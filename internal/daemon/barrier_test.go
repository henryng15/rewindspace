package daemon

// Tests of the barrier (T1.2.9, spec section 2.2). The numbers in the
// test comments are the cases of the Done when column.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
	"modernc.org/sqlite"
)

func barrier(t *testing.T, r *registry, id string, timeout time.Duration) proto.CheckpointBarrierResult {
	t.Helper()
	res, rerr := r.barrier(context.Background(), proto.CheckpointBarrierParams{WorkspaceID: id, TimeoutMS: timeout.Milliseconds()})
	if rerr != nil {
		t.Fatalf("checkpoint.barrier: %+v", rerr)
	}
	if res.CheckpointID <= 0 || res.Gaps == nil {
		t.Fatalf("barrier result %+v: want a checkpoint id and gaps that are not null", res)
	}
	return res
}

func wantOK(t *testing.T, res proto.CheckpointBarrierResult) {
	t.Helper()
	if !res.BarrierOK || len(res.Gaps) != 0 {
		t.Fatalf("barrier = %+v, want barrier_ok and no gaps", res)
	}
}

func wantGaps(t *testing.T, res proto.CheckpointBarrierResult, want ...proto.BarrierGap) {
	t.Helper()
	if res.BarrierOK || !reflect.DeepEqual(res.Gaps, want) {
		t.Fatalf("barrier = %+v, want not ok with gaps %+v", res, want)
	}
}

func latestIs(t *testing.T, r *registry, id, rel string, want version) {
	t.Helper()
	vs := versionsOf(t, r, id, rel)
	if len(vs) == 0 || vs[len(vs)-1] != want {
		t.Fatalf("versions of %s at the barrier's return: %v, want the latest %v", rel, vs, want)
	}
}

// idle is a registered workspace with a file in each folder of dirs,
// whose capture has caught up.
func idle(t *testing.T, dirs ...string) (r *registry, id, root string) {
	t.Helper()
	fastStatus(t)
	r = testRegistry(t, rootExt4)
	root = realTemp(t)
	for _, d := range dirs {
		writeFile(t, filepath.Join(root, d, "seed"), "seed")
	}
	id = register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	// Past the young-file second reads of the seeds.
	time.Sleep(capture.RecheckDelay + 200*time.Millisecond)
	return r, id, root
}

func skipRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads every file and folder")
	}
}

func chmod(t *testing.T, p string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

// What changed just before a barrier is durable when it returns: a new
// file, a change, a delete, a rename and a new folder.
func TestBarrierCapturesPendingChanges(t *testing.T) {
	r, id, root := idle(t, "d", "e")
	writeFile(t, filepath.Join(root, "new.txt"), "new")
	writeFile(t, filepath.Join(root, "d/seed"), "changed")
	writeFile(t, filepath.Join(root, "made/deep/f"), "deep")
	if err := os.Rename(filepath.Join(root, "e/seed"), filepath.Join(root, "e/moved")); err != nil {
		t.Fatal(err)
	}
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "new.txt", content("new"))
	latestIs(t, r, id, "d/seed", content("changed"))
	latestIs(t, r, id, "made/deep/f", content("deep"))
	latestIs(t, r, id, "e/moved", content("seed"))
	latestIs(t, r, id, "e/seed", version{kind: store.VersionTombstone})
	if err := os.Remove(filepath.Join(root, "new.txt")); err != nil {
		t.Fatal(err)
	}
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "new.txt", version{kind: store.VersionTombstone})
}

// scanModeFolder puts the folder d in scan mode with changes that scan
// mode dropped: its scan is held, so only a barrier can capture them.
func scanModeFolder(t *testing.T) (r *registry, id, root string) {
	t.Helper()
	fastStatus(t)
	r = testRegistry(t, rootExt4)
	held := make(chan struct{})
	var hold atomic.Bool
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if w.Kind == capture.WorkScan && w.Version != 0 && hold.CompareAndSwap(true, false) {
			select {
			case <-held:
			case <-ctx.Done():
			}
		}
	}
	root = realTemp(t)
	writeFile(t, filepath.Join(root, "d/seed"), "seed")
	id = register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	c := captureOf(r, id)
	hold.Store(true)
	t.Cleanup(func() { close(held) })
	c.sched.SetBounds(1, 1)
	for _, f := range []string{"d/a", "d/b", "d/c"} {
		writeFile(t, filepath.Join(root, f), "dropped "+f)
	}
	waitStatus(t, r, id, func(res proto.WorkspaceStatusResult) bool { return slices.Contains(causes(res), causeBackpressure) })
	time.Sleep(500 * time.Millisecond)
	c.sched.SetBounds(10_000, 50_000)
	return r, id, root
}

// (1) A folder in scan mode with a change that scan mode dropped.
func TestBarrierScanMode(t *testing.T) {
	r, id, _ := scanModeFolder(t)
	wantOK(t, barrier(t, r, id, 10*time.Second))
	for _, f := range []string{"d/a", "d/b", "d/c"} {
		latestIs(t, r, id, f, content("dropped "+f))
	}
}

// (2) The step 2 scan of a folder in scan mode fails.
func TestBarrierScanFailed(t *testing.T) {
	r, id, _ := scanModeFolder(t)
	r.failScan = func(dir string) error {
		if dir == "d" {
			return errors.New("injected scan failure")
		}
		return nil
	}
	wantGaps(t, barrier(t, r, id, 10*time.Second), proto.BarrierGap{Path: "d", Reason: proto.BarrierScanFailed})
}

