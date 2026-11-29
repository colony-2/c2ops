package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"math"
	"strings"
)

type taskMetricsKey struct{}

type MetricReport struct {
	Version   int              `json:"version"`
	Mutations []metricMutation `json:"mutations"`
}

type metricMutation struct {
	Name       string            `json:"name"`
	Kind       string            `json:"kind"`
	NumberType string            `json:"number_type"`
	Op         string            `json:"op"`
	Unit       string            `json:"unit,omitempty"`
	Labels     map[string]string `json:"labels"`
	Value      int64             `json:"value"`
}

type taskMetrics struct {
	op      string
	report  MetricReport
	started bool
	prior   *usageSnapshot
}

type usageSnapshot struct {
	home, thread string
	usage        tokenCounts
}

func WithTaskMetrics(ctx context.Context, op string) (context.Context, func() *MetricReport) {
	meter := &taskMetrics{op: op, report: MetricReport{Version: 1}}
	return context.WithValue(ctx, taskMetricsKey{}, meter), func() *MetricReport {
		if len(meter.report.Mutations) == 0 {
			return nil
		}
		return &meter.report
	}
}

func metricsFrom(ctx context.Context) *taskMetrics {
	meter, _ := ctx.Value(taskMetricsKey{}).(*taskMetrics)
	return meter
}

func (meter *taskMetrics) add(name, unit string, labels map[string]string, value int64) {
	if meter == nil || value <= 0 {
		return
	}
	labels["op"] = meter.op
	for index := range meter.report.Mutations {
		series := &meter.report.Mutations[index]
		if series.Name == name && maps.Equal(series.Labels, labels) {
			if value <= math.MaxInt64-series.Value {
				previous := series.Value
				series.Value += value
				if len(meter.report.Mutations) >= 128 {
					if encoded, _ := json.Marshal(meter.report); len(encoded) > 64*1024 {
						series.Value = previous
					}
				}
			}
			return
		}
	}
	mutation := metricMutation{Name: name, Kind: "counter", NumberType: "int64", Op: "add", Unit: unit, Labels: labels, Value: value}
	if len(meter.report.Mutations) >= 256 {
		return
	}
	meter.report.Mutations = append(meter.report.Mutations, mutation)
	if encoded, _ := json.Marshal(meter.report); len(encoded) > 64*1024 {
		meter.report.Mutations = meter.report.Mutations[:len(meter.report.Mutations)-1]
	}
}

func (meter *taskMetrics) validation(check string, valid bool) {
	result := "failed"
	if valid {
		result = "passed"
	}
	meter.add("codex_validations_total", "", map[string]string{"check": check, "result": result}, 1)
}

type tokenCounts [4]*int64

var tokenFields = [...]string{"input_tokens", "cached_input_tokens", "output_tokens", "reasoning_output_tokens"}
var tokenTypes = [...]string{"input", "cached_input", "output", "reasoning_output"}

func parseTokenCounts(raw json.RawMessage) (counts tokenCounts, usable bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return counts, false
	}
	for index, key := range tokenFields {
		var value *int64
		if json.Unmarshal(fields[key], &value) == nil && value != nil && *value >= 0 {
			counts[index] = value
			usable = usable || *value > 0
		}
	}
	return counts, usable
}

var metricModels = map[string]struct{}{
	"gpt-4o": {}, "gpt-4o-mini": {}, "gpt-4.1": {}, "gpt-4.1-mini": {}, "gpt-4.1-nano": {},
	"gpt-5": {}, "gpt-5-mini": {}, "gpt-5-nano": {}, "gpt-5-codex": {},
	"gpt-5.1": {}, "gpt-5.1-codex": {}, "gpt-5.1-codex-max": {}, "gpt-5.1-codex-mini": {},
	"gpt-5.2": {}, "gpt-5.2-codex": {}, "gpt-5.3-codex": {}, "gpt-5.3-codex-spark": {},
	"gpt-5.4": {}, "gpt-5.4-mini": {}, "gpt-5.4-nano": {}, "gpt-5.5": {},
	"o1": {}, "o1-mini": {}, "o1-pro": {}, "o3": {}, "o3-mini": {}, "o3-pro": {}, "o4-mini": {},
}

