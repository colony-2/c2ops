package codex

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func assertMeteredTokenValues(t *testing.T, report *MetricReport, want map[string]int64) {
	t.Helper()
	got := map[string]int64{}
	if report != nil {
		require.Equal(t, 1, report.Version)
		for _, mutation := range report.Mutations {
			if mutation.Name == "llm_tokens_total" {
				require.Equal(t, "{token}", mutation.Unit)
				require.Equal(t, "counter", mutation.Kind)
				require.Equal(t, "int64", mutation.NumberType)
				require.Equal(t, "add", mutation.Op)
				got[mutation.Labels["token_type"]] += mutation.Value
			}
		}
	}
	require.Equal(t, want, got)
}

func TestMeteredNativeToolCompletionBoundaries(t *testing.T) {
	ctx, report := WithTaskMetrics(context.Background(), "skill.run")
	events := []json.RawMessage{}
	for _, event := range []string{
		`{"type":"thread.started","thread_id":"thread"}`,
		`{"type":"turn.started"}`,
		`{"type":"item.started","item":{"id":"command","type":"command_execution"}}`,
		`{"type":"item.updated","item":{"id":"command","type":"command_execution","status":"failed"}}`,
		`{"type":"item.completed","item":{"id":"command","type":"command_execution","status":"declined"}}`,
		`{"type":"item.completed","item":{"id":"command","type":"command_execution","status":"failed"}}`,
		`{"type":"item.completed","item":{"id":"patch","type":"file_change","status":"failed"}}`,
		`{"type":"item.completed","item":{"id":"mcp","type":"mcp_tool_call","status":"completed"}}`,
		`{"type":"item.completed","item":{"id":"collab","type":"collab_tool_call","status":"declined"}}`,
		`{"type":"item.completed","item":{"id":"search","type":"web_search","status":"completed"}}`,
		`{"type":"item.completed","item":{"id":"bad_status","type":"command_execution","status":8}}`,
		`{"type":"item.completed","item":{"type":"command_execution","status":"failed"}}`,
		`{"type":"item.started","item":{"id":"incomplete","type":"mcp_tool_call"}}`,
		`{"type":"turn.completed"}`,
		`{"type":"turn.started"}`,
		`{"type":"item.completed","item":{"id":"command","type":"command_execution","status":"failed"}}`,
		`{"type":"turn.failed"}`,
	} {
		events = append(events, json.RawMessage(event))
	}
	meter := metricsFrom(ctx)
	meter.observeLaunch(Options{metricsRuntime: "0.157.1"}, events, true)
	require.Nil(t, report())
	for range 2 {
		meter.observeLaunch(Options{metricsRuntime: "0.161.0"}, events, false)
	}
	got := map[string]int64{}
	for _, mutation := range report().Mutations {
		require.Equal(t, "codex_tool_completions_total", mutation.Name)
		require.Equal(t, "skill.run", mutation.Labels["op"])
		require.Len(t, mutation.Labels, 3)
		got[mutation.Labels["tool_kind"]+":"+mutation.Labels["result"]] = mutation.Value
	}
	require.Equal(t, map[string]int64{
		"command_execution:declined": 2, "command_execution:failed": 2, "command_execution:unknown": 2,
	}, got)
}

func TestMeteredLaunchContinuity(t *testing.T) {
	ctx, report := WithTaskMetrics(context.Background(), "codex")
	meter := metricsFrom(ctx)
	opts := Options{CodexHome: "private", metricsRuntime: "0.161.0"}
	observe := func(thread, usage string, clean bool) {
		terminal := json.RawMessage(`{"type":"turn.completed","usage":` + usage + `}`)
		meter.observeLaunch(opts, []json.RawMessage{
			json.RawMessage(`{"type":"thread.started","thread_id":"` + thread + `"}`),
			json.RawMessage(`{"type":"turn.started"}`), terminal, terminal,
		}, clean)
	}
	observe("test", `{"input_tokens":9007199254740993,"output_tokens":10,"cache_write_input_tokens":11}`, true)
	opts.SessionID = "test"
	observe("test", `{"input_tokens":9007199254740995,"output_tokens":16,"reasoning_output_tokens":2,"cache_write_input_tokens":15}`, true)
	assertMeteredTokenValues(t, report(), map[string]int64{"input": 9007199254740995, "output": 16})
	observe("test", `{"input_tokens":9007199254740997}`, false)
	observe("test", `{"input_tokens":9007199254740999}`, true)
	observe("test", `{"input_tokens":0}`, true)
	observe("test", `{"input_tokens":9007199254741000}`, true)
	observe("wrong", `{"input_tokens":9007199254741001}`, true)
	observe("test", `{"input_tokens":9007199254741002}`, true)
	assertMeteredTokenValues(t, report(), map[string]int64{"input": 9007199254740995, "output": 16})
}

func TestModelAttributionRejectsUnsafeLabels(t *testing.T) {
	for _, test := range []struct{ reported, configured, model, source string }{
		{"gpt-5.4", "gpt-5.3-codex", "gpt-5.4", "reported"},
		{"https://example.test/hidden", "gpt-5.3-codex", "gpt-5.3-codex", "configured"},
		{"gpt-gateway.internal", "gpt-5.4", "gpt-5.4", "configured"},
		{"gpt-5.4.internal", "gpt-gateway.internal", "unknown", "unknown"},
		{"sk-fixture-secret", "../gpt-5.4", "unknown", "unknown"},
		{"", "gpt-5.4-a-very-long-model-identifier-not-suitable-for-metrics", "unknown", "unknown"},
	} {
		model, source := metricModel(test.reported, test.configured)
		require.Equal(t, test.model, model)
		require.Equal(t, test.source, source)
	}
}
