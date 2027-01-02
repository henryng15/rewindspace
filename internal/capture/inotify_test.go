//go:build linux

package capture

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// eventTimeout bounds every wait for an event; the race detector is slow.
const eventTimeout = 10 * time.Second

func mkdirs(t *testing.T, root string, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func writeFile(t *testing.T, name string) {
	t.Helper()
	if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func rename(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

// startWatcher watches root with the default scope plus exclude. add is
// the add-watch function, nil for the real one.
func startWatcher(t *testing.T, root string, exclude []string, add addWatchFunc) *Watcher {
	t.Helper()
	scope, err := NewScope(os.DirFS(root), exclude, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if add == nil {
		add = unix.InotifyAddWatch
	}
	w, err := newWatcher(root, scope, add)
	if err != nil {
		t.Fatalf("newWatcher(%s): %v", root, err)
	}
	t.Cleanup(func() { w.Close() })
	return w
}

// kernelWatches counts the watches the kernel holds for w's inotify
// instance, from /proc/self/fdinfo.
func kernelWatches(t *testing.T, w *Watcher) int {
	t.Helper()
	f, err := os.Open("/proc/self/fdinfo/" + strconv.Itoa(w.fd))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	n := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "inotify wd:") {
			n++
		}
	}
	return n
}

// next reads events of w until one matches and returns it with the events
// it skipped. It fails the test after eventTimeout.
func next(t *testing.T, w *Watcher, match func(Event) bool) (Event, []Event) {
	t.Helper()
	var skipped []Event
	timeout := time.After(eventTimeout)
	for {
		select {
		case ev, ok := <-w.Events():
			if !ok {
				t.Fatalf("event stream closed (err %v); skipped %v", w.Err(), skipped)
			}
			if match(ev) {
				return ev, skipped
			}
			skipped = append(skipped, ev)
		case <-timeout:
			t.Fatalf("no matching event after %v; skipped %v", eventTimeout, skipped)
		}
	}
}

func is(op Op, path string) func(Event) bool {
	return func(e Event) bool { return e.Op == op && e.Path == path }
}

// quiet fails if w delivers an event that matches within d.
func quiet(t *testing.T, w *Watcher, d time.Duration, match func(Event) bool) {
	t.Helper()
	timeout := time.After(d)
	for {
		select {
		case ev, ok := <-w.Events():
			if !ok {
				return
			}
			if match(ev) {
				t.Fatalf("unexpected event %+v", ev)
			}
		case <-timeout:
			return
		}
	}
}

// eventually polls cond until it holds or eventTimeout passes.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(eventTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not true after %v", what, eventTimeout)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func equal(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s = %q, want %q", what, got, want)
	}
}

// T1.2.3: every in-scope directory gets one watch; excluded directories
// (default, positively identified, user rule) and symlinks get none.
func TestWatcherWatchesInScopeDirs(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "a/b", "node_modules/x", ".venv/lib", "build/out", "src")
	writeFile(t, filepath.Join(root, ".venv/pyvenv.cfg"))
	if err := os.Symlink("a", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	w := startWatcher(t, root, []string{"build/"}, nil)
	want := []string{".", "a", "a/b", "src"}
	equal(t, "watched", w.watchedDirs(), want)
	if got := kernelWatches(t, w); got != len(want) {
		t.Errorf("kernel holds %d watches, want %d", got, len(want))
	}
	equal(t, "unwatched", w.UnwatchedDirs(), nil)

	// An excluded directory created later gets no watch either; its
	// event is still delivered, the caller applies the scope.
	mkdirs(t, root, "src/node_modules")
	ev, _ := next(t, w, is(OpCreate, "src/node_modules"))
	if !ev.Dir {
		t.Errorf("event %+v, want Dir", ev)
	}
	equal(t, "watched", w.watchedDirs(), want)
	if got := kernelWatches(t, w); got != len(want) {
		t.Errorf("kernel holds %d watches, want %d", got, len(want))
	}
}

