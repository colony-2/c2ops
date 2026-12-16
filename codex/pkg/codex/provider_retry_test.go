package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const auditedReconnect = `{"type":"error","message":"Reconnecting... waiting for network (Connection failed: error sending request)"}`
const auditedCapacity = `{"type":"turn.failed","error":{"message":"Selected model is at capacity. Please try a different model."}}`

func TestItemTypeStreamCompatibility(t *testing.T) {
	const thread = "test-thread"
	const done = `{"type":"turn.completed"}`
	source := t.TempDir()
	seedTestSession(t, source, thread)
	fixture := filepath.Join(t.TempDir(), "home")
	require.NoError(t, exportSessionHome(source, fixture))

	installFakeCodex(t, `#!/bin/sh
set -eu
if [ "$1" = "--version" ]; then echo codex-cli 0.161.0; exit 0; fi
cp -R "$C2OPS_TEST_SESSION/." "$CODEX_HOME/"
printf '%s\n' '{"type":"thread.started","thread_id":"test-thread"}' '{"type":"turn.started"}' "$C2OPS_TEST_ITEM" "$C2OPS_TEST_TERMINAL"
if [ "$C2OPS_TEST_TERMINAL" = '{"type":"turn.completed"}' ]; then exit 0; fi
exit 1
`)

	t.Setenv("C2OPS_TEST_SESSION", fixture)
	t.Setenv("C2J_EXTENSION_EAGAIN_TIMED_VERSION", "2")
	t.Setenv("C2J_EXTENSION_EAGAIN_RESUME", "")
	for _, test := range []struct {
		name, item, terminal, code string
	}{
		{"canonical", `{"id":"answer","type":"agent_message","text":"hello"}`, done, ""},
		{"alias", `{"id":"answer","item_type":"agent_message","text":"hello"}`, done, ""},
		{"canonical takes precedence", `{"id":"answer","type":"agent_message","item_type":"error","text":"hello"}`, done, ""},
		{"missing kind", `{"id":"answer","text":"hello"}`, done, "codex_protocol"},
		{"missing identity", `{"item_type":"agent_message","text":"hello"}`, done, "codex_protocol"},
		{"unverified alias tool result", `{"id":"command","item_type":"command_execution","command":"echo note","status":"completed","exit_code":0}`, auditedCapacity, "codex_checkpoint"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("C2J_OBJECT_OUTBOX", filepath.Join(root, "objects"))
			t.Setenv("C2OPS_TEST_ITEM", `{"type":"item.completed","item":`+test.item+`}`)
			t.Setenv("C2OPS_TEST_TERMINAL", test.terminal)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			output, err := Run(RequireManagedRetryRoute(ctx), ExecOpInput{Prompt: "test", WorkdirPath: root, WorktreePath: root})
			if test.code != "" {
				var failure *execFailure
				require.ErrorAs(t, err, &failure)
				require.Equal(t, test.code, failure.Code)
				require.Nil(t, output.Session)
				require.Empty(t, output.Objects)
				require.NoFileExists(t, filepath.Join(root, "outbox", retryDir, retryMarkerName))
				return
			}
			require.NoError(t, err)
			require.Equal(t, string(StatusCompleted), output.Status)
			require.JSONEq(t, `"hello"`, string(output.Response))
			require.Equal(t, thread, output.SessionID)
			require.NotNil(t, output.Session)
			require.Contains(t, output.Objects, "session")
			export := output.Objects["session"].Files["home"]
			require.FileExists(t, filepath.Join(export, "state_5.sqlite"))
			require.FileExists(t, filepath.Join(export, "sessions", thread+".jsonl"))
		})
	}
}

func TestProviderFailureSignals(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		raw, code string
		retry     bool
	}{
		{auditedReconnect, "provider_transport", true},
		{auditedCapacity, "provider_capacity", true},
		{`{"type":"turn.failed","error":{"status":429}}`, "", false},
		{`{"type":"turn.failed","error":{"message":"unexpected status 429 Too Many Requests"}}`, "", false},
		{`{"type":"turn.failed","error":{"status":429,"retry_after":60,"message":"stream disconnected before completion: unexpected status 429"}}`, "", false},
		{`{"type":"turn.failed","error":{"message":"unexpected status 429 Too Many Requests: Rate limit reached for the model"}}`, "provider_rate_limit", true},
		{`{"type":"turn.failed","error":{"code":"rate_limit_exceeded"}}`, "provider_rate_limit", true},
		{`{"type":"turn.failed","error":{"code":"insufficient_quota","status":429}}`, "provider_quota", false},
		{`{"type":"turn.failed","error":{"message":"503"}}`, "", false},
		{`{"type":"turn.failed","error":{"message":"unexpected status 503 Service Unavailable"}}`, "provider_unavailable", true},
		{`{"type":"turn.failed","error":{"message":"unexpected status 401 Unauthorized"}}`, "provider_auth", false},
		{`{"type":"turn.failed","error":{"code":"model_not_found"}}`, "provider_request", false},
		{`{"type":"turn.failed","error":{"message":"could not decode provider response"}}`, "", false},
		{`{"type":"item.completed","item":{"type":"agent_message","text":"Selected model is at capacity."}}`, "", false},
	} {
		failure, _ := classifyProviderEvent([]byte(tc.raw), now)
		require.Equal(t, tc.code, failure.code, tc.raw)
		require.Equal(t, tc.retry, failure.retry, tc.raw)
	}
	failure, _ := classifyProviderEvent([]byte(`{"type":"turn.failed","error":{"code":"rate_limit_exceeded","status":429,"retry_after":320}}`), now)
	require.Equal(t, now.Add(320*time.Second), failure.minimum)
}

