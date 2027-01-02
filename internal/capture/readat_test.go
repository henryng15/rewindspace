// These tests build on Linux and macOS, so they use no helper of the other
// test files, which build on Linux only.

package capture

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/osfs"
)

// atRoot makes a root holding d/f with content, d/link to it, the folder
// link dirlink to d, the folder d/sub and the FIFO d/fifo, and returns the
// root and a folder handle of it.
func atRoot(t *testing.T, content []byte) (string, int) {
	t.Helper()
	root := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(filepath.Join(root, "d"), 0o700))
	must(os.Mkdir(filepath.Join(root, "d/sub"), 0o700))
	must(os.WriteFile(filepath.Join(root, "d/f"), content, 0o600))
	must(os.Symlink("f", filepath.Join(root, "d/link")))
	must(os.Symlink("d", filepath.Join(root, "dirlink")))
	must(unix.Mkfifo(filepath.Join(root, "d/fifo"), 0o600))
	// Past the clock tick of the writes, so no read is racy.
	ctime := atStat(t, root, "d/f").CtimeNs
	deadline := time.Now().Add(5 * time.Second)
	for coarseNow() <= ctime {
		if time.Now().After(deadline) {
			t.Fatal("the clock did not pass the ctime")
		}
		time.Sleep(time.Millisecond)
	}
	dir, err := unix.Open(root, osfs.DirFlags, 0)
	must(err)
	t.Cleanup(func() { unix.Close(dir) })
	return root, dir
}

// atStat is the tuple of rel as lstat reports it.
func atStat(t *testing.T, root, rel string) Stat {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(filepath.Join(root, rel), &st); err != nil {
		t.Fatal(err)
	}
	return Stat{Mode: uint32(st.Mode), Size: st.Size, MtimeNs: st.Mtim.Nano(), CtimeNs: st.Ctim.Nano(), Inode: st.Ino}
}

// T1.9.4: ReadFileAt reads beneath a folder handle, follows no link, opens
// only a regular file and detects a torn read.
func TestReadFileAt(t *testing.T) {
	content := bytes.Repeat([]byte("rewind"), 50_000)
	// read reads rel and calls mid, if set, after the first 100 bytes.
	read := func(t *testing.T, dir int, rel string, mid func()) (ReadResult, []byte, error) {
		t.Helper()
		var got bytes.Buffer
		res, err := ReadFileAt(dir, rel, func(r io.Reader) ([32]byte, error) {
			if mid != nil {
				if _, err := io.CopyN(&got, r, 100); err != nil {
					return [32]byte{}, err
				}
				mid()
			}
			_, err := io.Copy(&got, r)
			return [32]byte{1}, err
		})
		return res, got.Bytes(), err
	}

	t.Run("done", func(t *testing.T) {
		root, dir := atRoot(t, content)
		// The handle, not the path it was opened at, is read from.
		moved := root + "-moved"
		if err := os.Rename(root, moved); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(moved) })
		res, got, err := read(t, dir, "d/f", nil)
		if err != nil || res.Status != ReadDone {
			t.Fatalf("status %d, error %v, want ReadDone", res.Status, err)
		}
		if res.Stat != atStat(t, moved, "d/f") || res.ID != [32]byte{1} || !bytes.Equal(got, content) {
			t.Fatalf("stat %+v, id %x, %d bytes", res.Stat, res.ID[0], len(got))
		}
	})

	for name, c := range map[string]struct {
		change func(name string) error
		want   ReadStatus
	}{
		"appended during the read": {func(name string) error {
			f, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				return err
			}
			_, err = f.WriteString("more")
			return errors.Join(err, f.Close())
		}, ReadChanged},
		"truncated during the read": {func(name string) error { return os.Truncate(name, 200) }, ReadChanged},
		"removed during the read":   {os.Remove, ReadVanished},
		"replaced during the read": {func(name string) error {
			return errors.Join(os.WriteFile(name+".new", content, 0o600), os.Rename(name+".new", name))
		}, ReadVanished},
	} {
		t.Run(name, func(t *testing.T) {
			root, dir := atRoot(t, content)
			res, _, err := read(t, dir, "d/f", func() {
				if err := c.change(filepath.Join(root, "d/f")); err != nil {
					t.Fatal(err)
				}
			})
			if err != nil || res.Status != c.want {
				t.Fatalf("status %d, error %v, want %d", res.Status, err, c.want)
			}
		})
	}

	// Spec section 8: a ctime not older than the clock sample is racy and
	// nothing is read; one 1 s after it means the clock stepped back.
	t.Run("racy", func(t *testing.T) {
		root, dir := atRoot(t, content)
		ctime := atStat(t, root, "d/f").CtimeNs
		old := coarseNow
		t.Cleanup(func() { coarseNow = old })
		coarseNow = func() int64 { return ctime }
		res, got, err := read(t, dir, "d/f", nil)
		if err != nil || res.Status != ReadRacy || len(got) != 0 {
			t.Fatalf("status %d, %d bytes, error %v, want ReadRacy and nothing read", res.Status, len(got), err)
		}
		coarseNow = func() int64 { return ctime - int64(time.Second) }
		res, got, err = read(t, dir, "d/f", nil)
		if err != nil || res.Status != ReadDone || !bytes.Equal(got, content) {
			t.Fatalf("1 s behind: status %d, %d bytes, error %v, want ReadDone", res.Status, len(got), err)
		}
	})

	root, dir := atRoot(t, content)
	for rel, want := range map[string]ReadStatus{
		"d/link":    ReadNotRegular,
		"d/sub":     ReadNotRegular,
		"d/fifo":    ReadNotRegular,
		".":         ReadNotRegular,
		"missing":   ReadVanished,
		"missing/f": ReadVanished,
		"d/f/x":     ReadVanished,
		"dirlink/f": ReadVanished,
	} {
		res, got, err := read(t, dir, rel, nil)
		if err != nil || res.Status != want || len(got) != 0 {
			t.Errorf("%s: status %d, %d bytes, error %v, want %d", rel, res.Status, len(got), err, want)
		} else if want == ReadNotRegular && res.Stat != atStat(t, root, rel) {
			t.Errorf("%s: stat %+v, want the path's own", rel, res.Stat)
		}
	}
	for _, rel := range []string{"../x", "d/..", "/etc/hosts", ""} {
		if res, _, err := read(t, dir, rel, nil); !errors.Is(err, unix.EXDEV) {
			t.Errorf("%q: status %d, error %v, want an escape error", rel, res.Status, err)
		}
	}

	for _, chmod := range []string{"d/f", "d"} {
		t.Run("denied "+chmod, func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("permission errors cannot be tested as root")
			}
			root, dir := atRoot(t, content)
			name := filepath.Join(root, chmod)
			if err := os.Chmod(name, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(name, 0o700) })
			res, _, err := read(t, dir, "d/f", nil)
			if err != nil || res.Status != ReadDenied || !errors.Is(res.Err, unix.EACCES) {
				t.Fatalf("status %d, error %v and %v, want ReadDenied with EACCES", res.Status, err, res.Err)
			}
		})
	}
}