// T1.2.3, section 5.4: a created directory is watched before its event
// reaches the caller, so the caller's scan of it misses nothing; a
// subtree moved in is watched as a whole before its event.
func TestWatcherCreateDirWatchedBeforeEvent(t *testing.T) {
	root := t.TempDir()
	w := startWatcher(t, root, nil, nil)

	mkdirs(t, root, "d")
	ev, _ := next(t, w, is(OpCreate, "d"))
	if !ev.Dir {
		t.Errorf("event %+v, want Dir", ev)
	}
	equal(t, "watched at the event", w.watchedDirs(), []string{".", "d"})
	writeFile(t, filepath.Join(root, "d/f"))
	next(t, w, is(OpCloseWrite, "d/f"))

	outside := t.TempDir()
	mkdirs(t, outside, "x/y/z")
	rename(t, filepath.Join(outside, "x"), filepath.Join(root, "x"))
	ev, _ = next(t, w, is(OpMovedTo, "x"))
	if !ev.Dir {
		t.Errorf("event %+v, want Dir", ev)
	}
	equal(t, "watched at the event", w.watchedDirs(), []string{".", "d", "x", "x/y", "x/y/z"})
	if got := kernelWatches(t, w); got != 5 {
		t.Errorf("kernel holds %d watches, want 5", got)
	}
	writeFile(t, filepath.Join(root, "x/y/z/f"))
	next(t, w, is(OpCloseWrite, "x/y/z/f"))
}

// T1.2.3: raw inotify events become typed events with paths relative to
// the root; a rename's two halves share a cookie.
func TestWatcherTranslatesEvents(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "d")
	w := startWatcher(t, root, nil, nil)
	f := filepath.Join(root, "d/f")

	writeFile(t, f)
	next(t, w, is(OpCreate, "d/f"))
	next(t, w, is(OpCloseWrite, "d/f"))
	if err := os.Chmod(f, 0o644); err != nil {
		t.Fatal(err)
	}
	next(t, w, is(OpAttrib, "d/f"))
	af, err := os.OpenFile(f, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	af.Write([]byte("y"))
	next(t, w, is(OpModify, "d/f"))
	af.Close()

	rename(t, f, filepath.Join(root, "g"))
	from, _ := next(t, w, is(OpMovedFrom, "d/f"))
	to, _ := next(t, w, is(OpMovedTo, "g"))
	if from.Cookie == 0 || from.Cookie != to.Cookie || from.Dir || to.Dir {
		t.Errorf("rename events %+v, %+v: want one nonzero cookie, not Dir", from, to)
	}
	if err := os.Remove(filepath.Join(root, "g")); err != nil {
		t.Fatal(err)
	}
	next(t, w, is(OpDelete, "g"))
	if err := os.Remove(filepath.Join(root, "d")); err != nil {
		t.Fatal(err)
	}
	ev, _ := next(t, w, is(OpDelete, "d"))
	if !ev.Dir {
		t.Errorf("event %+v, want Dir", ev)
	}
	eventually(t, "d unwatched after its delete", func() bool {
		return slices.Equal(w.watchedDirs(), []string{"."}) && kernelWatches(t, w) == 1
	})
}

// T1.2.3, P1-FR-17: a directory renamed inside the tree keeps its watches
// under the new path; renamed to an excluded name, it loses them.
func TestWatcherRenameDirInsideTree(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "a/b")
	w := startWatcher(t, root, nil, nil)

	rename(t, filepath.Join(root, "a"), filepath.Join(root, "z"))
	next(t, w, is(OpMovedFrom, "a"))
	next(t, w, is(OpMovedTo, "z"))
	equal(t, "watched after rename", w.watchedDirs(), []string{".", "z", "z/b"})
	writeFile(t, filepath.Join(root, "z/b/f"))
	next(t, w, is(OpCloseWrite, "z/b/f"))

	rename(t, filepath.Join(root, "z"), filepath.Join(root, "node_modules"))
	next(t, w, is(OpMovedTo, "node_modules"))
	equal(t, "watched after rename to node_modules", w.watchedDirs(), []string{"."})
	if got := kernelWatches(t, w); got != 1 {
		t.Errorf("kernel holds %d watches, want 1", got)
	}
}

// P1-FR-15: a directory made just before its parent is renamed is gone
// from its old path when the watcher handles its IN_CREATE, so that walk
// cannot watch it. The rename of the parent still gives it a watch at
// its new path, so later changes in it are reported.
func TestWatcherDirCreatedBeforeParentRename(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "e")
	var once sync.Once
	var renameErr error
	add := func(fd int, p string, mask uint32) (int, error) {
		if p == filepath.Join(root, "e/d") {
			// The parent is renamed between the IN_CREATE of e/d and
			// the watcher's walk of e/d.
			once.Do(func() { renameErr = os.Rename(filepath.Join(root, "e"), filepath.Join(root, "d")) })
		}
		return unix.InotifyAddWatch(fd, p, mask)
	}
	w := startWatcher(t, root, nil, add)

	mkdirs(t, root, "e/d")
	next(t, w, is(OpCreate, "e/d"))
	next(t, w, is(OpMovedTo, "d"))
	if renameErr != nil {
		t.Fatal(renameErr)
	}
	equal(t, "watched after the rename", w.watchedDirs(), []string{".", "d", "d/d"})
	writeFile(t, filepath.Join(root, "d/d/f"))
	next(t, w, is(OpCloseWrite, "d/d/f"))
}

