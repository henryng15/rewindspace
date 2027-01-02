//go:build linux

package capture

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// gitObject writes the Git object rel under root, read-only as Git
// writes it, and returns its path.
func gitObject(t *testing.T, root, rel string, data []byte) string {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o444); err != nil {
		t.Fatal(err)
	}
	return p
}

func link(t *testing.T, root, rel, gitlinks string) LinkStatus {
	t.Helper()
	st, err := LinkGitObject(root, rel, gitlinks)
	if err != nil {
		t.Fatalf("LinkGitObject(%s): %v", rel, err)
	}
	return st
}

func sameFile(t *testing.T, a, b string) bool {
	t.Helper()
	fa, err := os.Lstat(a)
	if err != nil {
		t.Fatal(err)
	}
	fb, err := os.Lstat(b)
	if err != nil {
		t.Fatal(err)
	}
	return os.SameFile(fa, fb)
}

// T1.2.14 Done when: a hard-linked object survives deletion of the
// original and its bytes equal the original's. Restoring it into .git/
// is M1.4.
func TestLinkGitObjectSurvivesDeletion(t *testing.T) {
	root, gitlinks := t.TempDir(), filepath.Join(t.TempDir(), "gitlinks")
	data := bytes.Repeat([]byte("PACK\x00\x00\x00\x02"), 4096)
	for _, rel := range []string{
		".git/objects/pack/pack-1a2b.pack", ".git/objects/ab/cdef0123",
		".git/objects/info/commit-graph", ".git/modules/libs/foo/objects/pack/pack-9.idx",
	} {
		orig := gitObject(t, root, rel, data)
		if st := link(t, root, rel, gitlinks); st != LinkDone {
			t.Fatalf("LinkGitObject(%s) = %v, want LinkDone", rel, st)
		}
		dst := filepath.Join(gitlinks, filepath.FromSlash(rel))
		if !sameFile(t, orig, dst) {
			t.Fatalf("%s is not a hard link to %s", dst, orig)
		}
		if st := link(t, root, rel, gitlinks); st != LinkDone {
			t.Errorf("second LinkGitObject(%s) = %v, want LinkDone", rel, st)
		}
		// git gc or git prune deletes the original.
		if err := os.Remove(orig); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatalf("link after the original was deleted: %v", err)
		}
		if !bytes.Equal(got, data) {
			t.Errorf("%s: %d bytes differ from the original's %d", dst, len(got), len(data))
		}
	}
	for _, d := range []string{gitlinks, filepath.Join(gitlinks, ".git/objects/pack")} {
		fi, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o700 {
			t.Errorf("%s has mode %v, want 0700", d, fi.Mode().Perm())
		}
	}
}

// Git rewrites the commit-graph through a new file and a rename: the link
// then follows the new file, and no temporary name is left behind.
func TestLinkGitObjectReplacedFile(t *testing.T) {
	root, gitlinks := t.TempDir(), filepath.Join(t.TempDir(), "gitlinks")
	const rel = ".git/objects/info/commit-graph"
	orig := gitObject(t, root, rel, []byte("old graph"))
	link(t, root, rel, gitlinks)
	tmp := gitObject(t, root, ".git/objects/info/tmp_graph", []byte("new graph"))
	if err := os.Rename(tmp, orig); err != nil {
		t.Fatal(err)
	}
	if st := link(t, root, rel, gitlinks); st != LinkDone {
		t.Fatalf("LinkGitObject after the rewrite = %v, want LinkDone", st)
	}
	dst := filepath.Join(gitlinks, filepath.FromSlash(rel))
	if !sameFile(t, orig, dst) {
		t.Errorf("%s does not link the new commit-graph", dst)
	}
	entries, err := os.ReadDir(filepath.Dir(dst))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "commit-graph" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("gitlinks holds %q, want only commit-graph", names)
	}
}

