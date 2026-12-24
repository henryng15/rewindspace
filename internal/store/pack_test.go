package store

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zeebo/blake3"
)

var (
	testStoreID  = [16]byte(seqBytes(0xa0, 16))
	otherStoreID = [16]byte(seqBytes(0xb0, 16))
)

// detBytes returns n pseudo-random bytes that depend only on seed.
func detBytes(seed uint64, n int) []byte {
	var s [32]byte
	binary.LittleEndian.PutUint64(s[:], seed)
	b := make([]byte, n)
	_, _ = rand.NewChaCha8(s).Read(b)
	return b
}

func idFor(i int) [32]byte {
	var id [32]byte
	binary.LittleEndian.PutUint64(id[:], uint64(i))
	id[31] = 0x5a
	return id
}

// plainFor is the plaintext of test record i: some compress, some do not.
func plainFor(i int) []byte {
	n := 1 + (i*7919)%3000
	if i%3 == 0 {
		return compressible(n)
	}
	return detBytes(uint64(i), n)
}

// wantHeader builds a pack header from the layout in
// docs/02-architecture.md section 4.1, independently of the writer.
func wantHeader(storeID [16]byte, seq uint64) []byte {
	b := []byte("RWSP")
	b = append(b, 1)
	b = append(b, storeID[:]...)
	return binary.LittleEndian.AppendUint64(b, seq)
}

// wantFooter builds the footer of a sealed pack whose bytes before the
// footer are body.
func wantFooter(body []byte, count uint64) []byte {
	f := []byte("RWSF")
	f = binary.LittleEndian.AppendUint64(f, count)
	h := blake3.New()
	h.Write(body)
	h.Write(f)
	return h.Sum(f)
}

type appended struct {
	off int64
	rec []byte
}

func mustCreate(t testing.TB, dir string, seq uint64) *PackWriter {
	t.Helper()
	w, err := CreatePack(dir, testStoreID, seq)
	if err != nil {
		t.Fatalf("CreatePack: %v", err)
	}
	return w
}

// appendRecords appends records from..from+n-1 and syncs.
func appendRecords(t testing.TB, w *PackWriter, c *RecordCodec, from, n int) []appended {
	t.Helper()
	var out []appended
	for i := from; i < from+n; i++ {
		rec := mustEncode(t, c, KindBlob, idFor(i), plainFor(i))
		before := w.Size()
		off, got, err := w.Append(rec)
		if err != nil {
			t.Fatalf("Append record %d: %v", i, err)
		}
		if off != before || got != len(rec) || w.Size() != before+int64(len(rec)) {
			t.Fatalf("Append record %d: offset %d length %d size %d, want offset %d length %d", i, off, got, w.Size(), before, len(rec))
		}
		out = append(out, appended{off, rec})
	}
	if err := w.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	return out
}