// holding runs ops while the reader of w cannot handle events, so the disk
// is ahead of the events when it does.
func holding(t *testing.T, w *Watcher, ops ...func() error) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, op := range ops {
		if err := op(); err != nil {
			t.Fatal(err)
		}
	}
}

func mvOp(root, from, to string) func() error {
	return func() error { return os.Rename(filepath.Join(root, from), filepath.Join(root, to)) }
}

func mkdirOp(root, dir string) func() error {
	return func() error { return os.MkdirAll(filepath.Join(root, dir), 0o700) }
}

func rmOp(root, name string) func() error {
	return func() error { return os.Remove(filepath.Join(root, name)) }
}

// T1.2.3, spec 2.2: the same as TestWatcherDirCreatedBeforeParentRename,
// but the walk of e/d fails on its stat, as in the model test (the
// IN_CREATE is handled after the rename).
func TestWatcherDirCreatedBeforeParentRenameStat(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "e")
	w := startWatcher(t, root, nil, nil)

	holding(t, w, mkdirOp(root, "e/d"), mvOp(root, "e", "d"))
	next(t, w, is(OpMovedTo, "d"))
	equal(t, "watched after the rename", w.watchedDirs(), []string{".", "d", "d/d"})
	writeFile(t, filepath.Join(root, "d/d/f"))
	next(t, w, is(OpCloseWrite, "d/d/f"))
}

// T1.2.3, spec 2.2: the walk of a new directory at a stale path can find
// another directory there: e/d is handled after e was renamed to q and a
// new e/d made. Both e/d and q/d end up watched.
func TestWatcherDirCreatedBeforeParentReplaced(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "e")
	var once sync.Once
	var opErr error
	add := func(fd int, p string, mask uint32) (int, error) {
		if p == filepath.Join(root, "e/d") {
			once.Do(func() {
				opErr = errors.Join(mvOp(root, "e", "q")(), mkdirOp(root, "e/d")())
			})
		}
		return unix.InotifyAddWatch(fd, p, mask)
	}
	w := startWatcher(t, root, nil, add)

	mkdirs(t, root, "e/d")
	next(t, w, is(OpMovedTo, "q"))
	if opErr != nil {
		t.Fatal(opErr)
	}
	eventually(t, "e, e/d, q and q/d watched", func() bool {
		return slices.Equal(w.watchedDirs(), []string{".", "e", "e/d", "q", "q/d"})
	})
	writeFile(t, filepath.Join(root, "q/d/f"))
	next(t, w, is(OpCloseWrite, "q/d/f"))
	writeFile(t, filepath.Join(root, "e/d/g"))
	next(t, w, is(OpCloseWrite, "e/d/g"))
}

// T1.2.3, P1-FR-15, spec 2.2 (review of 87c30b6, blocking 1): when a
// renamed directory lands after it, or a directory below it, was renamed
// again and replaced, the events still queued on the old watch can no
// longer be placed. The watcher reports an overflow, so the caller
// records a gap and scans, instead of dropping them quietly.
func TestWatcherLandedDirReplaced(t *testing.T) {
	for name, tc := range map[string]struct {
		dirs, files []string
		ops         func(root string) []func() error
		watched     []string
		write       string
	}{
		"folder": {
			dirs: []string{"e"}, files: []string{"e/f"},
			ops: func(root string) []func() error {
				return []func() error{mvOp(root, "e", "d"), rmOp(root, "d/f"), mvOp(root, "d", "z"), mkdirOp(root, "d")}
			},
			watched: []string{".", "d", "z"},
			write:   "z/g",
		},
		"subfolder": {
			dirs: []string{"e/s"}, files: []string{"e/s/f"},
			ops: func(root string) []func() error {
				return []func() error{mvOp(root, "e", "d"), rmOp(root, "d/s/f"), mvOp(root, "d/s", "d/s2"), mkdirOp(root, "d/s")}
			},
			watched: []string{".", "d", "d/s", "d/s2"},
			write:   "d/s2/g",
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			mkdirs(t, root, tc.dirs...)
			for _, f := range tc.files {
				writeFile(t, filepath.Join(root, f))
			}
			w := startWatcher(t, root, nil, nil)

			holding(t, w, tc.ops(root)...)
			next(t, w, func(e Event) bool { return e.Op == OpOverflow })
			eventually(t, "watched after the overflow", func() bool {
				return slices.Equal(w.watchedDirs(), tc.watched)
			})
			if got := kernelWatches(t, w); got != len(tc.watched) {
				t.Errorf("kernel holds %d watches, want %d", got, len(tc.watched))
			}
			writeFile(t, filepath.Join(root, tc.write))
			next(t, w, is(OpCloseWrite, tc.write))
		})
	}
}

