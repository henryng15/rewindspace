package daemon

// Tests of the release of Git object links by retention (T1.5.7, spec
// 1.5).

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// heldLink reports whether the gitlinks folder dir holds a link of rel, in
// place or under goneDir.
func heldLink(t *testing.T, dir, rel string) bool {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel))); err == nil {
		return true
	}
	m, err := filepath.Glob(filepath.Join(dir, goneDir, filepath.FromSlash(rel)) + "~*")
	if err != nil {
		t.Fatal(err)
	}
	return len(m) > 0
}

// goneFiles returns the files under the goneDir of the gitlinks folder dir.
func goneFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(filepath.Join(dir, goneDir), func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err == nil && !d.IsDir() {
			out = append(out, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// sameFile reports whether a and b name the same file.
func sameFile(a, b string) bool {
	x, errA := os.Lstat(a)
	y, errB := os.Lstat(b)
	return errA == nil && errB == nil && os.SameFile(x, y)
}

// linkedRepo is a Git repository of three commits whose objects are all
// linked into the gitlinks folder dir of a store, with a linker for it.
type linkedRepo struct {
	root, dir string
	git       func(args ...string)
	l         *linker
	objects   []string // the object files linked
}

func newLinkedRepo(t *testing.T) *linkedRepo {
	t.Helper()
	root := realTemp(t)
	x := &linkedRepo{root: root, dir: filepath.Join(realTemp(t), gitlinksDir), git: gitRunner(t, root)}
	x.git("init", "-q")
	gitCommits(t, root, x.git)
	x.objects = x.linkAll(t)
	x.l = newLinker(root, x.dir, slog.New(slog.DiscardHandler), nil, nil)
	return x
}

// linkAll links every object file of the repository, as the linker
// would, and returns them.
func (x *linkedRepo) linkAll(t *testing.T) []string {
	t.Helper()
	rels := gitObjectFiles(t, x.root)
	for _, p := range rels {
		if st, err := capture.LinkGitObject(x.root, p, x.dir); err != nil || st != capture.LinkDone {
			t.Fatalf("link %s: %v, %v", p, st, err)
		}
	}
	return rels
}

func (x *linkedRepo) link(p string) string { return filepath.Join(x.dir, filepath.FromSlash(p)) }

func (x *linkedRepo) release(t *testing.T, now time.Time, retention time.Duration) int {
	t.Helper()
	n, err := x.l.release(context.Background(), now, retention, nil)
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	return n
}

// goneLinks returns the links of rels whose original is gone from root,
// and their bytes.
func goneLinks(t *testing.T, root string, rels []string, link func(string) string) ([]string, int64) {
	t.Helper()
	var gone []string
	var bytes int64
	for _, p := range rels {
		if _, err := os.Lstat(filepath.Join(root, p)); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		fi, err := os.Lstat(link(p))
		if err != nil {
			t.Fatalf("link of %s: %v", p, err)
		}
		gone = append(gone, p)
		bytes += fi.Size()
	}
	if len(gone) == 0 {
		t.Fatal("git gc deleted no object; the test proves nothing")
	}
	return gone, bytes
}

// The Done-when of T1.5.7 (spec 1.5): after git gc deletes an object, its
// link is kept within retention and removed after it, and the store size
// drops by its bytes. The links of the objects still in .git/ are kept.
func TestReleaseGitLinks(t *testing.T) {
	x := newLinkedRepo(t)
	x.git("gc", "-q", "--prune=now")
	present := x.linkAll(t)
	gone, goneBytes := goneLinks(t, x.root, x.objects, x.link)
	store := filepath.Dir(x.dir)
	before := dirBytes(store)

	if n := x.release(t, time.Now(), 24*time.Hour); n != 0 {
		t.Fatalf("release within retention removed %d links, want 0", n)
	}
	for _, p := range gone {
		if !heldLink(t, x.dir, p) {
			t.Errorf("link of %s within retention: not held", p)
		}
	}
	if after := dirBytes(store); after != before {
		t.Errorf("store size = %d within retention, want %d", after, before)
	}
	if n := x.release(t, time.Now().Add(25*time.Hour), 24*time.Hour); n != len(gone) {
		t.Fatalf("release after retention removed %d links, want %d", n, len(gone))
	}
	for _, p := range gone {
		if heldLink(t, x.dir, p) {
			t.Errorf("link of %s after retention: still held", p)
		}
	}
	for _, p := range present {
		if !sameFile(filepath.Join(x.root, p), x.link(p)) {
			t.Errorf("link of %s, still in .git/, is not in place", p)
		}
	}
	if after := dirBytes(store); after != before-goneBytes {
		t.Errorf("store size = %d after release, want %d - %d", after, before, goneBytes)
	}
}

// Review of T1.5.7, blocking 1: a folder rename changes the change time of
// no file below it, so the objects of a renamed .git/ left it only then.
// Their links are kept for the retention from the release that found them
// gone, and removed after it.
func TestReleaseAfterGitDirRename(t *testing.T) {
	x := newLinkedRepo(t)
	time.Sleep(1500 * time.Millisecond) // the links are older than the retention
	if err := os.Rename(filepath.Join(x.root, ".git"), filepath.Join(x.root, ".git-old")); err != nil {
		t.Fatal(err)
	}
	if n := x.release(t, time.Now(), time.Second); n != 0 {
		t.Fatalf("release just after the rename of .git removed %d of %d links, want 0", n, len(x.objects))
	}
	for _, p := range x.objects {
		if !heldLink(t, x.dir, p) {
			t.Errorf("link of %s just after the rename of .git: not held", p)
		}
	}
	if n := x.release(t, time.Now().Add(2*time.Second), time.Second); n != len(x.objects) {
		t.Fatalf("release after retention from the rename removed %d links, want %d", n, len(x.objects))
	}
}

// Review of T1.5.7, blocking 1: an object back at its path, the same file,
// gets its link back in place, and retention does not remove it.
func TestReleaseLinkComesBack(t *testing.T) {
	x := newLinkedRepo(t)
	time.Sleep(1500 * time.Millisecond)
	gitDir, away := filepath.Join(x.root, ".git"), filepath.Join(x.root, ".git-old")
	if err := os.Rename(gitDir, away); err != nil {
		t.Fatal(err)
	}
	if n := x.release(t, time.Now(), time.Second); n != 0 {
		t.Fatalf("release after the rename of .git removed %d links, want 0", n)
	}
	if err := os.Rename(away, gitDir); err != nil {
		t.Fatal(err)
	}
	if n := x.release(t, time.Now().Add(2*time.Second), time.Second); n != 0 {
		t.Fatalf("release with .git back removed %d links, want 0", n)
	}
	for _, p := range x.objects {
		if !sameFile(filepath.Join(x.root, p), x.link(p)) {
			t.Errorf("link of %s is not back in place", p)
		}
	}
	if left := goneFiles(t, x.dir); len(left) > 0 {
		t.Errorf("%s left with .git back", left[0])
	}
}

// Review of T1.5.7, nit 3: Git replaced the file at a path (it rewrites the
// commit-graph through a rename): the link of the old file is kept for the
// retention, and then removed.
func TestReleaseReplacedObject(t *testing.T) {
	root := realTemp(t)
	dir := filepath.Join(realTemp(t), gitlinksDir)
	const rel = ".git/objects/info/commit-graph"
	orig := filepath.Join(root, rel)
	writeFile(t, orig, "old graph")
	if st, err := capture.LinkGitObject(root, rel, dir); err != nil || st != capture.LinkDone {
		t.Fatalf("link: %v, %v", st, err)
	}
	old, err := os.Lstat(filepath.Join(dir, rel))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, orig+".tmp", "new graph")
	if err := os.Rename(orig+".tmp", orig); err != nil {
		t.Fatal(err)
	}
	l := newLinker(root, dir, slog.New(slog.DiscardHandler), nil, nil)
	holds := func() bool {
		for _, p := range append(goneFiles(t, dir), filepath.Join(dir, rel)) {
			if fi, err := os.Lstat(p); err == nil && os.SameFile(fi, old) {
				return true
			}
		}
		return false
	}
	if n, err := l.release(context.Background(), time.Now(), time.Hour, nil); err != nil || n != 0 {
		t.Fatalf("release within retention = %d, %v; want 0", n, err)
	}
	if !holds() {
		t.Fatal("the link of the replaced file is not held within retention")
	}
	if n, err := l.release(context.Background(), time.Now().Add(2*time.Hour), time.Hour, nil); err != nil || n != 1 {
		t.Fatalf("release after retention = %d, %v; want 1", n, err)
	}
	if holds() {
		t.Error("the link of the replaced file is held after retention")
	}
}

// Review of T1.5.7, nit 3: a link whose path in .git/ cannot be checked
// is kept, and release says why.
func TestReleaseKeepsUncheckedLink(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any folder")
	}
	root := realTemp(t)
	dir := filepath.Join(realTemp(t), gitlinksDir)
	const rel = ".git/objects/ab/cdef"
	writeFile(t, filepath.Join(root, rel), "blob")
	if st, err := capture.LinkGitObject(root, rel, dir); err != nil || st != capture.LinkDone {
		t.Fatalf("link: %v, %v", st, err)
	}
	folder := filepath.Join(root, ".git/objects/ab")
	if err := os.Chmod(folder, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(folder, 0o700) })
	l := newLinker(root, dir, slog.New(slog.DiscardHandler), nil, nil)
	n, err := l.release(context.Background(), time.Now().Add(400*24*time.Hour), time.Hour, nil)
	if n != 0 || !errors.Is(err, fs.ErrPermission) {
		t.Errorf("release of a link whose path cannot be checked = %d, %v; want 0 and a permission error", n, err)
	}
	if _, err := os.Lstat(filepath.Join(dir, rel)); err != nil {
		t.Errorf("the link is not in place: %v", err)
	}
}