// A path that is gone or not a regular file, or that has a link on it, is
// never linked, and nothing outside the workspace is linked through a
// link.
func TestLinkGitObjectVanished(t *testing.T) {
	root, gitlinks := t.TempDir(), filepath.Join(t.TempDir(), "gitlinks")
	outside := t.TempDir()
	gitObject(t, outside, "objects/ab/cdef", []byte("outside"))
	gitObject(t, root, ".git/HEAD", []byte("ref: refs/heads/main\n"))
	if err := os.Symlink(filepath.Join(outside, "objects/ab/cdef"), filepath.Join(root, ".git/linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".git/modules/m"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "objects"), filepath.Join(root, ".git/modules/m/objects")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(root, ".git/fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".git/objects/pack"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{
		".git/objects/ab/missing", ".git/linked", ".git/modules/m/objects/ab/cdef",
		".git/fifo", ".git/objects/pack",
	} {
		if st := link(t, root, rel, gitlinks); st != LinkVanished {
			t.Errorf("LinkGitObject(%s) = %v, want LinkVanished", rel, st)
		}
		if _, err := os.Lstat(filepath.Join(gitlinks, filepath.FromSlash(rel))); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("LinkGitObject(%s) left %v in gitlinks, want nothing", rel, err)
		}
	}
}

// otherFilesystem returns a directory on another filesystem than dir, or
// "" when there is none that this user can write to without root.
func otherFilesystem(t *testing.T, dir string) string {
	t.Helper()
	var a unix.Stat_t
	if err := unix.Stat(dir, &a); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{os.Getenv("REWINDSPACE_TEST_OTHER_FS"), "/dev/shm"} {
		var b unix.Stat_t
		if c == "" || unix.Stat(c, &b) != nil || b.Dev == a.Dev {
			continue
		}
		d, err := os.MkdirTemp(c, "rws-gitlinks-")
		if err != nil {
			continue
		}
		t.Cleanup(func() { os.RemoveAll(d) })
		return d
	}
	return ""
}

// T1.2.14 Done when: a store on another filesystem reports
// git_objects_unprotected, and nothing is linked or copied.
func TestLinkGitObjectOtherFilesystem(t *testing.T) {
	const rel = ".git/objects/pack/pack-1.pack"
	check := func(t *testing.T, root, gitlinks string) {
		t.Helper()
		gitObject(t, root, rel, []byte("PACK"))
		st := link(t, root, rel, gitlinks)
		if st != LinkUnprotected || st.Cause() != GitObjectsUnprotected || GitObjectsUnprotected != "git_objects_unprotected" {
			t.Errorf("LinkGitObject = %v cause %q, want LinkUnprotected cause git_objects_unprotected", st, st.Cause())
		}
		if _, err := os.Lstat(filepath.Join(gitlinks, filepath.FromSlash(rel))); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a store on another filesystem holds %s: %v, want nothing", rel, err)
		}
	}
	t.Run("real", func(t *testing.T) {
		root := t.TempDir()
		other := otherFilesystem(t, root)
		if other == "" {
			t.Skip("no second filesystem writable without root; the injected EXDEV case covers it")
		}
		check(t, root, filepath.Join(other, "gitlinks"))
		// The device check comes before any directory is made.
		if _, err := os.Lstat(filepath.Join(other, "gitlinks")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a store on another filesystem got a gitlinks directory: %v", err)
		}
	})
	t.Run("injected EXDEV", func(t *testing.T) {
		old := linkat
		linkat = func(int, string, int, string, int) error { return syscall.EXDEV }
		t.Cleanup(func() { linkat = old })
		check(t, t.TempDir(), filepath.Join(t.TempDir(), "gitlinks"))
	})
	if st := LinkDone.Cause(); st != "" {
		t.Errorf("LinkDone.Cause() = %q, want empty", st)
	}
}