// T1.2.3, P1-FR-17: a directory moved out of the tree drops the watches
// of its whole subtree, and changes out there are not reported.
func TestWatcherMoveOutDropsWatches(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	mkdirs(t, root, "a/b/c", "keep")
	w := startWatcher(t, root, nil, nil)
	if got := kernelWatches(t, w); got != 5 {
		t.Fatalf("kernel holds %d watches, want 5", got)
	}

	rename(t, filepath.Join(root, "a"), filepath.Join(outside, "a"))
	ev, _ := next(t, w, is(OpMovedFrom, "a"))
	if !ev.Dir || ev.Cookie == 0 {
		t.Errorf("event %+v, want Dir with a cookie", ev)
	}
	eventually(t, "moved-out subtree unwatched", func() bool {
		return slices.Equal(w.watchedDirs(), []string{".", "keep"}) && kernelWatches(t, w) == 2
	})
	writeFile(t, filepath.Join(outside, "a/b/c/f"))
	quiet(t, w, 300*time.Millisecond, func(Event) bool { return true })
	writeFile(t, filepath.Join(root, "keep/f"))
	next(t, w, is(OpCloseWrite, "keep/f"))
}

// budget returns an add-watch function that adds real watches until n
// distinct watches exist, then fails with ENOSPC as the kernel does when
// fs.inotify.max_user_watches is reached. Adding a watch the instance
// already holds returns its descriptor and costs nothing, as in the
// kernel. Removed watches are not given back.
func budget(n int) addWatchFunc {
	add, _ := raisableBudget(n)
	return add
}

// raisableBudget is budget with a raise function that sets the limit to
// a new n, as raising fs.inotify.max_user_watches does.
func raisableBudget(n int) (addWatchFunc, func(n int)) {
	var mu sync.Mutex
	known := map[int]bool{}
	add := func(fd int, path string, mask uint32) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		wd, err := unix.InotifyAddWatch(fd, path, mask)
		if err != nil || known[wd] {
			return wd, err
		}
		if len(known) >= n {
			unix.InotifyRmWatch(fd, uint32(wd))
			return -1, unix.ENOSPC
		}
		known[wd] = true
		return wd, nil
	}
	raise := func(m int) {
		mu.Lock()
		n = m
		mu.Unlock()
	}
	return add, raise
}

// enospcTree is the tree of both ENOSPC tests. In lexical pre-order the
// first three directories are ".", "a" and "a/x".
var enospcTree = []string{"a/x", "b/y", "c"}

// T1.2.3, spec 6.2, P1-FR-18: once a watch fails with ENOSPC, that
// directory and its subtree are unwatched and listed; the watcher keeps
// running and still reports events of the watched directories.
func TestWatcherENOSPC(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, enospcTree...)
	w := startWatcher(t, root, nil, budget(3))
	equal(t, "watched", w.watchedDirs(), []string{".", "a", "a/x"})
	equal(t, "unwatched", w.UnwatchedDirs(), []string{"b", "b/y", "c"})
	if got := kernelWatches(t, w); got != 3 {
		t.Errorf("kernel holds %d watches, want 3", got)
	}

	mkdirs(t, root, "d")
	ev, _ := next(t, w, is(OpCreate, "d"))
	if !ev.Dir {
		t.Errorf("event %+v, want Dir", ev)
	}
	equal(t, "unwatched after mkdir d", w.UnwatchedDirs(), []string{"b", "b/y", "c", "d"})

	// An unwatched directory removed through a watched parent leaves the list.
	if err := os.Remove(filepath.Join(root, "c")); err != nil {
		t.Fatal(err)
	}
	next(t, w, is(OpDelete, "c"))
	equal(t, "unwatched after rmdir c", w.UnwatchedDirs(), []string{"b", "b/y", "d"})

	writeFile(t, filepath.Join(root, "a/x/f"))
	next(t, w, is(OpCloseWrite, "a/x/f"))
}