// Review of T1.5.7, nit 3: a link the linker makes again, for an object
// Git wrote back while release checks its old link, waits for release
// (linkMu), so release never moves or removes the new link.
func TestReleaseWaitsForLink(t *testing.T) {
	root := realTemp(t)
	const rel = ".git/objects/ab/cdef"
	orig := filepath.Join(root, rel)
	writeFile(t, orig, "blob")
	l, dir := testLinker(t, root)
	l.link(rel)
	if err := os.Remove(orig); err != nil {
		t.Fatal(err)
	}
	held := false
	linked := make(chan struct{})
	l.releaseHold = func(got string) {
		if got != rel || held {
			return
		}
		held = true
		writeFile(t, orig, "blob") // Git writes it back
		go func() {
			defer close(linked)
			l.link(rel)
		}()
		select {
		case <-linked:
			t.Error("a link was made while release held its path")
		case <-time.After(100 * time.Millisecond):
		}
	}
	if _, err := l.release(context.Background(), time.Now().Add(400*24*time.Hour), time.Hour, nil); err != nil {
		t.Fatalf("release: %v", err)
	}
	if !held {
		t.Fatal("release did not check the link of the deleted object")
	}
	<-linked
	if !sameFile(orig, filepath.Join(dir, rel)) {
		t.Error("the link made again for the object Git wrote back is not in place")
	}
}