// (3) and (6): an in-scope folder with mode 000, on every barrier until
// it is fixed, and the checkpoint stored with its gaps.
func TestBarrierUnreadableFolder(t *testing.T) {
	skipRoot(t)
	r, id, root := idle(t, "denied")
	dir := filepath.Join(root, "denied")
	chmod(t, dir, 0)
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	want := proto.BarrierGap{Path: "denied", Reason: proto.BarrierPermissionDenied}
	wantGaps(t, barrier(t, r, id, 10*time.Second), want)
	res := barrier(t, r, id, 10*time.Second)
	wantGaps(t, res, want)

	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ok, atMS, from, to int64
	var reason, scope string
	if err := db.QueryRow(`SELECT barrier_ok, at_ms FROM checkpoints WHERE id = ?`, res.CheckpointID).Scan(&ok, &atMS); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT from_ms, to_ms, scope, reason FROM gaps WHERE reason = 'barrier_permission_denied' ORDER BY id DESC`).
		Scan(&from, &to, &scope, &reason); err != nil {
		t.Fatal(err)
	}
	if ok != 0 || from != atMS || to != atMS || scope != "denied" {
		t.Errorf("checkpoint ok %d at %d, gap %d to %d scope %q; want not ok and the gap at the checkpoint on denied", ok, atMS, from, to, scope)
	}

	chmod(t, dir, 0o700)
	writeFile(t, filepath.Join(dir, "after"), "after")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "denied/after", content("after"))
}

// deniedFile moves a file with mode 000 into the workspace.
func deniedFile(t *testing.T, root string) string {
	t.Helper()
	tmp := filepath.Join(realTemp(t), "f")
	writeFile(t, tmp, "secret content")
	chmod(t, tmp, 0)
	p := filepath.Join(root, "locked")
	if err := os.Rename(tmp, p); err != nil {
		t.Fatal(err)
	}
	return p
}

func waitDenied(t *testing.T, r *registry, id, rel string) {
	t.Helper()
	deadline := time.Now().Add(captureTimeout)
	for !slices.Contains(captureOf(r, id).sched.Denied(), rel) {
		if time.Now().After(deadline) {
			t.Fatalf("the read of %s was not refused after %v", rel, captureTimeout)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

var deniedGap = proto.BarrierGap{Path: "locked", Reason: proto.BarrierPermissionDenied}

// (3b) A changed file with mode 000 whose capture read failed before any
// barrier stays pending until it is fixed.
func TestBarrierDeniedFile(t *testing.T) {
	skipRoot(t)
	r, id, root := idle(t)
	p := deniedFile(t, root)
	waitDenied(t, r, id, "locked")
	wantGaps(t, barrier(t, r, id, 10*time.Second), deniedGap)
	wantGaps(t, barrier(t, r, id, 10*time.Second), deniedGap)
	if n := captureOf(r, id).sched.Stats().Pending; n != 1 {
		t.Errorf("pending = %d, want the refused file", n)
	}
	chmod(t, p, 0o600)
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "locked", content("secret content"))
}

// (3c) The barrier's own read is the first to fail.
func TestBarrierDeniedFileFirstRead(t *testing.T) {
	skipRoot(t)
	r, id, root := idle(t)
	deniedFile(t, root)
	wantGaps(t, barrier(t, r, id, 10*time.Second), deniedGap)
	if n := captureOf(r, id).sched.Stats().Pending; n != 1 {
		t.Errorf("pending = %d, want the refused file", n)
	}
}

// (3d) A refused file deleted while pending gets a missed marker.
func TestBarrierDeniedFileDeleted(t *testing.T) {
	skipRoot(t)
	r, id, root := idle(t)
	p := deniedFile(t, root)
	waitDenied(t, r, id, "locked")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "locked", version{kind: store.VersionMissed})
}

// (4) The same folder excluded by a user rule.
func TestBarrierExcludedUnreadableFolder(t *testing.T) {
	skipRoot(t)
	r, id, root := idle(t, "denied")
	dir := filepath.Join(root, "denied")
	chmod(t, dir, 0)
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	mustSet(t, r, id, "exclude", `["denied/"]`)
	wantOK(t, barrier(t, r, id, 10*time.Second))
}

// (5) A timeout gives one gap with no path.
func TestBarrierTimeout(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	held := make(chan struct{})
	defer close(held)
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if w.Path == "slow" {
			select {
			case <-held:
			case <-ctx.Done():
			}
		}
	}
	root := realTemp(t)
	id := register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	writeFile(t, filepath.Join(root, "slow"), "x")
	res := barrier(t, r, id, 300*time.Millisecond)
	wantGaps(t, res, proto.BarrierGap{Reason: proto.BarrierTimeout})
	b, _ := json.Marshal(res.Gaps)
	if string(b) != `[{"reason":"timeout"}]` {
		t.Errorf("gaps = %s, want no path", b)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM gaps WHERE reason = 'barrier_timeout' AND scope IS NULL AND to_ms = from_ms`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("barrier_timeout gaps with NULL scope = %d, want 1", n)
	}
}

// mounted is a registry whose mount table gains a tmpfs on root/t when
// mount is called.
func mounted(t *testing.T) (r *registry, id string, mount func()) {
	t.Helper()
	fastStatus(t)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "t/seed"), "seed")
	var on atomic.Bool
	r = testRegistry(t, rootExt4)
	// Replaced before the capture starts, which reads it from then on.
	r.readMounts = func() ([]mounts.Mount, error) {
		if !on.Load() {
			return rootExt4, nil
		}
		return append(slices.Clone(rootExt4),
			mounts.Mount{Device: "tmpfs", Dir: filepath.Join(root, "t"), Type: "tmpfs", Options: "rw"}), nil
	}
	id = register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	return r, id, func() { on.Store(true) }
}

var tmpfsGap = proto.BarrierGap{Path: "t", Reason: proto.BarrierUnsupportedFilesystem, FSType: "tmpfs"}

// (7) An unsupported subtree, and no gap once it is excluded.
func TestBarrierUnsupportedSubtree(t *testing.T) {
	r, id, mount := mounted(t)
	mount()
	wantGaps(t, barrier(t, r, id, 10*time.Second), tmpfsGap)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var scope string
	if err := db.QueryRow(`SELECT scope FROM gaps WHERE reason = 'barrier_unsupported_filesystem:tmpfs'`).Scan(&scope); err != nil || scope != "t" {
		t.Errorf("stored gap scope = %q, %v; want t", scope, err)
	}
	mustSet(t, r, id, "exclude", `["t/"]`)
	wantOK(t, barrier(t, r, id, 10*time.Second))
}

