package main

import "encoding/json"

func archiveMetrics(files []Object) Object {
	var mutations []Object
	bounds := [...]int64{1 << 20, 4 << 20, 16 << 20, 64 << 20, 128 << 20}
	for _, file := range files {
		if file["kind"] != "archive" {
			continue
		}
		size, err := file["size"].(json.Number).Int64()
		if err != nil || size <= 0 {
			continue
		}
		var counts [len(bounds) + 1]int64
		bucket := 0
		for bucket < len(bounds) && size > bounds[bucket] {
			bucket++
		}
		counts[bucket] = 1
		mutations = append(mutations, Object{
			"name": "release_pack_archive_size_bytes", "kind": "histogram", "number_type": "int64", "op": "merge", "unit": "By",
			"labels": map[string]string{"goos": str(file, "goos"), "goarch": str(file, "goarch")}, "bounds": bounds,
			"delta": Object{"count": int64(1), "sum": size, "min": size, "max": size, "bucket_counts": counts},
		})
	}
	if len(mutations) == 0 {
		return nil
	}
	return Object{"version": 1, "mutations": mutations}
}
