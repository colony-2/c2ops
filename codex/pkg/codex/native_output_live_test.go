package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Runs against the actual pinned CLI and a local HTTP provider in the normal
// AMD64/ARM64 CI suite. No OpenAI account or external inference is involved.
func TestNativeRunOutputAndResumeSchema(t *testing.T) {
	requireCodexCLI(t)
	t.Setenv("C2J_OBJECT_OUTBOX", t.TempDir())
	api := newMockCodexAPI(t, []mockCodexTurn{
		{Summary: "Remembered native-output-memory"},
		{Summary: `{"answer":"invalid"}`},
		{Summary: `{"answer":42}`},
	})
	defer api.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	first := liveExecuteOptions(t, api)
	t.Setenv("CODEX_HOME", first.HostCodexHome)
	runInput := ExecOpInput{
		Prompt:       "Remember native-output-memory. Later return the answer 42.",
		Instructions: "initial-session-guidance: keep quoted \"text\".\nPreserve this guidance.",
		Env:          first.ExtraEnv, WorkdirPath: first.WorkDirRoot, WorktreePath: first.WorktreeRoot,
		ArtifactInboxPath: first.ArtifactInbox, ArtifactOutboxPath: first.ArtifactOutbox,
	}
	freshCtx, freshReport := WithTaskMetrics(ctx, "codex")
	output, err := Run(freshCtx, runInput)
	require.NoError(t, err)
	require.JSONEq(t, `"Remembered native-output-memory"`, string(output.Response))
	require.Equal(t, "completed", output.Status)
	require.NotEmpty(t, output.Events)
	require.NotEmpty(t, output.Items)
	require.NotEmpty(t, output.Usage)
	assertMeteredTokenValues(t, freshReport(), map[string]int64{"input": 2, "cached_input": 1, "output": 2, "reasoning_output": 1})
	require.NotEmpty(t, output.TerminalEvent)
	require.Equal(t, 0, *output.ExitCode)
	require.Nil(t, output.Workflow)
	requireArtifactOnlyTrace(t, first.ArtifactOutbox, output.NativeOutput, output)
	encoded, err := json.Marshal(output)
	require.NoError(t, err)
	var public map[string]any
	require.NoError(t, json.Unmarshal(encoded, &public))
	for _, field := range []string{"assistantSummary", "incompleteCategory", "pendingDependencies", "outcome"} {
		require.NotContains(t, public, field)
	}
	store := checkpointStore(t)
	draft := output.Objects[output.Session.Name]
	ref, err := store.Publish(ctx, draft.Type, draft.Metadata, draft.Files)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(first.WorkDirRoot))
	second := liveExecuteOptions(t, api)
	t.Setenv("CODEX_HOME", second.HostCodexHome)
	runInput = ExecOpInput{
		Prompt: "Return the remembered answer.", Session: hydrateSession(t, store, ref),
		Instructions: "ignored-continuation-guidance",
		Output:       ResponseOutputSpec{Schema: json.RawMessage(answerSchema)},
		Env:          second.ExtraEnv, WorkdirPath: second.WorkDirRoot, WorktreePath: second.WorktreeRoot,
		ArtifactInboxPath: second.ArtifactInbox, ArtifactOutboxPath: second.ArtifactOutbox,
	}
	repairCtx, repairReport := WithTaskMetrics(ctx, "codex")
	repaired, err := Run(repairCtx, runInput)
	require.NoError(t, err)
	require.Equal(t, output.SessionID, repaired.SessionID)
	require.NotNil(t, repaired.Session)
	require.True(t, *repaired.OutputSchemaValid)
	require.JSONEq(t, `{"answer":42}`, string(repaired.Response))
	require.Equal(t, 1, repaired.OutputRepairAttempts)
	require.Equal(t, "native", repaired.SchemaMode)
	assertMeteredTokenValues(t, repairReport(), map[string]int64{"input": 4, "cached_input": 3, "output": 6, "reasoning_output": 3})
	requireArtifactOnlyTrace(t, second.ArtifactOutbox, repaired.NativeOutput, repaired)
	var terminalInputs []int64
	for _, event := range repaired.Events {
		if strings.Contains(string(event), `"type":"turn.completed"`) {
			var terminal codexEvent
			require.NoError(t, json.Unmarshal(event, &terminal))
			counts, usable := parseTokenCounts(terminal.Usage)
			require.True(t, usable)
			terminalInputs = append(terminalInputs, *counts[0])
		}
	}
	require.Equal(t, []int64{5, 9}, terminalInputs)
	api.mu.Lock()
	defer api.mu.Unlock()
	require.Len(t, api.requests, 3)
	for _, request := range api.requests {
		requireInitialInstructions(t, request)
	}
	requireNoNativeSchema(t, api.requests[0])
	for _, request := range api.requests[1:] {
		text := request["text"].(map[string]any)
		format := text["format"].(map[string]any)
		require.Equal(t, "json_schema", format["type"])
		schema, err := json.Marshal(format["schema"])
		require.NoError(t, err)
		require.JSONEq(t, answerSchema, string(schema), "must send exactly the user's schema")
		history, err := json.Marshal(request["input"])
		require.NoError(t, err)
		require.Contains(t, string(history), "native-output-memory")
	}
}