// (8) A mount made just before the barrier is found by its own re-read.
func TestBarrierRereadsMounts(t *testing.T) {
	r, id, mount := mounted(t)
	wantOK(t, barrier(t, r, id, 10*time.Second))
	mount()
	wantGaps(t, barrier(t, r, id, 10*time.Second), tmpfsGap)
}

// rechecks records the second reads the workers carried out.
type rechecks struct {
	mu    sync.Mutex
	paths []string
}

func (x *rechecks) hold(_ context.Context, w capture.Work) {
	if w.Recheck {
		x.mu.Lock()
		x.paths = append(x.paths, w.Path)
		x.mu.Unlock()
	}
}

func (x *rechecks) done(p string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return slices.Contains(x.paths, p)
}

// youngWatched is a workspace with a second read of d/young pending.
func youngWatched(t *testing.T) (r *registry, id, root string, x *rechecks) {
	t.Helper()
	fastStatus(t)
	r = testRegistry(t, rootExt4)
	x = &rechecks{}
	r.holdWork = x.hold
	root = realTemp(t)
	writeFile(t, filepath.Join(root, "d/seed"), "seed")
	id = register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	writeFile(t, filepath.Join(root, "d/young"), "young")
	waitLatest(t, r, id, "d/young", content("young"))
	return r, id, root, x
}

// (9) A second read in a watched folder is not waited for.
func TestBarrierWatchedSecondRead(t *testing.T) {
	r, id, _, x := youngWatched(t)
	wantOK(t, barrier(t, r, id, 10*time.Second))
	if x.done("d/young") {
		t.Error("the barrier returned after the second read of d/young: it waited for it, or ran too late")
	}
}

// (12) The folder of a pending second read enters scan mode, and leaves
// it before the barrier (issue #114).
func TestBarrierSecondReadAfterScanMode(t *testing.T) {
	r, id, root, x := youngWatched(t)
	c := captureOf(r, id)
	c.sched.SetBounds(1, 1)
	for _, f := range []string{"d/a", "d/b", "d/c"} {
		writeFile(t, filepath.Join(root, f), f)
	}
	for deadline := time.Now().Add(captureTimeout); !hasGap(gapsOf(t, r, id), causeBackpressure, "d", false); {
		if time.Now().After(deadline) {
			t.Fatal("d did not enter and leave scan mode")
		}
		time.Sleep(20 * time.Millisecond)
	}
	c.sched.SetBounds(10_000, 50_000)
	if x.done("d/young") {
		t.Fatal("the second read ran before the barrier: the test is too slow to say anything")
	}
	wantOK(t, barrier(t, r, id, 10*time.Second))
	if !x.done("d/young") {
		t.Error("the barrier did not wait for the second read of d/young")
	}
}

// (13) IN_Q_OVERFLOW while a second read is pending, its reconcile scan
// done before the barrier.
func TestBarrierSecondReadAfterOverflow(t *testing.T) {
	r, id, _, x := youngWatched(t)
	captureOf(r, id).event(capture.Event{Op: capture.OpOverflow})
	waitStatus(t, r, id, inState(proto.StateProtected))
	if x.done("d/young") {
		t.Fatal("the second read ran before the barrier: the test is too slow to say anything")
	}
	wantOK(t, barrier(t, r, id, 10*time.Second))
	if !x.done("d/young") {
		t.Error("the barrier did not wait for the second read of d/young")
	}
}

// unwatchedChild runs test in a user namespace whose inotify limit holds
// the root's watch only, so u is unwatched.
func unwatchedChild(t *testing.T, test, env string, child func(t *testing.T, root string)) {
	t.Helper()
	if root := os.Getenv(env); root != "" {
		const limit = "/proc/sys/user/max_inotify_watches"
		if err := os.WriteFile(limit, []byte("1\n"), 0o644); err != nil {
			t.Skipf("cannot lower %s in the user namespace: %v", limit, err)
		}
		child(t, root)
		return
	}
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "u/seed"), "seed")
	runInUserNS(t, test, env, root)
}

// youngUnwatched is a workspace with u unwatched and a second read of
// u/seed pending, and the open file for a write in place.
func youngUnwatched(t *testing.T, root string) (r *registry, id string, x *rechecks, f *os.File) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(root, "u/seed"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if _, err := f.WriteAt([]byte("SE"), 0); err != nil {
		t.Fatal(err)
	}
	r = testRegistry(t, rootExt4)
	x = &rechecks{}
	r.holdWork = x.hold
	id = register(t, r, root, false)
	if got := captureOf(r, id).watcher.UnwatchedDirs(); !slices.Equal(got, []string{"u"}) {
		t.Fatalf("unwatched folders = %v, want [u]", got)
	}
	waitLatest(t, r, id, "u/seed", content("SEed"))
	return r, id, x, f
}

// (10) A second read in an unwatched subtree is waited for.
func TestBarrierUnwatchedSecondRead(t *testing.T) {
	unwatchedChild(t, "TestBarrierUnwatchedSecondRead", "RWS_BARRIER_10", func(t *testing.T, root string) {
		r, id, x, f := youngUnwatched(t, root)
		// The write ends while the barrier waits, with no event.
		done := make(chan struct{})
		go func() {
			defer close(done)
			time.Sleep(300 * time.Millisecond)
			_, _ = f.WriteAt([]byte("ED"), 2)
		}()
		wantOK(t, barrier(t, r, id, 10*time.Second))
		<-done
		if !x.done("u/seed") {
			t.Error("the barrier did not wait for the second read of u/seed")
		}
		latestIs(t, r, id, "u/seed", content("SEED"))
	})
}

