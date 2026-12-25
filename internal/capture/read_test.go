package capture

import (
	"bytes"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/zeebo/blake3"
	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"

	"github.com/henryng15/rewindspace/internal/store"
)

// collect is a put for ReadFile that reads everything into got and
// returns the unkeyed BLAKE3 of it. readErr is the error its read ended
// with, if any. mid, if set, runs once after the first n bytes.
type collect struct {
	got     bytes.Buffer
	readErr error
	n       int
	mid     func()
}

func (c *collect) put(r io.Reader) ([32]byte, error) {
	if c.mid != nil {
		if _, err := io.CopyN(&c.got, r, int64(c.n)); err != nil {
			c.readErr = err
			return [32]byte{}, err
		}
		c.mid()
	}
	if _, err := io.Copy(&c.got, r); err != nil {
		c.readErr = err
		return [32]byte{}, err
	}
	return blake3.Sum256(c.got.Bytes()), nil
}

// readTestFile writes size deterministic bytes to rel under a new root and
// returns the root and the content.
func readTestFile(t *testing.T, rel string, size int) (string, []byte) {
	t.Helper()
	root := t.TempDir()
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i*7 + i/251)
	}
	name := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return root, content
}

func mustReadFile(t *testing.T, root, rel string, put func(io.Reader) ([32]byte, error)) ReadResult {
	t.Helper()
	res, err := ReadFile(root, rel, put)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", rel, err)
	}
	return res
}

// T1.2.7: an unchanged file is read whole, with the stat it was read
// with and the id put returned.
func TestReadFileDone(t *testing.T) {
	for _, size := range []int{0, 1, 70_000, 5 << 20} {
		root, content := readTestFile(t, "a/b.txt", size)
		var c collect
		res := mustReadFile(t, root, "a/b.txt", c.put)
		if res.Status != ReadDone {
			t.Fatalf("%d bytes: status %d, want ReadDone", size, res.Status)
		}
		if want := diskStat(t, root, "a/b.txt"); res.Stat != want {
			t.Fatalf("%d bytes: stat %+v, want %+v", size, res.Stat, want)
		}
		if !bytes.Equal(c.got.Bytes(), content) {
			t.Fatalf("%d bytes: put got %d bytes", size, c.got.Len())
		}
		if res.ID != blake3.Sum256(content) {
			t.Fatalf("%d bytes: ID is not the id put returned", size)
		}
	}
}