// T1.2.4, issue #52, spec 6.2: RetryWatches walks every unwatched
// subtree again. While the limit holds, the directories stay unwatched,
// but the registry learns a directory made in them and forgets one
// removed from them, which no event reported. Once the limit is raised,
// every directory is watched and leaves UnwatchedDirs, and changes in
// them come as events.
func TestWatcherRetryWatches(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, enospcTree...)
	add, raise := raisableBudget(3)
	w := startWatcher(t, root, nil, add)
	equal(t, "unwatched", w.UnwatchedDirs(), []string{"b", "b/y", "c"})

	mkdirs(t, root, "b/z")
	if err := os.Remove(filepath.Join(root, "b/y")); err != nil {
		t.Fatal(err)
	}
	w.RetryWatches()
	equal(t, "unwatched at the same limit", w.UnwatchedDirs(), []string{"b", "b/z", "c"})
	if got := kernelWatches(t, w); got != 3 {
		t.Errorf("kernel holds %d watches at the same limit, want 3", got)
	}

	raise(100)
	w.RetryWatches()
	equal(t, "unwatched after the limit is raised", w.UnwatchedDirs(), nil)
	equal(t, "watched after the limit is raised", w.watchedDirs(), []string{".", "a", "a/x", "b", "b/z", "c"})
	if got := kernelWatches(t, w); got != 6 {
		t.Errorf("kernel holds %d watches after the limit is raised, want 6", got)
	}
	writeFile(t, filepath.Join(root, "b/z/f"))
	next(t, w, is(OpCloseWrite, "b/z/f"))
	writeFile(t, filepath.Join(root, "c/f"))
	next(t, w, is(OpCloseWrite, "c/f"))
}

// T1.2.3, P1-FR-18, fault test with a lowered limit: the child runs in a
// new user namespace where it lowers the per-namespace inotify watch limit
// (/proc/sys/user/max_inotify_watches) to 3, so the kernel itself returns
// ENOSPC on the fourth watch. No root and no global sysctl are needed.
// The test skips where unprivileged user namespaces are not allowed.
func TestWatcherRealENOSPC(t *testing.T) {
	if root := os.Getenv("RWS_ENOSPC_CHILD"); root != "" {
		enospcChild(t, root)
		return
	}
	root := t.TempDir()
	mkdirs(t, root, enospcTree...)
	runInUserNS(t, "TestWatcherRealENOSPC", "RWS_ENOSPC_CHILD", root)
}

// runInUserNS runs the test named test again in a child process in a new
// user namespace, where the child is root and may set the namespace's own
// inotify limits. The child finds root in the environment variable env.
// It skips where unprivileged user namespaces are refused, and fails if
// the child fails.
func runInUserNS(t *testing.T, test, env, root string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+test+"$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), env+"="+root)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err != nil && !errors.As(err, &exit):
		t.Skipf("cannot start a process in a new user namespace: %v", err)
	case err != nil:
		t.Fatalf("child: %v\n%s", err, out)
	case strings.Contains(string(out), "--- SKIP"):
		t.Skipf("child skipped:\n%s", out)
	case !strings.Contains(string(out), "--- PASS: "+test):
		t.Fatalf("child did not run the test:\n%s", out)
	}
}

func enospcChild(t *testing.T, root string) {
	const limit = "/proc/sys/user/max_inotify_watches"
	if err := os.WriteFile(limit, []byte("3\n"), 0o644); err != nil {
		t.Skipf("cannot lower %s in the user namespace: %v", limit, err)
	}
	w := startWatcher(t, root, nil, nil)
	equal(t, "watched", w.watchedDirs(), []string{".", "a", "a/x"})
	equal(t, "unwatched", w.UnwatchedDirs(), []string{"b", "b/y", "c"})
	if got := kernelWatches(t, w); got != 3 {
		t.Errorf("kernel holds %d watches, want 3", got)
	}
	if _, err := unix.InotifyAddWatch(w.fd, filepath.Join(root, "b"), watchMask); !errors.Is(err, unix.ENOSPC) {
		t.Errorf("a fourth watch: %v, want ENOSPC from the kernel", err)
	}
	writeFile(t, filepath.Join(root, "a/x/f"))
	next(t, w, is(OpCloseWrite, "a/x/f"))
}