func mustReader(t testing.TB, path string) *PackReader {
	t.Helper()
	r, err := OpenPackReader(path, testStoreID)
	if err != nil {
		t.Fatalf("OpenPackReader: %v", err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func readFile(t testing.TB, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func fileSize(t testing.TB, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// checkRecords reads every record of the pack at path with Records and
// ReadRecord, decodes it and checks it is record i, for i from 0. It
// returns the number of records and the offset after the last one.
func checkRecords(t testing.TB, c *RecordCodec, path string) (int, int64) {
	t.Helper()
	r := mustReader(t, path)
	i, end := 0, int64(PackHeaderSize)
	for e, err := range r.Records() {
		if err != nil {
			t.Fatalf("Records, after %d records: %v", i, err)
		}
		if e.Offset != end {
			t.Fatalf("record %d at offset %d, want %d", i, e.Offset, end)
		}
		h, plain, err := c.Decode(e.Raw)
		if err != nil {
			t.Fatalf("record %d at offset %d: %v", i, e.Offset, err)
		}
		if h != e.Header || h.ObjectID != idFor(i) || !bytes.Equal(plain, plainFor(i)) {
			t.Fatalf("record %d at offset %d holds the wrong object", i, e.Offset)
		}
		raw, err := r.ReadRecord(e.Offset)
		if err != nil || !bytes.Equal(raw, e.Raw) {
			t.Fatalf("ReadRecord(%d): %v, same bytes %v", e.Offset, err, bytes.Equal(raw, e.Raw))
		}
		end = e.Offset + int64(len(e.Raw))
		i++
	}
	return i, end
}

func TestPackFileName(t *testing.T) {
	for _, tc := range []struct {
		seq    uint64
		sealed bool
		want   string
	}{
		{1, false, "0000000001.pack.open"},
		{1, true, "0000000001.pack"},
		{1234567890, true, "1234567890.pack"},
	} {
		if got := PackFileName(tc.seq, tc.sealed); got != tc.want {
			t.Errorf("PackFileName(%d, %v) = %q, want %q", tc.seq, tc.sealed, got, tc.want)
		}
	}
}

func TestCreatePackLayoutAndModes(t *testing.T) {
	ws := t.TempDir()
	dir := filepath.Join(ws, "packs", "00")
	w := mustCreate(t, dir, 7)
	defer w.Close()

	path := filepath.Join(dir, "0000000007.pack.open")
	if w.Path() != path || w.Seq() != 7 || w.Count() != 0 || w.Sealed() {
		t.Fatalf("new pack: path %q seq %d count %d sealed %v", w.Path(), w.Seq(), w.Count(), w.Sealed())
	}
	for _, d := range []string{filepath.Join(ws, "packs"), dir} {
		if m := mode(t, d); m != 0o700 {
			t.Errorf("%s: mode %o, want 700", d, m)
		}
	}
	if m := mode(t, path); m != 0o600 {
		t.Errorf("open pack mode %o, want 600", m)
	}
	if got := readFile(t, path); !bytes.Equal(got, wantHeader(testStoreID, 7)) || w.Size() != PackHeaderSize {
		t.Fatalf("new pack holds %x (size %d), want header %x", got, w.Size(), wantHeader(testStoreID, 7))
	}
	if _, err := CreatePack(dir, testStoreID, 7); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("second CreatePack of the same sequence: %v, want fs.ErrExist", err)
	}
}

func TestPackRoundTripAcrossSeal(t *testing.T) {
	c := mustCodec(t, testKey)
	dir := t.TempDir()
	w := mustCreate(t, dir, 1)
	defer w.Close()
	recs := appendRecords(t, w, c, 0, 300)
	openPath := w.Path()

	// The open pack is readable while it still takes appends.
	if n, end := checkRecords(t, c, openPath); n != 300 || end != w.Size() {
		t.Fatalf("open pack: %d records ending at %d, want 300 ending at %d", n, end, w.Size())
	}
	before := readFile(t, openPath)

	if err := w.Seal(); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	sealedPath := filepath.Join(dir, "0000000001.pack")
	if !w.Sealed() || w.Path() != sealedPath {
		t.Fatalf("after Seal: sealed %v path %q", w.Sealed(), w.Path())
	}
	if _, err := os.Stat(openPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("open pack still present after Seal: %v", err)
	}
	got := readFile(t, sealedPath)
	want := append(before, wantFooter(before, 300)...)
	if !bytes.Equal(got, want) {
		t.Fatalf("sealed pack is %d bytes and differs from records plus footer (%d bytes)", len(got), len(want))
	}
	if w.Size() != int64(len(want)) {
		t.Fatalf("Size %d after Seal, want %d", w.Size(), len(want))
	}

	r := mustReader(t, sealedPath)
	if !r.Sealed() || r.Seq() != 1 || r.Count() != 300 {
		t.Fatalf("reader: sealed %v seq %d count %d", r.Sealed(), r.Seq(), r.Count())
	}
	if err := r.Verify(); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if n, end := checkRecords(t, c, sealedPath); n != 300 || end != int64(len(before)) {
		t.Fatalf("sealed pack: %d records ending at %d, want 300 ending at %d", n, end, len(before))
	}
	for i, a := range recs {
		raw, err := r.ReadRecord(a.off)
		if err != nil || !bytes.Equal(raw, a.rec) {
			t.Fatalf("ReadRecord record %d: %v", i, err)
		}
	}
	for _, off := range []int64{0, PackHeaderSize - 1, recs[1].off + 1, int64(len(before)), int64(len(got))} {
		if raw, err := r.ReadRecord(off); err == nil {
			t.Errorf("ReadRecord(%d) returned %d bytes, want an error", off, len(raw))
		}
	}
}

func TestPackSealsAtSizeLimit(t *testing.T) {
	defer func(old int64) { MaxPackSize = old }(MaxPackSize)
	c := mustCodec(t, testKey)
	plain := func(i int) []byte { return detBytes(uint64(1000+i), 100) }
	recSize := RecordHeaderSize + 100 + RecordTagSize
	MaxPackSize = int64(PackHeaderSize + 5*recSize + PackFooterSize)

	dir := t.TempDir()
	w := mustCreate(t, dir, 1)
	defer w.Close()
	for i := range 5 {
		if _, _, err := w.Append(mustEncode(t, c, KindChunk, idFor(i), plain(i))); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
	}
	if w.Sealed() {
		t.Fatal("pack sealed before a record failed to fit")
	}
	sixth := mustEncode(t, c, KindChunk, idFor(5), plain(5))
	if _, _, err := w.Append(sixth); !errors.Is(err, ErrPackFull) {
		t.Fatalf("Append past the limit: %v, want ErrPackFull", err)
	}
	if !w.Sealed() || w.Count() != 5 {
		t.Fatalf("full pack: sealed %v count %d, want sealed with 5", w.Sealed(), w.Count())
	}
	if got := fileSize(t, w.Path()); got != MaxPackSize {
		t.Fatalf("sealed pack is %d bytes, want exactly the limit %d", got, MaxPackSize)
	}
	if err := mustReader(t, w.Path()).Verify(); err != nil {
		t.Fatalf("Verify full pack: %v", err)
	}
	if _, _, err := w.Append(sixth); !errors.Is(err, ErrPackSealed) {
		t.Fatalf("Append to the sealed full pack: %v, want ErrPackSealed", err)
	}

	// The record that did not fit goes into the next pack.
	w2 := mustCreate(t, dir, 2)
	defer w2.Close()
	if off, _, err := w2.Append(sixth); err != nil || off != PackHeaderSize {
		t.Fatalf("Append to the next pack: offset %d, %v", off, err)
	}

	// A record larger than the limit still fits into an empty pack, alone.
	big := mustEncode(t, c, KindBlob, idFor(9), detBytes(9, int(MaxPackSize)))
	w3 := mustCreate(t, dir, 3)
	defer w3.Close()
	if _, _, err := w3.Append(big); err != nil {
		t.Fatalf("Append an oversized record to an empty pack: %v", err)
	}
	if _, _, err := w3.Append(sixth); !errors.Is(err, ErrPackFull) || !w3.Sealed() || w3.Count() != 1 {
		t.Fatalf("Append after an oversized record: %v, sealed %v, count %d", err, w3.Sealed(), w3.Count())
	}
}

func TestSealedPackIsImmutable(t *testing.T) {
	c := mustCodec(t, testKey)
	dir := filepath.Join(t.TempDir(), "packs")
	w := mustCreate(t, dir, 1)
	defer w.Close()
	appendRecords(t, w, c, 0, 10)
	if err := w.Seal(); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	path := w.Path()
	before := readFile(t, path)

	if m := mode(t, path); m != 0o400 {
		t.Fatalf("sealed pack mode %o, want 400", m)
	}
	if m := mode(t, dir); m != 0o700 {
		t.Fatalf("pack directory mode %o, want 700", m)
	}
	if _, _, err := w.Append(mustEncode(t, c, KindBlob, idFor(10), plainFor(10))); !errors.Is(err, ErrPackSealed) {
		t.Fatalf("Append after Seal: %v, want ErrPackSealed", err)
	}
	if err := w.Seal(); err != nil {
		t.Fatalf("second Seal: %v, want nil", err)
	}
	if err := w.Sync(); err != nil {
		t.Fatalf("Sync after Seal: %v", err)
	}
	if _, err := OpenPackWriter(path, testStoreID); !errors.Is(err, ErrPackSealed) {
		t.Fatalf("OpenPackWriter on a sealed pack: %v, want ErrPackSealed", err)
	}
	if os.Geteuid() != 0 {
		if f, err := os.OpenFile(path, os.O_WRONLY, 0); !errors.Is(err, fs.ErrPermission) {
			if f != nil {
				f.Close()
			}
			t.Fatalf("opening the sealed pack for writing: %v, want permission denied", err)
		}
	}
	if !bytes.Equal(readFile(t, path), before) {
		t.Fatal("sealed pack changed")
	}
}

// sealedPack writes a sealed pack of n test records and returns its path
// and bytes.
func sealedPack(t testing.TB, c *RecordCodec, dir string, n int) (string, []byte) {
	t.Helper()
	w := mustCreate(t, dir, 1)
	defer w.Close()
	appendRecords(t, w, c, 0, n)
	if err := w.Seal(); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	return w.Path(), readFile(t, w.Path())
}

// writePack writes b as a pack file named name in a new directory, with
// the given mode.
func writePack(t testing.TB, name string, b []byte, perm fs.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatal(err)
	}
	return path
}

// sealedErr opens the sealed pack at path and verifies it, returning the
// first error.
func sealedErr(path string) error {
	r, err := OpenPackReader(path, testStoreID)
	if err != nil {
		return err
	}
	defer r.Close()
	return r.Verify()
}

func TestSealedPackTamperRejected(t *testing.T) {
	c := mustCodec(t, testKey)
	_, good := sealedPack(t, c, t.TempDir(), 10)
	footer := len(good) - PackFooterSize
	flip := func(i int) []byte {
		b := bytes.Clone(good)
		b[i] ^= 0x01
		return b
	}
	recount := bytes.Clone(good[:footer])
	recount = append(recount, wantFooter(recount, 9)...)

	cases := map[string][]byte{
		"record payload byte":            flip(PackHeaderSize + RecordHeaderSize + 1),
		"record tag byte":                flip(footer - 1),
		"footer magic":                   flip(footer),
		"footer count":                   flip(footer + 4),
		"footer hash":                    flip(len(good) - 1),
		"count off by one, hash matches": recount,
		"last byte cut":                  good[:len(good)-1],
		"footer cut":                     good[:footer],
		"byte appended":                  append(bytes.Clone(good), 0),
	}
	for name, b := range cases {
		t.Run(name, func(t *testing.T) {
			path := writePack(t, "0000000001.pack", b, 0o400)
			if err := sealedErr(path); !errors.Is(err, ErrPackCorrupt) {
				t.Fatalf("tampered sealed pack: %v, want ErrPackCorrupt", err)
			}
			if _, err := OpenPackWriter(path, testStoreID); !errors.Is(err, ErrPackSealed) {
				t.Fatalf("OpenPackWriter: %v, want ErrPackSealed", err)
			}
			if !bytes.Equal(readFile(t, path), b) {
				t.Fatal("tampered sealed pack was changed")
			}
		})
	}
	if err := sealedErr(writePack(t, "0000000001.pack", good, 0o400)); err != nil {
		t.Fatalf("untampered copy: %v", err)
	}
}

func TestOpenPackRecoveryTruncatesTornTail(t *testing.T) {
	c := mustCodec(t, testKey)
	w := mustCreate(t, t.TempDir(), 1)
	recs := appendRecords(t, w, c, 0, 8)
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	full := readFile(t, w.Path())
	last := recs[len(recs)-1].off
	name := PackFileName(1, false)

	// recoverTo opens b as an open pack and checks recovery keeps exactly
	// n records ending at end. With extend it also appends and seals, which
	// costs several fsyncs, so the every-byte loops do it for a sample.
	recoverTo := func(t *testing.T, b []byte, n int, end int64, extend bool) {
		t.Helper()
		path := writePack(t, name, b, 0o600)
		w, err := OpenPackWriter(path, testStoreID)
		if err != nil {
			t.Fatalf("OpenPackWriter: %v", err)
		}
		defer w.Close()
		if int(w.Count()) != n || w.Size() != end || w.Sealed() {
			t.Fatalf("recovered count %d size %d sealed %v, want %d records ending at %d", w.Count(), w.Size(), w.Sealed(), n, end)
		}
		if wantCut := max(int64(len(b))-end, 0); w.TornBytes() != wantCut {
			t.Fatalf("TornBytes %d, want %d", w.TornBytes(), wantCut)
		}
		if got := fileSize(t, path); got != end {
			t.Fatalf("file is %d bytes after recovery, want %d", got, end)
		}
		if got, gotEnd := checkRecords(t, c, path); got != n || gotEnd != end {
			t.Fatalf("after recovery: %d records ending at %d", got, gotEnd)
		}
		if !extend {
			return
		}
		// The recovered pack takes appends and seals with a valid footer.
		appendRecords(t, w, c, n, 1)
		if err := w.Seal(); err != nil {
			t.Fatalf("Seal after recovery: %v", err)
		}
		if err := sealedErr(w.Path()); err != nil {
			t.Fatalf("Verify after recovery: %v", err)
		}
	}

	t.Run("every cut inside the last record", func(t *testing.T) {
		for cut := last; cut < int64(len(full)); cut++ {
			recoverTo(t, full[:cut], 7, last, cut%97 == 0 || cut == last)
		}
	})
	t.Run("complete pack kept", func(t *testing.T) {
		recoverTo(t, full, 8, int64(len(full)), true)
	})
	t.Run("every cut inside the header", func(t *testing.T) {
		for cut := range PackHeaderSize {
			recoverTo(t, full[:cut], 0, PackHeaderSize, cut%7 == 0)
		}
	})
	garbage := map[string][]byte{
		"zeros":                 make([]byte, 200),
		"random bytes":          detBytes(77, 200),
		"record header alone":   full[recs[0].off : recs[0].off+RecordHeaderSize],
		"footer of a lost seal": wantFooter(full, 8),
	}
	for gname, g := range garbage {
		t.Run("tail of "+gname, func(t *testing.T) {
			recoverTo(t, append(bytes.Clone(full), g...), 8, int64(len(full)), true)
		})
	}
}

// TestOpenPackRecoveryRefusesCorruptMiddle: a bad record with a valid
// record after it is corruption, not a torn tail. Recovery reports it and
// keeps every byte (PR #25 review, blocking 1).
func TestOpenPackRecoveryRefusesCorruptMiddle(t *testing.T) {
	c := mustCodec(t, testKey)
	w := mustCreate(t, t.TempDir(), 1)
	recs := appendRecords(t, w, c, 0, 8)
	w.Close()
	full := readFile(t, w.Path())
	r3 := recs[3].off
	edit := func(f func(b []byte)) []byte {
		b := bytes.Clone(full)
		f(b)
		return b
	}
	storedLen := func(b []byte, v uint32) { binary.LittleEndian.PutUint32(b[r3+46:], v) }
	cases := map[string][]byte{
		"bad magic":        edit(func(b []byte) { b[r3] ^= 0xff }),
		"unknown flag bit": edit(func(b []byte) { b[r3+50] |= 0x80 }),
		"length points inside a record": edit(func(b []byte) {
			storedLen(b, binary.LittleEndian.Uint32(b[r3+46:])+1000)
		}),
		"length points past the end":   edit(func(b []byte) { storedLen(b, 1<<30) }),
		"zeroed record, torn after it": edit(func(b []byte) { clear(b[r3:recs[4].off]) })[:len(full)-10],
	}
	for name, b := range cases {
		t.Run(name, func(t *testing.T) {
			path := writePack(t, PackFileName(1, false), b, 0o600)
			w, err := OpenPackWriter(path, testStoreID)
			if !errors.Is(err, ErrPackCorrupt) {
				if err == nil {
					w.Close()
					t.Fatalf("OpenPackWriter recovered %d records and cut %d bytes, want ErrPackCorrupt", w.Count(), w.TornBytes())
				}
				t.Fatalf("OpenPackWriter: %v, want ErrPackCorrupt", err)
			}
			if !bytes.Equal(readFile(t, path), b) {
				t.Fatal("corrupt open pack was changed")
			}
		})
	}
}

// TestSealedPackNeverReplaced: reusing the sequence of a sealed pack must
// not overwrite it (PR #25 review, blocking 2).
func TestSealedPackNeverReplaced(t *testing.T) {
	c := mustCodec(t, testKey)
	dir := t.TempDir()
	sealed, good := sealedPack(t, c, dir, 5)
	openName := filepath.Join(dir, PackFileName(1, false))
	unchanged := func(t *testing.T) {
		t.Helper()
		if !bytes.Equal(readFile(t, sealed), good) {
			t.Fatal("sealed pack was changed")
		}
	}

	t.Run("CreatePack of a sealed sequence", func(t *testing.T) {
		if w, err := CreatePack(dir, testStoreID, 1); !errors.Is(err, fs.ErrExist) {
			if err == nil {
				w.Close()
			}
			t.Fatalf("CreatePack: %v, want fs.ErrExist", err)
		}
		if _, err := os.Stat(openName); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("CreatePack left an open pack: %v", err)
		}
		unchanged(t)
	})

	// An open pack of the same sequence next to the sealed one, as a buggy
	// caller or a restored backup could leave it.
	other := t.TempDir()
	ow := mustCreate(t, other, 1)
	appendRecords(t, ow, c, 100, 1)
	ow.Close()
	openBytes := readFile(t, ow.Path())

	t.Run("Seal onto a sealed pack", func(t *testing.T) {
		if err := os.WriteFile(openName, openBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(openName)
		w, err := OpenPackWriter(openName, testStoreID)
		if err != nil {
			t.Fatalf("OpenPackWriter: %v", err)
		}
		defer w.Close()
		if err := w.Seal(); !errors.Is(err, fs.ErrExist) {
			t.Fatalf("Seal: %v, want fs.ErrExist", err)
		}
		unchanged(t)
		if _, err := os.Stat(openName); err != nil {
			t.Fatalf("open pack gone after a refused seal: %v", err)
		}
	})

	t.Run("finish a seal onto a sealed pack", func(t *testing.T) {
		// Another sealed pack 1, read-only under the open name: a seal that
		// stopped before its rename.
		_, otherSealed := sealedPack(t, c, t.TempDir(), 3)
		if err := os.WriteFile(openName, otherSealed, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(openName, 0o400); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(openName)
		before := readFile(t, openName)
		if _, err := OpenPackWriter(openName, testStoreID); !errors.Is(err, fs.ErrExist) {
			t.Fatalf("OpenPackWriter: %v, want fs.ErrExist", err)
		}
		unchanged(t)
		if !bytes.Equal(readFile(t, openName), before) {
			t.Fatal("read-only open pack was changed")
		}
	})

	t.Run("finish a seal that linked but did not unlink", func(t *testing.T) {
		if err := os.Link(sealed, openName); err != nil {
			t.Fatal(err)
		}
		w, err := OpenPackWriter(openName, testStoreID)
		if err != nil {
			t.Fatalf("OpenPackWriter: %v", err)
		}
		defer w.Close()
		if !w.Sealed() || w.Path() != sealed {
			t.Fatalf("sealed %v path %q, want the sealed pack", w.Sealed(), w.Path())
		}
		if _, err := os.Stat(openName); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("open name still present: %v", err)
		}
		unchanged(t)
	})
}

func TestOpenPackRecoveryFinishesInterruptedSeal(t *testing.T) {
	c := mustCodec(t, testKey)
	_, good := sealedPack(t, c, t.TempDir(), 6)

	// The seal made the file read-only, then the process died before the
	// rename: the pack still has its open name.
	path := writePack(t, PackFileName(1, false), good, 0o400)
	w, err := OpenPackWriter(path, testStoreID)
	if err != nil {
		t.Fatalf("OpenPackWriter: %v", err)
	}
	defer w.Close()
	want := filepath.Join(filepath.Dir(path), PackFileName(1, true))
	if !w.Sealed() || w.Path() != want || w.Count() != 6 {
		t.Fatalf("finished seal: sealed %v path %q count %d", w.Sealed(), w.Path(), w.Count())
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("open name still present: %v", err)
	}
	if !bytes.Equal(readFile(t, want), good) || mode(t, want) != 0o400 {
		t.Fatal("finished seal changed the pack")
	}

	t.Run("bad footer is reported, not truncated", func(t *testing.T) {
		b := bytes.Clone(good)
		b[PackHeaderSize+RecordHeaderSize+2] ^= 0x01
		path := writePack(t, PackFileName(1, false), b, 0o400)
		if _, err := OpenPackWriter(path, testStoreID); !errors.Is(err, ErrPackCorrupt) {
			t.Fatalf("OpenPackWriter: %v, want ErrPackCorrupt", err)
		}
		if !bytes.Equal(readFile(t, path), b) {
			t.Fatal("corrupt read-only open pack was changed")
		}
	})
}

func TestPackHeaderRejected(t *testing.T) {
	c := mustCodec(t, testKey)
	w := mustCreate(t, t.TempDir(), 1)
	appendRecords(t, w, c, 0, 3)
	w.Close()
	good := readFile(t, w.Path())
	set := func(i int, v byte) []byte {
		b := bytes.Clone(good)
		b[i] = v
		return b
	}

	cases := []struct {
		name    string
		file    string
		b       []byte
		storeID [16]byte
		want    error
	}{
		{"wrong magic", PackFileName(1, false), set(0, 'X'), testStoreID, ErrPackHeader},
		{"wrong version", PackFileName(1, false), set(4, 2), testStoreID, ErrPackHeader},
		{"wrong store id", PackFileName(1, false), good, otherStoreID, ErrPackStoreID},
		{"sequence differs from the name", PackFileName(2, false), good, testStoreID, ErrPackHeader},
		{"short file that is not a header prefix", PackFileName(1, false), []byte("XXXXXXXXXX"), testStoreID, ErrPackHeader},
		{"short file of another store", PackFileName(1, false), wantHeader(otherStoreID, 1)[:20], testStoreID, ErrPackHeader},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writePack(t, tc.file, tc.b, 0o600)
			if _, err := OpenPackWriter(path, tc.storeID); !errors.Is(err, tc.want) {
				t.Fatalf("OpenPackWriter: %v, want %v", err, tc.want)
			}
			if _, err := OpenPackReader(path, tc.storeID); !errors.Is(err, tc.want) {
				t.Fatalf("OpenPackReader: %v, want %v", err, tc.want)
			}
			if !bytes.Equal(readFile(t, path), tc.b) {
				t.Fatal("rejected pack was changed")
			}
		})
	}

	t.Run("sealed pack of another store", func(t *testing.T) {
		path, _ := sealedPack(t, c, t.TempDir(), 2)
		if _, err := OpenPackReader(path, otherStoreID); !errors.Is(err, ErrPackStoreID) {
			t.Fatalf("OpenPackReader: %v, want ErrPackStoreID", err)
		}
	})
	t.Run("bad file names", func(t *testing.T) {
		for _, name := range []string{"pack.open", "x1.pack.open", "0000000001.pak", "-1.pack", "1.pack.open", "01.pack.open", "1.pack", "+000000001.pack.open", "00000000001.pack.open"} {
			path := writePack(t, name, good, 0o600)
			if _, err := OpenPackWriter(path, testStoreID); err == nil {
				t.Errorf("OpenPackWriter(%q) accepted a bad name", name)
			}
			if _, err := OpenPackReader(path, testStoreID); err == nil {
				t.Errorf("OpenPackReader(%q) accepted a bad name", name)
			}
		}
	})
}

func TestPackAppendRejectsBadRecord(t *testing.T) {
	c := mustCodec(t, testKey)
	w := mustCreate(t, t.TempDir(), 1)
	defer w.Close()
	rec := mustEncode(t, c, KindBlob, idFor(0), plainFor(0))
	for name, b := range map[string][]byte{
		"not a record":     []byte("hello"),
		"cut record":       rec[:len(rec)-1],
		"trailing byte":    append(bytes.Clone(rec), 0),
		"two records":      append(bytes.Clone(rec), rec...),
		"unknown kind":     func() []byte { b := bytes.Clone(rec); b[5] = 9; return b }(),
		"empty":            nil,
		"header only":      rec[:RecordHeaderSize],
		"wrong magic":      func() []byte { b := bytes.Clone(rec); b[0] = 'X'; return b }(),
		"unknown version":  func() []byte { b := bytes.Clone(rec); b[4] = 2; return b }(),
		"unencrypted flag": func() []byte { b := bytes.Clone(rec); b[50] = 0; return b }(),
	} {
		if _, _, err := w.Append(b); err == nil {
			t.Errorf("%s: Append accepted it", name)
		}
	}
	if w.Size() != PackHeaderSize || w.Count() != 0 || fileSize(t, w.Path()) != PackHeaderSize {
		t.Fatalf("rejected appends changed the pack: size %d count %d", w.Size(), w.Count())
	}
}

const crashChildEnv = "RWS_PACK_CRASH_DIR"

// crashPlain is the plaintext of record i in the crash test: up to 256
// KiB, incompressible, so a write takes long enough for a kill to land in
// it.
func crashPlain(i int) []byte { return detBytes(uint64(i)+1<<32, 1+(i*7919)%(256<<10)) }

// crashBatch is how many records the child encodes before it starts
// appending, so its loop spends its time in write and fsync.
const crashBatch = 160

// TestPackCrashChild is the helper process of TestPackCrashKill: it opens
// or creates pack 1 and appends records until it is killed, printing the
// record count after each Sync.
func TestPackCrashChild(t *testing.T) {
	dir := os.Getenv(crashChildEnv)
	if dir == "" {
		t.Skip("helper process for TestPackCrashKill")
	}
	fail := func(err error) {
		fmt.Println("error", err)
		os.Exit(2)
	}
	c := mustCodec(t, testKey)
	path := filepath.Join(dir, PackFileName(1, false))
	var w *PackWriter
	var err error
	if _, statErr := os.Stat(path); statErr == nil {
		w, err = OpenPackWriter(path, testStoreID)
	} else {
		w, err = CreatePack(dir, testStoreID, 1)
	}
	if err != nil {
		fail(err)
	}
	first := int(w.Count())
	recs := make([][]byte, crashBatch)
	for j := range recs {
		if recs[j], err = c.Encode(KindBlob, idFor(first+j), crashPlain(first+j)); err != nil {
			fail(err)
		}
	}
	fmt.Println("ready")
	for j, rec := range recs {
		i := first + j
		if _, _, err := w.Append(rec); err != nil {
			fail(err)
		}
		if i%4 == 3 {
			if err := w.Sync(); err != nil {
				fail(err)
			}
			fmt.Printf("synced %d\n", i+1)
		}
	}
	fail(errors.New("out of records"))
}

// TestPackCrashKill is the T1.1.2 crash test: a child process appends in a
// loop and is killed with SIGKILL; reopening the pack keeps a valid prefix
// that holds every synced record and ends with a complete record.
func TestPackCrashKill(t *testing.T) {
	c := mustCodec(t, testKey)
	rng := rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 1))
	var dir, path string
	synced, torn := 0, 0
	// At least 8 kills; while none has torn a record, keep going up to 24.
	// Whether a kill lands inside a write is timing, so no torn tail at all
	// is logged, not failed: the every-byte cut test covers the logic.
	round := 0
	for ; round < 8 || (torn == 0 && round < 24); round++ {
		if round%8 == 0 { // a fresh pack, well below MaxPackSize
			dir = t.TempDir()
			path = filepath.Join(dir, PackFileName(1, false))
			synced = 0
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestPackCrashChild$", "-test.count=1")
		cmd.Env = append(os.Environ(), crashChildEnv+"="+dir)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		target := synced + 8 + rng.IntN(24)
		sc := bufio.NewScanner(out)
		var lines []string
		for synced < target && sc.Scan() {
			line := sc.Text()
			lines = append(lines, line)
			if v, ok := strings.CutPrefix(line, "synced "); ok {
				if synced, err = strconv.Atoi(v); err != nil {
					t.Fatal(err)
				}
			}
		}
		if synced < target {
			cmd.Process.Kill()
			cmd.Wait()
			t.Fatalf("round %d: child stopped at %d synced records: %q %s", round, synced, lines, stderr.String())
		}
		time.Sleep(time.Duration(rng.IntN(2000)) * time.Microsecond)
		if err := cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		cmd.Wait()

		before := fileSize(t, path)
		w, err := OpenPackWriter(path, testStoreID)
		if err != nil {
			t.Fatalf("round %d: OpenPackWriter after kill: %v", round, err)
		}
		count, size, cut := int(w.Count()), w.Size(), w.TornBytes()
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if count < synced {
			t.Fatalf("round %d: %d records after recovery, %d were synced", round, count, synced)
		}
		r := mustReader(t, path)
		i, end := 0, int64(PackHeaderSize)
		for e, err := range r.Records() {
			if err != nil {
				t.Fatalf("round %d: record %d: %v", round, i, err)
			}
			h, plain, err := c.Decode(e.Raw)
			if err != nil || h.ObjectID != idFor(i) || !bytes.Equal(plain, crashPlain(i)) {
				t.Fatalf("round %d: record %d does not decode to its object: %v", round, i, err)
			}
			end = e.Offset + int64(len(e.Raw))
			i++
		}
		if i != count || end != size || fileSize(t, path) != size {
			t.Fatalf("round %d: %d records ending at %d; writer says %d ending at %d; file %d bytes", round, i, end, count, size, fileSize(t, path))
		}
		if cut != before-size {
			t.Fatalf("round %d: TornBytes %d, file went from %d to %d bytes", round, cut, before, size)
		}
		if cut > 0 {
			torn++
		}
		t.Logf("round %d: %d synced, %d kept, %d torn bytes cut", round, synced, count, cut)
		synced = count
	}
	t.Logf("%d of %d kills tore a record", torn, round)
}