// T1.2.7, spec section 8: a change to the file during the read is a torn
// read. The reader fails put's read instead of ending it, so a store
// that commits only at the end of its content (PutReader) stores nothing.
func TestReadFileChangedDuringRead(t *testing.T) {
	const size = 256 << 10
	cases := map[string]func(t *testing.T, name string){
		"append": func(t *testing.T, name string) {
			f, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if _, err := f.Write([]byte("more")); err != nil {
				t.Fatal(err)
			}
		},
		"write in place": func(t *testing.T, name string) {
			f, err := os.OpenFile(name, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if _, err := f.WriteAt([]byte("XYZ"), size-10); err != nil {
				t.Fatal(err)
			}
		},
		"truncate": func(t *testing.T, name string) {
			if err := os.Truncate(name, size/2); err != nil {
				t.Fatal(err)
			}
		},
		"chmod": func(t *testing.T, name string) {
			if err := os.Chmod(name, 0o640); err != nil {
				t.Fatal(err)
			}
		},
	}
	for what, change := range cases {
		t.Run(what, func(t *testing.T) {
			root, _ := readTestFile(t, "f", size)
			name := filepath.Join(root, "f")
			waitCtimeTick(t, root, map[string]Stat{"f": diskStat(t, root, "f")})
			c := collect{n: size / 4, mid: func() { change(t, name) }}
			res := mustReadFile(t, root, "f", c.put)
			if res.Status != ReadChanged {
				t.Fatalf("status %d, want ReadChanged", res.Status)
			}
			if c.readErr == nil || errors.Is(c.readErr, io.EOF) {
				t.Fatalf("put's read ended with %v, want an error so nothing is committed", c.readErr)
			}
		})
	}
}

// T1.2.7: a file deleted or replaced during the read, or gone or not a
// regular file when the read starts, has vanished. Links are not
// followed, and a FIFO is not waited on.
func TestReadFileVanished(t *testing.T) {
	const size = 64 << 10
	t.Run("deleted during the read", func(t *testing.T) {
		root, _ := readTestFile(t, "d/f", size)
		c := collect{n: 100, mid: func() {
			if err := os.Remove(filepath.Join(root, "d/f")); err != nil {
				t.Fatal(err)
			}
		}}
		if res := mustReadFile(t, root, "d/f", c.put); res.Status != ReadVanished {
			t.Fatalf("status %d, want ReadVanished", res.Status)
		}
		if c.readErr == nil {
			t.Fatal("put's read ended without an error")
		}
	})
	t.Run("replaced during the read", func(t *testing.T) {
		root, _ := readTestFile(t, "d/f", size)
		c := collect{n: 100, mid: func() {
			tmp := filepath.Join(root, "d/tmp")
			if err := os.WriteFile(tmp, make([]byte, size), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(tmp, filepath.Join(root, "d/f")); err != nil {
				t.Fatal(err)
			}
		}}
		if res := mustReadFile(t, root, "d/f", c.put); res.Status != ReadVanished {
			t.Fatalf("status %d, want ReadVanished", res.Status)
		}
		if c.readErr == nil {
			t.Fatal("put's read ended without an error")
		}
	})

	notRead := func(t *testing.T) func(io.Reader) ([32]byte, error) {
		return func(io.Reader) ([32]byte, error) {
			t.Error("put called for a path that is not a regular file")
			return [32]byte{}, nil
		}
	}
	root, _ := readTestFile(t, "d/f", size)
	symlink(t, "f", filepath.Join(root, "d/link"))
	symlink(t, "d", filepath.Join(root, "dirlink"))
	if err := os.Mkdir(filepath.Join(root, "d/sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(root, "d/fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"missing", "d/missing", "missing/f", "d/link", "dirlink/f", "d/sub", "d/fifo", "d/f/x"} {
		t.Run(rel, func(t *testing.T) {
			type result struct {
				res ReadResult
				err error
			}
			done := make(chan result, 1)
			go func() {
				res, err := ReadFile(root, rel, notRead(t))
				done <- result{res, err}
			}()
			select {
			case r := <-done:
				if r.err != nil || r.res.Status != ReadVanished {
					t.Fatalf("status %d, error %v, want ReadVanished", r.res.Status, r.err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("ReadFile blocked")
			}
		})
	}
}

// T1.2.7: a file or an ancestor that cannot be read (EACCES, EPERM) is
// ReadDenied with the error, apart from the other outcomes, so the write
// path can keep the file pending (spec section 2.2, T1.2.9).
func TestReadFileDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission errors cannot be tested as root")
	}
	for _, chmod := range []string{"d/f", "d"} {
		t.Run(chmod, func(t *testing.T) {
			root, _ := readTestFile(t, "d/f", 100)
			name := filepath.Join(root, chmod)
			if err := os.Chmod(name, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(name, 0o700) })
			res := mustReadFile(t, root, "d/f", func(io.Reader) ([32]byte, error) {
				t.Error("put called for a file that cannot be opened")
				return [32]byte{}, nil
			})
			if res.Status != ReadDenied || !errors.Is(res.Err, unix.EACCES) {
				t.Fatalf("status %d, error %v, want ReadDenied with EACCES", res.Status, res.Err)
			}
		})
	}
}

// T1.2.7: an error from put that is not the reader's is ReadFile's error.
func TestReadFilePutError(t *testing.T) {
	root, _ := readTestFile(t, "f", 100)
	errFull := errors.New("store full")
	_, err := ReadFile(root, "f", func(r io.Reader) ([32]byte, error) {
		_, _ = io.Copy(io.Discard, r)
		return [32]byte{}, errFull
	})
	if !errors.Is(err, errFull) {
		t.Fatalf("ReadFile with a failing put: %v, want its error", err)
	}
}

// T1.2.7 Done when, P1-FR-13: a writer appends to a file while it is read
// again and again into a real store. Every read that ends ReadDone stored
// exactly the file as its stat describes it: a prefix of what the writer
// wrote, as long as the stat's size. No read stores a torn version.
func TestReadFileConcurrentWriter(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	meta, err := store.OpenMeta(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer meta.Close()
	s, err := store.OpenObjectStore(ctx, meta, filepath.Join(dir, "packs", "00"), [16]byte{1}, store.DeriveKeys([store.MasterKeySize]byte{2}))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	put := func(r io.Reader) ([32]byte, error) { return s.PutReader(ctx, r) }

	root := t.TempDir()
	name := filepath.Join(root, "log")
	const total, block = 6 << 20, 32 << 10
	want := make([]byte, total)
	for i := range want {
		want[i] = byte(i*13 + i/4093)
	}
	if err := os.WriteFile(name, want[:block], 0o600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	writeErr := make(chan error, 1)
	go func() {
		defer wg.Done()
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			writeErr <- err
			return
		}
		defer f.Close()
		for off := block; off < total; off += block {
			if _, err := f.Write(want[off : off+block]); err != nil {
				writeErr <- err
				return
			}
			time.Sleep(200 * time.Microsecond)
		}
		writeErr <- nil
	}()

	check := func(res ReadResult) {
		t.Helper()
		var got bytes.Buffer
		if err := s.GetWriter(ctx, res.ID, &got); err != nil {
			t.Fatalf("GetWriter: %v", err)
		}
		if int64(got.Len()) != res.Stat.Size || !bytes.Equal(got.Bytes(), want[:got.Len()]) {
			t.Fatalf("stored %d bytes for a stat of size %d, want the first %d bytes written", got.Len(), res.Stat.Size, res.Stat.Size)
		}
	}
	counts := map[ReadStatus]int{}
	for writing := true; writing; {
		select {
		case err := <-writeErr:
			if err != nil {
				t.Fatal(err)
			}
			writing = false
		default:
		}
		res := mustReadFile(t, root, "log", put)
		counts[res.Status]++
		switch res.Status {
		case ReadDone:
			check(res)
		case ReadChanged:
		default:
			t.Fatalf("status %d during appends, want ReadDone or ReadChanged", res.Status)
		}
	}
	wg.Wait()
	res := mustReadFile(t, root, "log", put)
	if res.Status != ReadDone || res.Stat.Size != total {
		t.Fatalf("after the writer stopped: status %d, size %d, want ReadDone of %d bytes", res.Status, res.Stat.Size, total)
	}
	check(res)
	t.Logf("reads during appends: %d done, %d changed", counts[ReadDone], counts[ReadChanged])
}

// midChange is a reader that runs change once, after n bytes of r.
type midChange struct {
	r      io.Reader
	n      int
	change func()
}

func (m *midChange) Read(p []byte) (int, error) {
	if m.change != nil && m.n <= 0 {
		m.change()
		m.change = nil
	}
	if m.change != nil {
		p = p[:min(len(p), m.n)]
	}
	k, err := m.r.Read(p)
	m.n -= k
	return k, err
}

// PR #72 review nit 5: a torn read through the real PutReader stores no
// objects row, for a blob and for chunked content.
func TestReadFileChangedStoresNoRow(t *testing.T) {
	for _, size := range []int{256 << 10, 3 << 20} {
		ctx := t.Context()
		dir := t.TempDir()
		meta, err := store.OpenMeta(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		s, err := store.OpenObjectStore(ctx, meta, filepath.Join(dir, "packs", "00"), [16]byte{1}, store.DeriveKeys([store.MasterKeySize]byte{2}))
		if err != nil {
			t.Fatal(err)
		}
		root, _ := readTestFile(t, "f", size)
		name := filepath.Join(root, "f")
		waitCtimeTick(t, root, map[string]Stat{"f": diskStat(t, root, "f")})
		put := func(r io.Reader) ([32]byte, error) {
			return s.PutReader(ctx, &midChange{r: r, n: size / 2, change: func() {
				f, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND, 0)
				if err != nil {
					t.Error(err)
					return
				}
				defer f.Close()
				if _, err := f.Write([]byte("more")); err != nil {
					t.Error(err)
				}
			}})
		}
		res := mustReadFile(t, root, "f", put)
		if res.Status != ReadChanged {
			t.Fatalf("%d bytes: status %d, want ReadChanged", size, res.Status)
		}
		db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, store.MetaFileName)+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM objects`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		db.Close()
		if n != 0 {
			t.Fatalf("%d bytes: %d objects rows after a torn read, want 0", size, n)
		}
		s.Close()
		meta.Close()
	}
}
