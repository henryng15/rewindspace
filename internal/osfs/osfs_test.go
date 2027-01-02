package osfs

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const readFlags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC

// tempDir is t.TempDir with no symlink in it (/var is one on macOS).
func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func openDir(t *testing.T, dir string) int {
	t.Helper()
	fd, err := unix.Open(dir, DirFlags, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	return fd
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func readFD(t *testing.T, fd int) string {
	t.Helper()
	f := os.NewFile(uintptr(fd), "opened")
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func inode(t *testing.T, path string) uint64 {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		t.Fatal(err)
	}
	return st.Ino
}

func TestOpenBeneathSwap(t *testing.T) {
	base := tempDir(t)
	root := filepath.Join(base, "root")
	write(t, filepath.Join(root, "dir", "f"), "inside")
	write(t, filepath.Join(base, "outside", "f"), "outside")
	symlink(t, filepath.Join(base, "outside"), filepath.Join(root, "alt"))
	outside := inode(t, filepath.Join(base, "outside", "f"))
	fd := openDir(t, root)

	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			if err := Exchange(fd, "dir", fd, "alt"); err != nil {
				done <- err
				return
			}
		}
	}()
	var opened, refused, escaped int
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); {
		f, err := OpenBeneath(fd, "dir/f", readFlags)
		switch {
		case err != nil:
			refused++
		default:
			opened++
			if readFD(t, f) != "inside" {
				escaped++
			}
		}
		if st, err := StatBeneath(fd, "dir/f"); err == nil && st.Ino == outside {
			escaped++
		}
	}
	close(stop)
	if err := <-done; err != nil {
		t.Fatalf("swap: %v", err)
	}
	t.Logf("opened %d, refused %d, escaped %d", opened, refused, escaped)
	if escaped != 0 {
		t.Errorf("%d of %d opens left the root", escaped, opened)
	}
	if opened == 0 || refused == 0 {
		t.Errorf("the swap did not race the opens: opened %d, refused %d", opened, refused)
	}
}

func TestOpenBeneathNames(t *testing.T) {
	root := tempDir(t)
	write(t, filepath.Join(root, "a", "b"), "x")
	fd := openDir(t, root)
	for _, rel := range []string{
		"", "..", "../a", "a/..", "a/../a/b", "/", filepath.Join(root, "a", "b"),
		"a//b", "a/", "./a", "a/./b",
	} {
		f, err := OpenBeneath(fd, rel, readFlags)
		if err == nil {
			unix.Close(f)
		}
		if !errors.Is(err, ErrEscape) || !errors.Is(err, unix.EXDEV) {
			t.Errorf("OpenBeneath(%q) = %v, want ErrEscape", rel, err)
		}
		if _, err := StatBeneath(fd, rel); !errors.Is(err, ErrEscape) {
			t.Errorf("StatBeneath(%q) = %v, want ErrEscape", rel, err)
		}
	}
	for _, rel := range []string{".", "a"} {
		f, err := OpenBeneath(fd, rel, DirFlags)
		if err != nil {
			t.Errorf("OpenBeneath(%q): %v", rel, err)
			continue
		}
		unix.Close(f)
	}
}

func TestOpenBeneathSymlinks(t *testing.T) {
	base := tempDir(t)
	root := filepath.Join(base, "root")
	write(t, filepath.Join(root, "a", "b", "c"), "x")
	write(t, filepath.Join(base, "a", "b", "c"), "y")
	fd := openDir(t, root)
	for _, at := range []string{"a", "a/b", "a/b/c"} {
		for _, where := range []string{"inside", "outside"} {
			t.Run(where+" "+at, func(t *testing.T) {
				p := filepath.Join(root, filepath.FromSlash(at))
				moved := filepath.Join(root, "moved")
				if err := os.Rename(p, moved); err != nil {
					t.Fatal(err)
				}
				target := moved
				if where == "outside" {
					target = filepath.Join(base, filepath.FromSlash(at))
				}
				symlink(t, target, p)
				defer func() {
					if err := errors.Join(os.Remove(p), os.Rename(moved, p)); err != nil {
						t.Fatal(err)
					}
				}()
				f, err := OpenBeneath(fd, "a/b/c", readFlags)
				if err == nil {
					unix.Close(f)
				}
				if !errors.Is(err, unix.ELOOP) {
					t.Errorf("OpenBeneath = %v, want ELOOP", err)
				}
				f, err = OpenBeneath(fd, "a/b/c", unix.O_RDONLY|unix.O_CLOEXEC)
				if err == nil {
					unix.Close(f)
				}
				if !errors.Is(err, unix.ELOOP) {
					t.Errorf("OpenBeneath without O_NOFOLLOW = %v, want ELOOP", err)
				}
				st, err := StatBeneath(fd, "a/b/c")
				switch {
				case at != "a/b/c" && !errors.Is(err, unix.ELOOP):
					t.Errorf("StatBeneath = %v, want ELOOP", err)
				case at == "a/b/c" && (err != nil || uint32(st.Mode)&unix.S_IFMT != unix.S_IFLNK):
					t.Errorf("StatBeneath = mode %o, %v, want the link", st.Mode, err)
				}
				f, err = OpenNoSymlinks(filepath.Join(root, "a", "b", "c"), readFlags)
				if err == nil {
					unix.Close(f)
				}
				if !errors.Is(err, unix.ELOOP) {
					t.Errorf("OpenNoSymlinks = %v, want ELOOP", err)
				}
			})
		}
	}
	f, err := OpenNoSymlinks(filepath.Join(root, "a", "b", "c"), readFlags)
	if err != nil {
		t.Fatalf("OpenNoSymlinks: %v", err)
	}
	if got := readFD(t, f); got != "x" {
		t.Errorf("read %q", got)
	}
}

