//go:build linux

package capture

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// put writes content to rel under root, creating its parent directories.
func put(t *testing.T, root, rel, content string) {
	t.Helper()
	name := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Fatal(err)
	}
}

// diskStat is the tuple of rel as lstat reports it, computed here on its
// own so the test does not share the scanner's conversion.
func diskStat(t *testing.T, root, rel string) Stat {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(filepath.Join(root, rel), &st); err != nil {
		t.Fatal(err)
	}
	return Stat{
		Mode:    st.Mode,
		Size:    st.Size,
		MtimeNs: st.Mtim.Sec*1e9 + st.Mtim.Nsec,
		CtimeNs: st.Ctim.Sec*1e9 + st.Ctim.Nsec,
		Inode:   st.Ino,
	}
}

func scopeFor(t *testing.T, root string, exclude ...string) *Scope {
	t.Helper()
	s, err := NewScope(os.DirFS(root), exclude, false, true)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// scanOK runs Scan, fails the test on an error and checks that the result
// is consistent with known.
func scanOK(t *testing.T, root string, scope *Scope, dir string, known map[string]Stat) ScanResult {
	t.Helper()
	res, err := Scan(root, scope, dir, KnownMap(known))
	if err != nil {
		t.Fatalf("Scan(%q): %v", dir, err)
	}
	checkConsistent(t, scope, dir, known, res)
	return res
}

// under reports whether rel is dir or below it.
func under(rel, dir string) bool {
	return dir == "." || rel == dir || strings.HasPrefix(rel, dir+"/")
}

// checkConsistent checks the invariants of every result: changes sorted
// by path and unique; a created path is new, a modified path differs and
// a deleted path was known and is gone from State; State holds only paths
// at or below dir, with the stat of their change.
func checkConsistent(t *testing.T, scope *Scope, dir string, known map[string]Stat, res ScanResult) {
	t.Helper()
	if !slices.IsSortedFunc(res.Changes, func(a, b Change) int { return strings.Compare(a.Path, b.Path) }) {
		t.Errorf("changes not sorted by path: %v", changeList(res))
	}
	seen := map[string]bool{}
	for _, c := range res.Changes {
		if seen[c.Path] {
			t.Errorf("path %s changed twice", c.Path)
		}
		seen[c.Path] = true
		if !under(c.Path, dir) {
			t.Errorf("change %s %s outside %s", c.Kind, c.Path, dir)
		}
		old, wasKnown := known[c.Path]
		now, inState := res.State[c.Path]
		switch c.Kind {
		case ChangeCreated:
			if wasKnown || !inState || now != c.Stat {
				t.Errorf("created %s: known %v, in state %v (%v vs %v)", c.Path, wasKnown, inState, now, c.Stat)
			}
		case ChangeModified:
			if !wasKnown || !inState || now != c.Stat || old == c.Stat {
				t.Errorf("modified %s: known %v, in state %v, old %v, new %v", c.Path, wasKnown, inState, old, c.Stat)
			}
		case ChangeDeleted:
			if !wasKnown || inState || c.Stat != (Stat{}) {
				t.Errorf("deleted %s: known %v, in state %v, stat %v", c.Path, wasKnown, inState, c.Stat)
			}
		default:
			t.Errorf("change %s has kind %v", c.Path, c.Kind)
		}
	}
	for p, st := range res.State {
		if !under(p, dir) {
			t.Errorf("state has %s outside %s", p, dir)
		}
		if old, ok := known[p]; ok && !seen[p] && old != st {
			t.Errorf("state of unchanged %s is %v, known %v", p, st, old)
		}
		if scope.Decide(p, false).Class != InScope {
			t.Errorf("state has out-of-scope %s", p)
		}
	}
}

// changeList renders the changes as "kind path" lines.
func changeList(res ScanResult) []string {
	var out []string
	for _, c := range res.Changes {
		out = append(out, c.Kind.String()+" "+c.Path)
	}
	return out
}

func wantChanges(t *testing.T, res ScanResult, want ...string) {
	t.Helper()
	got := changeList(res)
	if !slices.Equal(got, want) {
		t.Errorf("changes:\n got %q\nwant %q", got, want)
	}
}

func wantState(t *testing.T, res ScanResult, want ...string) {
	t.Helper()
	got := slices.Sorted(maps.Keys(res.State))
	if !slices.Equal(got, want) {
		t.Errorf("state paths:\n got %q\nwant %q", got, want)
	}
}

// waitCtimeTick waits until a file written now gets a ctime above every
// ctime of state, so a change made after it cannot keep its old ctime on
// a filesystem with coarse timestamps.
func waitCtimeTick(t *testing.T, root string, state map[string]Stat) {
	t.Helper()
	var maxC int64
	for _, st := range state {
		maxC = max(maxC, st.CtimeNs)
	}
	probe := filepath.Join(filepath.Dir(root), "ctime-probe")
	deadline := time.Now().Add(5 * time.Second)
	for {
		writeFile(t, probe)
		var st unix.Stat_t
		if err := unix.Lstat(probe, &st); err != nil {
			t.Fatal(err)
		}
		if st.Ctim.Sec*1e9+st.Ctim.Nsec > maxC {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("ctime did not advance")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestScanChangesWhileDown is the Done-when test of T1.2.4: record the
// state of a workspace, change it while nothing watches it, then scan
// with the recorded state and get exactly the changes.
func TestScanChangesWhileDown(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ws")
	put(t, root, "a.txt", "one")
	put(t, root, "keep.txt", "keep")
	put(t, root, "dir/b.txt", "b")
	put(t, root, "dir/sub/c.txt", "c")
	put(t, root, "gone/d.txt", "d")
	put(t, root, "gone/sub/e.txt", "e")
	put(t, root, "mv.txt", "mv")
	put(t, root, "mvdir/f.txt", "f")
	put(t, root, "touched.txt", "aaaa")
	put(t, root, "atomic.txt", "bbbb")
	put(t, root, "chmod.txt", "x")
	symlink(t, "a.txt", filepath.Join(root, "link"))
	symlink(t, "nowhere", filepath.Join(root, "tofile"))
	mkdirs(t, root, "emptydir")
	scope := scopeFor(t, root)

	// Record the state, as the daemon has it when it stops.
	before := scanOK(t, root, scope, ".", nil)
	wantChanges(t, before,
		"created a.txt", "created atomic.txt", "created chmod.txt",
		"created dir/b.txt", "created dir/sub/c.txt",
		"created gone/d.txt", "created gone/sub/e.txt",
		"created keep.txt", "created link", "created mv.txt", "created mvdir/f.txt",
		"created tofile", "created touched.txt")
	if len(before.Unreadable) != 0 {
		t.Errorf("unreadable %q", before.Unreadable)
	}
	for p, st := range before.State {
		if want := diskStat(t, root, p); st != want {
			t.Errorf("state of %s is %v, lstat %v", p, st, want)
		}
	}
	if m := before.State["link"].Mode & unix.S_IFMT; m != unix.S_IFLNK {
		t.Errorf("link has type %o, want symlink", m)
	}
	waitCtimeTick(t, root, before.State)

	// Change files and directories while the daemon is down.
	put(t, root, "a.txt", "one more")
	put(t, root, "new.txt", "new")
	put(t, root, "newdir/g.txt", "g")
	put(t, root, "newdir/deep/h.txt", "h")
	mkdirs(t, root, "newempty")
	if err := os.Remove(filepath.Join(root, "dir/b.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "gone")); err != nil {
		t.Fatal(err)
	}
	rename(t, filepath.Join(root, "mv.txt"), filepath.Join(root, "moved.txt"))
	rename(t, filepath.Join(root, "mvdir"), filepath.Join(root, "mvdir2"))
	if err := os.Chmod(filepath.Join(root, "chmod.txt"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	symlink(t, "keep.txt", filepath.Join(root, "link"))
	if err := os.Remove(filepath.Join(root, "tofile")); err != nil {
		t.Fatal(err)
	}
	put(t, root, "tofile", "now a file")
	if err := unix.Mkfifo(filepath.Join(root, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Same size, same inode, mtime set back: only ctime tells.
	old := before.State["touched.txt"]
	put(t, root, "touched.txt", "cccc")
	mtime := time.Unix(0, old.MtimeNs)
	if err := os.Chtimes(filepath.Join(root, "touched.txt"), mtime, mtime); err != nil {
		t.Fatal(err)
	}
	now := diskStat(t, root, "touched.txt")
	if now.Size != old.Size || now.MtimeNs != old.MtimeNs || now.Inode != old.Inode || now.Mode != old.Mode {
		t.Fatalf("touched.txt: want only ctime changed, old %v now %v", old, now)
	}
	if now.CtimeNs == old.CtimeNs {
		t.Fatalf("touched.txt: ctime did not change: %v", now)
	}

	// Atomic save with the old size and mtime: the inode tells.
	oldAtomic := before.State["atomic.txt"]
	put(t, root, "atomic.tmp", "dddd")
	mtime = time.Unix(0, oldAtomic.MtimeNs)
	if err := os.Chtimes(filepath.Join(root, "atomic.tmp"), mtime, mtime); err != nil {
		t.Fatal(err)
	}
	rename(t, filepath.Join(root, "atomic.tmp"), filepath.Join(root, "atomic.txt"))
	if st := diskStat(t, root, "atomic.txt"); st.Inode == oldAtomic.Inode || st.Size != oldAtomic.Size || st.MtimeNs != oldAtomic.MtimeNs {
		t.Fatalf("atomic.txt: want a new inode with the old size and mtime, old %v now %v", oldAtomic, st)
	}

	// The daemon starts again and reconciles.
	after := scanOK(t, root, scope, ".", before.State)
	wantChanges(t, after,
		"modified a.txt",
		"modified atomic.txt",
		"modified chmod.txt",
		"deleted dir/b.txt",
		"deleted gone/d.txt",
		"deleted gone/sub/e.txt",
		"modified link",
		"created moved.txt",
		"deleted mv.txt",
		"deleted mvdir/f.txt",
		"created mvdir2/f.txt",
		"created new.txt",
		"created newdir/deep/h.txt",
		"created newdir/g.txt",
		"modified tofile",
		"modified touched.txt",
	)
	for _, c := range after.Changes {
		if c.Kind != ChangeDeleted {
			if want := diskStat(t, root, c.Path); c.Stat != want {
				t.Errorf("%s %s has stat %v, lstat %v", c.Kind, c.Path, c.Stat, want)
			}
		}
	}

	// The new state is the disk: a scan from nothing finds the same, and
	// a scan against it finds no change.
	fresh := scanOK(t, root, scope, ".", nil)
	if !maps.Equal(after.State, fresh.State) {
		t.Errorf("state after reconcile differs from a fresh scan:\n got %v\nwant %v", after.State, fresh.State)
	}
	wantChanges(t, scanOK(t, root, scope, ".", after.State))
}

// TestScanSubtree checks that a subtree scan looks only at its subtree,
// also when the subtree or one of its ancestors is gone or replaced.
func TestScanSubtree(t *testing.T) {
	setup := func(t *testing.T) (string, *Scope, map[string]Stat) {
		root := filepath.Join(t.TempDir(), "ws")
		put(t, root, "dir/a.txt", "a")
		put(t, root, "dir/sub/b.txt", "b")
		put(t, root, "other/c.txt", "c")
		scope := scopeFor(t, root)
		known := scanOK(t, root, scope, ".", nil).State
		waitCtimeTick(t, root, known)
		return root, scope, known
	}

	t.Run("changes", func(t *testing.T) {
		root, scope, known := setup(t)
		put(t, root, "dir/a.txt", "a changed")
		put(t, root, "dir/new.txt", "n")
		put(t, root, "other/c.txt", "c changed")
		put(t, root, "other/new.txt", "n")
		res := scanOK(t, root, scope, "dir", known)
		wantChanges(t, res, "modified dir/a.txt", "created dir/new.txt")
		wantState(t, res, "dir/a.txt", "dir/new.txt", "dir/sub/b.txt")
		wantChanges(t, scanOK(t, root, scope, "dir/sub", known))
		wantChanges(t, scanOK(t, root, scope, "other/c.txt", known), "modified other/c.txt")
	})

	t.Run("removed", func(t *testing.T) {
		root, scope, known := setup(t)
		if err := os.RemoveAll(filepath.Join(root, "dir")); err != nil {
			t.Fatal(err)
		}
		res := scanOK(t, root, scope, "dir", known)
		wantChanges(t, res, "deleted dir/a.txt", "deleted dir/sub/b.txt")
		wantState(t, res)
	})

	t.Run("replaced by file", func(t *testing.T) {
		root, scope, known := setup(t)
		if err := os.RemoveAll(filepath.Join(root, "dir")); err != nil {
			t.Fatal(err)
		}
		put(t, root, "dir", "file")
		res := scanOK(t, root, scope, "dir", known)
		wantChanges(t, res, "created dir", "deleted dir/a.txt", "deleted dir/sub/b.txt")
	})

	t.Run("replaced by symlink", func(t *testing.T) {
		root, scope, known := setup(t)
		if err := os.RemoveAll(filepath.Join(root, "dir")); err != nil {
			t.Fatal(err)
		}
		outside := t.TempDir()
		put(t, outside, "a.txt", "outside")
		symlink(t, outside, filepath.Join(root, "dir"))
		res := scanOK(t, root, scope, "dir", known)
		wantChanges(t, res, "created dir", "deleted dir/a.txt", "deleted dir/sub/b.txt")
	})

	t.Run("ancestor replaced by symlink", func(t *testing.T) {
		root, scope, known := setup(t)
		if err := os.RemoveAll(filepath.Join(root, "dir")); err != nil {
			t.Fatal(err)
		}
		outside := t.TempDir()
		put(t, outside, "sub/b.txt", "outside")
		symlink(t, outside, filepath.Join(root, "dir"))
		res := scanOK(t, root, scope, "dir/sub", known)
		wantChanges(t, res, "deleted dir/sub/b.txt")
		wantState(t, res)
	})
}

// TestScanExcluded checks that excluded paths never become candidates:
// not when they change, and not when a known path is now excluded.
func TestScanExcluded(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ws")
	put(t, root, "src/main.go", "package main")
	put(t, root, "node_modules/pkg/i.js", "i")
	put(t, root, ".env", "SECRET=1")
	put(t, root, "app.log", "log")
	put(t, root, ".git/HEAD", "ref: refs/heads/main")
	put(t, root, ".git/objects/pack/p.pack", "pack")
	put(t, root, "venv/pyvenv.cfg", "home = /usr")
	put(t, root, "venv/lib/x.py", "x")
	put(t, root, "build/out.bin", "bin")
	scope := scopeFor(t, root, "*.log")

	before := scanOK(t, root, scope, ".", nil)
	wantChanges(t, before, "created .git/HEAD", "created build/out.bin", "created src/main.go")
	known := map[string]Stat{}
	maps.Copy(known, before.State)
	// Paths the daemon knew before they were excluded, now gone.
	known["node_modules/pkg/gone.js"] = Stat{Mode: unix.S_IFREG | 0o600, Size: 1}
	known[".env.old"] = Stat{Mode: unix.S_IFREG | 0o600, Size: 1}
	waitCtimeTick(t, root, before.State)

	put(t, root, ".env", "SECRET=2")
	put(t, root, "app.log", "more log")
	put(t, root, "node_modules/new.js", "n")
	put(t, root, ".git/objects/pack/q.pack", "pack")
	if err := os.Remove(filepath.Join(root, "venv/lib/x.py")); err != nil {
		t.Fatal(err)
	}
	// build/ is excluded from now on: it is still on disk but is no
	// longer a candidate, neither changed nor deleted.
	put(t, root, "build/out.bin", "changed bin")
	scope = scopeFor(t, root, "*.log", "build/")

	res := scanOK(t, root, scope, ".", known)
	wantChanges(t, res)
	wantState(t, res, ".git/HEAD", "src/main.go")
	wantChanges(t, scanOK(t, root, scope, "node_modules", known))
	wantState(t, scanOK(t, root, scope, "node_modules", known))
}

// TestScanSymlinks checks that links are entries of their own and are
// never followed, loops and dangling links included.
func TestScanSymlinks(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ws")
	outside := t.TempDir()
	put(t, outside, "secret.txt", "outside")
	put(t, root, "real/x.txt", "x")
	symlink(t, outside, filepath.Join(root, "linkdir"))
	symlink(t, "real", filepath.Join(root, "d"))
	symlink(t, "loop2", filepath.Join(root, "loop1"))
	symlink(t, "loop1", filepath.Join(root, "loop2"))
	symlink(t, "self", filepath.Join(root, "self"))
	symlink(t, "nowhere", filepath.Join(root, "dangling"))
	scope := scopeFor(t, root)

	res := scanOK(t, root, scope, ".", nil)
	wantChanges(t, res,
		"created d", "created dangling", "created linkdir", "created loop1",
		"created loop2", "created real/x.txt", "created self")
	for _, p := range []string{"d", "dangling", "linkdir", "loop1", "loop2", "self"} {
		st := res.State[p]
		if st.Mode&unix.S_IFMT != unix.S_IFLNK {
			t.Errorf("%s has type %o, want symlink", p, st.Mode&unix.S_IFMT)
		}
		if want := diskStat(t, root, p); st != want {
			t.Errorf("%s has stat %v, lstat %v", p, st, want)
		}
	}
	// A scan that starts at a link does not follow it either.
	wantChanges(t, scanOK(t, root, scope, "linkdir", nil), "created linkdir")
}

// TestScanPermissionDenied checks that a directory the daemon cannot read
// is reported and its known files are kept, never reported deleted.
func TestScanPermissionDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	root := filepath.Join(t.TempDir(), "ws")
	put(t, root, "locked/a.txt", "a")
	put(t, root, "locked/sub/b.txt", "b")
	put(t, root, "noexec/c.txt", "c")
	put(t, root, "open/d.txt", "d")
	put(t, root, "open/e.txt", "e")
	scope := scopeFor(t, root)
	known := scanOK(t, root, scope, ".", nil).State

	if err := os.Remove(filepath.Join(root, "open/d.txt")); err != nil {
		t.Fatal(err)
	}
	for dir, mode := range map[string]os.FileMode{"locked": 0, "noexec": 0o600} {
		name := filepath.Join(root, dir)
		if err := os.Chmod(name, mode); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(name, 0o700) })
	}

	res := scanOK(t, root, scope, ".", known)
	wantChanges(t, res, "deleted open/d.txt")
	if want := []string{"locked", "noexec"}; !slices.Equal(res.Unreadable, want) {
		t.Errorf("unreadable %q, want %q", res.Unreadable, want)
	}
	wantState(t, res, "locked/a.txt", "locked/sub/b.txt", "noexec/c.txt", "open/e.txt")

	sub := scanOK(t, root, scope, "locked/sub", known)
	wantChanges(t, sub)
	if want := []string{"locked"}; !slices.Equal(sub.Unreadable, want) {
		t.Errorf("subtree unreadable %q, want %q", sub.Unreadable, want)
	}
	wantState(t, sub, "locked/sub/b.txt")

	file := scanOK(t, root, scope, "noexec/c.txt", known)
	wantChanges(t, file)
	if want := []string{"noexec"}; !slices.Equal(file.Unreadable, want) {
		t.Errorf("file unreadable %q, want %q", file.Unreadable, want)
	}
	wantState(t, file, "noexec/c.txt")
}

// TestScanRootMissing checks that a missing root is an error, not the
// deletion of every known file.
func TestScanRootMissing(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ws")
	put(t, root, "a.txt", "a")
	scope := scopeFor(t, root)
	known := scanOK(t, root, scope, ".", nil).State
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if res, err := Scan(root, scope, ".", KnownMap(known)); err == nil {
		t.Errorf("Scan of a missing root: no error, changes %q", changeList(res))
	}
	put(t, filepath.Dir(root), "ws", "a file")
	if res, err := Scan(root, scope, "a.txt", KnownMap(known)); err == nil {
		t.Errorf("Scan of a root that is a file: no error, changes %q", changeList(res))
	}
}

// TestScanConcurrentWrites scans while another goroutine creates,
// rewrites, renames and deletes files and directories. Each scan must
// succeed with a consistent result; once the writes stop, one more scan
// against the last state reaches the disk state.
func TestScanConcurrentWrites(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ws")
	for i := range 4 {
		put(t, root, fmt.Sprintf("w%d/seed.txt", i), "seed")
	}
	scope := scopeFor(t, root)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			dir := filepath.Join(root, fmt.Sprintf("w%d", i%4))
			f := filepath.Join(dir, fmt.Sprintf("f%d", i%50))
			_ = os.WriteFile(f, []byte(strings.Repeat("x", i%7)), 0o600)
			_ = os.Rename(f, f+".moved")
			if i%3 == 0 {
				_ = os.Remove(f + ".moved")
			}
			sub := filepath.Join(dir, fmt.Sprintf("d%d", i%10))
			switch i % 4 {
			case 0:
				_ = os.MkdirAll(filepath.Join(sub, "deep"), 0o700)
				_ = os.WriteFile(filepath.Join(sub, "deep", "g"), []byte("g"), 0o600)
			case 1:
				_ = os.RemoveAll(sub)
				_ = os.Symlink("..", sub)
			case 2:
				_ = os.Remove(sub)
				_ = os.RemoveAll(sub)
			}
		}
	}()

	var state map[string]Stat
	changes := 0
	for start := time.Now(); time.Since(start) < 300*time.Millisecond; {
		res := scanOK(t, root, scope, ".", state)
		changes += len(res.Changes)
		state = res.State
	}
	close(stop)
	wg.Wait()
	t.Logf("%d candidates while the writer ran", changes)

	final := scanOK(t, root, scope, ".", state)
	fresh := scanOK(t, root, scope, ".", nil)
	if !maps.Equal(final.State, fresh.State) {
		t.Errorf("state after the writes stopped differs from a fresh scan")
	}
	wantChanges(t, scanOK(t, root, scope, ".", final.State))
}

// TestEventScanDir checks which watcher events call for a reconcile scan
// (section 5.4): an overflow scans the workspace, a new or moved-in
// directory scans itself.
func TestEventScanDir(t *testing.T) {
	cases := []struct {
		ev   Event
		dir  string
		scan bool
	}{
		{Event{Op: OpOverflow}, ".", true},
		{Event{Op: OpCreate, Path: "a/b", Dir: true}, "a/b", true},
		{Event{Op: OpMovedTo, Path: "c", Dir: true, Cookie: 7}, "c", true},
		{Event{Op: OpCreate, Path: "a/f.txt"}, "", false},
		{Event{Op: OpMovedTo, Path: "a/f.txt", Cookie: 7}, "", false},
		{Event{Op: OpMovedFrom, Path: "d", Dir: true, Cookie: 7}, "", false},
		{Event{Op: OpDelete, Path: "d", Dir: true}, "", false},
		{Event{Op: OpModify, Path: "a/f.txt"}, "", false},
		{Event{Op: OpRootGone}, "", false},
	}
	for _, c := range cases {
		dir, scan := c.ev.ScanDir()
		if dir != c.dir || scan != c.scan {
			t.Errorf("%v %q dir=%v: ScanDir() = %q, %v; want %q, %v", c.ev.Op, c.ev.Path, c.ev.Dir, dir, scan, c.dir, c.scan)
		}
	}
}

// TestScanRaces changes the tree between two system calls of the walk,
// through scanHook, so each race happens at its exact point. A directory
// or entry that goes away there counts as absent; the scan never fails.
func TestScanRaces(t *testing.T) {
	cases := []struct {
		name, step, target string
		remove             func(t *testing.T, name string)
		want               []string
	}{
		// Removed after openat and before getdents: Linux returns ENOENT
		// from getdents on a removed directory (PR 53 review).
		{"dir removed before list", "list", "d", func(t *testing.T, name string) {
			if err := os.Remove(name); err != nil {
				t.Fatal(err)
			}
		}, []string{"deleted d/x.txt"}},
		{"dir removed before open", "open", "e", func(t *testing.T, name string) {
			if err := os.RemoveAll(name); err != nil {
				t.Fatal(err)
			}
		}, []string{"deleted d/x.txt", "deleted e/y.txt"}},
		{"dir replaced by link before open", "open", "e", func(t *testing.T, name string) {
			if err := os.RemoveAll(name); err != nil {
				t.Fatal(err)
			}
			symlink(t, t.TempDir(), name)
		}, []string{"deleted d/x.txt", "deleted e/y.txt"}},
		{"file removed before stat", "stat", "f.txt", func(t *testing.T, name string) {
			if err := os.Remove(name); err != nil {
				t.Fatal(err)
			}
		}, []string{"deleted d/x.txt", "deleted f.txt"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "ws")
			put(t, root, "d/x.txt", "x")
			put(t, root, "e/y.txt", "y")
			put(t, root, "f.txt", "f")
			scope := scopeFor(t, root)
			known := scanOK(t, root, scope, ".", nil).State
			// d is empty when the race comes, so rmdir can remove it.
			if err := os.Remove(filepath.Join(root, "d/x.txt")); err != nil {
				t.Fatal(err)
			}

			hit := false
			scanHook = func(step, rel string) {
				if step == c.step && rel == c.target && !hit {
					hit = true
					c.remove(t, filepath.Join(root, rel))
				}
			}
			t.Cleanup(func() { scanHook = func(string, string) {} })

			res, err := Scan(root, scope, ".", KnownMap(known))
			if !hit {
				t.Fatalf("hook for %s %s never ran", c.step, c.target)
			}
			if err != nil {
				t.Fatalf("Scan: %v", err)
			}
			checkConsistent(t, scope, ".", known, res)
			wantChanges(t, res, c.want...)
		})
	}
}

// TestScanMkdirRmdirStress scans while empty directories are made and
// removed in a tight loop; no scan may fail.
func TestScanMkdirRmdirStress(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ws")
	mkdirs(t, root, ".")
	scope := scopeFor(t, root)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			d := filepath.Join(root, fmt.Sprintf("d%d", i%4))
			_ = os.Mkdir(d, 0o700)
			_ = os.Remove(d)
		}
	}()
	defer func() { close(stop); wg.Wait() }()
	for start := time.Now(); time.Since(start) < 300*time.Millisecond; {
		if _, err := Scan(root, scope, ".", nil); err != nil {
			t.Fatalf("Scan: %v", err)
		}
	}
}

// TestScanUnreadableExcluded checks that a known path the scope excludes
// stays out of State also when its directory cannot be read (PR 53
// review).
func TestScanUnreadableExcluded(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	root := filepath.Join(t.TempDir(), "ws")
	put(t, root, "locked/app.log", "log")
	put(t, root, "locked/a.txt", "a")
	known := scanOK(t, root, scopeFor(t, root), ".", nil).State
	scope := scopeFor(t, root, "*.log")
	name := filepath.Join(root, "locked")
	if err := os.Chmod(name, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(name, 0o700) })

	res := scanOK(t, root, scope, ".", known)
	wantChanges(t, res)
	wantState(t, res, "locked/a.txt")
	if want := []string{"locked"}; !slices.Equal(res.Unreadable, want) {
		t.Errorf("unreadable %q, want %q", res.Unreadable, want)
	}
}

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