// T1.2.3, section 5.4, spec 6.2: a real IN_Q_OVERFLOW in one of two
// workspaces is a gap signal for that workspace only. Workspace A's
// events are not read, so its reader stalls on the full channel and the
// kernel queue of A's own inotify instance overflows; B keeps delivering.
// After the overflow A watches a directory whose IN_CREATE was lost.
func TestWatcherOverflowGapsOnlyItsWorkspace(t *testing.T) {
	b, err := os.ReadFile("/proc/sys/fs/inotify/max_queued_events")
	if err != nil {
		t.Fatal(err)
	}
	queue, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	if queue > 1<<17 {
		t.Skipf("max_queued_events is %d; overflowing it takes too many files", queue)
	}
	rootA, rootB := t.TempDir(), t.TempDir()
	mkdirs(t, rootA, "r1/sub", "gone")
	wa := startWatcher(t, rootA, nil, nil)
	wb := startWatcher(t, rootB, nil, nil)
	if wa.fd == wb.fd {
		t.Fatalf("both workspaces use inotify fd %d", wa.fd)
	}

	// Each file gives IN_CREATE, IN_MODIFY and IN_CLOSE_WRITE: well over
	// the kernel queue plus the channel plus one read buffer.
	files := queue/2 + eventBuffer + 4096
	for i := range files {
		writeFile(t, filepath.Join(rootA, fmt.Sprintf("f%06d", i)))
	}
	// The queue is full now: these events are lost.
	mkdirs(t, rootA, "lost")
	rename(t, filepath.Join(rootA, "r1"), filepath.Join(rootA, "r2"))
	if err := os.Remove(filepath.Join(rootA, "gone")); err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(rootB, "b.txt"))
	_, skippedB := next(t, wb, is(OpCloseWrite, "b.txt"))

	_, skippedA := next(t, wa, func(e Event) bool { return e.Op == OpOverflow })
	for _, e := range skippedA {
		if e.Path == "lost" || e.Path == "r1" || e.Path == "r2" || e.Path == "gone" {
			t.Fatalf("event %+v was delivered; the queue did not overflow", e)
		}
	}
	// The resync watched the new directory, found the renamed one (and
	// its subdirectory) under its new name, and dropped the removed one.
	equal(t, "watched after the overflow", wa.watchedDirs(), []string{".", "lost", "r2", "r2/sub"})
	equal(t, "unwatched after the overflow", wa.UnwatchedDirs(), nil)
	if got := kernelWatches(t, wa); got != 4 {
		t.Errorf("kernel holds %d watches after the overflow, want 4", got)
	}

	for _, e := range skippedB {
		if e.Op == OpOverflow {
			t.Fatalf("workspace B got an overflow: %+v", e)
		}
	}
	quiet(t, wb, 200*time.Millisecond, func(e Event) bool { return e.Op == OpOverflow })
}

// T1.2.3: deleting the workspace root is reported once.
func TestWatcherRootGone(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "a")
	w := startWatcher(t, root, nil, nil)
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	next(t, w, func(e Event) bool { return e.Op == OpRootGone })
	quiet(t, w, 200*time.Millisecond, func(e Event) bool { return e.Op == OpRootGone })
}

// T1.2.3: Close ends the stream and releases the instance; a second Close
// is harmless.
func TestWatcherClose(t *testing.T) {
	root := t.TempDir()
	w := startWatcher(t, root, nil, nil)
	fd := w.fd
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok := <-w.Events(); ok {
		t.Error("event stream still open after Close")
	}
	if err := w.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if _, err := os.Stat("/proc/self/fdinfo/" + strconv.Itoa(fd)); err == nil {
		// The number may be reused by another open file; it must not be
		// an inotify instance with our watch.
		if b, _ := os.ReadFile("/proc/self/fdinfo/" + strconv.Itoa(fd)); strings.Contains(string(b), "inotify wd:") {
			t.Errorf("fd %d still holds inotify watches after Close", fd)
		}
	}
}

// T1.2.3: a missing root is an error, not an empty watcher.
func TestWatcherMissingRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing")
	scope, err := NewScope(os.DirFS(root), nil, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if w, err := NewWatcher(root, scope); err == nil {
		w.Close()
		t.Fatal("NewWatcher on a missing root succeeded")
	}
}

// T1.2.3: WalkDirs visits exactly the directories the watcher watches,
// in lexical pre-order, from any start.
func TestWalkDirs(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "a/b", "a/node_modules/x", "c")
	writeFile(t, filepath.Join(root, "a/file"))
	fsys := os.DirFS(root)
	scope, err := NewScope(fsys, nil, false, true)
	if err != nil {
		t.Fatal(err)
	}
	walk := func(start string) []string {
		var got []string
		err := WalkDirs(fsys, scope, start, func(rel string, d fs.DirEntry) error {
			got = append(got, rel)
			return nil
		})
		if err != nil {
			t.Fatalf("WalkDirs(%q): %v", start, err)
		}
		return got
	}
	equal(t, "from .", walk("."), []string{".", "a", "a/b", "c"})
	equal(t, "from a", walk("a"), []string{"a", "a/b"})
	equal(t, "from an excluded start", walk("a/node_modules"), nil)
	if err := WalkDirs(fsys, scope, "missing", func(string, fs.DirEntry) error { return nil }); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("WalkDirs(missing) = %v, want ErrNotExist", err)
	}
}

