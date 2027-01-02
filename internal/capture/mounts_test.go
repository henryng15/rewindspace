//go:build linux

package capture

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// fenced is scopeFor with the mount points m.
func fenced(t *testing.T, root string, m Mounts, exclude ...string) *Scope {
	t.Helper()
	return scopeFor(t, root, exclude...).WithMounts(m)
}

// T1.2.16: a folder that is a mount of a refused type, and everything
// below it, is Unsupported, with the type as its rule; a rule that
// excludes the folder wins, so it is excluded and not unsupported.
func TestScopeUnsupportedSubtree(t *testing.T) {
	root := t.TempDir()
	m := Mounts{Unsupported: map[string]string{"data": "tmpfs", "x/deep": "nfs4"}, Supported: map[string]bool{"src": true}}
	s := fenced(t, root, m)
	for _, tc := range []struct {
		rel   string
		dir   bool
		class Class
		rule  string
	}{
		{"data", true, Unsupported, "tmpfs"},
		{"data/f.txt", false, Unsupported, "tmpfs"},
		{"data/cache", true, Unsupported, "tmpfs"},
		{"x", true, InScope, ""},
		{"x/deep/a/b.go", false, Unsupported, "nfs4"},
		{"src", true, InScope, ""},
		{"src/main.go", false, InScope, ""},
		{"database", true, InScope, ""},
		{".", true, InScope, ""},
	} {
		if d := s.Decide(tc.rel, tc.dir); d.Class != tc.class || d.Rule != tc.rule {
			t.Errorf("Decide(%q, %v) = %+v, want %v with rule %q", tc.rel, tc.dir, d, tc.class, tc.rule)
		}
	}
	if got := s.Mounts(); got.Unsupported["data"] != "tmpfs" || !got.Supported["src"] {
		t.Errorf("Mounts() = %+v, want %+v", got, m)
	}
	if d := scopeFor(t, root).Decide("data", true); d.Class != InScope {
		t.Errorf("WithMounts changed the scope it was called on: Decide(data) = %+v", d)
	}
	if d := s.WithMounts(Mounts{}).Decide("data", true); d.Class != InScope {
		t.Errorf("WithMounts(none) kept the old mounts: Decide(data) = %+v", d)
	}

	ex := fenced(t, root, m, "data/")
	if d := ex.Decide("data", true); d.Class != ExcludedUser {
		t.Errorf("excluded unsupported folder: Decide(data) = %+v, want excluded_user", d)
	}
	nm := fenced(t, root, Mounts{Unsupported: map[string]string{"node_modules": "tmpfs"}})
	if d := nm.Decide("node_modules", true); d.Class != ExcludedDefault {
		t.Errorf("default-excluded unsupported folder: Decide(node_modules) = %+v, want excluded_default", d)
	}

	whole := fenced(t, root, Mounts{Unsupported: map[string]string{".": "tmpfs"}})
	for _, rel := range []string{"src", "src/main.go", "a/b/c"} {
		if d := whole.Decide(rel, false); d.Class != Unsupported || d.Rule != "tmpfs" {
			t.Errorf("root unsupported: Decide(%q) = %+v, want unsupported_subtree tmpfs", rel, d)
		}
	}
	if d := whole.Decide(".", true); d.Class != InScope {
		t.Errorf("root unsupported: Decide(.) = %+v, want in scope", d)
	}
}

