package capture

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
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
	waitCoarsePast(t, diskStat(t, root, rel).CtimeNs)
	return root, content
}

// waitCoarsePast waits until the coarse clock is past ctime, so a read of
// a file changed at ctime is not racy (spec section 8).
func waitCoarsePast(t *testing.T, ctime int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for coarseNow() <= ctime {
		if time.Now().After(deadline) {
			t.Fatal("coarse clock did not pass the ctime")
		}
		time.Sleep(time.Millisecond)
	}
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

// T1.2.7: a file deleted or replaced during the read, or gone when the
// read starts, has vanished. A path that is there but is not a regular
// file (a link, a directory, a FIFO) is ReadNotRegular with its own stat,
// so the wiring gives a FIFO no missed marker (PR #99 review). Links are
// not followed, and a FIFO is not waited on.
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
	notRegular := []string{"d/link", "d/sub", "d/fifo"}
	for _, rel := range []string{"missing", "d/missing", "missing/f", "d/link", "dirlink/f", "d/sub", "d/fifo", "d/f/x"} {
		want := ReadVanished
		if slices.Contains(notRegular, rel) {
			want = ReadNotRegular
		}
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
				if r.err != nil || r.res.Status != want {
					t.Fatalf("status %d, error %v, want %d", r.res.Status, r.err, want)
				}
				if want == ReadNotRegular && r.res.Stat != diskStat(t, root, rel) {
					t.Fatalf("stat %+v, want the path's own %+v", r.res.Stat, diskStat(t, root, rel))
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
			// Longer than a coarse tick (4 ms on REF-WSL), so some reads
			// start a tick after the last append and are not racy.
			time.Sleep(10 * time.Millisecond)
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
		case ReadChanged, ReadRacy:
		default:
			t.Fatalf("status %d during appends, want ReadDone, ReadChanged or ReadRacy", res.Status)
		}
	}
	wg.Wait()
	waitCoarsePast(t, diskStat(t, root, "log").CtimeNs)
	res := mustReadFile(t, root, "log", put)
	if res.Status != ReadDone || res.Stat.Size != total {
		t.Fatalf("after the writer stopped: status %d, size %d, want ReadDone of %d bytes", res.Status, res.Stat.Size, total)
	}
	check(res)
	t.Logf("reads during appends: %d done, %d changed, %d racy", counts[ReadDone], counts[ReadChanged], counts[ReadRacy])
	if counts[ReadDone]+counts[ReadChanged] == 0 {
		t.Fatal("every read during the appends was racy: the test no longer reads while the file changes")
	}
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

// kernelBefore613 reports whether the running kernel predates multigrain
// timestamps (Linux 6.13), where ctime comes from the coarse clock.
func kernelBefore613(t *testing.T) (string, bool) {
	t.Helper()
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		t.Fatal(err)
	}
	rel := unix.ByteSliceToString(u.Release[:])
	var major, minor int
	if _, err := fmt.Sscanf(rel, "%d.%d", &major, &minor); err != nil {
		t.Fatalf("kernel release %q: %v", rel, err)
	}
	return rel, major < 6 || major == 6 && minor < 13
}

