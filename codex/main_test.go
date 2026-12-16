package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/colony-2/c2ops/codex/pkg/codex"
	"github.com/stretchr/testify/require"
)

func TestProviderProtocolProcess(t *testing.T) {
	if os.Getenv("C2OPS_TEST_PROVIDER_PROCESS") == "1" {
		main()
	}
}

func TestProviderProtocol(t *testing.T) {
	const capacity = `{"type":"turn.failed","error":{"message":"Selected model is at capacity. Please try a different model."}}`
	const rate = `{"type":"turn.failed","error":{"message":"unexpected status 429: private-body","code":"rate_limit_exceeded","status":429,"retry_after":330}}`
	const quota = `{"type":"turn.failed","error":{"message":"private-body","code":"insufficient_quota","status":429}}`
	const completedTool = `{"type":"item.completed","item":{"id":"command-1","type":"command_execution","status":"completed","aggregated_output":"private-tool-output"}}`
	for _, tc := range []struct {
		name, capability, stream, code string
		resume, floor, metrics         bool
	}{
		{name: "capacity", capability: "2", stream: capacity},
		{name: "rate limit", capability: "2", stream: rate, floor: true},
		{name: "legacy route", capability: "1", stream: capacity, code: "provider_retry_unsupported"},
		{name: "no capability", stream: capacity, code: "provider_retry_unsupported"},
		{name: "unknown protocol", capability: "2", stream: `not a JSON event: private-body`, code: "codex_protocol"},
		{name: "status-only 429", capability: "2", stream: `{"type":"turn.failed","error":{"status":429}}`, code: "codex_protocol"},
		{name: "permanent quota", capability: "2", stream: quota, code: "provider_quota"},
		{name: "terminal metrics", capability: "2", stream: completedTool + "\n" + quota, code: "provider_quota", metrics: true},
		{name: "expired retry", capability: "2", stream: capacity, code: "provider_retry_exhausted", resume: true},
		{name: "lost capability", stream: capacity, code: "provider_retry_unsupported", resume: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			binary := filepath.Join(root, "fake-codex")
			launches := filepath.Join(root, "launches")
			script := `#!/bin/sh
printf '%s\n' "$1" >> "$C2OPS_TEST_LAUNCHES"
if [ "$1" = "--version" ]; then echo codex-cli 0.161.0; exit 0; fi
echo private-stderr >&2
printf '%s\n' '{"type":"thread.started","thread_id":"test-thread"}' '{"type":"turn.started"}' "$C2OPS_TEST_STREAM"
exit 1
`
			require.NoError(t, os.WriteFile(binary, []byte(script), 0700))
			cmd := exec.Command(os.Args[0], "-test.run=^TestProviderProtocolProcess$")
			resume := ""
			if tc.resume {
				data, err := json.Marshal(map[string]any{"version": 2, "mode": "abandon", "count": 3, "eligible_at": time.Now().Add(-time.Hour), "retry_before": time.Now().Add(-time.Minute)})
				require.NoError(t, err)
				resume = string(data)
			}
			cmd.Env = append(os.Environ(),
				"C2OPS_TEST_PROVIDER_PROCESS=1", "C2OPS_TEST_STREAM="+tc.stream, "C2OPS_TEST_LAUNCHES="+launches,
				"C2J_CURRENT_JOB_ID=fixture", "C2J_OBJECT_OUTBOX="+filepath.Join(root, "objects"), "C2OPS_CODEX_BIN="+binary,
				"CODEX_HOME="+filepath.Join(root, "unused-home"), "C2J_EXTENSION_EAGAIN_VERSION=1", "C2J_EXTENSION_EAGAIN_TIMED_VERSION="+tc.capability,
				"C2J_EXTENSION_EAGAIN_RESUME="+resume)
			input, err := json.Marshal(codex.ExecOpInput{Prompt: "test", WorkdirPath: root, WorktreePath: root})
			require.NoError(t, err)
			cmd.Stdin = bytes.NewReader(input)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			var exit *exec.ExitError
			require.ErrorAs(t, cmd.Run(), &exit)
			outbox := filepath.Join(root, "outbox")
			if tc.resume {
				require.NoFileExists(t, launches)
			} else {
				native, err := os.ReadFile(filepath.Join(outbox, "stdout.jsonl"))
				require.NoError(t, err)
				require.Contains(t, string(native), tc.stream)
				require.FileExists(t, filepath.Join(outbox, "stderr.txt"))
			}
			if tc.code == "" {
				require.Equal(t, 77, exit.ExitCode(), stderr.String())
				require.Empty(t, stderr.String())
				require.Equal(t, 1, strings.Count(stdout.String(), "\n"))
				var wire struct {
					Eagain codex.RetryControl `json:"eagain"`
				}
				dec := json.NewDecoder(&stdout)
				dec.DisallowUnknownFields()
				require.NoError(t, dec.Decode(&wire))
				require.Equal(t, 2, wire.Eagain.Version)
				require.Equal(t, "abandon", wire.Eagain.Mode)
				require.Nil(t, wire.Eagain.NextInputs)
				require.Empty(t, wire.Eagain.CheckpointID)
				require.Equal(t, 6*time.Hour, wire.Eagain.RetryBefore.Sub(wire.Eagain.FailedAt))
				if tc.floor {
					require.WithinDuration(t, wire.Eagain.FailedAt.Add(330*time.Second), *wire.Eagain.NotBefore, time.Second)
				}
				require.NoFileExists(t, filepath.Join(outbox, "codex-error.json"))
				return
			}
			require.Equal(t, 1, exit.ExitCode(), stderr.String())
			if tc.metrics {
				require.JSONEq(t, `{
					"output":null,
					"metrics":{"version":1,"mutations":[{
						"name":"codex_tool_completions_total","kind":"counter","number_type":"int64","op":"add",
						"labels":{"op":"codex","tool_kind":"command_execution","result":"completed"},"value":1
					}]}
				}`, stdout.String())
			} else {
				require.Empty(t, stdout.String())
			}
			require.Equal(t, 1, strings.Count(stderr.String(), "\n"))
			require.True(t, strings.HasPrefix(stderr.String(), "["+tc.code+"] "), stderr.String())
			diagnostic, err := os.ReadFile(filepath.Join(outbox, "codex-error.json"))
			require.NoError(t, err)
			require.Less(t, len(diagnostic), 1024)
			require.NotContains(t, string(diagnostic), "private-")
			var failure struct {
				Code   string `json:"code"`
				Count  int    `json:"retry_count"`
				Stage  string `json:"stage"`
				Status int    `json:"provider_status"`
			}
			require.NoError(t, json.Unmarshal(diagnostic, &failure))
			require.Equal(t, tc.code, failure.Code)
			if tc.name == "status-only 429" {
				require.Equal(t, 429, failure.Status)
			}
			if tc.name == "expired retry" {
				require.Equal(t, 3, failure.Count)
				require.Equal(t, "retry_admission", failure.Stage)
			}
		})
	}
}