// Review of PR #96, finding 1 (spec 1.5 and 2.2): with protectGitDir
// false the root .git/ is out of scope, so a scan does not enter it and
// an unreadable folder in it is not reported as unreadable.
func TestScanSkipsGitDirWithoutProtectGitDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode 000 directory")
	}
	root := t.TempDir()
	put(t, root, ".git/HEAD", "ref: refs/heads/main")
	put(t, root, ".git/objects/ab/cdef", "x")
	put(t, root, "src/main.go", "package main")
	locked := filepath.Join(root, ".git/objects/ab")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })

	on := scanOK(t, root, scopeFor(t, root), ".", nil)
	if !slices.Equal(on.Unreadable, []string{".git/objects/ab"}) {
		t.Fatalf("protectGitDir true: unreadable = %q, want [.git/objects/ab]", on.Unreadable)
	}
	off, err := NewScope(os.DirFS(root), nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{".", ".git", ".git/objects", ".git/objects/ab"} {
		res := scanOK(t, root, off, dir, nil)
		if len(res.Unreadable) != 0 {
			t.Errorf("Scan(%q) with protectGitDir false: unreadable = %q, want none", dir, res.Unreadable)
		}
	}
	wantState(t, scanOK(t, root, off, ".", nil), "src/main.go")
}