// (11) The same with a short timeout: one young gap and no timeout gap.
func TestBarrierYoungTimeout(t *testing.T) {
	unwatchedChild(t, "TestBarrierYoungTimeout", "RWS_BARRIER_11", func(t *testing.T, root string) {
		r, id, _, _ := youngUnwatched(t, root)
		wantGaps(t, barrier(t, r, id, 300*time.Millisecond), proto.BarrierGap{Path: "u/seed", Reason: proto.BarrierYoung})
	})
}

// Issue #114: the unwatched folder gets its watch before the barrier.
func TestBarrierSecondReadAfterWatchGained(t *testing.T) {
	unwatchedChild(t, "TestBarrierSecondReadAfterWatchGained", "RWS_BARRIER_114", func(t *testing.T, root string) {
		r, id, x, _ := youngUnwatched(t, root)
		if err := os.WriteFile("/proc/sys/user/max_inotify_watches", []byte("100\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		c := captureOf(r, id)
		c.loop.Tick()
		if got := c.watcher.UnwatchedDirs(); len(got) != 0 {
			t.Fatalf("unwatched folders after the retry = %v, want none", got)
		}
		wantOK(t, barrier(t, r, id, 10*time.Second))
		if !x.done("u/seed") {
			t.Error("the barrier did not wait for the second read of u/seed")
		}
	})
}

// A request with a bad id, an unregistered workspace or a negative
// timeout is refused.
func TestBarrierInvalidParams(t *testing.T) {
	r, id, _ := idle(t)
	for _, p := range []proto.CheckpointBarrierParams{
		{WorkspaceID: "x"}, {WorkspaceID: strings.Repeat("0", 32)}, {WorkspaceID: id, TimeoutMS: -1},
	} {
		if _, rerr := r.barrier(context.Background(), p); rerr == nil || rerr.Code != proto.CodeInvalidParams {
			t.Errorf("barrier %+v: %+v, want invalid params", p, rerr)
		}
	}
}

// A new scope gives a folder its watch: the walk of the scope scans it.
func TestBarrierScopeChangeWatchesFolder(t *testing.T) {
	unwatchedChild(t, "TestBarrierScopeChangeWatchesFolder", "RWS_BARRIER_R1", func(t *testing.T, root string) {
		r, id := unwatchedRewrite(t, root)
		mustSet(t, r, id, "exclude", `["zzz/"]`)
		wantOK(t, barrier(t, r, id, 10*time.Second))
		latestIs(t, r, id, "u/seed", content("changed"))
	})
}

// unwatchedRewrite is a workspace with u unwatched and a rewritten u/seed
// that nothing has read, and an inotify limit that lets u get a watch.
func unwatchedRewrite(t *testing.T, root string) (r *registry, id string) {
	t.Helper()
	fastStatus(t)
	r = testRegistry(t, rootExt4)
	r.holdWork = func(_ context.Context, w capture.Work) {
		if w.Path == "u/seed" && w.Kind == capture.WorkRead {
			time.Sleep(500 * time.Millisecond) // a barrier that does not wait returns first
		}
	}
	id = register(t, r, root, false)
	waitLatest(t, r, id, "u/seed", content("seed"))
	time.Sleep(capture.RecheckDelay + time.Second) // past the second read
	writeFile(t, filepath.Join(root, "u/seed"), "changed")
	if err := os.WriteFile("/proc/sys/user/max_inotify_watches", []byte("100\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return r, id
}

// The unwatched loop gives a folder its watch while the barrier takes its
// mark.
func TestBarrierWatchGainedAtMark(t *testing.T) {
	unwatchedChild(t, "TestBarrierWatchGainedAtMark", "RWS_BARRIER_R2", func(t *testing.T, root string) {
		r, id := unwatchedRewrite(t, root)
		var once sync.Once
		r.holdMark = func() { once.Do(captureOf(r, id).loop.Tick) }
		wantOK(t, barrier(t, r, id, 10*time.Second))
		latestIs(t, r, id, "u/seed", content("changed"))
	})
}

// A barrier takes its mark in a later tick of the coarse clock than its
// call, so a file a scan saw that left before the call is dated before
// the mark (issue #205).
func TestBarrierMarkAfterTick(t *testing.T) {
	r, id, _ := idle(t)
	var at int64
	r.holdMark = func() { at = capture.CoarseNow() }
	for range 10 {
		call := capture.CoarseNow()
		wantOK(t, barrier(t, r, id, 10*time.Second))
		if at <= call {
			t.Fatalf("the mark at %d is in the tick of the call at %d", at, call)
		}
	}
}

// A tombstone that could not be stored is reported by one barrier, also
// after a later write succeeded.
func TestBarrierFailedMark(t *testing.T) {
	r, id, root := idle(t)
	c := captureOf(r, id)
	c.marks <- struct{}{}
	c.marked(job{w: capture.Work{Kind: capture.WorkTombstone, Path: "gone"}}, store.VersionTombstone, time.Now(), errors.New("injected"))
	writeFile(t, filepath.Join(root, "later"), "later")
	waitLatest(t, r, id, "later", content("later"))
	wantGaps(t, barrier(t, r, id, 10*time.Second), proto.BarrierGap{Reason: proto.BarrierTimeout})
	wantOK(t, barrier(t, r, id, 10*time.Second))
}

// A failed write with nothing left to store does not hold a barrier for
// its timeout, and only that barrier reports it.
func TestBarrierWriteFailedIdle(t *testing.T) {
	r, id, _ := idle(t)
	captureOf(r, id).noteMark(errors.New("injected"))
	res := barrier(t, r, id, 30*time.Second)
	wantGaps(t, res, proto.BarrierGap{Reason: proto.BarrierTimeout})
	if res.DurationMS > 10_000 {
		t.Errorf("the barrier took %d ms with nothing to wait for", res.DurationMS)
	}
	wantOK(t, barrier(t, r, id, 10*time.Second))
}

var stoppedGap = proto.BarrierGap{Path: ".", Reason: proto.BarrierScanFailed}

// A stopped watcher or a root that is gone: scan_failed "." only, at once.
func TestBarrierStopped(t *testing.T) {
	check := func(t *testing.T, res proto.CheckpointBarrierResult) {
		t.Helper()
		wantGaps(t, res, stoppedGap)
		if res.DurationMS > 10_000 {
			t.Errorf("the barrier took %d ms, want it at once", res.DurationMS)
		}
	}
	t.Run("watcher", func(t *testing.T) {
		r, id, _ := idle(t)
		c := captureOf(r, id)
		if err := c.watcher.Close(); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(captureTimeout); !c.watcherFailed.Load(); {
			if time.Now().After(deadline) {
				t.Fatal("the capture did not see the watcher stop")
			}
			time.Sleep(10 * time.Millisecond)
		}
		check(t, barrier(t, r, id, 30*time.Second))
	})
	t.Run("root", func(t *testing.T) {
		r, id, root := idle(t)
		if err := os.RemoveAll(root); err != nil {
			t.Fatal(err)
		}
		c := captureOf(r, id)
		for deadline := time.Now().Add(captureTimeout); !c.rootGone.Load(); {
			if time.Now().After(deadline) {
				t.Fatal("the capture did not see the root go")
			}
			time.Sleep(10 * time.Millisecond)
		}
		check(t, barrier(t, r, id, 30*time.Second))
	})
}

// A workspace where nothing was ever stored has nothing to wait for.
func TestBarrierEmptyWorkspace(t *testing.T) {
	r, id, _ := idle(t)
	wantOK(t, barrier(t, r, id, 10*time.Second))
}

// heldRead is a workspace whose reads of held wait for release.
func heldRead(t *testing.T, held string) (r *registry, id, root string, release func()) {
	t.Helper()
	fastStatus(t)
	r = testRegistry(t, rootExt4)
	hold := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(hold) }) }
	t.Cleanup(release)
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if w.Path == held {
			select {
			case <-hold:
			case <-ctx.Done():
			}
		}
	}
	root = realTemp(t)
	writeFile(t, filepath.Join(root, "seed"), "seed")
	id = register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	return r, id, root, release
}