func TestRunRetainsNativeDiagnosticsOnFailure(t *testing.T) {
	for _, schemaFailure := range []bool{false, true} {
		name := "execution failure"
		if schemaFailure {
			name = "schema failure"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("C2J_OBJECT_OUTBOX", filepath.Join(root, "objects"))
			t.Setenv("CODEX_HOME", filepath.Join(root, "missing-host-home"))
			script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo codex-cli 0.161.0; exit 0; fi
printf '%s\n' '{"type":"thread.started","thread_id":"diagnostic-session"}'
printf '%s\n' '{"type":"turn.started"}'
`
			if schemaFailure {
				script += `printf '%s\n' '{"type":"item.completed","item":{"id":"answer","type":"agent_message","text":"not JSON"}}'
printf '%s\n' '{"type":"turn.completed","usage":{"input_tokens":1}}'
`
			} else {
				script += `printf '%s\n' '{"type":"error","message":"Missing API key"}'
printf '%s\n' '{"type":"turn.failed","error":{"message":"Missing API key"}}'
exit 1
`
			}
			binary := filepath.Join(root, "fake-codex")
			require.NoError(t, os.WriteFile(binary, []byte(script), 0755))
			t.Setenv("C2OPS_CODEX_BIN", binary)
			input := codex.ExecOpInput{Prompt: "test", WorkdirPath: root, WorktreePath: filepath.Join(root, "worktree")}
			if schemaFailure {
				zero := 0
				input.Output = codex.ResponseOutputSpec{Schema: json.RawMessage(`{"type":"object"}`), MaxRepairAttempts: &zero}
			}
			result, err := run(context.Background(), input)
			require.Error(t, err)
			require.Equal(t, "error", result.Output.Status)
			require.Equal(t, "diagnostic-session", result.Output.SessionID)
			require.NotEmpty(t, result.Output.Events)
			require.NotEmpty(t, result.Output.TerminalEvent)
			require.NotEmpty(t, result.Output.ErrorMessage)
			require.Nil(t, result.Output.Session)
			require.Empty(t, result.Objects)
			encoded, err := json.Marshal(result.Output)
			require.NoError(t, err)
			var public map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(encoded, &public))
			for _, field := range []string{"events", "items", "response_text", "terminal_event"} {
				require.NotContains(t, public, field)
			}
			transcript, err := os.ReadFile(filepath.Join(root, "outbox", "stdout.jsonl"))
			require.NoError(t, err)
			for _, event := range result.Output.Events {
				require.Contains(t, string(transcript), string(event))
			}
			if schemaFailure {
				require.Nil(t, result.Output.Response)
				require.Equal(t, "not JSON", result.Output.ResponseText)
				require.False(t, *result.Output.OutputSchemaValid)
			}
		})
	}
}
