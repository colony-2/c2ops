package main

type buildMetricsKey struct{}

type buildMetrics struct {
	Version   int              `json:"version"`
	Mutations []map[string]any `json:"mutations"`
}

func (m *buildMetrics) target(target Target, result string) {
	if m == nil {
		return
	}
	m.Version = 1
	m.Mutations = append(m.Mutations, map[string]any{
		"name": "go_build_targets_total", "kind": "counter", "number_type": "int64", "op": "add", "value": int64(1),
		"labels": map[string]string{"goos": target.GOOS, "goarch": target.GOARCH, "result": result},
	})
}

func (m *buildMetrics) size(file File) {
	if m == nil || file.Size <= 0 {
		return
	}
	bounds := [...]int64{1 << 20, 4 << 20, 16 << 20, 64 << 20, 128 << 20}
	var counts [len(bounds) + 1]int64
	bucket := 0
	for bucket < len(bounds) && file.Size > bounds[bucket] {
		bucket++
	}
	counts[bucket] = 1
	m.Version = 1
	m.Mutations = append(m.Mutations, map[string]any{
		"name": "go_build_binary_size_bytes", "kind": "histogram", "number_type": "int64", "op": "merge", "unit": "By",
		"labels": map[string]string{"goos": file.GOOS, "goarch": file.GOARCH}, "bounds": bounds,
		"delta": map[string]any{"count": int64(1), "sum": file.Size, "min": file.Size, "max": file.Size, "bucket_counts": counts},
	})
}
