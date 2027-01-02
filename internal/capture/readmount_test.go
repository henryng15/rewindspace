//go:build linux

package capture

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// mountID is the mount id of the file p.
func mountID(t *testing.T, p string) int {
	t.Helper()
	var stx unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, p, 0, unix.STATX_MNT_ID, &stx); err != nil || stx.Mask&unix.STATX_MNT_ID == 0 {
		t.Skipf("statx reports no mount id: %v", err)
	}
	return int(stx.Mnt_id)
}

// Issue #71: the reader refuses a path whose mount id is not one of the
// mounts that the scope knows on the way to it. Where statx reports no
// mount id, it checks nothing.
func TestReadRefusesUnknownMount(t *testing.T) {
	root := t.TempDir()
	put(t, root, "sub/a.txt", "a")
	if err := os.Symlink("a.txt", filepath.Join(root, "sub/l")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // past the tick of the writes: not racy
	id := mountID(t, root)
	read := func(ids map[string]int, rel string) ReadStatus {
		t.Helper()
		var stored bool
		s := fenced(t, root, Mounts{IDs: ids})
		res, err := s.ReadFile(root, rel, func(r io.Reader) ([32]byte, error) {
			stored = true
			_, err := io.Copy(io.Discard, r)
			return [32]byte{}, err
		})
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", rel, err)
		}
		if res.Status == ReadHidden && stored {
			t.Errorf("ReadFile(%s) handed a hidden file to put", rel)
		}
		return res.Status
	}
	link := func(ids map[string]int) ReadStatus {
		t.Helper()
		target, res, err := fenced(t, root, Mounts{IDs: ids}).ReadLink(root, "sub/l")
		if err != nil {
			t.Fatal(err)
		}
		if res.Status == ReadHidden && target != "" {
			t.Errorf("ReadLink returned the hidden target %q", target)
		}
		return res.Status
	}
	other := map[string]int{".": id + 100000}
	for _, tc := range []struct {
		name string
		ids  map[string]int
		rel  string
		want ReadStatus
	}{
		{"root's mount", map[string]int{".": id}, "sub/a.txt", ReadDone},
		{"unknown mount", other, "sub/a.txt", ReadHidden},
		{"unknown mount, no file", other, "sub/gone.txt", ReadHidden},
		{"unknown mount, a folder", other, "sub", ReadHidden},
		{"known mount point above", map[string]int{".": id + 100000, "sub": id}, "sub/a.txt", ReadDone},
		{"known mount point elsewhere", map[string]int{".": id + 100000, "su": id}, "sub/a.txt", ReadHidden},
		{"gone", map[string]int{".": id}, "sub/gone.txt", ReadVanished},
		{"no ids", nil, "sub/a.txt", ReadDone},
	} {
		if got := read(tc.ids, tc.rel); got != tc.want {
			t.Errorf("%s: ReadFile = %d, want %d", tc.name, got, tc.want)
		}
	}
	if got := link(map[string]int{".": id}); got != ReadDone {
		t.Errorf("ReadLink on the root's mount = %d, want done", got)
	}
	if got := link(other); got != ReadHidden {
		t.Errorf("ReadLink on an unknown mount = %d, want hidden", got)
	}

	old := statx
	t.Cleanup(func() { statx = old })
	for name, fake := range map[string]func(int, string, int, int, *unix.Statx_t) error{
		"EPERM":   func(int, string, int, int, *unix.Statx_t) error { return unix.EPERM },
		"ENOSYS":  func(int, string, int, int, *unix.Statx_t) error { return unix.ENOSYS },
		"no mask": func(int, string, int, int, *unix.Statx_t) error { return nil },
	} {
		statx = fake
		if got := read(other, "sub/a.txt"); got != ReadDone {
			t.Errorf("statx %s: ReadFile = %d, want done", name, got)
		}
	}
}