// TestPackNonCanonicalNameNeverTouchesAnotherPack: a pack file under a
// name that is not PackFileName (here 01.pack.open next to
// 0000000001.pack.open) is refused, so sealing it can never remove the
// other pack (PR #25 review 2, blocking 1).
func TestPackNonCanonicalNameNeverTouchesAnotherPack(t *testing.T) {
	c := mustCodec(t, testKey)
	dir := t.TempDir()
	w := mustCreate(t, dir, 1)
	appendRecords(t, w, c, 0, 3)
	w.Close()
	canonical := w.Path()
	good := readFile(t, canonical)

	t.Run("single file under a short name", func(t *testing.T) {
		d := t.TempDir()
		path := filepath.Join(d, "1.pack.open")
		if err := os.WriteFile(path, good, 0o600); err != nil {
			t.Fatal(err)
		}
		w, err := OpenPackWriter(path, testStoreID)
		if err == nil {
			defer w.Close()
			t.Fatalf("OpenPackWriter(1.pack.open) accepted a non-canonical name")
		}
		if !errors.Is(err, ErrPackHeader) {
			t.Fatalf("OpenPackWriter: %v, want ErrPackHeader", err)
		}
		if !bytes.Equal(readFile(t, path), good) {
			t.Fatal("refused pack was changed")
		}
	})

	t.Run("two names for one sequence", func(t *testing.T) {
		other := filepath.Join(dir, "01.pack.open")
		if err := os.WriteFile(other, good, 0o600); err != nil {
			t.Fatal(err)
		}
		if w, err := OpenPackWriter(other, testStoreID); err == nil {
			appendRecords(t, w, c, 3, 1)
			sealErr := w.Seal()
			w.Close()
			t.Errorf("OpenPackWriter(01.pack.open) accepted a non-canonical name; Seal: %v", sealErr)
		}
		got, err := os.ReadFile(canonical)
		if err != nil || !bytes.Equal(got, good) {
			t.Fatalf("the canonical open pack was changed or removed: %v", err)
		}
	})
}

