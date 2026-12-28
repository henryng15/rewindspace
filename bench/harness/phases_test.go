package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The phases T1.8.3 adds run end to end against the real daemon on tiny
// workspaces: the idle window, the restore of an rm -rf, and the churn
// workload. Only that each gives its metrics is checked, never a time.
func TestRunPhases(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the daemon")
	}
	top, err := git(".", "rev-parse", "--show-toplevel")
	if err != nil {
		t.Fatal(err)
	}
	repo := strings.TrimSpace(top)
	ctx := context.Background()
	bin, err := buildDaemon(ctx, repo, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run := func(t *testing.T, dir string, opts runOptions) Result {
		t.Helper()
		opts.repo, opts.bin, opts.machine, opts.timeout = repo, bin, "test", 2*time.Minute
		r, err := runIngest(ctx, Corpus{ID: "C-TINY"}, dir, opts)
		if err != nil && strings.Contains(err.Error(), "set TMPDIR") {
			t.Skip(err)
		}
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	t.Run("idle and restore", func(t *testing.T) {
		dir := t.TempDir()
		for i := range 30 {
			writeFile(t, filepath.Join(dir, fmt.Sprintf("d%d", i%3), fmt.Sprintf("f%02d.txt", i)), strings.Repeat(fmt.Sprintf("line %d\n", i), 100+i))
		}
		// A link is captured and restored but not in the probe's count
		// (C-MEDIUM holds 4): the restore check counts it.
		if err := os.Symlink("f00.txt", filepath.Join(dir, "d0", "link.txt")); err != nil {
			t.Fatal(err)
		}
		// A link in an excluded folder is neither captured nor counted.
		writeFile(t, filepath.Join(dir, "node_modules", "pkg", "index.js"), "x\n")
		if err := os.Symlink("index.js", filepath.Join(dir, "node_modules", "pkg", "link.js")); err != nil {
			t.Fatal(err)
		}
		r := run(t, dir, runOptions{barriers: 3, idle: time.Second, restore: true})
		m := r.Metrics
		b, _ := json.Marshal(m)
		t.Logf("metrics %s", b)
		if r.Benchmark != "restore" || r.Scope.Files != 30 || m.BarrierLatencyMS.N != 3 {
			t.Errorf("benchmark %s, scope %+v, barriers %+v", r.Benchmark, r.Scope, m.BarrierLatencyMS)
		}
		if m.IdleS < 1 || m.IdleCPUPct == nil || m.IdleRSSMiB <= 0 || m.IdleRSSEndMiB <= 0 || m.IdleRSSEndMiB > m.IdleRSSMiB {
			t.Errorf("idle: %v s, rss peak %v MiB, end %v MiB", m.IdleS, m.IdleRSSMiB, m.IdleRSSEndMiB)
		}
		if m.RestoreFiles != 31 || m.RestoreBytes == 0 || m.RestoreTimeS <= 0 {
			t.Errorf("restore: %d files, %d bytes, %v s", m.RestoreFiles, m.RestoreBytes, m.RestoreTimeS)
		}
		if m.StoreBytes != 0 || m.StoreRatio != 0 {
			t.Errorf("a restore run gave store_bytes %d, store_ratio %v", m.StoreBytes, m.StoreRatio)
		}
	})

	t.Run("churn", func(t *testing.T) {
		s := churnSpec{Files: 6, MinSize: 4 << 10, MaxSize: 64 << 10, Rate: 10, Duration: time.Second, MinGap: 500 * time.Millisecond, Seed: 5}
		dir := t.TempDir()
		if err := generateChurnSeed(dir, s); err != nil {
			t.Fatal(err)
		}
		r := run(t, dir, runOptions{barriers: 1, churn: &s})
		m := r.Metrics
		b, _ := json.Marshal(m)
		t.Logf("metrics %s", b)
		if r.Benchmark != "churn" || m.ChurnWrites != 10 || m.ChurnRate <= 0 {
			t.Errorf("benchmark %s, %d writes at %v/s", r.Benchmark, m.ChurnWrites, m.ChurnRate)
		}
		// Every write has a latency, a stored one or one written over.
		if m.CaptureLatencyMS == nil || m.UnstoredWrites == nil || m.CaptureLatencyMS.N != 10 || *m.UnstoredWrites > 10 {
			t.Errorf("capture latency %+v, unstored %v: want a latency for each of the 10 writes", m.CaptureLatencyMS, m.UnstoredWrites)
		}
		if m.MissedVersions == nil || m.DaemonLagMSP99 == nil || m.BusyRSSMiB <= 0 {
			t.Errorf("missed %v, daemon lag %v, busy rss %v", m.MissedVersions, m.DaemonLagMSP99, m.BusyRSSMiB)
		}
		if m.StoreBytes != 0 {
			t.Errorf("a churn run gave store_bytes %d", m.StoreBytes)
		}
	})
}