// T1.2.16: a scan never enters an unsupported subtree. Its files are not
// candidates, and the known paths below it are neither deleted nor
// changed: a mount hides them, they were not deleted (spec 6.3).
func TestScanStopsAtUnsupportedSubtree(t *testing.T) {
	root := t.TempDir()
	put(t, root, "data/a.txt", "a")
	put(t, root, "data/sub/b.txt", "b")
	put(t, root, "src/c.txt", "c")
	known := KnownMap{
		"data/old.txt": {Mode: unix.S_IFREG | 0o600, Size: 1, Inode: 1},
		"data/a.txt":   {Mode: unix.S_IFREG | 0o600, Size: 9, Inode: 2},
	}
	s := fenced(t, root, Mounts{Unsupported: map[string]string{"data": "tmpfs"}})
	for _, dir := range []string{".", "data", "data/sub"} {
		res, err := Scan(root, s, dir, known)
		if err != nil {
			t.Fatalf("Scan(%s): %v", dir, err)
		}
		var want []string
		if dir == "." {
			want = []string{"created src/c.txt"}
		}
		equal(t, "changes of a scan of "+dir, describe(res.Changes), want)
		if len(res.Unreadable) != 0 {
			t.Errorf("Scan(%s) unreadable = %v, want none", dir, res.Unreadable)
		}
	}
	// The root itself unsupported: nothing is a candidate.
	whole := fenced(t, root, Mounts{Unsupported: map[string]string{".": "tmpfs"}})
	res, err := Scan(root, whole, ".", known)
	if err != nil || len(res.Changes) != 0 {
		t.Errorf("Scan with the root unsupported = %v, %v; want no changes", describe(res.Changes), err)
	}
}

// describe lists changes as "kind path".
func describe(cs []Change) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Kind.String()+" "+c.Path)
	}
	return out
}

// T1.2.16: the watcher does not watch an unsupported subtree, and watches
// it once a new scope no longer has it.
func TestWatcherSkipsUnsupportedSubtree(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "data/sub", "src")
	m := Mounts{Unsupported: map[string]string{"data": "tmpfs"}}
	w, err := newWatcher(root, fenced(t, root, m), unix.InotifyAddWatch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	equal(t, "watched", w.watchedDirs(), []string{".", "src"})
	w.SetScope(scopeFor(t, root))
	equal(t, "watched after the mount went away", w.watchedDirs(), []string{".", "data", "data/sub", "src"})
	w.SetScope(fenced(t, root, m))
	equal(t, "watched after the mount came back", w.watchedDirs(), []string{".", "src"})
}

// T1.2.16: a scan does not enter a folder that is the root of a mount the
// scope does not know as supported, made since the mount table was read,
// so the files the mount hides are not reported deleted; once the scope
// knows the mount as supported, the scan enters it. It runs in a user and
// mount namespace (runInMountNS).
func TestScanStopsAtUnknownMount(t *testing.T) {
	if root := os.Getenv("RWS_MOUNTNS_SCAN"); root != "" {
		unknownMountChild(t, root)
		return
	}
	root := t.TempDir()
	put(t, root, "m/old.txt", "old")
	put(t, root, "src/a.txt", "a")
	runInMountNS(t, "TestScanStopsAtUnknownMount", "RWS_MOUNTNS_SCAN", root)
}

func unknownMountChild(t *testing.T, root string) {
	known := KnownMap{}
	for _, rel := range []string{"m/old.txt", "src/a.txt"} {
		known[rel] = diskStat(t, root, rel)
	}
	if err := unix.Mount("none", filepath.Join(root, "m"), "tmpfs", 0, ""); err != nil {
		mountRefused(t, err)
		t.Fatalf("mount a tmpfs: %v", err)
	}
	put(t, root, "m/new.txt", "new")
	res, err := Scan(root, scopeFor(t, root), ".", known)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "changes with the mount unknown", describe(res.Changes), nil)
	equal(t, "mounts not entered", res.Hidden, []string{"m"})
	if _, ok := res.State["m/old.txt"]; !ok {
		t.Error("the hidden m/old.txt left the scan's state")
	}
	res, err = Scan(root, scopeFor(t, root), "m", known)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "changes of a scan of the unknown mount", describe(res.Changes), nil)
	// Known as a supported mount first seen after m/old.txt was captured:
	// the mount hides m/old.txt, which gets no tombstone (spec 6.3).
	res, err = Scan(root, fenced(t, root, Mounts{Supported: map[string]bool{"m": true}, Since: map[string]int64{"m": 0}}), ".", known)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "changes with the mount supported", describe(res.Changes), []string{"created m/new.txt"})
	if _, ok := res.State["m/old.txt"]; !ok {
		t.Error("m/old.txt, hidden by the supported mount, left the scan's state")
	}
}