func metricModel(reported, configured string) (string, string) {
	for _, candidate := range []struct{ model, source string }{{reported, "reported"}, {configured, "configured"}} {
		if _, known := metricModels[candidate.model]; known {
			return candidate.model, candidate.source
		}
	}
	return "unknown", "unknown"
}

func (meter *taskMetrics) observeLaunch(opts Options, events []json.RawMessage, clean bool) {
	if meter == nil {
		return
	}
	prior, fresh := meter.prior, !meter.started && opts.SessionID == ""
	meter.prior, meter.started = nil, true
	if opts.metricsRuntime != "0.161.0" {
		return
	}
	var thread, reported string
	var terminal json.RawMessage
	var usage json.RawMessage
	turn := 0
	turnEnded := false
	conflict := false
	seenItems := make(map[string]struct{})
	for _, raw := range events {
		var event struct {
			Type     string          `json:"type"`
			ThreadID string          `json:"thread_id"`
			Model    string          `json:"model"`
			Usage    json.RawMessage `json:"usage"`
			Item     struct {
				ID     string          `json:"id"`
				Type   string          `json:"type"`
				Status json.RawMessage `json:"status"`
			} `json:"item"`
		}
		if json.Unmarshal(raw, &event) != nil {
			continue
		}
		switch event.Type {
		case "thread.started":
			conflict = conflict || event.ThreadID == "" || (thread != "" && thread != event.ThreadID)
			thread = event.ThreadID
			reported = event.Model
		case "turn.started":
			turn++
			turnEnded = false
			if event.Model != "" {
				reported = event.Model
			}
			seenItems = make(map[string]struct{})
		case "turn.completed":
			turnEnded = true
			if terminal != nil {
				conflict = conflict || !bytes.Equal(raw, terminal)
				continue
			}
			if event.Model != "" {
				reported = event.Model
			}
			terminal, usage = raw, event.Usage
		case "turn.failed":
			turnEnded = true
			conflict = true
		case "item.completed":
			if thread == "" || turn == 0 || turnEnded || strings.TrimSpace(event.Item.ID) == "" {
				continue
			}
			if _, seen := seenItems[event.Item.ID]; seen {
				continue
			}
			var status string
			_ = json.Unmarshal(event.Item.Status, &status)
			result, recognized := nativeToolResult(event.Item.Type, status)
			if recognized {
				seenItems[event.Item.ID] = struct{}{}
				meter.add("codex_tool_completions_total", "", map[string]string{"tool_kind": event.Item.Type, "result": result}, 1)
			}
		}
	}
	counts, usable := parseTokenCounts(usage)
	if !clean || conflict || thread == "" || turn != 1 || !usable || (opts.SessionID != "" && thread != opts.SessionID) {
		return
	}
	meter.prior = &usageSnapshot{home: opts.CodexHome, thread: thread, usage: counts}
	provider := "unknown"
	if opts.API != nil {
		provider = "external"
	}
	model, source := metricModel(reported, opts.Model)
	for index, value := range counts {
		if value == nil {
			continue
		}
		var baseline int64
		if !fresh {
			if prior == nil || prior.home != opts.CodexHome || prior.thread != thread || opts.SessionID != thread || prior.usage[index] == nil {
				continue
			}
			baseline = *prior.usage[index]
		}
		if *value < baseline {
			meter.prior.usage[index] = nil
			continue
		}
		meter.add("llm_tokens_total", "{token}", map[string]string{"provider": provider, "model": model, "model_source": source, "token_type": tokenTypes[index]}, *value-baseline)
	}
}

func nativeToolResult(kind, status string) (string, bool) {
	if kind != "command_execution" {
		return "", false
	}
	if status == "completed" || status == "failed" || status == "declined" {
		return status, true
	}
	return "unknown", true
}