// linkQuota is a registered Git repository whose loose objects git gc
// deleted, with a retention of 7 days, a quota of 1 GiB and clocks that
// move together, as across a suspend, so the trusted time follows the
// wall clock. Once over is set, the store is over its quota while a link
// of a deleted object is held.
type linkQuota struct {
	r             *registry
	id, root, dir string
	gone, present []string
	gcAt          time.Time // when git gc returned
	slept         atomic.Int64
	over          atomic.Bool
	gcRuns        atomic.Int64
	mu            sync.Mutex
	runs          []gcRun // the GC runs of the policy
}

// gcRun is one GC run of the policy: the time it compared with and its
// retention.
type gcRun struct {
	now       time.Time
	retention time.Duration
}

func newLinkQuota(t *testing.T) *linkQuota {
	t.Helper()
	fastStatus(t)
	q := &linkQuota{}
	start := time.Now()
	oldWall, oldBoot, oldGC := wallClock, bootClock, runGC
	wallClock = func() time.Time { return time.Now().Add(time.Duration(q.slept.Load())) }
	bootClock = func() time.Duration { return time.Hour + time.Since(start) + time.Duration(q.slept.Load()) }
	runGC = func(s *store.ObjectStore, ctx context.Context, now time.Time, retention time.Duration) (store.GCReport, error) {
		q.gcRuns.Add(1)
		q.mu.Lock()
		q.runs = append(q.runs, gcRun{now, retention})
		q.mu.Unlock()
		return oldGC(s, ctx, now, retention)
	}
	t.Cleanup(func() { wallClock, bootClock, runGC = oldWall, oldBoot, oldGC })
	measureWith(t, func(string) int64 {
		if q.over.Load() && q.holdsGone(t) {
			return gib
		}
		return 0
	})
	q.r = testRegistry(t, rootExt4)
	q.root = realTemp(t)
	git := gitRunner(t, q.root)
	git("init", "-q")
	q.id = register(t, q.r, q.root, false)
	q.dir = linkPath(q.r, q.id, ".")
	gitCommits(t, q.root, git)
	loose := gitObjectFiles(t, q.root)
	waitLinked(t, q.r, q.id, q.root, loose...)
	git("gc", "-q", "--prune=now")
	q.gcAt = time.Now()
	q.present = gitObjectFiles(t, q.root)
	waitLinked(t, q.r, q.id, q.root, q.present...)
	q.gone, _ = goneLinks(t, q.root, loose, func(p string) string { return linkPath(q.r, q.id, p) })
	mustSet(t, q.r, q.id, "retentionDays", "7")
	mustSet(t, q.r, q.id, "quotaGiB", "1")
	return q
}