// Review 2 of PR #96, finding 2: a .git that is a file (a gitfile pointer
// of a linked worktree or an absorbed submodule) stays in scope with
// protectGitDir false, so a subtree scan of .git must not report it as
// deleted.
func TestScanGitFileWithoutProtectGitDir(t *testing.T) {
	root := t.TempDir()
	put(t, root, ".git", "gitdir: ../main/.git/worktrees/ws")
	put(t, root, "src/main.go", "package main")
	off, err := NewScope(os.DirFS(root), nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	full := scanOK(t, root, off, ".", nil)
	wantState(t, full, ".git", "src/main.go")
	res := scanOK(t, root, off, ".git", full.State)
	if len(res.Changes) != 0 {
		t.Errorf("Scan(.git) of a gitfile with protectGitDir false: changes %+v, want none", res.Changes)
	}
	wantState(t, res, ".git")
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

// Review of T1.5.3 round 2, nit 4: a scan stops at the next directory once
// its context is canceled.
func TestScanContextCanceled(t *testing.T) {
	root := t.TempDir()
	put(t, root, "d/e/f", "f")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := scanHook
	scanHook = func(step, rel string) {
		if step == "list" && rel == "d" {
			cancel()
		}
		if step == "list" && rel == "d/e" {
			t.Error("the scan listed d/e after its context was canceled")
		}
	}
	t.Cleanup(func() { scanHook = old })
	if _, err := ScanContext(ctx, root, scopeFor(t, root), ".", nil); !errors.Is(err, context.Canceled) {
		t.Errorf("ScanContext = %v, want context.Canceled", err)
	}
}