// The kernel must refuse to leave the folder without the check of the name:
// a flag it does not know may be ignored in silence (S8).
func TestKernelStaysBeneath(t *testing.T) {
	base := tempDir(t)
	write(t, filepath.Join(base, "x"), "outside")
	write(t, filepath.Join(base, "root", "f"), "inside")
	fd := openDir(t, filepath.Join(base, "root"))
	for _, rel := range []string{"../x", filepath.Join(base, "x")} {
		f, err := openBeneath(fd, rel, readFlags)
		if err == nil {
			unix.Close(f)
		}
		// macOS 15 says EACCES, which stays as it is.
		if !errors.Is(err, ErrEscape) && (runtime.GOOS != "darwin" || !errors.Is(err, unix.EACCES)) {
			t.Errorf("openBeneath(%q) = %v, want a refusal of the escape", rel, err)
		}
	}
}

// A denied open must not look like an escape: macOS 15 gives EACCES for both.
func TestOpenBeneathDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	root := tempDir(t)
	write(t, filepath.Join(root, "f"), "x")
	write(t, filepath.Join(root, "d", "f"), "x")
	fd := openDir(t, root)
	for _, name := range []string{"f", "d"} {
		if err := os.Chmod(filepath.Join(root, name), 0); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "d"), 0o700) })
	for _, rel := range []string{"f", "d/f"} {
		f, err := OpenBeneath(fd, rel, readFlags)
		if err == nil {
			unix.Close(f)
		}
		if !errors.Is(err, unix.EACCES) || errors.Is(err, ErrEscape) {
			t.Errorf("OpenBeneath(%q) = %v, want EACCES", rel, err)
		}
	}
}

func TestStatBeneath(t *testing.T) {
	root := tempDir(t)
	write(t, filepath.Join(root, "d", "f"), "hello")
	if err := unix.Mkfifo(filepath.Join(root, "d", "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlink(t, "nowhere", filepath.Join(root, "d", "l"))
	fd := openDir(t, root)
	for rel, kind := range map[string]uint32{
		".": unix.S_IFDIR, "d": unix.S_IFDIR, "d/f": unix.S_IFREG,
		"d/pipe": unix.S_IFIFO, "d/l": unix.S_IFLNK,
	} {
		st, err := StatBeneath(fd, rel)
		if err != nil || uint32(st.Mode)&unix.S_IFMT != kind {
			t.Errorf("StatBeneath(%q) = mode %o, %v, want type %o", rel, st.Mode, err, kind)
		}
	}
	if st, err := StatBeneath(fd, "d/f"); err != nil || st.Size != 5 || st.Ino != inode(t, filepath.Join(root, "d", "f")) {
		t.Errorf("StatBeneath(d/f) = size %d inode %d, %v", st.Size, st.Ino, err)
	}
	for rel, want := range map[string]error{"gone": unix.ENOENT, "gone/f": unix.ENOENT, "d/f/x": unix.ENOTDIR} {
		if _, err := StatBeneath(fd, rel); !errors.Is(err, want) {
			t.Errorf("StatBeneath(%q) = %v, want %v", rel, err, want)
		}
	}
}

func TestLinkVerifiesInode(t *testing.T) {
	// swap changes what the name "src" is between the open and the link.
	for name, swap := range map[string]func(t *testing.T, src string){
		"not swapped": nil,
		"another file": func(t *testing.T, src string) {
			write(t, src, "other")
		},
		"a symlink to outside": func(t *testing.T, src string) {
			outside := filepath.Join(tempDir(t), "f")
			write(t, outside, "outside")
			symlink(t, outside, src)
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := tempDir(t)
			src, dst := filepath.Join(root, "src"), filepath.Join(root, "dst")
			write(t, src, "checked")
			dir := openDir(t, root)
			f, err := OpenBeneath(dir, "src", readFlags)
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(f)
			want := inode(t, src)
			if swap != nil {
				// The open file keeps a name, so that Linux can link it.
				if err := os.Rename(src, src+".old"); err != nil {
					t.Fatal(err)
				}
				swap(t, src)
			}
			err = Link(f, dir, "src", dir, "dst")
			if swap != nil && runtime.GOOS == "darwin" {
				if !errors.Is(err, ErrLinkMismatch) {
					t.Errorf("Link = %v, want ErrLinkMismatch", err)
				}
				if _, err := os.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the stray link is still there: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Link: %v", err)
			}
			if got := inode(t, dst); got != want {
				t.Errorf("linked inode %d, want %d", got, want)
			}
			if err := Link(f, dir, "src", dir, "dst"); !errors.Is(err, unix.EEXIST) {
				t.Errorf("Link over a name = %v, want EEXIST", err)
			}
			if got := inode(t, dst); got != want {
				t.Errorf("a failed Link changed the destination")
			}
		})
	}
}

func TestRenameNoReplace(t *testing.T) {
	root := tempDir(t)
	write(t, filepath.Join(root, "a"), "a")
	write(t, filepath.Join(root, "b"), "b")
	fd := openDir(t, root)
	if err := RenameNoReplace(fd, "a", "b"); !errors.Is(err, unix.EEXIST) {
		t.Errorf("over a file: %v, want EEXIST", err)
	}
	if err := RenameNoReplace(fd, "a", "c"); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"b": "b", "c": "a"} {
		if got, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v, want %q", name, got, err, want)
		}
	}
}

