package capture

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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
