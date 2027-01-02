package capture

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func inode(t *testing.T, p string) uint64 {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		t.Fatal(err)
	}
	return st.Ino
}

// datalessRead reads rel and fails the test if anything was handed to put
// to the end.
func datalessRead(t *testing.T, root, rel string) ReadResult {
	t.Helper()
	res, err := ReadFile(root, rel, func(r io.Reader) ([32]byte, error) {
		_, err := io.Copy(io.Discard, r)
		if err == nil {
			t.Errorf("ReadFile(%s): put read the file", rel)
		}
		return [32]byte{}, err
	})
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", rel, err)
	}
	return res
}

// T1.10.7: a file with SF_DATALESS is reported not protected (ReadDenied,
// as a file that cannot be read) and never opened: mode 000 would make an
// open fail with EACCES instead. A scan does not list a dataless folder.
func TestDatalessNotRead(t *testing.T) {
	root := t.TempDir()
	put(t, root, "a.txt", "a")
	put(t, root, "d/b.txt", "b")
	put(t, root, "late.txt", "l")
	if err := os.Chmod(filepath.Join(root, "a.txt"), 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // past the tick of the writes: not racy
	file, dir, late := inode(t, filepath.Join(root, "a.txt")), inode(t, filepath.Join(root, "d")), inode(t, filepath.Join(root, "late.txt"))
	lateStats := 0
	defer func(old func(*unix.Stat_t) bool) { IsDataless = old }(IsDataless)
	IsDataless = func(st *unix.Stat_t) bool {
		if uint64(st.Ino) == late {
			lateStats++
			return lateStats > 1 // evicted between the stat and the open
		}
		return uint64(st.Ino) == file || uint64(st.Ino) == dir
	}

	for _, rel := range []string{"a.txt", "late.txt"} {
		res := datalessRead(t, root, rel)
		if res.Status != ReadDenied || !errors.Is(res.Err, ErrDataless) {
			t.Errorf("ReadFile(%s) = %d, %v, want denied, not downloaded", rel, res.Status, res.Err)
		}
	}

	known := KnownMap{"d/b.txt": Stat{Size: 1}}
	res, err := Scan(root, scopeFor(t, root), ".", known)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Unreadable, []string{"d"}) {
		t.Errorf("Unreadable = %v, want [d]", res.Unreadable)
	}
	if res.State["d/b.txt"] != known["d/b.txt"] {
		t.Errorf("a known file in a dataless folder: state %v", res.State["d/b.txt"])
	}
	if _, ok := res.State["a.txt"]; !ok {
		t.Error("the dataless file is not in the scan")
	}
}

// T1.10.7: a read that the materialization policy refuses is reported like
// a dataless file. The errno is injected: none was seen on a Mac.
func TestMaterializeOff(t *testing.T) {
	root := t.TempDir()
	put(t, root, "a.txt", "a")
	time.Sleep(50 * time.Millisecond)
	defer func(e error, r func(int, []byte) (int, error)) { RefusedErrno, readFD = e, r }(RefusedErrno, readFD)
	RefusedErrno = unix.EDEADLK
	readFD = func(int, []byte) (int, error) { return -1, unix.EDEADLK }

	res := datalessRead(t, root, "a.txt")
	if res.Status != ReadDenied || !errors.Is(res.Err, ErrDataless) {
		t.Errorf("ReadFile = %d, %v, want denied, not downloaded", res.Status, res.Err)
	}
}

// refuse sets the errno of a refused read, which Linux does not have.
func refuse(t *testing.T) {
	old := RefusedErrno
	RefusedErrno = unix.EDEADLK
	t.Cleanup(func() { RefusedErrno = old })
}

// T1.10.7: a folder that becomes dataless between the check of its flag and
// its listing is unreadable; it does not end the scan.
func TestListingRefused(t *testing.T) {
	root := t.TempDir()
	put(t, root, "a.txt", "a")
	put(t, root, "d/b.txt", "b")
	refuse(t)
	defer func(old func(*os.File, int) ([]string, error)) { readdirnames = old }(readdirnames)
	list := readdirnames
	readdirnames = func(f *os.File, n int) ([]string, error) {
		if f.Name() == "d" {
			return nil, &os.PathError{Op: "readdirent", Path: "d", Err: unix.EDEADLK}
		}
		return list(f, n)
	}
	known := KnownMap{"d/b.txt": Stat{Size: 1}}
	for _, dir := range []string{".", "d"} {
		res, err := Scan(root, scopeFor(t, root), dir, known)
		if err != nil {
			t.Fatalf("Scan(%s): %v", dir, err)
		}
		if !slices.Equal(res.Unreadable, []string{"d"}) || res.State["d/b.txt"] != known["d/b.txt"] {
			t.Errorf("Scan(%s): unreadable %v, state %v", dir, res.Unreadable, res.State)
		}
	}
}

// T1.10.7: a workspace root that is not downloaded, or whose listing is
// refused, is a permission error of the scan (a permission_denied gap), and
// it is not listed.
func TestDatalessRoot(t *testing.T) {
	root := t.TempDir()
	put(t, root, "d/b.txt", "b")
	refuse(t)
	top := inode(t, root)
	defer func(old func(*unix.Stat_t) bool, list func(*os.File, int) ([]string, error)) {
		IsDataless, readdirnames = old, list
	}(IsDataless, readdirnames)
	listed := false
	readdirnames = func(*os.File, int) ([]string, error) {
		listed = true
		return nil, unix.EDEADLK
	}

	if _, err := Scan(root, scopeFor(t, root), ".", nil); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("refused listing of the root: %v, want a permission error", err)
	}
	listed = false
	IsDataless = func(st *unix.Stat_t) bool { return uint64(st.Ino) == top }
	for _, dir := range []string{".", "d"} {
		if _, err := Scan(root, scopeFor(t, root), dir, nil); !errors.Is(err, fs.ErrPermission) || !errors.Is(err, ErrDataless) {
			t.Errorf("Scan(%s) of a dataless root: %v, want a permission error", dir, err)
		}
	}
	if listed {
		t.Error("a dataless root was listed")
	}
}

// T1.10.7: an open that the policy refuses, of a folder or of a file.
func TestOpenRefused(t *testing.T) {
	root := t.TempDir()
	put(t, root, "a.txt", "a")
	put(t, root, "d/b.txt", "b")
	time.Sleep(50 * time.Millisecond)
	refuse(t)
	defer func(a func(int, string, int, uint32) (int, error), b func(int, string, int) (int, error)) {
		openat, openBeneath = a, b
	}(openat, openBeneath)
	openat = func(int, string, int, uint32) (int, error) { return -1, unix.EDEADLK }
	openBeneath = func(int, string, int) (int, error) { return -1, unix.EDEADLK }

	res := datalessRead(t, root, "a.txt")
	if res.Status != ReadDenied || !errors.Is(res.Err, ErrDataless) {
		t.Errorf("ReadFile = %d, %v, want denied, not downloaded", res.Status, res.Err)
	}
	scan, err := Scan(root, scopeFor(t, root), ".", nil)
	if err != nil || !slices.Equal(scan.Unreadable, []string{"d"}) {
		t.Errorf("Scan: unreadable %v, %v", scan.Unreadable, err)
	}
}
