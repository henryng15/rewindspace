package daemon

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// Issue #107: with many unreadable files, a refresh records one open
// read_denied gap per file, also after a restart. The times are logged.
func TestStatusManyDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	const files = 5000
	// The status loop is off, so that the refresh timed here records
	// every gap.
	tick := statusTick
	statusTick = time.Hour
	t.Cleanup(func() { statusTick = tick })
	root := realTemp(t)
	for i := range files {
		if err := os.WriteFile(filepath.Join(root, "f"+strconv.Itoa(i)), []byte("x"), 0); err != nil {
			t.Fatal(err)
		}
	}
	r := testRegistry(t, rootExt4)
	id := register(t, r, root, false)
	check := func(r *registry) {
		t.Helper()
		c := captureOf(r, id)
		deadline := time.Now().Add(2 * captureTimeout)
		for len(c.sched.DeniedSince()) < files {
			if time.Now().After(deadline) {
				t.Fatalf("%d files refused, want %d", len(c.sched.DeniedSince()), files)
			}
			time.Sleep(10 * time.Millisecond)
		}
		start := time.Now()
		statusOf(t, r, id)
		t.Logf("status that records the gaps: %v", time.Since(start))
		open := map[string]int{}
		for _, g := range gapsOf(t, r, id) {
			if g.Reason == "read_denied" && g.ToMS == 0 {
				open[g.Scope]++
			}
		}
		if len(open) != files {
			t.Fatalf("open read_denied gaps on %d files, want %d", len(open), files)
		}
		for p, n := range open {
			if n != 1 {
				t.Fatalf("%d open read_denied gaps on %s, want 1", n, p)
			}
		}
	}
	check(r)
	start := time.Now()
	r.stop()
	t.Logf("stop: %v", time.Since(start))
	check(restart(t, r))
}