func TestExchange(t *testing.T) {
	root := tempDir(t)
	write(t, filepath.Join(root, "a", "f"), "a")
	write(t, filepath.Join(root, "p", "b", "f"), "b")
	fd, sub := openDir(t, root), openDir(t, filepath.Join(root, "p"))
	if err := Exchange(fd, "a", sub, "b"); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"a/f": "b", "p/b/f": "a"} {
		if got, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v, want %q", name, got, err, want)
		}
	}
	if err := Exchange(fd, "a", fd, "gone"); !errors.Is(err, unix.ENOENT) {
		t.Errorf("with a missing name: %v, want ENOENT", err)
	}
}

// Link and the renames take one name in a folder: a path would follow a
// symlink on the way and leave the folder (review of PR #227).
func TestNamesAreOneComponent(t *testing.T) {
	base := tempDir(t)
	root, outside := filepath.Join(base, "root"), filepath.Join(base, "outside")
	write(t, filepath.Join(root, "a"), "a")
	write(t, filepath.Join(outside, "f"), "outside")
	symlink(t, outside, filepath.Join(root, "x"))
	fd := openDir(t, root)
	f, err := OpenBeneath(fd, "a", readFlags)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(f)
	for _, name := range []string{"x/f", "x/new", "", ".", "..", filepath.Join(outside, "new")} {
		for call, err := range map[string]error{
			"Link source":          Link(f, fd, name, fd, "linked"),
			"Link destination":     Link(f, fd, "a", fd, name),
			"RenameNoReplace from": RenameNoReplace(fd, name, "moved"),
			"RenameNoReplace to":   RenameNoReplace(fd, "a", name),
			"Exchange first name":  Exchange(fd, name, fd, "a"),
			"Exchange second name": Exchange(fd, "a", fd, name),
		} {
			if !errors.Is(err, ErrEscape) {
				t.Errorf("%s %q = %v, want ErrEscape", call, name, err)
			}
		}
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 1 {
		t.Errorf("outside the root: %v, %v, want f alone", entries, err)
	}
	if got, err := os.ReadFile(filepath.Join(outside, "f")); err != nil || string(got) != "outside" {
		t.Errorf("outside/f = %q, %v", got, err)
	}
}

func TestSync(t *testing.T) {
	root := tempDir(t)
	write(t, filepath.Join(root, "f"), "x")
	for _, name := range []string{"f", "."} {
		f, err := os.Open(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := Sync(int(f.Fd())); err != nil {
			t.Errorf("Sync(%q): %v", name, err)
		}
		if err := SyncFS(int(f.Fd())); err != nil {
			t.Errorf("SyncFS(%q): %v", name, err)
		}
	}
	if err := Sync(-1); !errors.Is(err, unix.EBADF) {
		t.Errorf("Sync(-1) = %v, want EBADF", err)
	}
}

// TestExactName: a lookup takes only the name as the folder stores it, also
// on a case-insensitive volume, for each part of the path.
func TestExactName(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "Dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Dir", "A.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// A hard link: macOS may give either name for the file.
	if err := os.Link(filepath.Join(root, "Dir", "A.txt"), filepath.Join(root, "Dir", "b")); err != nil {
		t.Fatal(err)
	}
	dir, err := unix.Open(root, DirFlags, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(dir)
	for _, rel := range []string{".", "Dir", "Dir/A.txt", "Dir/b"} {
		if err := ExactName(dir, rel); err != nil {
			t.Errorf("ExactName(%q) = %v", rel, err)
		}
		if _, err := StatBeneath(dir, rel); err != nil {
			t.Errorf("StatBeneath(%q) = %v", rel, err)
		}
	}
	for _, rel := range []string{"dir", "dir/A.txt", "Dir/a.txt", "Dir/B"} {
		if _, err := StatBeneath(dir, rel); !errors.Is(err, unix.ENOENT) {
			t.Errorf("StatBeneath(%q) = %v, want ENOENT", rel, err)
		}
		if err := ExactName(dir, rel); runtime.GOOS == "darwin" && !errors.Is(err, unix.ENOENT) {
			t.Errorf("ExactName(%q) = %v, want ENOENT", rel, err)
		}
	}
}