// A real repository with a submodule, also checked out in a linked
// worktree: every file under an objects/ of the root .git/ or of a
// submodule Git directory goes to Git protection,
// except objects/info/alternates and objects/info/packs, and every other
// file of .git/ is versioned. The linked objects keep their bytes after
// git gc --prune=now deletes or repacks the originals.
func TestLinkGitObjectRealRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	base := t.TempDir()
	gitCmd := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "protocol.file.allow=always",
			"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	sub, root := filepath.Join(base, "sub"), filepath.Join(base, "ws")
	for _, d := range []string{sub, root} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		gitCmd(d, "init", "-q")
		if err := os.WriteFile(filepath.Join(d, "a.txt"), []byte("hello "+d), 0o644); err != nil {
			t.Fatal(err)
		}
		gitCmd(d, "add", "a.txt")
		gitCmd(d, "commit", "-q", "-m", "one")
	}
	gitCmd(root, "submodule", "add", "-q", sub, "libs/foo")
	gitCmd(root, "commit", "-q", "-m", "sub")
	wt := filepath.Join(base, "wt")
	gitCmd(root, "worktree", "add", "-q", wt)
	gitCmd(wt, "submodule", "update", "--init", "-q")
	gitCmd(root, "commit-graph", "write", "--reachable")

	scope := newScope(t, os.DirFS(root), nil, false)
	gitlinks := filepath.Join(t.TempDir(), "gitlinks")
	linked := map[string][]byte{}
	sawSub, sawWorktree := false, false
	err := fs.WalkDir(os.DirFS(root), ".git", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		dec := scope.Decide(p, false)
		inObjects := strings.Contains(p, "/objects/") &&
			!strings.HasSuffix(p, "/objects/info/alternates") && !strings.HasSuffix(p, "/objects/info/packs")
		if (dec.Class == GitObjects) != inObjects {
			t.Errorf("Decide(%s) = %+v, want Git objects: %v", p, dec, inObjects)
		}
		if dec.Class != GitObjects {
			return nil
		}
		sawSub = sawSub || dec.Rule == ".git/modules/**/objects/**"
		sawWorktree = sawWorktree || dec.Rule == ".git/worktrees/*/modules/**/objects/**"
		data, err := os.ReadFile(filepath.Join(root, p))
		if err != nil {
			return err
		}
		if st := link(t, root, p, gitlinks); st != LinkDone {
			t.Errorf("LinkGitObject(%s) = %v, want LinkDone", p, st)
		}
		linked[p] = data
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sawSub || linked[".git/objects/info/commit-graph"] == nil {
		t.Fatalf("linked %d objects, submodule objects %v, commit-graph %v", len(linked), sawSub, linked[".git/objects/info/commit-graph"] != nil)
	}
	if !sawWorktree {
		t.Error("no object of the submodule checked out in the linked worktree")
	}
	gitCmd(root, "gc", "-q", "--prune=now")
	gone := 0
	for p, data := range linked {
		if _, err := os.Lstat(filepath.Join(root, p)); errors.Is(err, fs.ErrNotExist) {
			gone++
		}
		got, err := os.ReadFile(filepath.Join(gitlinks, filepath.FromSlash(p)))
		if err != nil || !bytes.Equal(got, data) {
			t.Errorf("link of %s after git gc: %d bytes, %v; want the original %d bytes", p, len(got), err, len(data))
		}
	}
	if gone == 0 {
		t.Errorf("git gc deleted none of the %d linked objects; the test proves nothing", len(linked))
	}
}

// Review of PR #96, finding 2: a link found in place may come from a call
// that died before its sync, so the idempotent path syncs too.
func TestLinkGitObjectSyncsExistingLink(t *testing.T) {
	root, gitlinks := t.TempDir(), filepath.Join(t.TempDir(), "gitlinks")
	const rel = ".git/objects/pack/pack-1.pack"
	gitObject(t, root, rel, []byte("PACK"))
	link(t, root, rel, gitlinks)
	var synced []string
	old := dirSync
	dirSync = func(dir string) error { synced = append(synced, dir); return old(dir) }
	t.Cleanup(func() { dirSync = old })
	if st := link(t, root, rel, gitlinks); st != LinkDone {
		t.Fatalf("second LinkGitObject = %v, want LinkDone", st)
	}
	want := filepath.Join(gitlinks, ".git/objects/pack")
	if !slices.Contains(synced, want) {
		t.Errorf("an existing link returned LinkDone after syncing %q, want %s synced", synced, want)
	}
}

