package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func sampleResult() Result {
	return Result{
		Schema:    resultSchema,
		Benchmark: "ingest",
		// 2026-12-28 in ICT, 2026-12-27 in UTC.
		Date:    time.Date(2026, 12, 28, 5, 0, 0, 0, time.FixedZone("ICT", 7*3600)),
		Git:     GitInfo{Commit: "8bd4649aabbccddeeff00112233445566778899a"},
		Machine: Machine{Name: "REF-WSL", CPUs: 16, Go: "go1.27.5"},
		Corpus:  CorpusInfo{ID: "C-SMALL", Files: 1000, Bytes: 4 << 20},
		Metrics: Metrics{IngestTimeS: 1.5, PeakRSSMiB: 40.5,
			BarrierLatencyMS: Percentiles{N: 3, P50: 2, P95: 3, P99: 3, Max: 3}},
	}
}

func TestWriteResult(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "results") // made when missing
	r := sampleResult()
	path, err := writeResult(dir, r)
	if err != nil {
		t.Fatal(err)
	}
	// The date is the UTC day of the run.
	if want := filepath.Join(dir, "2026-12-27-REF-WSL-8bd4649aabbc.json"); path != want {
		t.Errorf("path %s, want %s", path, want)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, b)
	}
	for _, key := range []string{"schema", "benchmark", "date", "git", "machine", "corpus", "metrics"} {
		if _, ok := raw[key]; !ok {
			t.Errorf("no %q in %s", key, b)
		}
	}
	if raw["schema"] != float64(1) {
		t.Errorf("schema %v, want 1", raw["schema"])
	}
	m := raw["metrics"].(map[string]any)
	if m["ingest_time_s"] != 1.5 || m["peak_rss_mib"] != 40.5 {
		t.Errorf("metrics %v", m)
	}
	var back Result
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !back.Date.Equal(r.Date) || back.Corpus != r.Corpus || back.Metrics != r.Metrics || back.Git != r.Git || back.Machine != r.Machine {
		t.Errorf("read back %+v, want %+v", back, r)
	}

	// A second run of the same day and commit does not overwrite it.
	again, err := writeResult(dir, r)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "2026-12-27-REF-WSL-8bd4649aabbc-2.json"); again != want {
		t.Errorf("second path %s, want %s", again, want)
	}

	// A dirty tree says so in the name.
	r.Git.Dirty = true
	if dirty, err := writeResult(dir, r); err != nil || filepath.Base(dirty) != "2026-12-27-REF-WSL-8bd4649aabbc-dirty.json" {
		t.Errorf("dirty path %s, %v", dirty, err)
	}
}

func TestWriteResultRefuses(t *testing.T) {
	for name, edit := range map[string]func(*Result){
		"machine with a slash": func(r *Result) { r.Machine.Name = "a/b" },
		"no machine":           func(r *Result) { r.Machine.Name = "" },
		"short commit":         func(r *Result) { r.Git.Commit = "abc" },
		"no schema":            func(r *Result) { r.Schema = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			r := sampleResult()
			edit(&r)
			dir := t.TempDir()
			if path, err := writeResult(dir, r); err == nil {
				t.Errorf("wrote %s, want an error", path)
			}
		})
	}
}

func TestPercentiles(t *testing.T) {
	if got := percentiles(nil); got != (Percentiles{}) {
		t.Errorf("percentiles(nil) = %+v", got)
	}
	v := make([]float64, 0, 100)
	for i := 100; i >= 1; i-- {
		v = append(v, float64(i))
	}
	got := percentiles(v)
	if want := (Percentiles{N: 100, P50: 50, P95: 95, P99: 99, Max: 100}); got != want {
		t.Errorf("percentiles(1..100) = %+v, want %+v", got, want)
	}
	if v[0] != 100 {
		t.Error("percentiles changed its input")
	}
	if got := percentiles([]float64{7}); got != (Percentiles{N: 1, P50: 7, P95: 7, P99: 7, Max: 7}) {
		t.Errorf("percentiles([7]) = %+v", got)
	}
}