// waitReading waits until the read of rel is out.
func waitReading(t *testing.T, r *registry, id, rel string) {
	t.Helper()
	c := captureOf(r, id)
	for deadline := time.Now().Add(captureTimeout); ; time.Sleep(10 * time.Millisecond) {
		if e, ok := c.table.Lookup(rel); ok && e.State == capture.PathReading {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is not read after %v", rel, captureTimeout)
		}
	}
}

// A change deleted after the mark, before it is read, is lost.
func TestBarrierLostAfterDrain(t *testing.T) {
	r, id, root, release := heldRead(t, "changed")
	writeFile(t, filepath.Join(root, "changed"), "changed")
	waitReading(t, r, id, "changed")
	r.holdMarked = func() {
		_ = os.Remove(filepath.Join(root, "changed"))
		c := captureOf(r, id)
		<-c.syncEvents() // the delete is handled
		release()
		for deadline := time.Now().Add(captureTimeout); ; time.Sleep(10 * time.Millisecond) {
			if _, ok := c.table.Lookup("changed"); !ok {
				break // the read has ended
			}
			if time.Now().After(deadline) {
				t.Error("the read of the deleted file did not end")
				break
			}
		}
	}
	wantGaps(t, barrier(t, r, id, 10*time.Second), proto.BarrierGap{Reason: proto.BarrierTimeout})
}

// A temporary file deleted before the call, its read still out, does not
// fail the barrier.
func TestBarrierDeletedBeforeCall(t *testing.T) {
	r, id, root, release := heldRead(t, "tmp")
	writeFile(t, filepath.Join(root, "tmp"), "tmp")
	waitReading(t, r, id, "tmp")
	if err := os.Remove(filepath.Join(root, "tmp")); err != nil {
		t.Fatal(err)
	}
	r.holdMarked = release
	wantOK(t, barrier(t, r, id, 10*time.Second))
}

// A scan-mode folder below one that cannot be scanned does not hold the
// barrier.
func TestBarrierNestedScanMode(t *testing.T) {
	skipRoot(t)
	r, id, root := idle(t, "a/b")
	outer, inner := filepath.Join(root, "a"), filepath.Join(root, "a/b")
	t.Cleanup(func() { _ = os.Chmod(outer, 0o700); _ = os.Chmod(inner, 0o700) })
	chmod(t, inner, 0)
	wantGaps(t, barrier(t, r, id, 10*time.Second), proto.BarrierGap{Path: "a/b", Reason: proto.BarrierPermissionDenied})
	chmod(t, outer, 0)
	// Both in scan mode before the barrier takes its mark.
	c := captureOf(r, id)
	for deadline := time.Now().Add(captureTimeout); !slices.Equal(c.sched.BackpressureDirs(), []string{"a", "a/b"}); {
		if time.Now().After(deadline) {
			t.Fatalf("folders in scan mode = %q, want a and a/b", c.sched.BackpressureDirs())
		}
		time.Sleep(10 * time.Millisecond)
	}
	res := barrier(t, r, id, 10*time.Second)
	wantGaps(t, res, proto.BarrierGap{Path: "a", Reason: proto.BarrierPermissionDenied})
	if res.DurationMS > 5_000 {
		t.Errorf("the barrier took %d ms", res.DurationMS)
	}
}

// lostGap is the gap of a change that was deleted or replaced before it
// was read.
var lostGap = proto.BarrierGap{Reason: proto.BarrierTimeout}

// removeOnRead makes the first read of rel, once armed, find it deleted.
func removeOnRead(rel, file string, armed *atomic.Bool) func(context.Context, capture.Work) {
	return func(_ context.Context, w capture.Work) {
		if w.Kind == capture.WorkRead && w.Path == rel && armed.CompareAndSwap(true, false) {
			_ = os.Remove(file)
		}
	}
}