// T1.2.16 review: a known path below a mount point that a scan does not
// find gets no tombstone when its latest version is not newer than the
// mount (Mounts.Since): the mount hides it. One captured since, from the
// mount itself, is deleted as usual. Without a mount point nothing is
// kept.
func TestScanKeepsPathsHiddenByMount(t *testing.T) {
	root := t.TempDir()
	put(t, root, "m/here.txt", "here")
	put(t, root, "n/x.txt", "x")
	known := NewTable()
	for p, v := range map[string]int64{"m/old.txt": 5, "m/deep/old.txt": 10, "m/gone.txt": 11, "n/old.txt": 3, "top.txt": 2} {
		if err := known.Upsert(p, func(e *Entry) {
			e.Stat, e.Version, e.State = Stat{Mode: unix.S_IFREG | 0o600, Size: 1, Inode: uint64(v)}, v, PathClean
		}); err != nil {
			t.Fatal(err)
		}
	}
	m := Mounts{Supported: map[string]bool{"m": true}, Since: map[string]int64{"m": 10, ".": 0}}
	res, err := Scan(root, fenced(t, root, m), ".", known)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "changes", describe(res.Changes), []string{
		"deleted m/gone.txt", "created m/here.txt", "deleted n/old.txt", "created n/x.txt", "deleted top.txt"})
	for _, p := range []string{"m/old.txt", "m/deep/old.txt"} {
		if _, ok := res.State[p]; !ok {
			t.Errorf("%s, hidden by the mount on m, left the scan's state", p)
		}
	}
	// The root's own mount first seen after every version: all hidden.
	whole := Mounts{Since: map[string]int64{".": 100}}
	res, err = Scan(root, fenced(t, root, whole), ".", known)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "changes under a new root mount", describe(res.Changes), []string{"created m/here.txt", "created n/x.txt"})
}

// runInMountNS runs the test named test again in a child process in a new
// user and mount namespace, where the child is root and may mount a
// tmpfs or bind mount a folder (unshare -rm). The child finds root in the
// environment variable env. Where such namespaces are refused it skips,
// except under CI (CI=true), where it fails, so CI always runs the test.
func runInMountNS(t *testing.T, test, env, root string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+test+"$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), env+"="+root)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	skip := t.Skipf
	if os.Getenv("CI") == "true" {
		skip = t.Fatalf
	}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err != nil && !errors.As(err, &exit):
		skip("cannot start a process in a new user and mount namespace: %v", err)
	case err != nil:
		t.Fatalf("child: %v\n%s", err, out)
	case strings.Contains(string(out), "--- SKIP"):
		skip("child skipped:\n%s", out)
	case !strings.Contains(string(out), "--- PASS: "+test):
		t.Fatalf("child did not run the test:\n%s", out)
	}
}

// mountRefused skips the test, in the child of runInMountNS, when the
// namespace may not mount (EPERM or EACCES), as on Ubuntu 23.10 and later,
// where AppArmor gives an unprivileged user namespace no capabilities.
// Under CI (CI=true) it does not skip: the caller fails.
func mountRefused(t *testing.T, err error) {
	t.Helper()
	if (errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES)) && os.Getenv("CI") != "true" {
		t.Skipf("the user and mount namespace may not mount (AppArmor restricts unprivileged user namespaces?): %v", err)
	}
}

// T1.2.16 review (nit 9): where statx is refused, as by a seccomp filter,
// the scan does not fail: no folder counts as a mount root.
func TestScanWithStatxRefused(t *testing.T) {
	for _, refused := range []error{unix.EPERM, unix.ENOSYS} {
		old := statx
		statx = func(int, string, int, int, *unix.Statx_t) error { return refused }
		root := t.TempDir()
		put(t, root, "sub/a.txt", "a")
		res, err := Scan(root, scopeFor(t, root), ".", KnownMap{})
		statx = old
		if err != nil {
			t.Fatalf("Scan with statx refused by %v: %v", refused, err)
		}
		equal(t, "changes with statx refused", describe(res.Changes), []string{"created sub/a.txt"})
	}
}

