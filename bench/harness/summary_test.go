package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestMedian(t *testing.T) {
	v := []float64{5, 1, 3}
	if m := median(v); m != 3 {
		t.Errorf("median of 5 1 3 = %v", m)
	}
	if v[0] != 5 {
		t.Error("median changed its input")
	}
	if m := median([]float64{4, 1, 3, 2}); m != 2.5 {
		t.Errorf("median of 4 1 3 2 = %v", m)
	}
	if m := median([]float64{7}); m != 7 {
		t.Errorf("median of 7 = %v", m)
	}
}

// The summary holds the median, lowest and highest of every number of
// the runs' metrics, nested ones by their path, a metric counted over the
// runs that have it, and names the run files.
func TestSummarize(t *testing.T) {
	var runs []Result
	for i, ms := range []float64{30, 10, 20, 50, 40} {
		r := sampleResult()
		r.Metrics.IngestTimeS = ms
		r.Metrics.BarrierLatencyMS.P99 = ms / 10
		if i < 2 {
			missed := i
			r.Metrics.MissedVersions = &missed
		}
		runs = append(runs, r)
	}
	s, err := summarize(runs, []string{"a.json", "b.json", "c.json", "d.json", "e.json"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Schema != summarySchema || s.Corpus != runs[0].Corpus || s.Git != runs[0].Git || s.Machine != runs[0].Machine || len(s.Runs) != 5 {
		t.Errorf("summary head %+v", s)
	}
	for key, want := range map[string]Stat{
		"ingest_time_s":          {N: 5, Median: 30, Min: 10, Max: 50},
		"barrier_latency_ms.p99": {N: 5, Median: 3, Min: 1, Max: 5},
		"missed_versions":        {N: 2, Median: 0.5, Min: 0, Max: 1},
		"peak_rss_mib":           {N: 5, Median: 40.5, Min: 40.5, Max: 40.5},
	} {
		if got := s.Metrics[key]; got != want {
			t.Errorf("%s: %+v, want %+v", key, got, want)
		}
	}
	if _, ok := s.Metrics["restore_time_s"]; ok {
		t.Error("a metric no run has is in the summary")
	}
	if _, err := summarize(nil, nil); err == nil {
		t.Error("summary of no runs: no error")
	}
	other := append([]Result{}, runs...)
	other[1].Corpus.ID = "C-OTHER"
	if _, err := summarize(other, s.Runs); err == nil {
		t.Error("summary of runs of two corpora: no error")
	}
}

func TestWriteSummary(t *testing.T) {
	runs := []Result{sampleResult()}
	s, err := summarize(runs, []string{"x.json"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path, err := writeSummary(dir, s)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "2026-12-27-REF-WSL-8bd4649aabbc-C-SMALL-ingest-summary.json"); path != want {
		t.Errorf("path %s, want %s", path, want)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var back Summary
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Metrics["ingest_time_s"].Median != 1.5 || back.Runs[0] != "x.json" {
		t.Errorf("read back %+v", back)
	}
	// A second summary of the same day does not overwrite the first.
	again, err := writeSummary(dir, s)
	if err != nil || again == path {
		t.Errorf("second summary at %s, %v", again, err)
	}
}
