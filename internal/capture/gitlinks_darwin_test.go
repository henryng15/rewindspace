package capture

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/osfs"
)

// T1.9.4: macOS links a Git object by name, so a name that was replaced or
// removed after the object was opened is a mismatch and no link stays.
func TestLinkObjectNameChanged(t *testing.T) {
	root, gitlinks := t.TempDir(), t.TempDir()
	put(t, root, "d/obj", "old")
	rootFD, err := unix.Open(root, osfs.DirFlags, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(rootFD)
	src, err := openObject(rootFD, "d/obj")
	if err != nil {
		t.Fatal(err)
	}
	defer src.close()
	dst := filepath.Join(gitlinks, "obj")
	name := filepath.Join(root, "d", "obj")
	check := func(when string) {
		t.Helper()
		if err := linkObject(src, dst); !errors.Is(err, osfs.ErrLinkMismatch) {
			t.Errorf("%s: linkObject = %v, want ErrLinkMismatch", when, err)
		}
		if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: a link stayed: %v", when, err)
		}
	}
	put(t, root, "d/obj.new", "new")
	if err := os.Rename(name+".new", name); err != nil {
		t.Fatal(err)
	}
	check("replaced")
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	check("removed")
}