// Review of PR #96, nit: an error never comes with LinkDone, so a caller
// that reads the status first cannot take it for done.
func TestLinkGitObjectErrorIsNotDone(t *testing.T) {
	st, err := LinkGitObject(filepath.Join(t.TempDir(), "missing"), ".git/objects/ab/cd", t.TempDir())
	if err == nil {
		t.Fatal("LinkGitObject on a missing root returned no error")
	}
	if st == LinkDone || LinkStatus(0) == LinkDone {
		t.Errorf("error status = %v, zero status = %v; neither may be done", st, LinkStatus(0))
	}
}

// hookLinkat replaces linkat for the test with fn, which gets the real one.
func hookLinkat(t *testing.T, fn func(real func(int, string, int, string, int) error, oldDir int, oldPath string, newDir int, newPath string, flags int) error) {
	t.Helper()
	old := linkat
	linkat = func(od int, op string, nd int, np string, f int) error { return fn(old, od, op, nd, np, f) }
	t.Cleanup(func() { linkat = old })
}

// Review of PR #96, finding 5: a file deleted between its open and the
// link is LinkVanished, and nothing is linked.
func TestLinkGitObjectDeletedAfterOpen(t *testing.T) {
	root, gitlinks := t.TempDir(), filepath.Join(t.TempDir(), "gitlinks")
	const rel = ".git/objects/ab/cdef"
	orig := gitObject(t, root, rel, []byte("blob"))
	hookLinkat(t, func(real func(int, string, int, string, int) error, od int, op string, nd int, np string, f int) error {
		if err := os.Remove(orig); err != nil {
			t.Fatal(err)
		}
		return real(od, op, nd, np, f)
	})
	if st := link(t, root, rel, gitlinks); st != LinkVanished {
		t.Errorf("LinkGitObject of a file deleted after its open = %v, want LinkVanished", st)
	}
	if _, err := os.Lstat(filepath.Join(gitlinks, rel)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("gitlinks holds %s: %v, want nothing", rel, err)
	}
}

// Review of PR #96, finding 5: when the sync after a new link fails, the
// link is removed, so the next call links and syncs again.
func TestLinkGitObjectSyncFailureRemovesLink(t *testing.T) {
	root, gitlinks := t.TempDir(), filepath.Join(t.TempDir(), "gitlinks")
	const rel = ".git/objects/pack/pack-1.pack"
	gitObject(t, root, rel, []byte("PACK"))
	boom := errors.New("injected sync failure")
	old := dirSync
	dirSync = func(string) error { return boom }
	st, err := LinkGitObject(root, rel, gitlinks)
	dirSync = old
	if !errors.Is(err, boom) || st != LinkUnknown {
		t.Fatalf("LinkGitObject with a failed sync = %v, %v; want LinkUnknown and the sync error", st, err)
	}
	dst := filepath.Join(gitlinks, rel)
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the unsynced link is still there: %v", err)
	}
	if st := link(t, root, rel, gitlinks); st != LinkDone || !sameFile(t, filepath.Join(root, rel), dst) {
		t.Errorf("retry = %v, want LinkDone with the link in place", st)
	}
}

// Review of PR #96, finding 5: a concurrent call links the same file
// between this call's EEXIST check and its rename. rename(2) over the
// same inode does nothing, so the temporary name must be removed.
func TestLinkGitObjectConcurrentLink(t *testing.T) {
	root, gitlinks := t.TempDir(), filepath.Join(t.TempDir(), "gitlinks")
	const rel = ".git/objects/info/commit-graph"
	orig := gitObject(t, root, rel, []byte("graph"))
	dst := filepath.Join(gitlinks, rel)
	first := true
	hookLinkat(t, func(real func(int, string, int, string, int) error, od int, op string, nd int, np string, f int) error {
		if first && np == dst {
			first = false
			// The other call links first.
			if err := real(od, op, nd, np, f); err != nil {
				return err
			}
			return unix.EEXIST
		}
		return real(od, op, nd, np, f)
	})
	if st := link(t, root, rel, gitlinks); st != LinkDone {
		t.Fatalf("LinkGitObject = %v, want LinkDone", st)
	}
	if !sameFile(t, orig, dst) {
		t.Errorf("%s does not link the object", dst)
	}
	entries, err := os.ReadDir(filepath.Dir(dst))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("gitlinks holds %q, want only commit-graph", names)
	}
}