// rawBytes encodes events as the kernel does: a 16-byte header and the
// name padded with NULs to a multiple of 16.
func rawBytes(evs ...rawEvent) []byte {
	var b []byte
	for _, e := range evs {
		name := []byte(e.name)
		if len(name) > 0 {
			name = append(name, make([]byte, 16-len(name)%16)...)
		}
		b = binary.NativeEndian.AppendUint32(b, uint32(int32(e.wd)))
		b = binary.NativeEndian.AppendUint32(b, e.mask)
		b = binary.NativeEndian.AppendUint32(b, e.cookie)
		b = binary.NativeEndian.AppendUint32(b, uint32(len(name)))
		b = append(b, name...)
	}
	return b
}

// step feeds hand-made raw events to w as one read, as the reader would.
// Nothing changes on disk, so the reader itself stays blocked in read.
func step(t *testing.T, w *Watcher, raw []byte, err error, now time.Time) []Event {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	out, err := w.step(raw, err, now)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// wdOf returns the watch descriptor of the directory rel.
func wdOf(t *testing.T, w *Watcher, rel string) int {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	n := w.rootDir
	if rel != "." {
		for _, name := range strings.Split(rel, "/") {
			if n = n.children[name]; n == nil {
				t.Fatalf("no node for %s", rel)
			}
		}
	}
	return n.wd
}

// PR 51 review, should-fix 3: an event from inside a directory that is
// being renamed is held until the pair arrives, then delivered under the
// new path after the moved-to.
func TestWatcherReplaysEventsHeldDuringRename(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "a")
	w := startWatcher(t, root, nil, nil)
	rootWD, aWD := wdOf(t, w, "."), wdOf(t, w, "a")
	got := step(t, w, rawBytes(
		rawEvent{wd: rootWD, mask: unix.IN_MOVED_FROM | unix.IN_ISDIR, cookie: 7, name: "a"},
		rawEvent{wd: aWD, mask: unix.IN_CLOSE_WRITE, name: "f"},
		rawEvent{wd: rootWD, mask: unix.IN_MOVED_TO | unix.IN_ISDIR, cookie: 7, name: "z"},
	), nil, time.Now())
	want := []Event{
		{Op: OpMovedFrom, Path: "a", Dir: true, Cookie: 7},
		{Op: OpMovedTo, Path: "z", Dir: true, Cookie: 7},
		{Op: OpCloseWrite, Path: "z/f"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("events %+v, want %+v", got, want)
	}
	equal(t, "watched", w.watchedDirs(), []string{".", "z"})
}

// PR 51 review, should-fix 3: a directory renamed away expires only after
// a read that emptied the kernel queue (a short read or a read deadline),
// never after a full read, even long past its 100 ms window: its
// IN_MOVED_TO may be queued behind.
func TestWatcherMoveExpiresOnlyAfterDrainedRead(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "a", "b")
	w := startWatcher(t, root, nil, nil)
	rootWD := wdOf(t, w, ".")
	now := time.Now()
	late := now.Add(time.Second)

	step(t, w, rawBytes(rawEvent{wd: rootWD, mask: unix.IN_MOVED_FROM | unix.IN_ISDIR, cookie: 7, name: "a"}), nil, now)
	var full []byte
	for len(full) <= readBuffer-maxEventSize {
		full = append(full, rawBytes(rawEvent{wd: rootWD, mask: unix.IN_MODIFY, name: "f"})...)
	}
	if len(full) > readBuffer {
		t.Fatalf("filler of %d bytes does not fit one read", len(full))
	}
	step(t, w, full, nil, late)
	step(t, w, rawBytes(rawEvent{wd: rootWD, mask: unix.IN_MOVED_TO | unix.IN_ISDIR, cookie: 7, name: "z"}), nil, late)
	equal(t, "watched after a full read and the pair", w.watchedDirs(), []string{".", "b", "z"})

	step(t, w, rawBytes(rawEvent{wd: rootWD, mask: unix.IN_MOVED_FROM | unix.IN_ISDIR, cookie: 8, name: "b"}), nil, now)
	step(t, w, nil, os.ErrDeadlineExceeded, late)
	equal(t, "watched after a read deadline", w.watchedDirs(), []string{".", "z"})

	step(t, w, rawBytes(rawEvent{wd: rootWD, mask: unix.IN_MOVED_FROM | unix.IN_ISDIR, cookie: 9, name: "z"}), nil, now)
	step(t, w, rawBytes(rawEvent{wd: rootWD, mask: unix.IN_MODIFY, name: "f"}), nil, late)
	equal(t, "watched after a short read", w.watchedDirs(), []string{"."})
	if got := kernelWatches(t, w); got != 1 {
		t.Errorf("kernel holds %d watches, want 1", got)
	}
}