// holdsGone reports whether a link of a deleted object is held.
func (q *linkQuota) holdsGone(t *testing.T) bool {
	for _, p := range q.gone {
		if heldLink(t, q.dir, p) {
			return true
		}
	}
	return false
}

// holdsAllGone fails t unless every link of a deleted object is held.
func (q *linkQuota) holdsAllGone(t *testing.T, when string) {
	t.Helper()
	for _, p := range q.gone {
		if !heldLink(t, q.dir, p) {
			t.Fatalf("link of %s %s: not held", p, when)
		}
	}
}

// fastBackoff makes the back-off of a step of retention that removed
// nothing short.
func fastBackoff(t *testing.T) {
	oldWait, oldMax := gcWait, gcWaitMax
	gcWait, gcWaitMax = 10*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { gcWait, gcWaitMax = oldWait, oldMax })
}

// The quota policy's GC releases the links of objects gone from .git/
// (T1.5.7): over the quota, a link is kept while retention, shortened
// down to 1 day, keeps it, and removed by the GC at the set retention once
// it is older. The links of objects still in .git/ are kept. Second review
// of T1.5.7, blocking 1: the clocks then move so that the cutoff of the
// set retention is 1 s after git gc deleted the objects, by the real
// clock that sets the change time, and before the runs of the policy so
// far: the first run after it removes the links at the set retention,
// with no GC at a shorter one.
func TestQuotaReleasesGitLinks(t *testing.T) {
	fastBackoff(t)
	q := newLinkQuota(t)
	time.Sleep(time.Until(q.gcAt.Add(2 * time.Second)))
	q.over.Store(true)
	waitStatus(t, q.r, q.id, func(res proto.WorkspaceStatusResult) bool {
		x, ok := reasonOf(res, causeRetentionShortened)
		return ok && x.Count == 1
	})
	time.Sleep(200 * time.Millisecond) // more runs of the policy
	q.holdsAllGone(t, "deleted just now, with retention shortened to 1 day")
	const week = 7 * 24 * time.Hour
	q.slept.Store(int64(time.Until(q.gcAt.Add(time.Second)) + week))
	waitFor(t, "release of the links of the deleted objects", func() bool { return !q.holdsGone(t) })
	q.mu.Lock()
	for _, run := range q.runs {
		if run.now.After(time.Now().Add(24*time.Hour)) && run.retention != week {
			t.Errorf("GC at a retention of %v after the clocks moved, want only the set 7 days", run.retention)
		}
	}
	q.mu.Unlock()
	for _, p := range q.present {
		if !linkedNow(q.r, q.id, q.root, p) {
			t.Errorf("link of %s, still in .git/, was released", p)
		}
	}
	waitStatus(t, q.r, q.id, func(res proto.WorkspaceStatusResult) bool {
		_, ok := reasonOf(res, causeQuotaReached)
		return !ok
	})
}