// Scan mode: a change that only the barrier's scan
// finds, deleted before it is read.
func TestBarrierLostScanMode(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	held := make(chan struct{})
	t.Cleanup(func() { close(held) })
	var hold, armed atomic.Bool
	remove := removeOnRead("d/a", filepath.Join(root, "d/a"), &armed)
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if w.Kind == capture.WorkScan && w.Version != 0 && hold.CompareAndSwap(true, false) {
			select {
			case <-held:
			case <-ctx.Done():
			}
		}
		remove(ctx, w)
	}
	writeFile(t, filepath.Join(root, "d/seed"), "seed")
	id := register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	c := captureOf(r, id)
	hold.Store(true)
	c.sched.SetBounds(1, 1)
	for _, f := range []string{"d/a", "d/b", "d/c"} {
		writeFile(t, filepath.Join(root, f), "dropped "+f)
	}
	waitStatus(t, r, id, func(res proto.WorkspaceStatusResult) bool { return slices.Contains(causes(res), causeBackpressure) })
	time.Sleep(500 * time.Millisecond)
	c.sched.SetBounds(10_000, 50_000)
	armed.Store(true)
	wantGaps(t, barrier(t, r, id, 10*time.Second), lostGap)
}

// Unwatched folder.
func TestBarrierLostUnwatched(t *testing.T) {
	unwatchedChild(t, "TestBarrierLostUnwatched", "RWS_BARRIER_F1U", func(t *testing.T, root string) {
		fastStatus(t)
		r := testRegistry(t, rootExt4)
		var armed atomic.Bool
		r.holdWork = removeOnRead("u/seed", filepath.Join(root, "u/seed"), &armed)
		id := register(t, r, root, false)
		waitLatest(t, r, id, "u/seed", content("seed"))
		time.Sleep(capture.RecheckDelay + time.Second) // past the second read
		writeFile(t, filepath.Join(root, "u/seed"), "changed")
		armed.Store(true)
		wantGaps(t, barrier(t, r, id, 10*time.Second), lostGap)
	})
}

// A change that only the barrier's scan finds is read,
// and its file is deleted while the barrier waits for its second read.
func TestBarrierLostSecondRead(t *testing.T) {
	unwatchedChild(t, "TestBarrierLostSecondRead", "RWS_BARRIER_F1Y", func(t *testing.T, root string) {
		fastStatus(t)
		r := testRegistry(t, rootExt4)
		id := register(t, r, root, false)
		waitLatest(t, r, id, "u/seed", content("seed"))
		time.Sleep(capture.RecheckDelay + time.Second) // past the second read
		writeFile(t, filepath.Join(root, "u/seed"), "changed")
		done := make(chan struct{})
		r.holdMarked = func() {
			go func() {
				defer close(done)
				time.Sleep(time.Second)
				_ = os.Remove(filepath.Join(root, "u/seed"))
			}()
		}
		res := barrier(t, r, id, 10*time.Second)
		<-done
		wantGaps(t, res, lostGap)
	})
}

// A change made during a read is renamed over during
// the barrier.
func TestBarrierReplacedDuringRead(t *testing.T) {
	r, id, root, release := heldRead(t, "f")
	writeFile(t, filepath.Join(root, "f"), "A")
	waitReading(t, r, id, "f")
	writeFile(t, filepath.Join(root, "f"), "BB")
	r.holdMarked = func() {
		writeFile(t, filepath.Join(root, "new.tmp"), "CCC")
		if err := os.Rename(filepath.Join(root, "new.tmp"), filepath.Join(root, "f")); err != nil {
			t.Error(err)
		}
		<-captureOf(r, id).syncEvents()
		release()
	}
	wantGaps(t, barrier(t, r, id, 10*time.Second), lostGap)
	if !slices.ContainsFunc(versionsOf(t, r, id, "f"), func(v version) bool { return v.kind == store.VersionMissed }) {
		t.Errorf("versions of f: %v, want a missed marker", versionsOf(t, r, id, "f"))
	}
}

// Temporary files deleted before the call do not fail a barrier.
func TestBarrierTempFiles(t *testing.T) {
	r, id, root := idle(t, "d")
	for round := range 40 {
		var names []string
		for i := range 200 {
			names = append(names, filepath.Join(root, "d", fmt.Sprintf("tmp%d-%d", round, i)))
			writeFile(t, names[i], "tmp")
		}
		for _, n := range names {
			if err := os.Remove(n); err != nil {
				t.Fatal(err)
			}
		}
		if res := barrier(t, r, id, 10*time.Second); !res.BarrierOK {
			t.Fatalf("round %d: barrier = %+v, want ok", round, res)
		}
	}
}

// commits counts the SQLite write transactions committed on the databases
// whose DSN contains a key of dirs, on the connections opened after the
// first call of countCommits.
var commits struct {
	once sync.Once
	mu   sync.Mutex
	dirs map[string]int
}

// countCommits starts counting the commits of the databases under dir and
// returns a function that reports how many there were.
func countCommits(t *testing.T, dir string) func() int {
	t.Helper()
	commits.once.Do(func() {
		commits.dirs = map[string]int{}
		sqlite.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, dsn string) error {
			hr, ok := conn.(sqlite.HookRegisterer)
			if !ok {
				return errors.New("the connection registers no hooks")
			}
			hr.RegisterCommitHook(func() int32 {
				commits.mu.Lock()
				defer commits.mu.Unlock()
				for d := range commits.dirs {
					if strings.Contains(dsn, d) {
						commits.dirs[d]++
					}
				}
				return 0
			})
			return nil
		})
	})
	commits.mu.Lock()
	commits.dirs[dir] = 0
	commits.mu.Unlock()
	t.Cleanup(func() {
		commits.mu.Lock()
		delete(commits.dirs, dir)
		commits.mu.Unlock()
	})
	return func() int {
		commits.mu.Lock()
		defer commits.mu.Unlock()
		return commits.dirs[dir]
	}
}