// T1.2.14: with protectGitDir false the content of .git/ is excluded, but
// the watcher still watches .git/ and reports its changes, so Git
// operations are still detected (git_op, section 5.6; the detector is
// T1.3.3).
func TestWatcherKeepsGitDirWithoutProtectGitDir(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, ".git/refs/heads", ".git/objects/pack", "src")
	writeFile(t, filepath.Join(root, ".git/HEAD"))
	fsys := os.DirFS(root)
	scope, err := NewScope(fsys, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if d := scope.Decide(".git/HEAD", false); d.Class != ExcludedUser || d.Rule != "rewindspace.protectGitDir" {
		t.Errorf(".git/HEAD = %+v, want excluded by rewindspace.protectGitDir", d)
	}
	var dirs []string
	if err := WalkDirs(fsys, scope, ".", func(rel string, _ fs.DirEntry) error {
		dirs = append(dirs, rel)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{".", ".git", ".git/objects", ".git/objects/pack", ".git/refs", ".git/refs/heads", "src"}
	if !slices.Equal(dirs, want) {
		t.Errorf("watched directories = %q, want %q", dirs, want)
	}
	w, err := newWatcher(root, scope, unix.InotifyAddWatch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	writeFile(t, filepath.Join(root, ".git/refs/heads/main"))
	next(t, w, is(OpCloseWrite, ".git/refs/heads/main"))
	writeFile(t, filepath.Join(root, ".git/HEAD"))
	next(t, w, is(OpCloseWrite, ".git/HEAD"))
}

// Review of PR #96, finding 1: with protectGitDir false a folder of the
// root .git/ that cannot be watched is not listed as unwatched, since it
// is out of scope; the rest of .git/ is still watched.
func TestWatcherGitDirUnwatchedNotListed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root watches a mode 000 directory")
	}
	root := t.TempDir()
	mkdirs(t, root, ".git/objects/ab", ".git/refs/heads", "locked")
	for _, d := range []string{".git/objects/ab", "locked"} {
		p := filepath.Join(root, d)
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(p, 0o755) })
	}
	scope, err := NewScope(os.DirFS(root), nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	w, err := newWatcher(root, scope, unix.InotifyAddWatch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	equal(t, "unwatched", w.UnwatchedDirs(), []string{"locked"})
	if !slices.Contains(w.watchedDirs(), ".git/refs/heads") {
		t.Errorf("watched = %q, want .git/refs/heads among them", w.watchedDirs())
	}
}

// TestInotifyMergesMovedTo documents a kernel behaviour behind a limit of
// T1.2.20 (phase 1 section 5.4, "Deletes"): two files renamed from outside
// a watched folder onto one name, the second before the first event is
// read, leave one IN_MOVED_TO. inotify merges an event into the last
// queued one when mask, watch and name match, and does not compare the
// cookie, so the second rename has no event. The test skips on a kernel
// that keeps both events.
func TestInotifyMergesMovedTo(t *testing.T) {
	ws, out := t.TempDir(), t.TempDir()
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if _, err := unix.InotifyAddWatch(fd, ws, unix.IN_MOVED_TO|unix.IN_MOVED_FROM|unix.IN_CREATE|unix.IN_DELETE); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"x", "y"} {
		if err := os.WriteFile(filepath.Join(out, n), []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(out, n), filepath.Join(ws, "a")); err != nil {
			t.Fatal(err)
		}
	}
	buf := make([]byte, 4096)
	n, err := unix.Read(fd, buf)
	if err != nil {
		t.Fatal(err)
	}
	var cookies []uint32
	for off := 0; off+unix.SizeofInotifyEvent <= n; {
		mask := binary.NativeEndian.Uint32(buf[off+4:])
		if mask&unix.IN_MOVED_TO != 0 {
			cookies = append(cookies, binary.NativeEndian.Uint32(buf[off+8:]))
		}
		off += unix.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(buf[off+12:]))
	}
	switch len(cookies) {
	case 1:
		t.Logf("one IN_MOVED_TO (cookie %d) for two renames: the second rename has no event", cookies[0])
	case 2:
		t.Skipf("this kernel keeps both IN_MOVED_TO events (cookies %v): the limit does not apply", cookies)
	default:
		t.Fatalf("%d IN_MOVED_TO events for two renames, want 1 (merged) or 2", len(cookies))
	}
}