// Review of T1.5.7, should-fix 2: while a restore is unfinished nothing is
// removed from the history of the workspace (privacy page, phase 1 section
// 5.8), Git object links included, and a GC that stopped for it does not
// end the back-off of its step.
func TestQuotaKeepsGitLinksDuringRestore(t *testing.T) {
	q := newLinkQuota(t)
	c := captureOf(q.r, q.id)
	ctx := context.Background()
	rid, err := c.meta.AddRestore(ctx, []byte{0}, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.meta.FailRestore(ctx, rid, -1); err != nil {
		t.Fatal(err)
	}
	q.slept.Store(int64(8 * 24 * time.Hour))
	q.over.Store(true)
	waitFor(t, "a run of the policy", func() bool { return q.gcRuns.Load() > 0 })
	time.Sleep(500 * time.Millisecond) // runs of the policy every 20 ms
	q.holdsAllGone(t, "with a failed restore")
	if n := q.gcRuns.Load(); n != 3 {
		t.Errorf("GC ran %d times, want each of the 3 steps once, then its back-off", n)
	}
}

// Review of T1.5.7, blocking 1: while the workspace root is gone (here
// moved away, its objects with it), no link is released or moved, however
// old.
func TestQuotaSkipsReleaseWhileRootGone(t *testing.T) {
	fastBackoff(t)
	q := newLinkQuota(t)
	if err := os.Rename(q.root, q.root+"-moved"); err != nil {
		t.Fatal(err)
	}
	c := captureOf(q.r, q.id)
	waitFor(t, "the root gone", func() bool { return c.rootGone.Load() })
	q.slept.Store(int64(8 * 24 * time.Hour))
	q.over.Store(true)
	waitFor(t, "a run of the policy", func() bool { return q.gcRuns.Load() > 0 })
	time.Sleep(300 * time.Millisecond) // more runs of the policy
	for _, p := range append(q.gone, q.present...) {
		if _, err := os.Lstat(linkPath(q.r, q.id, p)); err != nil {
			t.Errorf("link of %s with the root gone: %v", p, err)
		}
	}
}

// Review of T1.5.7, nit 3: links made while protectGitDir was true are
// released by retention once it is false.
func TestQuotaReleasesGitLinksAfterProtectGitDirOff(t *testing.T) {
	fastBackoff(t)
	q := newLinkQuota(t)
	mustSet(t, q.r, q.id, "protectGitDir", "false")
	q.slept.Store(int64(8 * 24 * time.Hour))
	q.over.Store(true)
	waitFor(t, "release of the links of the deleted objects", func() bool { return !q.holdsGone(t) })
}

// Second review of T1.5.7, blocking 1: a link whose object git gc deleted
// longer ago than the retention is removed by the first release that sees
// it. No other name of the file is left, so its change time is when the
// object left.
func TestReleaseLongDeletedAtOnce(t *testing.T) {
	x := newLinkedRepo(t)
	x.git("gc", "-q", "--prune=now")
	present := x.linkAll(t)
	gone, _ := goneLinks(t, x.root, x.objects, x.link)
	time.Sleep(1500 * time.Millisecond)
	if n := x.release(t, time.Now(), time.Second); n != len(gone) {
		t.Fatalf("first release, objects deleted 1.5 s ago with a retention of 1 s, removed %d links, want %d", n, len(gone))
	}
	for _, p := range present {
		if !sameFile(filepath.Join(x.root, p), x.link(p)) {
			t.Errorf("link of %s, still in .git/, is not in place", p)
		}
	}
}

// Second review of T1.5.7, nit 2: release asks before each removal
// whether a restore is unfinished, and stops when one is.
func TestReleaseStopsWhenRestoring(t *testing.T) {
	x := newLinkedRepo(t)
	x.git("gc", "-q", "--prune=now")
	x.linkAll(t)
	gone, _ := goneLinks(t, x.root, x.objects, x.link)
	time.Sleep(1500 * time.Millisecond)
	asked := 0
	busy := func() bool {
		asked++
		return asked > 1 // a restore starts after the first removal
	}
	n, err := x.l.release(context.Background(), time.Now(), time.Second, busy)
	if err != nil || n != 1 {
		t.Fatalf("release with a restore started after one removal = %d, %v; want 1", n, err)
	}
	held := 0
	for _, p := range gone {
		if heldLink(t, x.dir, p) {
			held++
		}
	}
	if held != len(gone)-1 {
		t.Errorf("%d links of deleted objects held, want %d", held, len(gone)-1)
	}
}

// Second review of T1.5.7, nit 3: links are not released while the root
// cannot be reached, also before the watcher reports it gone.
func TestCanReleaseNeedsReachableRoot(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	writeFile(t, file, "")
	for _, x := range []struct {
		root string
		gone bool
		want bool
	}{
		{dir, false, true},
		{dir, true, false},
		{filepath.Join(dir, "missing"), false, false},
		{file, false, false},
	} {
		c := &wsCapture{root: x.root}
		c.rootGone.Store(x.gone)
		if got := c.canRelease(); got != x.want {
			t.Errorf("canRelease with root %s, root gone %v = %v, want %v", x.root, x.gone, got, x.want)
		}
	}
}

// Second review of T1.5.7, blocking 1: Git writes an object under a
// temporary name and renames it into place, so the store can hold two
// names of it. Once Git deleted it, no name is left outside the store,
// and the first release past retention removes both.
func TestReleaseTwoNamesInStore(t *testing.T) {
	root := realTemp(t)
	dir := filepath.Join(realTemp(t), gitlinksDir)
	const tmp, rel = ".git/objects/pack/tmp_pack_abc123", ".git/objects/pack/pack-1.pack"
	writeFile(t, filepath.Join(root, tmp), "pack")
	for i, p := range []string{tmp, rel} {
		if i == 1 {
			if err := os.Rename(filepath.Join(root, tmp), filepath.Join(root, rel)); err != nil {
				t.Fatal(err)
			}
		}
		if st, err := capture.LinkGitObject(root, p, dir); err != nil || st != capture.LinkDone {
			t.Fatalf("link %s: %v, %v", p, st, err)
		}
	}
	if err := os.Remove(filepath.Join(root, rel)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	l := newLinker(root, dir, slog.New(slog.DiscardHandler), nil, nil)
	if n, err := l.release(context.Background(), time.Now(), time.Second, nil); err != nil || n != 2 {
		t.Fatalf("first release, object deleted 1.5 s ago with a retention of 1 s = %d, %v; want both names removed", n, err)
	}
}

// inodeOf returns the inode number of the file p.
func inodeOf(t *testing.T, p string) uint64 {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t).Ino
}

// Third review of T1.5.7, should-fix 1: once release removed the last name
// of a file, a new file that gets its inode number in the same release
// does not inherit its verdict: an object deleted milliseconds ago is kept
// for the retention. The filesystem may not hand out the freed number
// again within the bounded tries; the test is skipped then.
func TestReleaseReusedInode(t *testing.T) {
	root, dir := realTemp(t), filepath.Join(realTemp(t), gitlinksDir)
	link := func(rel string) {
		t.Helper()
		writeFile(t, filepath.Join(root, rel), rel)
		if st, err := capture.LinkGitObject(root, rel, dir); err != nil || st != capture.LinkDone {
			t.Fatalf("link %s: %v, %v", rel, st, err)
		}
	}
	const oldRel, midRel = ".git/objects/aa/old", ".git/objects/bb/mid"
	link(oldRel)
	freed := inodeOf(t, filepath.Join(root, oldRel))
	if err := os.Remove(filepath.Join(root, oldRel)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond) // aa/old is older than the retention
	link(midRel)
	if err := os.Remove(filepath.Join(root, midRel)); err != nil { // deleted just now: kept
		t.Fatal(err)
	}
	link(".git/objects/cc/keep") // still in .git/: its link folder is walked after bb/
	l := newLinker(root, dir, slog.New(slog.DiscardHandler), nil, nil)
	newRel := ""
	l.releaseHold = func(rel string) {
		if rel != midRel || newRel != "" {
			return
		}
		// The release removed aa/old just before: its inode is free.
		for i := range 500 {
			p := filepath.Join(root, fmt.Sprintf(".git/objects/cc/f%04d", i))
			writeFile(t, p, "new object")
			if inodeOf(t, p) != freed {
				continue
			}
			newRel = fmt.Sprintf(".git/objects/cc/f%04d", i)
			if st, err := capture.LinkGitObject(root, newRel, dir); err != nil || st != capture.LinkDone {
				t.Fatalf("link %s: %v, %v", newRel, st, err)
			}
			if err := os.Remove(p); err != nil { // the new object leaves .git/ at once
				t.Fatal(err)
			}
			return
		}
	}
	if _, err := l.release(context.Background(), time.Now(), time.Second, nil); err != nil {
		t.Fatalf("release: %v", err)
	}
	if newRel == "" {
		t.Skip("the freed inode number was not handed out again")
	}
	if !heldLink(t, dir, newRel) {
		t.Errorf("link of %s, an object deleted milliseconds ago with the inode of a released one, was released at a retention of 1 s", newRel)
	}
}

// Third review of T1.5.7, nit 2: the policy's release asks the store
// whether a restore is unfinished before each removal, so a restore that
// starts while it walks stops it before it removes a link.
func TestQuotaReleaseStopsForRestore(t *testing.T) {
	q := newLinkQuota(t)
	c := captureOf(q.r, q.id)
	var started atomic.Bool
	c.links.releaseHold = func(string) {
		if started.Swap(true) {
			return
		}
		if _, err := c.meta.AddRestore(context.Background(), []byte{0}, time.Now().UnixMilli()); err != nil {
			t.Error(err)
		}
	}
	q.slept.Store(int64(8 * 24 * time.Hour))
	q.over.Store(true)
	waitFor(t, "a release that saw a deleted object", started.Load)
	time.Sleep(300 * time.Millisecond) // more runs of the policy
	q.holdsAllGone(t, "with a restore started during the release")
}
