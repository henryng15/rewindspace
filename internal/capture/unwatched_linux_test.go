package capture

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// sendTick hands one tick to a running loop, failing the test if the loop
// does not take it.
func sendTick(t *testing.T, ticks chan<- time.Time) {
	t.Helper()
	select {
	case ticks <- t0:
	case <-time.After(eventTimeout):
		t.Fatal("the loop took no tick")
	}
}

// T1.2.4, issue #52, spec 6.2, S-13: every 30 s the loop scans the
// folders without a live watch and hands what it finds to the scheduler
// as changes found by a scan, and on each pass it retries their watches.
// A change in an unwatched folder, which no event reports, is offered
// for reading on the next pass, so within 30 s plus the scan time. Once
// the limit is raised, the next pass watches the folders again, its scan
// still finds the changes made before the watch came, and they leave
// UnwatchedDirs, so later passes scan nothing.
func TestUnwatchedLoop(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ws")
	mkdirs(t, root, enospcTree...)
	put(t, root, "b/y/old", "old")
	add, raise := raisableBudget(3)
	w := startWatcher(t, root, nil, add)
	equal(t, "unwatched", w.UnwatchedDirs(), []string{"b", "b/y", "c"})
	h := schedOn(t, root)
	h.durable("b/y/old", 1)

	l := NewUnwatchedLoop(w, h.s)
	ticks := make(chan time.Time)
	var period time.Duration
	l.ticker = func(d time.Duration) (<-chan time.Time, func()) {
		period = d
		return ticks, func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Run(ctx)
	}()
	put(t, root, "b/y/f", "x")
	put(t, root, "c/g", "x")
	sendTick(t, ticks)
	cancel()
	select {
	case <-done:
	case <-time.After(eventTimeout):
		t.Fatal("Run did not return after its context was done")
	}
	if period != 30*time.Second {
		t.Errorf("Run ticks every %v, want 30s", period)
	}
	h.want(reconcile("b/y/f"), reconcile("c/g"))
	h.s.Complete(reconcile("b/y/f"), durableResult(diskStat(t, root, "b/y/f"), 2))
	h.s.Complete(reconcile("c/g"), durableResult(diskStat(t, root, "c/g"), 3))

	// Still at the limit: the folders stay unwatched, and one made inside
	// an unwatched folder is listed and scanned.
	put(t, root, "b/new/h", "x")
	l.Tick()
	h.want(reconcile("b/new/h"))
	equal(t, "unwatched at the same limit", w.UnwatchedDirs(), []string{"b", "b/new", "b/y", "c"})
	h.s.Complete(reconcile("b/new/h"), durableResult(diskStat(t, root, "b/new/h"), 4))

	raise(100)
	put(t, root, "c/late", "x")
	l.Tick()
	h.want(reconcile("c/late"))
	equal(t, "unwatched after the limit is raised", w.UnwatchedDirs(), nil)
	h.s.Complete(reconcile("c/late"), durableResult(diskStat(t, root, "c/late"), 5))

	// Watched again: a change comes as an event, and a pass scans nothing.
	put(t, root, "c/live", "x")
	next(t, w, is(OpCloseWrite, "c/live"))
	l.Tick()
	h.want()
}

// T1.2.4, issue #52: a folder that cannot be read (EACCES) stays
// unwatched, and the pass hands its failed scan to the scheduler, which
// keeps its gap open in scan mode (issue #62) instead of losing it.
func TestUnwatchedLoopUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every folder")
	}
	root := filepath.Join(t.TempDir(), "ws")
	mkdirs(t, root, "a/locked")
	if err := os.Chmod(filepath.Join(root, "a/locked"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(root, "a/locked"), 0o700) })
	w := startWatcher(t, root, nil, nil)
	equal(t, "unwatched", w.UnwatchedDirs(), []string{"a/locked"})
	h := schedOn(t, root)

	NewUnwatchedLoop(w, h.s).Tick()
	equal(t, "unwatched after a pass", w.UnwatchedDirs(), []string{"a/locked"})
	h.wantModeDirs("a/locked")
}