func TestFreshNativeSchemaRepairMetersBothLaunches(t *testing.T) {
	requireCodexCLI(t)
	t.Setenv("C2J_OBJECT_OUTBOX", t.TempDir())
	api := newMockCodexAPI(t, []mockCodexTurn{{Summary: `{"answer":"invalid"}`}, {Summary: `{"answer":42}`}})
	defer api.Close()
	opts := liveExecuteOptions(t, api)
	t.Setenv("CODEX_HOME", opts.HostCodexHome)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx, report := WithTaskMetrics(ctx, "codex")
	output, err := Run(ctx, ExecOpInput{
		Prompt: "Return the answer 42.", Output: ResponseOutputSpec{Schema: json.RawMessage(answerSchema)},
		Env: opts.ExtraEnv, WorkdirPath: opts.WorkDirRoot, WorktreePath: opts.WorktreeRoot,
		ArtifactInboxPath: opts.ArtifactInbox, ArtifactOutboxPath: opts.ArtifactOutbox,
	})
	require.NoError(t, err)
	require.Equal(t, 1, output.OutputRepairAttempts)
	assertMeteredTokenValues(t, report(), map[string]int64{"input": 5, "cached_input": 3, "output": 6, "reasoning_output": 3})
	repairAndValidation := map[string]int64{}
	for _, mutation := range report().Mutations {
		switch mutation.Name {
		case "codex_repair_attempts_total":
			repairAndValidation[mutation.Labels["repair_kind"]] = mutation.Value
		case "codex_validations_total":
			repairAndValidation[mutation.Labels["check"]+":"+mutation.Labels["result"]] = mutation.Value
		}
	}
	require.Equal(t, map[string]int64{"schema": 1, "schema_response:passed": 1, "schema_response:failed": 1}, repairAndValidation)
	requireArtifactOnlyTrace(t, opts.ArtifactOutbox, output.NativeOutput, output)
}

func requireArtifactOnlyTrace(t *testing.T, outbox string, native NativeOutput, output any) {
	t.Helper()
	encoded, err := json.Marshal(output)
	require.NoError(t, err)
	var public map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(encoded, &public))
	for _, field := range []string{"events", "items", "response_text", "terminal_event"} {
		require.NotContains(t, public, field)
	}
	require.JSONEq(t, string(native.Usage), string(public["usage"]))
	restored, err := parseJSONL(filepath.Join(outbox, "stdout.jsonl"))
	require.NoError(t, err)
	require.Equal(t, native.Events, restored.Events)
	require.Equal(t, native.Items, restored.Items)
	require.Equal(t, native.ResponseText, restored.ResponseText)
	require.Equal(t, native.TerminalEvent, restored.TerminalEvent)
}

func TestNativeSchemaRejectionFallsBackToPromptAndLocalValidation(t *testing.T) {
	requireCodexCLI(t)
	api := newMockCodexAPI(t, []mockCodexTurn{
		{SchemaRejection: true}, {Summary: `{"answer":42}`},
	})
	defer api.Close()
	opts := liveExecuteOptions(t, api)
	opts.StructuredSchema = []byte(answerSchema)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx, report := WithTaskMetrics(ctx, "codex")
	result, out, errout, dir, err := Execute(ctx, opts)
	defer cleanupArtifacts(out, errout, dir)
	require.NoError(t, err)
	require.Equal(t, StatusCompleted, result.Status, result.ErrorMessage)
	require.True(t, *result.OutputSchemaValid)
	require.JSONEq(t, `{"answer":42}`, string(result.Response))
	require.Equal(t, "prompt", result.SchemaMode)
	require.Equal(t, 1, result.OutputRepairAttempts)
	require.ElementsMatch(t, []metricMutation{
		{Name: "codex_repair_attempts_total", Kind: "counter", NumberType: "int64", Op: "add", Value: 1, Labels: map[string]string{"op": "codex", "repair_kind": "schema"}},
		{Name: "codex_validations_total", Kind: "counter", NumberType: "int64", Op: "add", Value: 1, Labels: map[string]string{"op": "codex", "check": "schema_response", "result": "passed"}},
	}, report().Mutations)
	logs, err := os.ReadFile(out)
	require.NoError(t, err)
	require.Contains(t, string(logs), "invalid_json_schema")
	api.mu.Lock()
	defer api.mu.Unlock()
	require.Len(t, api.requests, 2)
	requireNoNativeSchema(t, api.requests[1])
	prompt, err := json.Marshal(api.requests[1]["input"])
	require.NoError(t, err)
	require.Contains(t, string(prompt), "Native structured output is unavailable")
	require.Contains(t, string(prompt), "answer")
}

