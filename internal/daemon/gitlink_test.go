package daemon

// Tests of the Git object links of the capture (T1.2.19, issue #116).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
)

func linkPath(r *registry, id, rel string) string {
	return filepath.Join(r.dataDir, workspacesDir, id, gitlinksDir, filepath.FromSlash(rel))
}

// linkedNow reports whether the link of rel is the file at root/rel.
func linkedNow(r *registry, id, root, rel string) bool {
	a, errA := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
	b, errB := os.Lstat(linkPath(r, id, rel))
	return errA == nil && errB == nil && os.SameFile(a, b)
}

// linkWait is how long waitLinked waits for a new link. A var so a test
// can shorten it.
var linkWait = captureTimeout

// waitLinked waits until every rel is linked. It fails only after linkWait
// without a new link: the linker links one object at a time and syncs
// folders for each, so many objects take long on a busy disk.
func waitLinked(t *testing.T, r *registry, id, root string, rels ...string) {
	t.Helper()
	left := slices.Clone(rels)
	end := time.Now().Add(linkWait)
	for {
		n := len(left)
		left = slices.DeleteFunc(left, func(rel string) bool { return linkedNow(r, id, root, rel) })
		switch {
		case len(left) == 0:
			return
		case len(left) < n:
			end = time.Now().Add(linkWait)
		case time.Now().After(end):
			t.Fatalf("%s is not linked (%d of %d)", left[0], len(left), len(rels))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Objects there at registration, and objects made while the daemon was
// down, are linked; they get no version.
func TestGitObjectsLinkedAtRegistrationAndStart(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	first := []string{".git/objects/ab/cdef", ".git/objects/pack/pack-1.pack", ".git/modules/libs/foo/objects/cd/ef"}
	for _, d := range []string{"objects", "refs"} {
		if err := os.MkdirAll(filepath.Join(root, ".git/modules/libs/foo", d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(root, ".git/modules/libs/foo/HEAD"), "ref: refs/heads/main\n")
	for _, rel := range first {
		writeFile(t, filepath.Join(root, rel), rel)
	}
	id := register(t, r, root, false)
	waitLinked(t, r, id, root, first...)
	settle(t, r, id, root)
	for _, rel := range first {
		if vs := versionsOf(t, r, id, rel); len(vs) != 0 {
			t.Errorf("versions of %s: %v, want none", rel, vs)
		}
	}

	r.stop()
	const down = ".git/objects/12/3456"
	writeFile(t, filepath.Join(root, down), "made while down")
	n := restart(t, r)
	waitLinked(t, n, id, root, down)
}

// Objects that appear while the capture runs are linked: a .git made after
// registration, new folders, many files at once, and temporary files that
// Git renames into place.
func TestGitObjectsLinkedAsCreated(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	settle(t, r, id, root)

	var rels []string
	for i := range 300 {
		rel := fmt.Sprintf(".git/objects/%02x/%04d", i%7, i)
		writeFile(t, filepath.Join(root, rel), rel)
		rels = append(rels, rel)
	}
	waitLinked(t, r, id, root, rels...)

	const tmp, pack = ".git/objects/pack/tmp_pack_x", ".git/objects/pack/pack-2.pack"
	writeFile(t, filepath.Join(root, tmp), "PACK")
	if err := os.Rename(filepath.Join(root, tmp), filepath.Join(root, pack)); err != nil {
		t.Fatal(err)
	}
	waitLinked(t, r, id, root, pack)

	// A commit-graph rewritten through a rename replaces its link.
	const graph = ".git/objects/info/commit-graph"
	writeFile(t, filepath.Join(root, graph), "one")
	waitLinked(t, r, id, root, graph)
	writeFile(t, filepath.Join(root, ".git/objects/info/graph.lock"), "two")
	if err := os.Rename(filepath.Join(root, ".git/objects/info/graph.lock"), filepath.Join(root, graph)); err != nil {
		t.Fatal(err)
	}
	waitLinked(t, r, id, root, graph)
}

// A linker slower than linkWait for all the objects together, under
// load, is still waited for while it links them: only linkWait without a
// new link fails (flake of TestGitObjectsLinkedAsCreated, 2026-12-26: a
// new link syncs two folders, so on a busy disk 300 links took over 15 s).
func TestWaitLinkedWhileLinking(t *testing.T) {
	old := linkWait
	linkWait = 5 * time.Second
	t.Cleanup(func() { linkWait = old })
	r := testRegistry(t, rootExt4)
	// The first link of each object is slow. A walk of .git/ links again
	// the objects already linked, which shows no new link: those stay fast.
	var mu sync.Mutex
	held := map[string]bool{}
	r.holdLink = func(ctx context.Context, rel string) {
		mu.Lock()
		first := !held[rel]
		held[rel] = true
		mu.Unlock()
		if !first {
			return
		}
		select {
		case <-time.After(300 * time.Millisecond):
		case <-ctx.Done():
		}
	}
	root := realTemp(t)
	id := register(t, r, root, false)
	settle(t, r, id, root)
	var rels []string
	for i := range 30 { // 9 s of links at least
		rel := fmt.Sprintf(".git/objects/ab/%04d", i)
		writeFile(t, filepath.Join(root, rel), rel)
		rels = append(rels, rel)
	}
	waitLinked(t, r, id, root, rels...)
}

// A real repository: the linked objects keep their bytes after git gc
// --prune=now deletes or repacks the originals, and the new pack is linked.
func TestGitObjectsSurviveGC(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	git := gitRunner(t, root)
	objects := func() []string { return gitObjectFiles(t, root) }
	git("init", "-q")
	id := register(t, r, root, false)
	gitCommits(t, root, git)
	loose := objects()
	waitLinked(t, r, id, root, loose...)
	want := map[string][]byte{}
	for _, p := range loose {
		b, err := os.ReadFile(filepath.Join(root, p))
		if err != nil {
			t.Fatal(err)
		}
		want[p] = b
	}
	git("gc", "-q", "--prune=now")
	waitLinked(t, r, id, root, objects()...)
	gone := 0
	for p, b := range want {
		if _, err := os.Lstat(filepath.Join(root, p)); errors.Is(err, fs.ErrNotExist) {
			gone++
		}
		if got, err := os.ReadFile(linkPath(r, id, p)); err != nil || !bytes.Equal(got, b) {
			t.Errorf("link of %s after git gc: %v", p, err)
		}
	}
	if gone == 0 {
		t.Error("git gc deleted no object; the test proves nothing")
	}
}

// gitRunner returns a runner of git in root (gitIn), which skips the test
// when git is not installed.
func gitRunner(t *testing.T, root string) func(args ...string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	return func(args ...string) {
		t.Helper()
		gitIn(t, root, args...)
	}
}

// gitCommits commits three versions of a.txt in root, which leaves loose
// objects that git gc packs and deletes.
func gitCommits(t *testing.T, root string, git func(args ...string)) {
	t.Helper()
	for i := range 3 {
		writeFile(t, filepath.Join(root, "a.txt"), fmt.Sprintf("version %d", i))
		git("add", "a.txt")
		git("commit", "-q", "-m", "c")
	}
}

// gitObjectFiles returns the Git object files under root/.git/objects.
func gitObjectFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := fs.WalkDir(os.DirFS(root), ".git/objects", func(p string, d fs.DirEntry, err error) error {
		// A lock file is not an object, and Git's background
		// maintenance may remove its own at any moment.
		if err == nil && !d.IsDir() && p != ".git/objects/info/packs" && !strings.HasSuffix(p, ".lock") {
			out = append(out, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// protectGitDir = false links nothing; setting it back links what was made
// meanwhile.
func TestGitObjectsProtectGitDir(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	mustSet(t, r, id, "protectGitDir", "false")
	settle(t, r, id, root)
	const rel = ".git/objects/ab/cdef"
	writeFile(t, filepath.Join(root, rel), "blob")
	settle(t, r, id, root)
	if _, err := os.Lstat(linkPath(r, id, rel)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("protectGitDir = false linked %s: %v", rel, err)
	}
	mustSet(t, r, id, "protectGitDir", "true")
	waitLinked(t, r, id, root, rel)
}

// Objects written before their submodule Git directory passes
// is_git_directory are linked once it does.
func TestGitObjectsSubmoduleCompletedLater(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	const gitDir = ".git/modules/m"
	const rel = gitDir + "/objects/ab/cdef"
	writeFile(t, filepath.Join(root, rel), "blob")
	settle(t, r, id, root)
	writeFile(t, filepath.Join(root, gitDir, "HEAD"), "ref: refs/heads/main\n")
	if err := os.Mkdir(filepath.Join(root, gitDir, "refs"), 0o755); err != nil {
		t.Fatal(err)
	}
	waitLinked(t, r, id, root, rel)
}

// A link that cannot be made gives git_objects_unprotected, which changes
// no state, and is tried again.
func TestGitObjectsLinkFailureInStatus(t *testing.T) {
	fastStatus(t)
	old := linkRetry
	linkRetry = 50 * time.Millisecond
	t.Cleanup(func() { linkRetry = old })
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	// A file where the gitlinks folder belongs makes every link fail.
	blocker := linkPath(r, id, ".")
	writeFile(t, blocker, "")
	const rel = ".git/objects/ab/cdef"
	writeFile(t, filepath.Join(root, rel), "blob")
	has := func(res proto.WorkspaceStatusResult) bool {
		return slices.Contains(causes(res), capture.GitObjectsUnprotected)
	}
	res := waitStatus(t, r, id, has)
	if res.State == proto.StateUnprotected || strings.Contains(strings.Join(causes(res), " "), "store_") {
		t.Errorf("status = %+v, want only the Git objects cause", res)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	waitLinked(t, r, id, root, rel)
	waitStatus(t, r, id, func(res proto.WorkspaceStatusResult) bool { return !has(res) })
}

// A link costs no store space while its original exists (spec 1.5); after
// that the file counts once, however many links of it the store holds.
func TestStoreBytesCountsDeletedObjects(t *testing.T) {
	dir, outside := t.TempDir(), filepath.Join(t.TempDir(), "obj")
	writeFile(t, outside, strings.Repeat("x", 1000))
	writeFile(t, filepath.Join(dir, "other"), "12345")
	links := filepath.Join(dir, gitlinksDir, ".git", "objects")
	if err := os.MkdirAll(links, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tmp_obj", "obj"} {
		if err := os.Link(outside, filepath.Join(links, name)); err != nil {
			t.Fatal(err)
		}
	}
	if n := dirBytes(dir); n != 5 {
		t.Errorf("dirBytes with the original there = %d, want 5", n)
	}
	if err := os.Remove(outside); err != nil {
		t.Fatal(err)
	}
	if n := dirBytes(dir); n != 1005 {
		t.Errorf("dirBytes with the original deleted = %d, want 1005", n)
	}
}

// Spec 7: the workspace is Catching up, with the reconcile gap, until the
// walk of .git/ has tried every object there; one that cannot be linked
// does not keep it so.
func TestGitObjectsCatchingUpUntilLinked(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	release := make(chan struct{})
	r.holdLink = func(ctx context.Context, _ string) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	root := realTemp(t)
	const rel = ".git/objects/ab/cdef"
	writeFile(t, filepath.Join(root, rel), "blob")
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	for range 25 { // well past the scan
		time.Sleep(20 * time.Millisecond)
		if res := statusOf(t, r, id); res.State != proto.StateCatchingUp {
			t.Fatalf("status with an object not linked yet = %+v, want catching_up", res)
		}
	}
	if gaps := gapsOf(t, r, id); !hasGap(gaps, gapReconcile, "", true) {
		t.Errorf("gaps = %+v, want an open reconcile gap", gaps)
	}
	close(release)
	waitStatus(t, r, id, inState(proto.StateProtected))
	if !linkedNow(r, id, root, rel) {
		t.Errorf("Protected with %s not linked", rel)
	}

	r.stop()
	if err := os.RemoveAll(linkPath(r, id, ".")); err != nil {
		t.Fatal(err)
	}
	// No link can be made now. The file is 0600, as the store's own files
	// are, so the permission check (P1-FR-81) passes.
	if err := os.WriteFile(linkPath(r, id, "."), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	n := restart(t, r)
	waitStatus(t, n, id, func(res proto.WorkspaceStatusResult) bool {
		return res.State == proto.StateProtected && slices.Contains(causes(res), capture.GitObjectsUnprotected)
	})
}

// testLinker runs a linker on its own for the workspace root, with the
// folders unwatched without a watch.
func testLinker(t *testing.T, root string, unwatched ...string) (*linker, string) {
	t.Helper()
	scope, err := capture.NewScope(os.DirFS(root), nil, false, true)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), gitlinksDir)
	l := newLinker(root, dir, slog.New(slog.NewTextHandler(io.Discard, nil)),
		func() *capture.Scope { return scope }, func() []string { return unwatched })
	return l, dir
}

func runLinker(t *testing.T, l *linker) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })
}

func waitFiles(t *testing.T, root, dir string, rels ...string) {
	t.Helper()
	end := time.Now().Add(5 * time.Second)
	for _, rel := range rels {
		for {
			a, errA := os.Lstat(filepath.Join(root, rel))
			b, errB := os.Lstat(filepath.Join(dir, rel))
			if errA == nil && errB == nil && os.SameFile(a, b) {
				break
			}
			if time.Now().After(end) {
				t.Fatalf("%s is not linked", rel)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

// The events lost by an overflow are made up for by a walk of .git/.
func TestLinkerOverflow(t *testing.T) {
	root := realTemp(t)
	const rel = ".git/objects/ab/cdef"
	writeFile(t, filepath.Join(root, rel), "blob")
	l, dir := testLinker(t, root)
	release := make(chan struct{})
	l.hold = func(string) { <-release }
	runLinker(t, l)
	l.event(capture.Event{Op: capture.OpOverflow})
	if !l.walking() {
		t.Error("walking() = false while the link is held")
	}
	close(release)
	waitFiles(t, root, dir, rel)
	waitFor(t, "end of the walk", func() bool { return !l.walking() })
}

// Issue #119: a walk counted as asked for is queued with it, so the linker
// cannot report it done before it took it. The loop takes what is queued
// as run does.
func TestLinkerWalkQueuedWhenCounted(t *testing.T) {
	l, _ := testLinker(t, realTemp(t))
	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for !stop.Load() {
			l.walk()
		}
	}()
	defer func() { stop.Store(true); <-done }()
	taken := 0
	for range 200_000 {
		l.mu.Lock()
		batch, asked := l.pending, l.asked
		l.pending = map[string]bool{}
		l.mu.Unlock()
		if asked > taken && !batch[".git"] {
			t.Fatalf("walk %d is counted and not queued", asked)
		}
		taken = asked
	}
}

// A folder of .git/ without a watch reports nothing: it is walked on each
// tick.
func TestLinkerUnwatched(t *testing.T) {
	old := linkRetry
	linkRetry = 20 * time.Millisecond
	t.Cleanup(func() { linkRetry = old })
	root := realTemp(t)
	const rel = ".git/objects/ab/cdef"
	writeFile(t, filepath.Join(root, rel), "blob")
	l, dir := testLinker(t, root, ".git/objects/ab")
	runLinker(t, l)
	waitFiles(t, root, dir, rel)
}

// Past maxFailed, failures are not kept one by one, and none is lost.
func TestLinkerTooManyFailures(t *testing.T) {
	oldRetry, oldMax := linkRetry, maxFailed
	linkRetry, maxFailed = 20*time.Millisecond, 2
	t.Cleanup(func() { linkRetry, maxFailed = oldRetry, oldMax })
	root := realTemp(t)
	var rels []string
	for i := range 8 {
		rel := fmt.Sprintf(".git/objects/ab/%04d", i)
		writeFile(t, filepath.Join(root, rel), rel)
		rels = append(rels, rel)
	}
	l, dir := testLinker(t, root)
	writeFile(t, dir, "") // a file where the folder belongs: every link fails
	var tried atomic.Int32
	l.hold = func(string) { tried.Add(1) }
	for _, rel := range rels {
		l.add(rel)
	}
	runLinker(t, l)
	for end := time.Now().Add(5 * time.Second); tried.Load() < int32(len(rels)); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("tried %d links, want %d", tried.Load(), len(rels))
		}
	}
	if !l.failing() {
		t.Error("failing() = false after every link failed")
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	waitFiles(t, root, dir, rels...)
}