// PR #72, spec section 8 (racy timestamps), on the running kernel: the
// reader's sequence is a clock sample, then the stat it compares with,
// and a writer may write in between and after. Every second same-size
// write that leaves the stat equal must be flagged by the racy rule. On a
// kernel before 6.13 such writes happen: at least one in 2000 tries.
func TestRacyRuleOnThisKernel(t *testing.T) {
	name := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(name, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(name, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var res unix.Timespec
	if err := unix.ClockGetres(unix.CLOCK_REALTIME_COARSE, &res); err != nil {
		t.Fatal(err)
	}
	const tries = 2000
	equal, missed := 0, 0
	for i := range tries {
		if _, err := f.WriteAt([]byte{byte(i)}, 10); err != nil {
			t.Fatal(err)
		}
		sample := coarseNow()
		var a, b unix.Stat_t
		if err := unix.Fstat(int(f.Fd()), &a); err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte{byte(i + 1)}, 20); err != nil {
			t.Fatal(err)
		}
		if err := unix.Fstat(int(f.Fd()), &b); err != nil {
			t.Fatal(err)
		}
		if statOf(&a) == statOf(&b) {
			equal++
			if !racy(statOf(&a).CtimeNs, sample) {
				missed++
			}
		}
	}
	rel, old := kernelBefore613(t)
	t.Logf("kernel %s, coarse clock resolution %d ns: %d of %d second writes left the stat equal, %d of them not flagged racy",
		rel, res.Nano(), equal, tries, missed)
	if missed != 0 {
		t.Fatalf("kernel %s, coarse resolution %d ns: %d of %d stat-equal second writes (of %d tries) were not flagged racy",
			rel, res.Nano(), missed, equal, tries)
	}
	if old && equal == 0 {
		t.Fatalf("kernel %s predates multigrain timestamps, but no second write in %d tries left the stat equal", rel, tries)
	}
}

// simulateCoarse makes the reader see the timestamps of a kernel before
// 6.13 with a tick of tick: every stat's mtime and ctime, and the clock
// sample, are cut down to the tick.
func simulateCoarse(t *testing.T, tick int64) {
	t.Helper()
	oldNow, oldHook := coarseNow, readStatHook
	realNow := coarseNow
	coarseNow = func() int64 { n := realNow(); return n - n%tick }
	readStatHook = func(s *Stat) {
		s.MtimeNs -= s.MtimeNs % tick
		s.CtimeNs -= s.CtimeNs % tick
	}
	t.Cleanup(func() { coarseNow, readStatHook = oldNow, oldHook })
}

// PR #72, spec section 8: with coarse timestamps (simulated, a 50 ms
// tick so the test stays inside one), a same-size write in place during
// the read leaves the stat equal. The racy rule must keep ReadFile from
// returning ReadDone with that torn content.
func TestReadFileRacySimulated(t *testing.T) {
	const size, tick = 256 << 10, int64(50e6)
	for i := range 20 {
		root := t.TempDir()
		name := filepath.Join(root, "f")
		content := bytes.Repeat([]byte{'a'}, size)
		simulateCoarse(t, tick)
		if err := os.WriteFile(name, content, 0o600); err != nil {
			t.Fatal(err)
		}
		c := collect{n: size / 4, mid: func() {
			f, err := os.OpenFile(name, os.O_WRONLY, 0)
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			if _, err := f.WriteAt([]byte("XYZ"), size-10); err != nil {
				t.Error(err)
			}
		}}
		res := mustReadFile(t, root, "f", c.put)
		if res.Status == ReadDone {
			t.Fatalf("try %d: ReadDone after a same-size write in the same tick during the read; stored %d bytes, torn: %v",
				i, c.got.Len(), !bytes.Equal(c.got.Bytes(), content))
		}
		if res.Status != ReadRacy && res.Status != ReadChanged {
			t.Fatalf("try %d: status %d, want ReadRacy or ReadChanged", i, res.Status)
		}
	}
}

// PR #72, spec section 8: a racy read reads nothing, and the same file
// read again once the clock is past its ctime is ReadDone. This is what
// keeps racy reads from repeating for a file that does not change.
func TestReadFileRacyThenDone(t *testing.T) {
	root, content := readTestFile(t, "f", 70_000)
	ctime := diskStat(t, root, "f").CtimeNs
	old := coarseNow
	coarseNow = func() int64 { return ctime } // the read starts in the tick of the change
	var c collect
	res := mustReadFile(t, root, "f", c.put)
	coarseNow = old
	if res.Status != ReadRacy || c.got.Len() != 0 {
		t.Fatalf("status %d after reading %d bytes, want ReadRacy and nothing read", res.Status, c.got.Len())
	}
	var c2 collect
	if res := mustReadFile(t, root, "f", c2.put); res.Status != ReadDone || !bytes.Equal(c2.got.Bytes(), content) {
		t.Fatalf("second read: status %d, %d bytes, want ReadDone with the content", res.Status, c2.got.Len())
	}
}

// PR #72, spec section 8: a ctime less than 1 s after the clock sample is
// racy; more than 1 s after it, the wall clock stepped back and the rule
// is skipped, so a clock step cannot keep a file unread.
func TestReadFileRacyClockStep(t *testing.T) {
	root, content := readTestFile(t, "f", 70_000)
	ctime := diskStat(t, root, "f").CtimeNs
	old := coarseNow
	t.Cleanup(func() { coarseNow = old })
	for _, c := range []struct {
		behind int64
		want   ReadStatus
	}{
		{0, ReadRacy},
		{int64(500e6), ReadRacy},
		{int64(2e9), ReadDone},
	} {
		coarseNow = func() int64 { return ctime - c.behind }
		var got collect
		res := mustReadFile(t, root, "f", got.put)
		if res.Status != c.want {
			t.Fatalf("clock %d ns behind the ctime: status %d, want %d", c.behind, res.Status, c.want)
		}
		if c.want == ReadDone && !bytes.Equal(got.got.Bytes(), content) {
			t.Fatalf("clock %d ns behind: read %d bytes, want the content", c.behind, got.got.Len())
		}
	}
}

// T1.2.18 (issue #102, P1-FR-15): a read held before it opens its file,
// whose path another regular file is renamed over meanwhile, reads the new
// file. The change the read was started for was never read: it gets a
// missed marker, and the latest version of the path is the content of the
// new file. A read that ended before the rename read the old file: the
// change was stored and gets no marker. The rename comes from a temp file
// the scheduler does not know, from one with a durable version (landFile),
// and from outside the workspace (a moved-to alone).
func TestReadRacedByRenameOver(t *testing.T) {
	for _, src := range []struct {
		name string
		prep func(h *sched) // after new.tmp is written
		feed func(h *sched) // the events of the rename
		want []Work         // what the events offer
	}{
		{"unknown temp", nil, func(h *sched) { h.renameOver("a") }, nil},
		{
			"known temp",
			func(h *sched) { h.durable("new.tmp", 5) },
			func(h *sched) {
				h.move(OpMovedFrom, "new.tmp", false, 7)
				h.move(OpMovedTo, "a", false, 7)
			},
			[]Work{tomb("new.tmp", 5)},
		},
		{"moved in from outside", nil, func(h *sched) { h.move(OpMovedTo, "a", false, 9) }, nil},
	} {
		for _, c := range []struct {
			name  string
			held  bool   // the read opens the file after the rename
			first string // what the read the change went out for reads
		}{
			{"held before open", true, "new"},
			{"read before the rename", false, "old"},
		} {
			t.Run(src.name+"/"+c.name, func(t *testing.T) {
				h := newSched(t)
				contents := map[int64]string{}
				readAs := func(v int64) Result {
					t.Helper()
					var got collect
					waitCoarsePast(t, diskStat(t, h.root, "a").CtimeNs)
					res := mustReadFile(t, h.root, "a", got.put)
					if res.Status != ReadDone {
						t.Fatalf("read status %d, want ReadDone", res.Status)
					}
					contents[v] = got.got.String()
					return durableResult(res.Stat, v)
				}
				put(t, h.root, "a", "old")
				h.ev(OpModify, "a")
				at := h.clock.now()
				h.after(settleDelay)
				h.want(read("a"))

				var r Result
				if !c.held {
					r = readAs(1)
				}
				h.clock.add(10 * time.Millisecond)
				put(t, h.root, "new.tmp", "new")
				if src.prep != nil {
					src.prep(h)
				}
				if err := os.Rename(filepath.Join(h.root, "new.tmp"), filepath.Join(h.root, "a")); err != nil {
					t.Fatal(err)
				}
				src.feed(h)
				h.want(src.want...)
				if c.held {
					r = readAs(1) // the read is released
				}
				if contents[1] != c.first {
					t.Fatalf("the read read %q, want %q", contents[1], c.first)
				}
				h.s.Complete(read("a"), r)
				if c.held {
					h.want(missed("a", at))
				} else {
					h.want()
				}

				h.after(settleDelay)
				h.want(read("a"))
				h.s.Complete(read("a"), readAs(2))
				h.want()
				e, ok := h.tab.Lookup("a")
				if !ok || contents[e.Version] != "new" {
					t.Errorf("latest version of a = %d (%q), want the new file's content", e.Version, contents[e.Version])
				}
				if ino := diskStat(t, h.root, "a").Inode; e.Stat.Inode != ino {
					t.Errorf("latest stat of a has inode %d, want %d (the new file)", e.Stat.Inode, ino)
				}
			})
		}
	}
}