// The missed markers of temporary files deleted before their reads, and
// the paths rows they need, share group commits: a barrier after many of
// them does not wait for one SQLite transaction per file, which under load
// took it past its timeout (TestBarrierTempFiles).
func TestBarrierTempFilesShareCommits(t *testing.T) {
	window := store.GroupWindow
	store.GroupWindow = time.Second // groups end at a flush, not by the clock
	t.Cleanup(func() { store.GroupWindow = window })
	n := countCommits(t, filepath.Dir(t.TempDir())) // every temp dir of the test
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "d/seed"), "seed")
	id := register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	wantOK(t, barrier(t, r, id, 10*time.Second))
	const files = 200
	before := n()
	for i := range files {
		writeFile(t, filepath.Join(root, "d", fmt.Sprintf("tmp%d", i)), "tmp")
	}
	for i := range files {
		if err := os.Remove(filepath.Join(root, "d", fmt.Sprintf("tmp%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	res := barrier(t, r, id, 10*time.Second)
	got := n() - before
	t.Logf("%d SQLite commits", got)
	if got >= files/4 {
		t.Errorf("%d SQLite commits for %d temporary files and a barrier, want fewer than %d", got, files, files/4)
	}
	wantOK(t, res)
}

// buildFolder rewrites the files of the folder dir with round's content.
func buildFolder(t *testing.T, dir, what string, round int) {
	t.Helper()
	for i := range 40 {
		writeFile(t, filepath.Join(dir, fmt.Sprintf("x%d", i)), fmt.Sprintf("%s %d %d", what, round, i))
	}
}

func renameAll(t *testing.T, pairs ...string) {
	t.Helper()
	for i := 0; i < len(pairs); i += 2 {
		if err := os.Rename(pairs[i], pairs[i+1]); err != nil {
			t.Error(err)
		}
	}
}

// A folder swapped for another one during a barrier, and changed again at
// once: the barrier is ok only if the change of the old folder was stored.
// The delays of the read and between the two steps let the read fall
// between them.
func TestBarrierFolderSwap(t *testing.T) {
	const rounds = 20
	for name, way := range map[string]struct{ swap, then func(root, out string) error }{
		"once":          {swapIn, nil},
		"swapped again": {swapIn, func(root, out string) error { return swapFolder(root, "new2", out+"-2") }},
		"deleted":       {swapIn, func(root, _ string) error { return os.Remove(filepath.Join(root, "dist/b/x")) }},
		"renamed over": {swapIn, func(root, _ string) error {
			return os.Rename(filepath.Join(root, "new2/b/x"), filepath.Join(root, "dist/b/x"))
		}},
		"removed, then written in place": {func(root, _ string) error {
			return errors.Join(os.RemoveAll(filepath.Join(root, "dist")), os.Rename(filepath.Join(root, "new.tmp"), filepath.Join(root, "dist")))
		}, func(root, _ string) error {
			return os.WriteFile(filepath.Join(root, "dist/b/x"), []byte("written"), 0o600)
		}},
		"made again, then deleted": {func(root, _ string) error {
			return errors.Join(os.RemoveAll(filepath.Join(root, "dist")), os.Mkdir(filepath.Join(root, "dist"), 0o700),
				os.Rename(filepath.Join(root, "new.tmp/b"), filepath.Join(root, "dist/b")))
		}, func(root, _ string) error { return os.Remove(filepath.Join(root, "dist/b/x")) }},
	} {
		t.Run(name, func(t *testing.T) {
			fastStatus(t)
			r := testRegistry(t, rootExt4)
			root, out := realTemp(t), realTemp(t)
			spin := func(d time.Duration) {
				for at := time.Now(); time.Since(at) < d; {
				}
			}
			var delay atomic.Int64 // of the read
			r.holdWork = func(_ context.Context, w capture.Work) {
				if w.Kind == capture.WorkRead && w.Path == "dist/b/x" {
					spin(time.Duration(delay.Load()))
				}
			}
			id := register(t, r, root, false)
			waitStatus(t, r, id, inState(proto.StateProtected))
			falseOK, oks := 0, 0
			for round := range rounds {
				for _, d := range []string{"dist", "new.tmp", "new2"} {
					if err := os.RemoveAll(filepath.Join(root, d)); err != nil {
						t.Fatal(err)
					}
					writeFile(t, filepath.Join(root, d, "b/x"), fmt.Sprintf("%s %d", d, round))
				}
				// With no earlier read of the file that changes, its inode is
				// not known.
				if err := os.Remove(filepath.Join(root, "dist/b/x")); err != nil {
					t.Fatal(err)
				}
				barrier(t, r, id, 10*time.Second)
				changed := fmt.Sprintf("changed %d", round)
				writeFile(t, filepath.Join(root, "dist/b/x"), changed)
				delay.Store(int64(round%7) * int64(100*time.Microsecond))
				r.holdMarked = func() {
					err := way.swap(root, filepath.Join(out, fmt.Sprint(round)))
					spin(time.Duration(round%10) * 50 * time.Microsecond)
					if way.then != nil {
						err = errors.Join(err, way.then(root, filepath.Join(out, fmt.Sprint(round))))
					}
					if err != nil {
						t.Error(err)
					}
				}
				res := barrier(t, r, id, 10*time.Second)
				r.holdMarked = nil
				if res.BarrierOK {
					oks++
					if !slices.Contains(versionsOf(t, r, id, "dist/b/x"), content(changed)) {
						falseOK++
					}
				}
			}
			t.Logf("%d rounds: ok %d, false ok %d", rounds, oks, falseOK)
			if falseOK != 0 {
				t.Errorf("%d of %d rounds: ok with a change not stored", falseOK, rounds)
			}
		})
	}
}

// swapFolder moves dist to away and the folder from in its place.
func swapFolder(root, from, away string) error {
	return errors.Join(os.Rename(filepath.Join(root, "dist"), away), os.Rename(filepath.Join(root, from), filepath.Join(root, "dist")))
}

func swapIn(root, out string) error { return swapFolder(root, "new.tmp", out) }

// The event that says that a changed file was replaced is lost in an
// overflow of the inotify queue, and the read finds the new file.
func TestBarrierOverflow(t *testing.T) {
	const rounds = 3
	b, err := os.ReadFile("/proc/sys/fs/inotify/max_queued_events")
	if err != nil {
		t.Fatal(err)
	}
	queue, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	if queue > 1<<17 {
		t.Skipf("max_queued_events is %d; overflowing it takes too long", queue)
	}
	// The new files come from outside the workspace: no path that the scan
	// of the overflow misses says so.
	for name, replace := range map[string]func(dist, from string) error{
		"file": func(dist, from string) error { return os.Rename(from+"/x", dist+"/x") },
		"folder": func(dist, from string) error {
			return errors.Join(os.Rename(dist, from+"-old"), os.Rename(from, dist))
		},
	} {
		t.Run(name, func(t *testing.T) {
			fastStatus(t)
			r := testRegistry(t, rootExt4)
			root, out := realTemp(t), realTemp(t)
			var armed atomic.Bool
			held, release := make(chan struct{}), make(chan struct{})
			r.holdWork = func(_ context.Context, w capture.Work) {
				if w.Kind == capture.WorkRead && w.Path == "dist/x" && armed.CompareAndSwap(true, false) {
					held <- struct{}{}
					<-release
				}
			}
			flood := []string{filepath.Join(root, "f0"), filepath.Join(root, "f1")}
			for _, f := range flood {
				writeFile(t, f, "f")
			}
			id := register(t, r, root, false)
			waitStatus(t, r, id, inState(proto.StateProtected))
			c := captureOf(r, id)
			falseOK, overflowed := 0, 0
			for round := range rounds {
				dist, from := filepath.Join(root, "dist"), filepath.Join(out, fmt.Sprint(round))
				writeFile(t, filepath.Join(from, "x"), fmt.Sprintf("new %d", round))
				if err := errors.Join(os.RemoveAll(dist), os.Mkdir(dist, 0o700)); err != nil {
					t.Fatal(err)
				}
				barrier(t, r, id, 20*time.Second)
				armed.Store(true)
				changed := fmt.Sprintf("changed %d", round)
				writeFile(t, filepath.Join(dist, "x"), changed)
				c.mu.Lock()
				before := c.overflows
				c.mu.Unlock()
				r.holdMarked = func() {
					<-held
					// The sync event stops the event loop at the lock.
					c.mu.Lock()
					c.watcher.Sync(1 << 31)
					time.Sleep(20 * time.Millisecond)
					for i := range queue + 3*4096 {
						if err := os.Chmod(flood[i%2], 0o600|os.FileMode(i/2%2)<<3); err != nil {
							t.Error(err)
						}
					}
					if err := replace(dist, from); err != nil {
						t.Error(err)
					}
					c.mu.Unlock()
					release <- struct{}{}
				}
				res := barrier(t, r, id, 20*time.Second)
				r.holdMarked = nil
				c.mu.Lock()
				if c.overflows != before {
					overflowed++
				}
				c.mu.Unlock()
				if res.BarrierOK && !slices.Contains(versionsOf(t, r, id, "dist/x"), content(changed)) {
					falseOK++
				}
			}
			t.Logf("%d rounds: overflowed %d, false ok %d", rounds, overflowed, falseOK)
			if overflowed != rounds {
				t.Errorf("the queue overflowed in %d of %d rounds", overflowed, rounds)
			}
			if falseOK != 0 {
				t.Errorf("%d of %d rounds: ok with a change not stored", falseOK, rounds)
			}
		})
	}
}

// A folder renamed during a barrier, after its files were read, does not
// fail it.
func TestBarrierFolderRename(t *testing.T) {
	r, id, root := idle(t)
	for round := range 10 {
		from, to := filepath.Join(root, fmt.Sprintf("d%d", round)), filepath.Join(root, fmt.Sprintf("e%d", round))
		buildFolder(t, from, "changed", round)
		r.holdMarked = func() {
			for i := range 40 { // read, then renamed
				waitLatest(t, r, id, fmt.Sprintf("d%d/x%d", round, i), content(fmt.Sprintf("changed %d %d", round, i)))
			}
			// A stored version does not mean no further read is queued or
			// out: one that starts after the rename finds no file.
			time.Sleep(500 * time.Millisecond)
			waitFor(t, "no read queued or out", func() bool { return captureOf(r, id).sched.Stats().Pending == 0 })
			renameAll(t, from, to)
		}
		res := barrier(t, r, id, 10*time.Second)
		r.holdMarked = nil
		if !res.BarrierOK {
			t.Fatalf("round %d: barrier = %+v, want ok", round, res)
		}
	}
}

// A barrier's checkpoint takes a seq of the workspace sequence, which
// must go on after it across a restart (docs/03-engineering-standards.md
// section 2.1, invariant 4): a version made after the restart with the
// checkpoint's seq would count as before it, and a restore to the
// checkpoint, which takes the versions with seq <= checkpoint.seq, would
// bring back content made after it.
func TestBarrierSeqSurvivesRestart(t *testing.T) {
	r, id, root := idle(t)
	writeFile(t, filepath.Join(root, "a.txt"), "before")
	waitLatest(t, r, id, "a.txt", content("before"))
	waitConfirmed(t, r, id)
	res := barrier(t, r, id, 10*time.Second)
	wantOK(t, res)
	var cpSeq int64
	if err := metaDB(t, r, id).QueryRow(`SELECT seq FROM checkpoints WHERE id = ?`, res.CheckpointID).Scan(&cpSeq); err != nil {
		t.Fatal(err)
	}

	r = restart(t, r)
	writeFile(t, filepath.Join(root, "a.txt"), "after")
	waitLatest(t, r, id, "a.txt", content("after"))
	rows := rowsOf(t, r, id, "a.txt")
	if last := rows[len(rows)-1]; last.seq <= cpSeq {
		t.Fatalf("version made after the restart has seq %d, checkpoint seq %d: want it after the checkpoint", last.seq, cpSeq)
	}
}