func requireNoNativeSchema(t *testing.T, request map[string]any) {
	t.Helper()
	if text, ok := request["text"].(map[string]any); ok {
		if format, ok := text["format"].(map[string]any); ok {
			require.NotEqual(t, "json_schema", format["type"])
		}
	}
}

func TestArtifactTextNativeSessionAndRepairs(t *testing.T) {
	requireCodexCLI(t)
	for _, rejection := range []bool{false, true} {
		t.Run(fmt.Sprintf("nativeRejection=%t", rejection), func(t *testing.T) {
			t.Setenv("C2J_OBJECT_OUTBOX", t.TempDir())
			secondTurn := mockCodexTurn{Summary: `{"answer":"invalid"}`}
			if rejection {
				secondTurn = mockCodexTurn{SchemaRejection: true}
			}
			api := newMockCodexAPI(t, []mockCodexTurn{{Summary: "remembered"}, secondTurn, {Summary: `{"answer":42}`}})
			defer api.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			first := liveExecuteOptions(t, api)
			t.Setenv("CODEX_HOME", first.HostCodexHome)
			input := ExecOpInput{Prompt: "Remember the answer 42.", Env: first.ExtraEnv,
				WorkdirPath: first.WorkDirRoot, WorktreePath: first.WorktreeRoot,
				ArtifactInboxPath: first.ArtifactInbox, ArtifactOutboxPath: first.ArtifactOutbox,
				InstructionsFile: artifactTextFixture(t, first.WorkDirRoot, "instructions.txt", "initial-session-guidance: keep quoted \"text\".\nPreserve this guidance."),
				PromptPrefixFile: artifactTextFixture(t, first.WorkDirRoot, "prefix.txt", "initial-prefix-marker\t\r\n"),
			}
			output, err := Run(ctx, input)
			require.NoError(t, err)
			store := checkpointStore(t)
			draft := output.Objects[output.Session.Name]
			ref, err := store.Publish(ctx, draft.Type, draft.Metadata, draft.Files)
			require.NoError(t, err)
			require.NoError(t, os.RemoveAll(first.WorkDirRoot))
			second := liveExecuteOptions(t, api)
			t.Setenv("CODEX_HOME", second.HostCodexHome)
			input = ExecOpInput{Prompt: "Return the remembered answer.", Session: hydrateSession(t, store, ref), Env: second.ExtraEnv,
				WorkdirPath: second.WorkDirRoot, WorktreePath: second.WorktreeRoot,
				ArtifactInboxPath: second.ArtifactInbox, ArtifactOutboxPath: second.ArtifactOutbox,
				InstructionsFile: artifactTextFixture(t, second.WorkDirRoot, "instructions.txt", "ignored-continuation-guidance"),
				PromptPrefixFile: artifactTextFixture(t, second.WorkDirRoot, "prefix.txt", "current-prefix-marker"),
				Output:           ResponseOutputSpec{Schema: json.RawMessage(answerSchema)},
				StatusContract:   StatusContractRef{Path: "status.json"},
			}
			repaired, err := Run(ctx, input)
			require.NoError(t, err)
			require.Equal(t, output.SessionID, repaired.SessionID)
			require.True(t, *repaired.OutputSchemaValid)
			require.Equal(t, 1, repaired.OutputRepairAttempts)
			api.mu.Lock()
			defer api.mu.Unlock()
			require.Len(t, api.requests, 3)
			for i, request := range api.requests {
				requireInitialInstructions(t, request)
				history, err := json.Marshal(request["input"])
				require.NoError(t, err)
				require.Equal(t, 1, strings.Count(string(history), "initial-prefix-marker"))
				wantCurrent := 0
				if i > 0 {
					wantCurrent = 1
				}
				require.Equal(t, wantCurrent, strings.Count(string(history), "current-prefix-marker"))
			}
			if rejection {
				require.Equal(t, "prompt", repaired.SchemaMode)
				requireNoNativeSchema(t, api.requests[2])
				history, err := json.Marshal(api.requests[2]["input"])
				require.NoError(t, err)
				require.Contains(t, string(history), "Native structured output is unavailable")
				require.Contains(t, string(history), "Execution contract:")
				require.Contains(t, string(history), "Return the remembered answer.")
			}
		})
	}
}

// Verify the provider sees the original developer message, exactly once, even
// after restoring a checkpoint on a different worker and repairing a response.
func requireInitialInstructions(t *testing.T, request map[string]any) {
	t.Helper()
	history, err := json.Marshal(request["input"])
	require.NoError(t, err)
	require.NotContains(t, string(history), "ignored-continuation-guidance")
	require.Equal(t, 1, strings.Count(string(history), "initial-session-guidance"))
	found := false
	for _, raw := range request["input"].([]any) {
		message, ok := raw.(map[string]any)
		if !ok || message["role"] != "developer" {
			continue
		}
		content, err := json.Marshal(message["content"])
		require.NoError(t, err)
		if strings.Contains(string(content), "initial-session-guidance") {
			found = true
		}
	}
	require.True(t, found, "instructions must be a developer message")
}