// T1.2.16: a scan of a *Table reads the versions of the known paths it
// does not find without taking the table's lock again inside its walk, so
// a writer that waits for the lock cannot deadlock it.
func TestScanHiddenCheckWithWriter(t *testing.T) {
	root := t.TempDir()
	known := NewTable()
	for i := range 2000 {
		if err := known.Upsert(fmt.Sprintf("m/%d.txt", i), func(e *Entry) {
			e.Stat, e.Version, e.State = Stat{Mode: unix.S_IFREG | 0o600, Size: 1, Inode: uint64(i + 1)}, int64(i+1), PathClean
		}); err != nil {
			t.Fatal(err)
		}
	}
	s := fenced(t, root, Mounts{Since: map[string]int64{".": 0}})
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_ = known.Upsert(fmt.Sprintf("w/%d.txt", i%100), func(e *Entry) { e.State = PathClean })
		}
	}()
	done := make(chan error, 1)
	go func() {
		for range 50 {
			if _, err := Scan(root, s, ".", known); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Scan with a writer on the table did not end: deadlock")
	}
}

// T1.2.21: a scan that walks the whole folder of a mount point whose
// Since is above 0 and finds every known path below it that the mount
// could hide (latest version not newer than Since) reports it as
// Unhidden, so the daemon can end its hidden state. A path newer than
// Since that is gone is a real delete and does not count against it. A
// scan below the mount point, a path kept as hidden, an unreadable folder
// or a mount root the scope does not know leaves it out.
func TestScanUnhidden(t *testing.T) {
	root := t.TempDir()
	put(t, root, "m/a.txt", "a")
	put(t, root, "m/deep/b.txt", "b")
	put(t, root, "n/c.txt", "c")
	put(t, root, "p/d.txt", "d")
	put(t, root, "q/e.txt", "e")
	put(t, root, "zero/f.txt", "f")
	known := NewTable()
	for p, v := range map[string]int64{
		"m/a.txt": 5, "m/deep/b.txt": 10, // present, hideable
		"n/c.txt": 3, "n/gone.txt": 4, // gone.txt hidden by n
		"p/d.txt": 2, "p/new.txt": 12, // new.txt captured after the mount and deleted
		"q/e.txt": 1, "q/locked/x.txt": 1, // q/locked cannot be read
		"zero/f.txt": 1,
	} {
		if err := known.Upsert(p, func(e *Entry) {
			e.Stat, e.Version, e.State = Stat{Mode: unix.S_IFREG | 0o600, Size: 1, Inode: uint64(v)}, v, PathClean
		}); err != nil {
			t.Fatal(err)
		}
	}
	locked := os.Geteuid() != 0
	if locked {
		if err := os.MkdirAll(filepath.Join(root, "q/locked"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(root, "q/locked"), 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "q/locked"), 0o700) })
	}
	m := Mounts{
		Supported: map[string]bool{"m": true, "n": true, "p": true, "q": true, "zero": true, "absent": true},
		Since:     map[string]int64{".": 0, "m": 10, "n": 10, "p": 10, "q": 10, "zero": 0, "absent": 10},
	}
	s := fenced(t, root, m)
	scan := func(dir string) []string {
		t.Helper()
		res, err := Scan(root, s, dir, known)
		if err != nil {
			t.Fatal(err)
		}
		return res.Unhidden
	}
	if !locked {
		// q/locked is then missing, so q/locked/x.txt is kept as hidden.
		t.Log("running as root: q/locked is not made unreadable")
	}
	equal(t, "unhidden after a full scan", scan("."), []string{"m", "p"})
	equal(t, "unhidden after a scan of m", scan("m"), []string{"m"})
	equal(t, "unhidden after a scan below m", scan("m/deep"), nil)

	// The root's own mount point, when every known path is found.
	root2 := t.TempDir()
	put(t, root2, "a.txt", "a")
	put(t, root2, "b/c.txt", "c")
	known2 := NewTable()
	for p, v := range map[string]int64{"a.txt": 1, "b/c.txt": 2} {
		if err := known2.Upsert(p, func(e *Entry) {
			e.Stat, e.Version, e.State = Stat{Mode: unix.S_IFREG | 0o600, Size: 1, Inode: uint64(v)}, v, PathClean
		}); err != nil {
			t.Fatal(err)
		}
	}
	res, err := Scan(root2, fenced(t, root2, Mounts{Since: map[string]int64{".": 5}}), ".", known2)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "unhidden root", res.Unhidden, []string{"."})
	// A folder that is the root of a mount the scope does not know is not
	// entered: the root's paths below it cannot be checked.
	old := statx
	statx = func(fd int, p string, flags, mask int, stx *unix.Statx_t) error {
		err := old(fd, p, flags, mask, stx)
		var st unix.Stat_t
		if err == nil && unix.Fstat(fd, &st) == nil {
			if fi, e := os.Stat(filepath.Join(root2, "b")); e == nil && fi.Sys().(*syscall.Stat_t).Ino == st.Ino {
				stx.Attributes_mask |= unix.STATX_ATTR_MOUNT_ROOT
				stx.Attributes |= unix.STATX_ATTR_MOUNT_ROOT
			}
		}
		return err
	}
	t.Cleanup(func() { statx = old })
	res, err = Scan(root2, fenced(t, root2, Mounts{Since: map[string]int64{".": 5}}), ".", known2)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "unhidden root with an unknown mount below it", res.Unhidden, nil)
}

