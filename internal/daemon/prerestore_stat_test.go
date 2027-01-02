package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// T1.9.12: the pre-restore stat follows no link, at the path or above it,
// and takes no path with "..".
func TestPreRestoreStatBeneath(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "d"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "d/f"), "hello")
	for name, target := range map[string]string{"link": "d/f", "dir": "d"} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	c := &wsCapture{root: root}

	if st, err := c.statBeneath("d/f"); err != nil || uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG || st.Size != 5 {
		t.Errorf("file: mode %o, size %d, %v", st.Mode, st.Size, err)
	}
	if st, err := c.statBeneath("link"); err != nil || uint32(st.Mode)&unix.S_IFMT != unix.S_IFLNK {
		t.Errorf("symlink: mode %o, %v, want the link", st.Mode, err)
	}
	if _, err := c.statBeneath("dir/f"); !errors.Is(err, unix.ELOOP) {
		t.Errorf("through a symlinked folder: %v, want ELOOP", err)
	}
	// Snapshot tells these apart: an escape is EXDEV, a missing name ENOENT.
	for _, rel := range []string{"../x", "d/../d/f"} {
		if _, err := c.statBeneath(rel); !errors.Is(err, unix.EXDEV) {
			t.Errorf("statBeneath(%q) = %v, want EXDEV", rel, err)
		}
	}
	for rel, want := range map[string]error{"gone": unix.ENOENT, "gone/f": unix.ENOENT, "d/f/x": unix.ENOTDIR} {
		if _, err := c.statBeneath(rel); !errors.Is(err, want) {
			t.Errorf("statBeneath(%q) = %v, want %v", rel, err, want)
		}
	}
}