func TestProviderWatchdogProgress(t *testing.T) {
	obs := newProviderObserver()
	start := time.Now()
	obs.observe([]byte(`{"type":"turn.started"}`), start)
	deadline, code := obs.deadline(start)
	require.Equal(t, "codex_startup_timeout", code)
	require.Equal(t, start.Add(5*time.Minute), deadline)
	obs.observe([]byte(auditedReconnect), start.Add(time.Second))
	obs.observe([]byte(auditedReconnect), start.Add(time.Minute))
	obs.observe([]byte(`{"type":"turn.started"}`), start.Add(time.Minute))
	deadline, code = obs.deadline(start)
	require.Equal(t, "provider_transport", code)
	require.Equal(t, start.Add(time.Second+2*time.Minute), deadline)
	obs.observe([]byte(`{"type":"item.started","item":{"type":"command_execution","id":"tool"}}`), start.Add(time.Minute))
	deadline, _ = obs.deadline(start)
	require.True(t, deadline.IsZero(), "silent in-flight tool is not a startup stall")
	obs.observe([]byte(auditedReconnect), start.Add(2*time.Minute))
	obs.observe([]byte(`{"type":"turn.completed"}`), start.Add(2*time.Minute+time.Second))
	failure, uncertain := obs.finish()
	require.Empty(t, failure.code)
	require.False(t, uncertain)
}

func TestProviderWatchdogStopsChild(t *testing.T) {
	for _, reconnect := range []bool{false, true} {
		t.Run(fmt.Sprint(reconnect), func(t *testing.T) {
			script := `while :; do echo heartbeat >&2; sleep .02; done`
			code := "codex_startup_timeout"
			if reconnect {
				script = `while :; do printf '%s\n' '` + auditedReconnect + `'; sleep .02; done`
				code = "provider_transport"
			}
			cmd := exec.Command("sh", "-c", script)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			collector := newOutputCollector(io.Discard, io.Discard)
			collector.provider = newProviderObserver()
			collector.provider.reconnectTimeout = 200 * time.Millisecond
			collector.provider.startupTimeout = 500 * time.Millisecond
			cmd.Stdout, cmd.Stderr = collector.stdoutWriter(), collector.stderrWriter()
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			var stop *watchdogStop
			require.ErrorAs(t, runCommandWithWatchdog(ctx, cmd, 0, collector), &stop)
			require.Equal(t, code, stop.code)
			require.NotNil(t, cmd.ProcessState)
			require.ErrorIs(t, syscall.Kill(cmd.Process.Pid, 0), syscall.ESRCH)
		})
	}
}