// T1.9.4: ReadLinkAt reads the target of a symlink beneath a folder handle
// and detects a link that changed meanwhile.
func TestReadLinkAt(t *testing.T) {
	root, dir := atRoot(t, []byte("x"))
	target, res, err := ReadLinkAt(dir, "d/link")
	if err != nil || res.Status != ReadDone || target != "f" || res.Stat != atStat(t, root, "d/link") {
		t.Fatalf("target %q, status %d, error %v, want f", target, res.Status, err)
	}
	for _, rel := range []string{"d/f", "d/sub", ".", "d/missing", "dirlink/link"} {
		target, res, err := ReadLinkAt(dir, rel)
		if err != nil || res.Status != ReadVanished || target != "" {
			t.Errorf("%s: target %q, status %d, error %v, want ReadVanished", rel, target, res.Status, err)
		}
	}
	for _, rel := range []string{"../x", "d/..", "/etc/hosts", ""} {
		if _, res, err := ReadLinkAt(dir, rel); !errors.Is(err, unix.EXDEV) {
			t.Errorf("%q: status %d, error %v, want an escape error", rel, res.Status, err)
		}
	}

	// Every stat taken differs from the one before: the link changed.
	old := readStatHook
	t.Cleanup(func() { readStatHook = old })
	var n int64
	readStatHook = func(s *Stat) { n++; s.CtimeNs += n }
	if target, res, err := ReadLinkAt(dir, "d/link"); err != nil || res.Status != ReadChanged || target != "" {
		t.Errorf("changed: target %q, status %d, error %v, want ReadChanged", target, res.Status, err)
	}
}

// A file or a link that is removed, with its folder, between its open and
// the stat of the open descriptor is gone, never an error of the read. The
// mount check runs at that point.
func TestReadRemovedAfterOpen(t *testing.T) {
	root := t.TempDir()
	put(t, root, "d/f", "content")
	put(t, root, "e/x", "x")
	if err := os.Symlink("x", filepath.Join(root, "e/l")); err != nil {
		t.Fatal(err)
	}
	dir, err := openRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(dir)
	waitCoarsePast(t, diskStat(t, root, "d/f").CtimeNs)
	remove := func(name string) func(int, string) bool {
		return func(int, string) bool {
			if err := os.RemoveAll(filepath.Join(root, name)); err != nil {
				t.Fatal(err)
			}
			// Past the ctime that the unlink set: the read is not racy.
			waitCoarsePast(t, coarseNow())
			return false
		}
	}
	var got collect
	res, err := readFileAt(dir, "d/f", got.put, remove("d"))
	if err != nil || res.Status != ReadVanished {
		t.Errorf("readFileAt = %d, %v, want vanished", res.Status, err)
	}
	_, res, err = readLinkAt(dir, "e/l", remove("e"))
	if err != nil || res.Status != ReadVanished {
		t.Errorf("readLinkAt = %d, %v, want vanished", res.Status, err)
	}
}