// TestFindRecordHeaderWindows places one record header before, at and
// across the 1 MiB read window of findRecordHeader (PR #25 review 2, nit).
func TestFindRecordHeaderWindows(t *testing.T) {
	const W, H = 1 << 20, RecordHeaderSize
	c := mustCodec(t, testKey)
	hdr := mustEncode(t, c, KindBlob, idFor(0), plainFor(1))[:H]
	find := func(b []byte, from int64) int64 {
		t.Helper()
		at, err := findRecordHeader(bytes.NewReader(b), from, int64(len(b)))
		if err != nil {
			t.Fatalf("findRecordHeader: %v", err)
		}
		return at
	}
	for _, off := range []int{0, 5, W - H, W - H + 1, W - 3, W - 1, W, W + 1, 2*W - 2, 3 * W} {
		for _, trail := range []int{0, 1, 100} {
			b := make([]byte, off+H+trail)
			copy(b[off:], hdr)
			if got := find(b, 0); got != int64(off) {
				t.Errorf("header at %d, %d bytes after it: found %d", off, trail, got)
			}
			if got := find(b, int64(off)+1); got != -1 {
				t.Errorf("header at %d, search from after it: found %d", off, got)
			}
		}
		cut := make([]byte, off+H-1)
		copy(cut[off:], hdr)
		if got := find(cut, 0); got != -1 {
			t.Errorf("header at %d cut short by EOF: found %d", off, got)
		}
	}
	// Decoy magics with bad headers before a real one across the boundary.
	b := make([]byte, 2*W+H)
	for _, d := range []int{10, W - 40, W - 30} {
		copy(b[d:], "RWSR")
	}
	copy(b[W-20:], hdr)
	if got := find(b, 0); got != W-20 {
		t.Errorf("decoys then a header at %d: found %d", W-20, got)
	}
}