func TestProviderRetryCheckpointAcrossAttempts(t *testing.T) {
	installFakeCodex(t, "#!/bin/sh\necho codex-cli 0.161.0\n")
	t.Setenv("C2J_OBJECT_OUTBOX", t.TempDir())
	t.Setenv(timedVersionEnv, "2")
	t.Setenv(retryResumeEnv, "")
	ctx := RequireManagedRetryRoute(context.Background())
	oldExecute := executeLibrary
	t.Cleanup(func() { executeLibrary = oldExecute })
	thread := "thread-retry"
	originalPrompt := "Repeat a completed action if replayed"
	const message = `{"type":"item.completed","item":{"type":"agent_message","id":"item_0","text":"Work already recorded"}}`
	const tool = `{"type":"item.completed","item":{"type":"command_execution","id":"item_1","command":"echo note","aggregated_output":"note\n","exit_code":0,"status":"completed"}}`
	const metadata = `{"type":"session_meta","payload":{"id":"thread-retry"}}`
	const turn = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn-1"}}`
	const savedMessage = `{"type":"event_msg","payload":{"type":"item_completed","thread_id":"thread-retry","turn_id":"turn-1","item":{"type":"AgentMessage","id":"msg_11","content":[{"type":"Text","text":"Work already recorded"}]}}}`
	const savedResponse = `{"type":"response_item","payload":{"type":"message","id":"msg_11","role":"assistant","content":[{"type":"output_text","text":"Work already recorded"}]}}`
	const savedCall = `{"type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"call-1"}}`
	const savedTool = `{"type":"event_msg","payload":{"type":"item_completed","thread_id":"thread-retry","turn_id":"turn-1","item":{"type":"CommandExecution","id":"call-1","command":["echo","note"],"status":"completed","aggregated_output":"note\n","exit_code":0}}}`
	const savedResult = `{"type":"response_item","payload":{"type":"function_call_output","call_id":"call-1","output":"Chunk ID: example\nProcess exited with code 0\nOutput:\nnote\n"}}`
	for _, scenario := range []string{"restore", "missing-result", "wrong-order", "different-turn", "unexpected-action", "tampered-export", "retained-early-failure", "v1-retains-artifacts"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			outbox := filepath.Join(root, "outbox")
			input := ExecOpInput{Prompt: originalPrompt, WorkdirPath: root, WorktreePath: root}
			if scenario == "v1-retains-artifacts" {
				t.Setenv(timedVersionEnv, "")
				t.Setenv("C2J_CURRENT_JOB_ID", "test-job")
			}
			executeLibrary = func(_ context.Context, opts Options) (Result, string, string, string, error) {
				require.Equal(t, originalPrompt, opts.Prompt)
				seedTestSession(t, opts.CodexHome, thread)
				lines := []string{metadata, turn, savedMessage, savedCall, savedTool, savedResponse, savedResult}
				switch scenario {
				case "missing-result":
					lines = lines[:6]
				case "wrong-order":
					lines[2], lines[4] = lines[4], lines[2]
				case "different-turn":
					lines = append(lines[:2:2], strings.ReplaceAll(turn, "turn-1", "turn-2"), strings.ReplaceAll(savedMessage, "turn-1", "turn-2"), savedCall, strings.ReplaceAll(savedTool, "turn-1", "turn-2"), savedResponse, savedResult)
				case "unexpected-action":
					lines = append(lines, `{"type":"response_item","payload":{"type":"function_call","call_id":"unobserved"}}`)
				}
				require.NoError(t, os.WriteFile(filepath.Join(opts.CodexHome, "sessions", thread+".jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0600))
				return Result{Status: StatusError, SessionID: thread, NativeOutput: NativeOutput{SchemaMode: "prompt", OutputRepairAttempts: 1, Events: []json.RawMessage{json.RawMessage(`{"type":"turn.started"}`), json.RawMessage(message), json.RawMessage(tool)}}, failure: providerFailure{code: "provider_capacity", retry: true}}, "", "", "", nil
			}
			output, err := Run(ctx, input)
			require.Empty(t, output.Objects)
			var control *RetryControl
			if scenario == "missing-result" || scenario == "wrong-order" || scenario == "different-turn" || scenario == "unexpected-action" {
				require.ErrorContains(t, err, "[codex_checkpoint]")
				require.NoFileExists(t, filepath.Join(outbox, retryDir, retryMarkerName))
				return
			}
			if scenario == "v1-retains-artifacts" {
				require.ErrorContains(t, err, "[provider_retry_unsupported]")
				require.FileExists(t, filepath.Join(outbox, retryDir, retryMarkerName))
				return
			}
			require.ErrorAs(t, err, &control)
			require.Equal(t, "persist", control.Mode)
			require.Equal(t, 6*time.Hour, control.RetryBefore.Sub(control.FailedAt))
			marker, err := os.ReadFile(filepath.Join(outbox, retryDir, retryMarkerName))
			require.NoError(t, err)
			require.Equal(t, digestBytes(marker), control.CheckpointID)
			replacement := t.TempDir()
			restoredOutbox := filepath.Join(replacement, "outbox")
			require.NoError(t, copyDirContents(outbox, restoredOutbox))
			require.NoError(t, os.RemoveAll(root))
			retryState, err := json.Marshal(retryResume{Version: 2, Mode: "persist", Count: 1, EligibleAt: time.Now().Add(-time.Second), RetryBefore: control.RetryBefore, CheckpointID: control.CheckpointID})
			require.NoError(t, err)
			t.Setenv(retryResumeEnv, string(retryState))
			input.WorkdirPath, input.WorktreePath = replacement, replacement
			executeLibrary = func(_ context.Context, opts Options) (Result, string, string, string, error) {
				require.Equal(t, thread, opts.SessionID)
				require.Equal(t, continuePrompt, opts.Prompt)
				require.Equal(t, 1, opts.retryRepairs)
				require.Equal(t, "prompt", opts.retrySchemaMode)
				file, _, err := openRollout(opts.CodexHome, thread)
				require.NoError(t, err)
				defer file.Close()
				data, err := io.ReadAll(file)
				require.NoError(t, err)
				require.Contains(t, string(data), savedResult)
				if scenario == "retained-early-failure" {
					return Result{SessionID: thread, Status: StatusError, failure: providerFailure{code: "provider_capacity", retry: true}}, "", "", "", nil
				}
				return Result{SessionID: thread, Status: StatusCompleted}, "", "", "", nil
			}
			if scenario == "tampered-export" {
				require.NoError(t, os.WriteFile(filepath.Join(restoredOutbox, retryDir, "home", "sessions", thread+".jsonl"), []byte(metadata), 0600))
				executeLibrary = func(context.Context, Options) (Result, string, string, string, error) {
					t.Fatal("must not launch")
					return Result{}, "", "", "", nil
				}
				_, err := Run(ctx, input)
				require.ErrorContains(t, err, "[codex_checkpoint]")
				return
			}
			output, err = Run(ctx, input)
			if scenario == "retained-early-failure" {
				var next *RetryControl
				require.ErrorAs(t, err, &next)
				require.Equal(t, control.CheckpointID, next.CheckpointID)
				require.Equal(t, control.RetryBefore, next.RetryBefore)
				return
			}
			require.NoError(t, err)
			require.NotEmpty(t, output.Objects)
			require.NoDirExists(t, filepath.Join(restoredOutbox, retryDir))
		})
	}
}

func TestProviderRetryNativeRollout(t *testing.T) {
	requireCodexCLI(t)
	t.Setenv("C2J_OBJECT_OUTBOX", t.TempDir())
	api := newMockCodexAPI(t, []mockCodexTurn{{Command: "printf note"}, {Summary: "An answer"}})
	defer api.Close()
	opts := liveExecuteOptions(t, api)
	t.Setenv("CODEX_HOME", opts.HostCodexHome)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	output, err := Run(ctx, ExecOpInput{Prompt: "test", Env: opts.ExtraEnv, WorkdirPath: opts.WorkDirRoot, WorktreePath: opts.WorktreeRoot})
	require.NoError(t, err)
	trace, err := observeRetryTrace(output, output.SessionID)
	require.NoError(t, err)
	home := output.Objects["session"].Files["home"]
	_, err = proveProgress(home, output.SessionID, rolloutBaseline{}, trace)
	require.NoError(t, err)

	t.Run("gateway_after_tool", func(t *testing.T) {
		t.Setenv(timedVersionEnv, "2")
		t.Setenv(retryResumeEnv, "")
		provider := newMockCodexAPI(t, []mockCodexTurn{{Command: "printf checkpoint-result"}, {FailureStatus: 503}})
		defer provider.Close()
		opts := liveExecuteOptions(t, provider)
		t.Setenv("CODEX_HOME", opts.HostCodexHome)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		output, err := Run(RequireManagedRetryRoute(ctx), ExecOpInput{Prompt: "test", Env: opts.ExtraEnv, WorkdirPath: opts.WorkDirRoot, WorktreePath: opts.WorktreeRoot, ArtifactOutboxPath: opts.ArtifactOutbox})
		var control *RetryControl
		require.ErrorAs(t, err, &control, output.ErrorMessage)
		require.Equal(t, "persist", control.Mode)
		require.Equal(t, &map[string]any{}, control.NextInputs)
		input, marker, err := restoreRetry(opts.ArtifactOutbox, control.CheckpointID)
		require.NoError(t, err)
		require.Equal(t, output.SessionID, marker.SessionID)
		rollout, _, err := openRollout(input.Files["home"], marker.SessionID)
		require.NoError(t, err)
		defer rollout.Close()
		data, err := io.ReadAll(rollout)
		require.NoError(t, err)
		require.Contains(t, string(data), `"type":"function_call_output"`)
		require.Contains(t, string(data), "checkpoint-result")
	})
}

func TestProviderRetryCutoff(t *testing.T) {
	t.Setenv(timedVersionEnv, "2")
	failed := time.Now().UTC()
	deadline := failed.Add(time.Hour)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	control, err := makeRetryControl(ctx, providerFailure{minimum: failed.Add(6 * time.Minute)}, retryResume{}, "", failed)
	require.NoError(t, err)
	require.Equal(t, deadline, control.RetryBefore)
	require.Equal(t, failed.Add(6*time.Minute), *control.NotBefore)
	_, err = makeRetryControl(ctx, providerFailure{minimum: deadline}, retryResume{}, "", failed)
	require.ErrorContains(t, err, "[provider_retry_exhausted]")
	_, err = makeRetryControl(ctx, providerFailure{}, retryResume{RetryBefore: failed.Add(13 * time.Second)}, "", failed)
	require.ErrorContains(t, err, "[provider_retry_exhausted]")
	cancel()
	_, err = makeRetryControl(ctx, providerFailure{}, retryResume{}, "", failed)
	require.ErrorIs(t, err, context.Canceled)
}
