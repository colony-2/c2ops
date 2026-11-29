package main

import (
	"bytes"
	"encoding/json"
	"testing"
)

func assertBuildFailureEnvelope(t *testing.T, raw []byte) {
	t.Helper()
	if len(bytes.TrimSpace(raw)) == 0 {
		return
	}
	var env struct {
		Output  json.RawMessage `json:"output"`
		Metrics buildMetrics    `json:"metrics"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || string(env.Output) != "null" || env.Metrics.Version != 1 || len(env.Metrics.Mutations) == 0 {
		t.Fatalf("invalid failure metrics envelope: %s %v", raw, err)
	}
	for _, mutation := range env.Metrics.Mutations {
		if mutation["name"] != "go_build_targets_total" {
			t.Fatalf("uncommitted outputs contributed metrics: %s", raw)
		}
	}
}

func assertBuildSuccessMetrics(t *testing.T, metrics *buildMetrics, out Output) {
	t.Helper()
	expected := new(buildMetrics)
	for _, file := range out.Files {
		if file.Kind != "binary" {
			continue
		}
		expected.target(Target{file.GOOS, file.GOARCH}, "passed")
	}
	for _, file := range out.Files {
		if file.Kind == "binary" {
			expected.size(file)
		}
	}
	want, _ := json.Marshal(expected)
	got, _ := json.Marshal(metrics)
	if !bytes.Equal(want, got) {
		t.Fatalf("expected %s; got %s", want, got)
	}
}

func TestBinarySizeBuckets(t *testing.T) {
	for _, example := range []struct {
		size   int64
		bucket int
	}{{1 << 20, 0}, {1<<20 + 1, 1}, {128 << 20, 4}, {128<<20 + 1, 5}} {
		metrics := new(buildMetrics)
		metrics.size(File{Size: example.size, GOOS: "linux", GOARCH: "arm64"})
		point := metrics.Mutations[0]
		delta := point["delta"].(map[string]any)
		var counts [6]int64
		counts[example.bucket] = 1
		if point["unit"] != "By" || point["op"] != "merge" || point["number_type"] != "int64" || delta["bucket_counts"] != counts || delta["sum"] != example.size {
			t.Fatalf("bad distribution: %+v", point)
		}
	}
}