// T1.2.21 review (blocking 1): a mount on a/b that a later mount on a
// covers is still a mount point of Mounts.Since. A known path below both
// is judged by the largest Since among them, so a file of a/b captured
// before the mount on a hides it is kept, and a is not listed in
// Unhidden; a file captured after the mount on a and gone is deleted.
func TestScanCoveredMountHides(t *testing.T) {
	root := t.TempDir()
	put(t, root, "a/b/here.txt", "here")
	known := NewTable()
	for p, v := range map[string]int64{"a/b/here.txt": 3, "a/b/x.txt": 5, "a/b/y.txt": 12} {
		if err := known.Upsert(p, func(e *Entry) {
			e.Stat, e.Version, e.State = Stat{Mode: unix.S_IFREG | 0o600, Size: 1, Inode: uint64(v)}, v, PathClean
		}); err != nil {
			t.Fatal(err)
		}
	}
	m := Mounts{Supported: map[string]bool{"a": true, "a/b": true}, Since: map[string]int64{".": 0, "a": 10, "a/b": 0}}
	res, err := Scan(root, fenced(t, root, m), ".", known)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "changes", describe(res.Changes), []string{"modified a/b/here.txt", "deleted a/b/y.txt"})
	if _, ok := res.State["a/b/x.txt"]; !ok {
		t.Error("a/b/x.txt, hidden by the mount on a, left the scan's state")
	}
	equal(t, "unhidden", res.Unhidden, nil)
}

// TestHidesKnownPlaceholder pins issue #208: the negative placeholder
// version of a rename target still committing is hidden by no mount, as a
// scan and the daemon read's gone() judge it.
func TestHidesKnownPlaceholder(t *testing.T) {
	s := scopeFor(t, t.TempDir()).WithMounts(Mounts{Since: map[string]int64{".": 0, "d": 10}})
	if got := s.hiders("d/c", -1); got != nil {
		t.Errorf("hiders(d/c, -1) = %q, want none", got)
	}
	if s.HidesKnown("d/c", -1) {
		t.Error("HidesKnown(d/c, -1) = true, want false")
	}
	if !s.HidesKnown("d/c", 5) {
		t.Error("HidesKnown(d/c, 5) = false, want true (mount d seen at 10)")
	}
}
