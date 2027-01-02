package capture

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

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