// T1.2.4, issue #52, S-13 with the kernel's own limit: the child lowers
// the inotify watch limit of a new user namespace to 3, so the kernel
// returns ENOSPC; a pass of the loop finds a change in an unwatched
// folder; then the child raises the limit again, and the next pass
// watches every folder. No root and no global sysctl are needed; the
// test skips where unprivileged user namespaces are refused.
func TestUnwatchedLoopRealLimit(t *testing.T) {
	if root := os.Getenv("RWS_LOOP_CHILD"); root != "" {
		unwatchedLoopChild(t, root)
		return
	}
	root := filepath.Join(t.TempDir(), "ws")
	mkdirs(t, root, enospcTree...)
	runInUserNS(t, "TestUnwatchedLoopRealLimit", "RWS_LOOP_CHILD", root)
}

func unwatchedLoopChild(t *testing.T, root string) {
	const limit = "/proc/sys/user/max_inotify_watches"
	old, err := os.ReadFile(limit)
	if err != nil {
		t.Skipf("cannot read %s: %v", limit, err)
	}
	if err := os.WriteFile(limit, []byte("3\n"), 0o644); err != nil {
		t.Skipf("cannot lower %s in the user namespace: %v", limit, err)
	}
	w := startWatcher(t, root, nil, nil)
	equal(t, "unwatched", w.UnwatchedDirs(), []string{"b", "b/y", "c"})
	h := schedOn(t, root)
	l := NewUnwatchedLoop(w, h.s)

	put(t, root, "b/y/f", "x")
	l.Tick()
	h.want(reconcile("b/y/f"))
	equal(t, "unwatched at the same limit", w.UnwatchedDirs(), []string{"b", "b/y", "c"})
	if got := kernelWatches(t, w); got != 3 {
		t.Errorf("kernel holds %d watches at the same limit, want 3", got)
	}
	h.s.Complete(reconcile("b/y/f"), durableResult(diskStat(t, root, "b/y/f"), 1))

	if err := os.WriteFile(limit, old, 0o644); err != nil {
		t.Fatalf("raise %s: %v", limit, err)
	}
	put(t, root, "c/late", "x")
	l.Tick()
	h.want(reconcile("c/late"))
	equal(t, "unwatched after the limit is raised", w.UnwatchedDirs(), nil)
	if got := kernelWatches(t, w); got != 6 {
		t.Errorf("kernel holds %d watches after the limit is raised, want 6", got)
	}
	put(t, root, "b/y/live", "x")
	next(t, w, is(OpCloseWrite, "b/y/live"))
}

// Review 2 of PR #96, finding 1: with protectGitDir false a .git/ folder
// that could not be watched is left out of UnwatchedDirs, but the loop
// still retries its watch, so git_op stays detectable there.
func TestUnwatchedLoopRetriesGitDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root watches a mode 000 directory")
	}
	root := filepath.Join(t.TempDir(), "ws")
	mkdirs(t, root, ".git/objects/ab", ".git/refs/heads")
	locked := filepath.Join(root, ".git/objects/ab")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	scope, err := NewScope(os.DirFS(root), nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	w, err := newWatcher(root, scope, unix.InotifyAddWatch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	if slices.Contains(w.watchedDirs(), ".git/objects/ab") {
		t.Fatal(".git/objects/ab is watched at mode 000")
	}
	if err := os.Chmod(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	NewUnwatchedLoop(w, schedOn(t, root).s).Tick()
	if !slices.Contains(w.watchedDirs(), ".git/objects/ab") {
		t.Errorf("after a pass of the loop, watched = %q, want .git/objects/ab among them", w.watchedDirs())
	}
	equal(t, "unwatched", w.UnwatchedDirs(), nil)
}
