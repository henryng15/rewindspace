package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zeebo/blake3"
)

// testKeys derives the per-purpose keys of a fixed master key.
func testKeys(seed byte) DerivedKeys {
	return DeriveKeys([MasterKeySize]byte(seqBytes(seed, MasterKeySize)))
}

// keyedID is the reference object id: keyed BLAKE3-256 of content.
func keyedID(t testing.TB, key [MasterKeySize]byte, content []byte) [32]byte {
	t.Helper()
	h, err := blake3.NewKeyed(key[:])
	if err != nil {
		t.Fatal(err)
	}
	h.Write(content)
	return [32]byte(h.Sum(nil))
}

func objPacksDir(dir string) string { return filepath.Join(dir, "packs", "00") }

// objStore is an object store over a fresh or existing workspace
// directory, with its own metadata database.
type objStore struct {
	*ObjectStore
	meta  *Meta
	dir   string
	keys  DerivedKeys
	close func()
}

func openObjStore(t *testing.T, dir string, keys DerivedKeys) *objStore {
	t.Helper()
	meta := mustOpen(t, dir)
	s, err := OpenObjectStore(t.Context(), meta, objPacksDir(dir), testStoreID, keys)
	if err != nil {
		meta.Close()
		t.Fatalf("OpenObjectStore: %v", err)
	}
	var once sync.Once
	o := &objStore{ObjectStore: s, meta: meta, dir: dir, keys: keys}
	o.close = func() {
		once.Do(func() {
			if err := s.Close(); err != nil {
				t.Errorf("ObjectStore.Close: %v", err)
			}
			mustClose(t, meta)
		})
	}
	t.Cleanup(o.close)
	return o
}

func mustPut(t *testing.T, s *objStore, content []byte) [32]byte {
	t.Helper()
	id, err := s.Put(t.Context(), content)
	if err != nil {
		t.Fatalf("Put(%d bytes): %v", len(content), err)
	}
	return id
}

func mustGet(t *testing.T, s *objStore, id [32]byte, want []byte) {
	t.Helper()
	got, err := s.Get(t.Context(), id)
	if err != nil {
		t.Fatalf("Get(%x): %v", id[:4], err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("Get(%x) returned %d bytes, want the %d bytes put", id[:4], len(got), len(want))
	}
}

func queryInt(t *testing.T, m *Meta, q string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := m.db.QueryRowContext(t.Context(), q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func objectRows(t *testing.T, m *Meta) int64 {
	return queryInt(t, m, `SELECT count(*) FROM objects`)
}

// objectRow is the objects row of id.
type objectRow struct {
	kind, plainLen, packID, offset, storedLen, corrupt int64
}

func readObjectRow(t *testing.T, m *Meta, id [32]byte) objectRow {
	t.Helper()
	var r objectRow
	err := m.db.QueryRowContext(t.Context(), `SELECT kind, plain_len, pack_id, offset, stored_len, corrupt
		FROM objects WHERE id = ?`, id[:]).Scan(&r.kind, &r.plainLen, &r.packID, &r.offset, &r.storedLen, &r.corrupt)
	if err != nil {
		t.Fatalf("objects row of %x: %v", id[:4], err)
	}
	return r
}

// packFiles lists the pack file names in the packs directory.
func packFiles(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(objPacksDir(dir))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

// packRecords counts the records in every pack file, read without SQLite.
func packRecords(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	for _, name := range packFiles(t, dir) {
		r, err := OpenPackReader(filepath.Join(objPacksDir(dir), name), testStoreID)
		if err != nil {
			t.Fatalf("OpenPackReader(%s): %v", name, err)
		}
		for _, err := range r.Records() {
			if err != nil {
				t.Fatalf("records of %s: %v", name, err)
			}
			n++
		}
		r.Close()
	}
	return n
}

// openPackPath is the path of the open pack holding the object row r.
func openPackPath(dir string, r objectRow) string {
	return filepath.Join(objPacksDir(dir), PackFileName(uint64(r.packID), false))
}

func TestObjectPutGetRoundTrip(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	contents := [][]byte{nil, []byte("x"), compressible(10_000), incompressible(5000)}
	ids := make([][32]byte, len(contents))
	for i, c := range contents {
		ids[i] = mustPut(t, s, c)
		if want := keyedID(t, s.keys.ObjectID, c); ids[i] != want {
			t.Fatalf("content %d: id %x, want keyed BLAKE3 %x", i, ids[i], want)
		}
	}
	for i, c := range contents {
		mustGet(t, s, ids[i], c)
		r := readObjectRow(t, s.meta, ids[i])
		if r.kind != 0 || r.plainLen != int64(len(c)) || r.corrupt != 0 {
			t.Errorf("content %d: row kind %d plain_len %d corrupt %d, want 0, %d, 0", i, r.kind, r.plainLen, r.corrupt, len(c))
		}
	}
}

// P1-FR-30: two copies of a file cost one object.
func TestObjectDedupTwoCopiesCostOneObject(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	file := incompressible(4096)
	id1 := mustPut(t, s, file)
	r := readObjectRow(t, s.meta, id1)
	size := fileSize(t, openPackPath(s.dir, r))
	id2 := mustPut(t, s, bytes.Clone(file))
	if id1 != id2 {
		t.Fatalf("two copies got ids %x and %x", id1, id2)
	}
	if n := objectRows(t, s.meta); n != 1 {
		t.Errorf("%d objects rows, want 1", n)
	}
	if n := packRecords(t, s.dir); n != 1 {
		t.Errorf("%d pack records, want 1", n)
	}
	if got := fileSize(t, openPackPath(s.dir, r)); got != size {
		t.Errorf("pack grew from %d to %d bytes for the second copy", size, got)
	}
	mustGet(t, s, id1, file)
}

func TestObjectDifferentContentDifferentIDs(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	a := incompressible(1000)
	b := bytes.Clone(a)
	b[500] ^= 1
	ida, idb := mustPut(t, s, a), mustPut(t, s, b)
	if ida == idb {
		t.Fatal("contents differing in one bit got the same id")
	}
	if n := objectRows(t, s.meta); n != 2 {
		t.Errorf("%d objects rows, want 2", n)
	}
	mustGet(t, s, ida, a)
	mustGet(t, s, idb, b)
}

func TestObjectIDDependsOnKey(t *testing.T) {
	s1 := openObjStore(t, t.TempDir(), testKeys(1))
	s2 := openObjStore(t, t.TempDir(), testKeys(2))
	c := []byte("same content in two workspaces")
	id1, id2 := mustPut(t, s1, c), mustPut(t, s2, c)
	if id1 == id2 {
		t.Fatal("two workspace keys gave the same id")
	}
	if id1 == blake3.Sum256(c) {
		t.Fatal("id is the unkeyed BLAKE3 of the content")
	}
	if want := keyedID(t, testKeys(2).ObjectID, c); id2 != want {
		t.Fatalf("id %x, want %x", id2, want)
	}
	if _, err := s2.Get(t.Context(), id1); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("Get of the other workspace's id: %v, want ErrObjectNotFound", err)
	}
}

func TestObjectGetNotFound(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	mustPut(t, s, []byte("present"))
	_, err := s.Get(t.Context(), keyedID(t, s.keys.ObjectID, []byte("absent")))
	if !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("Get: %v, want ErrObjectNotFound", err)
	}
}

func TestObjectGetTamperedRecordFailsAuthentication(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	c := incompressible(2000)
	id := mustPut(t, s, c)
	r := readObjectRow(t, s.meta, id)
	f, err := os.OpenFile(openPackPath(s.dir, r), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	at := r.offset + RecordHeaderSize + 100
	var b [1]byte
	if _, err := f.ReadAt(b[:], at); err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0x40
	if _, err := f.WriteAt(b[:], at); err != nil {
		t.Fatal(err)
	}
	f.Close()
	got, err := s.Get(t.Context(), id)
	if !errors.Is(err, ErrRecordAuth) || !errors.Is(err, ErrObjectCorrupt) {
		t.Fatalf("Get of a tampered record: %v, want ErrRecordAuth and ErrObjectCorrupt", err)
	}
	if got != nil {
		t.Fatalf("Get returned %d bytes with the error", len(got))
	}
}

// A record that authenticates but does not hold the object the row names
// is corrupt: Get re-hashes the plaintext instead of trusting the header.
func TestObjectGetVerifiesPlaintextAgainstID(t *testing.T) {
	cases := []struct {
		name string
		// record builds the record to point the row of a at, given the
		// ids of a and b.
		record func(c *RecordCodec, ida, idb [32]byte) ([]byte, error)
	}{
		{"plaintext of another object under this id", func(c *RecordCodec, ida, _ [32]byte) ([]byte, error) {
			return c.Encode(KindBlob, ida, []byte("content b"))
		}},
		{"record of another id", func(c *RecordCodec, _, idb [32]byte) ([]byte, error) {
			return c.Encode(KindBlob, idb, []byte("content b"))
		}},
		{"right plaintext, chunk kind", func(c *RecordCodec, ida, _ [32]byte) ([]byte, error) {
			return c.Encode(KindChunk, ida, []byte("content a"))
		}},
		{"right plaintext, manifest kind", func(c *RecordCodec, ida, _ [32]byte) ([]byte, error) {
			return c.Encode(KindManifest, ida, []byte("content a"))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := openObjStore(t, t.TempDir(), testKeys(1))
			ida := mustPut(t, s, []byte("content a"))
			idb := keyedID(t, s.keys.ObjectID, []byte("content b"))
			rec, err := tc.record(s.codec, ida, idb)
			if err != nil {
				t.Fatal(err)
			}
			off, _, err := s.w.Append(rec)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.w.Sync(); err != nil {
				t.Fatal(err)
			}
			h, err := ParseRecordHeader(rec)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.meta.db.ExecContext(t.Context(), `UPDATE objects SET offset = ?, stored_len = ?, plain_len = ?
				WHERE id = ?`, off, h.StoredLen, h.PlainLen, ida[:]); err != nil {
				t.Fatal(err)
			}
			got, err := s.Get(t.Context(), ida)
			if !errors.Is(err, ErrObjectCorrupt) || errors.Is(err, ErrRecordAuth) {
				t.Fatalf("Get: %v, want ErrObjectCorrupt without ErrRecordAuth", err)
			}
			if got != nil {
				t.Fatalf("Get returned %d bytes with the error", len(got))
			}
		})
	}
}

// A row whose lengths disagree with the record it points to is corrupt.
func TestObjectGetChecksRowAgainstRecord(t *testing.T) {
	for _, col := range []string{"plain_len", "stored_len"} {
		t.Run(col, func(t *testing.T) {
			s := openObjStore(t, t.TempDir(), testKeys(1))
			id := mustPut(t, s, incompressible(300))
			if _, err := s.meta.db.ExecContext(t.Context(),
				fmt.Sprintf(`UPDATE objects SET %s = %s + 1 WHERE id = ?`, col, col), id[:]); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Get(t.Context(), id); !errors.Is(err, ErrObjectCorrupt) {
				t.Fatalf("Get: %v, want ErrObjectCorrupt", err)
			}
		})
	}
}

func TestBloomFilterNoFalseNegatives(t *testing.T) {
	const n = 5000
	b := newBloomFilter(n)
	key := testKeys(3).ObjectID
	for i := range n {
		b.add(keyedID(t, key, fmt.Appendf(nil, "in %d", i)))
	}
	for i := range n {
		if !b.mayContain(keyedID(t, key, fmt.Appendf(nil, "in %d", i))) {
			t.Fatalf("id %d added but not contained", i)
		}
	}
	fp := 0
	for i := range n {
		if b.mayContain(keyedID(t, key, fmt.Appendf(nil, "out %d", i))) {
			fp++
		}
	}
	// About 1% by design; 3% leaves room for chance.
	if fp > n*3/100 {
		t.Fatalf("%d false positives in %d, want at most 3%%", fp, n)
	}
}

// A filter that answers "maybe" for every id must still give right
// answers: a false positive only costs a SQLite lookup.
func TestObjectBloomFalsePositiveStillCorrect(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	a, b := []byte("content a"), []byte("content b")
	ida := mustPut(t, s, a)
	s.mu.Lock()
	s.bloom = newBloomFilter(1)
	for i := range s.bloom.bits {
		s.bloom.bits[i] = ^uint64(0)
	}
	s.mu.Unlock()
	if !s.bloom.mayContain(keyedID(t, s.keys.ObjectID, b)) {
		t.Fatal("saturated filter does not report b as maybe present")
	}
	idb := mustPut(t, s, b)
	if n := objectRows(t, s.meta); n != 2 {
		t.Fatalf("%d objects rows after a false positive, want 2", n)
	}
	if mustPut(t, s, a) != ida {
		t.Fatal("id of a changed")
	}
	if n := packRecords(t, s.dir); n != 2 {
		t.Fatalf("%d pack records, want 2", n)
	}
	mustGet(t, s, ida, a)
	mustGet(t, s, idb, b)
}

func TestObjectRollsOverToNewPack(t *testing.T) {
	defer func(old int64) { MaxPackSize = old }(MaxPackSize)
	const plain = 1000
	recSize := int64(RecordHeaderSize + plain + RecordTagSize) // incompressible: stored as is
	MaxPackSize = PackHeaderSize + 3*recSize + PackFooterSize

	s := openObjStore(t, t.TempDir(), testKeys(1))
	var ids [][32]byte
	var contents [][]byte
	for i := range 10 {
		c := detBytes(uint64(100+i), plain)
		contents = append(contents, c)
		ids = append(ids, mustPut(t, s, c))
	}
	// 10 records, 3 per pack: packs 1-3 sealed, pack 4 open with one.
	want := []string{PackFileName(1, true), PackFileName(2, true), PackFileName(3, true), PackFileName(4, false)}
	if got := packFiles(t, s.dir); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("pack files %v, want %v", got, want)
	}
	for i, id := range ids {
		mustGet(t, s, id, contents[i])
		if r := readObjectRow(t, s.meta, id); r.packID != int64(i/3+1) {
			t.Errorf("object %d in pack %d, want %d", i, r.packID, i/3+1)
		}
	}
	rows, err := s.meta.db.QueryContext(t.Context(), `SELECT id, path, size, live_bytes, sealed FROM packs ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var id, size, live, sealed int64
		var path string
		if err := rows.Scan(&id, &path, &size, &live, &sealed); err != nil {
			t.Fatal(err)
		}
		n++
		isSealed := id < 4
		if path != PackFileName(uint64(id), isSealed) || (sealed == 1) != isSealed {
			t.Errorf("packs row %d: path %q sealed %d", id, path, sealed)
		}
		full := filepath.Join(objPacksDir(s.dir), path)
		if got := fileSize(t, full); size != got {
			t.Errorf("packs row %d: size %d, file has %d", id, size, got)
		}
		records := int64(3)
		if id == 4 {
			records = 1
		}
		if live != records*recSize {
			t.Errorf("packs row %d: live_bytes %d, want %d", id, live, records*recSize)
		}
		if isSealed {
			r, err := OpenPackReader(full, testStoreID)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.Verify(); err != nil {
				t.Errorf("sealed pack %d: %v", id, err)
			}
			r.Close()
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n != 4 {
		t.Fatalf("%d packs rows, want 4", n)
	}
}

func TestObjectReopenKeepsDedup(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	a, b := incompressible(700), compressible(9000)
	ida, idb := mustPut(t, s, a), mustPut(t, s, b)
	s.close()

	s = openObjStore(t, dir, testKeys(1))
	for _, id := range [][32]byte{ida, idb} {
		if !s.bloom.mayContain(id) {
			t.Fatalf("bloom filter after reopen lacks %x", id[:4])
		}
	}
	if mustPut(t, s, a) != ida || mustPut(t, s, b) != idb {
		t.Fatal("ids changed across reopen")
	}
	if n := packRecords(t, dir); n != 2 {
		t.Fatalf("%d pack records after putting the same content again, want 2", n)
	}
	c := []byte("new after reopen")
	idc := mustPut(t, s, c)
	if got := packFiles(t, dir); len(got) != 1 || got[0] != PackFileName(1, false) {
		t.Fatalf("pack files %v, want the one open pack reused", got)
	}
	mustGet(t, s, ida, a)
	mustGet(t, s, idb, b)
	mustGet(t, s, idc, c)
	if n := objectRows(t, s.meta); n != 3 {
		t.Fatalf("%d objects rows, want 3", n)
	}
}

func TestObjectConcurrentPutSameContent(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	same := incompressible(3000)
	const workers = 16
	ids := make([][32]byte, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			ids[i], errs[i] = s.Put(context.Background(), same)
			if errs[i] == nil {
				// Interleave distinct puts and gets.
				var id [32]byte
				id, errs[i] = s.Put(context.Background(), fmt.Appendf(nil, "worker %d", i))
				if errs[i] == nil {
					_, errs[i] = s.Get(context.Background(), id)
				}
			}
		})
	}
	wg.Wait()
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d: %v", i, errs[i])
		}
		if ids[i] != ids[0] {
			t.Fatalf("worker %d got id %x, worker 0 %x", i, ids[i], ids[0])
		}
	}
	if n := queryInt(t, s.meta, `SELECT count(*) FROM objects WHERE id = ?`, ids[0][:]); n != 1 {
		t.Fatalf("%d rows for the shared content, want 1", n)
	}
	if n := objectRows(t, s.meta); n != workers+1 {
		t.Fatalf("%d objects rows, want %d", n, workers+1)
	}
	if n := packRecords(t, s.dir); n != workers+1 {
		t.Fatalf("%d pack records, want %d", n, workers+1)
	}
	mustGet(t, s, ids[0], same)
}

// Durability order: the record is appended and synced before the objects
// row is inserted. When the insert fails, the record is unreferenced and
// harmless: nothing points at it, the store reopens, and the same content
// can be put again.
func TestObjectFailedInsertLeavesHarmlessRecord(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	if _, err := s.meta.db.ExecContext(t.Context(), `CREATE TRIGGER fail_insert BEFORE INSERT ON objects
		BEGIN SELECT RAISE(ABORT, 'injected insert failure'); END`); err != nil {
		t.Fatal(err)
	}
	c := incompressible(1500)
	if _, err := s.Put(t.Context(), c); err == nil {
		t.Fatal("Put succeeded although the objects insert failed")
	}
	if n := packRecords(t, dir); n != 1 {
		t.Fatalf("%d pack records after the failed insert, want the 1 appended", n)
	}
	if n := objectRows(t, s.meta); n != 0 {
		t.Fatalf("%d objects rows after the failed insert, want 0", n)
	}
	if n := queryInt(t, s.meta, `SELECT count(*) FROM packs`); n != 0 {
		t.Fatalf("%d packs rows after the failed insert, want 0 (same transaction)", n)
	}
	if _, err := s.meta.db.ExecContext(t.Context(), `DROP TRIGGER fail_insert`); err != nil {
		t.Fatal(err)
	}
	s.close()

	s = openObjStore(t, dir, testKeys(1))
	id := keyedID(t, s.keys.ObjectID, c)
	if _, err := s.Get(t.Context(), id); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("Get of the unreferenced object: %v, want ErrObjectNotFound", err)
	}
	if mustPut(t, s, c) != id {
		t.Fatal("id changed")
	}
	mustGet(t, s, id, c)
	if n := packRecords(t, dir); n != 2 {
		t.Fatalf("%d pack records, want the unreferenced one and the new one", n)
	}
	if r := readObjectRow(t, s.meta, id); r.offset == PackHeaderSize {
		t.Fatal("row points at the unreferenced record")
	}
}

// An open pack that has no packs row (created, then every insert failed or
// the process died) is adopted and appended to, not replaced.
func TestObjectOpenAdoptsPackWithoutRow(t *testing.T) {
	dir := t.TempDir()
	w, err := CreatePack(objPacksDir(dir), testStoreID, 1)
	if err != nil {
		t.Fatal(err)
	}
	keys := testKeys(1)
	c := mustCodec(t, keys.AEAD[:])
	if _, _, err := w.Append(mustEncode(t, c, KindBlob, idFor(1), []byte("unreferenced"))); err != nil {
		t.Fatal(err)
	}
	if err := w.Sync(); err != nil {
		t.Fatal(err)
	}
	w.Close()

	s := openObjStore(t, dir, testKeys(1))
	id := mustPut(t, s, []byte("new"))
	if r := readObjectRow(t, s.meta, id); r.packID != 1 {
		t.Fatalf("object in pack %d, want the existing pack 1", r.packID)
	}
	if got := packFiles(t, dir); len(got) != 1 {
		t.Fatalf("pack files %v, want only pack 1", got)
	}
	if n := queryInt(t, s.meta, `SELECT count(*) FROM packs WHERE id = 1 AND sealed = 0`); n != 1 {
		t.Fatal("no open packs row for pack 1")
	}
	mustGet(t, s, id, []byte("new"))
}

// A pack sealed on disk whose row still says open (a crash after the seal
// and before the row update) is recorded as sealed, and the next object
// goes to a new pack.
func TestObjectOpenRecordsSealedPack(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	a := []byte("in pack 1")
	ida := mustPut(t, s, a)
	s.close()
	w, err := OpenPackWriter(filepath.Join(objPacksDir(dir), PackFileName(1, false)), testStoreID)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Seal(); err != nil {
		t.Fatal(err)
	}

	s = openObjStore(t, dir, testKeys(1))
	var path string
	var sealed, size int64
	if err := s.meta.db.QueryRowContext(t.Context(), `SELECT path, sealed, size FROM packs WHERE id = 1`).
		Scan(&path, &sealed, &size); err != nil {
		t.Fatal(err)
	}
	if path != PackFileName(1, true) || sealed != 1 || size != fileSize(t, filepath.Join(objPacksDir(dir), path)) {
		t.Fatalf("packs row 1: path %q sealed %d size %d", path, sealed, size)
	}
	mustGet(t, s, ida, a)
	idb := mustPut(t, s, []byte("in pack 2"))
	if r := readObjectRow(t, s.meta, idb); r.packID != 2 {
		t.Fatalf("new object in pack %d, want 2", r.packID)
	}
}

// A pack in the index whose file is gone is reported, not recreated.
func TestObjectOpenRefusesMissingPack(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	mustPut(t, s, []byte("content"))
	s.close()
	if err := os.Remove(filepath.Join(objPacksDir(dir), PackFileName(1, false))); err != nil {
		t.Fatal(err)
	}
	meta := mustOpen(t, dir)
	defer mustClose(t, meta)
	os2, err := OpenObjectStore(t.Context(), meta, objPacksDir(dir), testStoreID, testKeys(1))
	if !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			os2.Close()
		}
		t.Fatalf("OpenObjectStore with a missing pack: %v, want fs.ErrNotExist", err)
	}
}

func TestObjectKindMapping(t *testing.T) {
	// docs/02-architecture.md: record kind 0 blob, 1 chunk, 2 manifest;
	// objects.kind 0 blob, 1 chunked manifest, 2 chunk.
	for _, tc := range []struct {
		rec RecordKind
		obj int64
	}{{KindBlob, 0}, {KindManifest, 1}, {KindChunk, 2}} {
		if got, err := objectKindOf(tc.rec); err != nil || got != tc.obj {
			t.Errorf("objectKindOf(%d) = %d, %v; want %d", tc.rec, got, err, tc.obj)
		}
		if got, err := recordKindOf(tc.obj); err != nil || got != tc.rec {
			t.Errorf("recordKindOf(%d) = %d, %v; want %d", tc.obj, got, err, tc.rec)
		}
	}
	if _, err := objectKindOf(3); err == nil {
		t.Error("objectKindOf(3) accepted an unknown record kind")
	}
	if _, err := recordKindOf(3); err == nil {
		t.Error("recordKindOf(3) accepted an unknown objects.kind")
	}
}

// A filter that fills up is rebuilt larger from the objects table and
// still holds every id.
func TestObjectBloomGrows(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	s.mu.Lock()
	s.bloom = newBloomFilter(2)
	s.mu.Unlock()
	var ids [][32]byte
	for i := range 5 {
		ids = append(ids, mustPut(t, s, fmt.Appendf(nil, "object %d", i)))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bloom.capacity <= 2 {
		t.Fatalf("filter capacity %d after 5 ids, want it grown", s.bloom.capacity)
	}
	for i, id := range ids {
		if !s.bloom.mayContain(id) {
			t.Fatalf("grown filter lacks id %d", i)
		}
	}
}

// Get finds a record whose pack was sealed after its packs row was last
// written (the row still has the open name), and the next Put records the
// seal before it starts a new pack.
func TestObjectGetAcrossSeal(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	a := []byte("sealed under the row")
	ida := mustPut(t, s, a)
	s.mu.Lock()
	err := s.w.Seal()
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	mustGet(t, s, ida, a)
	idb := mustPut(t, s, []byte("next"))
	if r := readObjectRow(t, s.meta, idb); r.packID != 2 {
		t.Fatalf("object after the seal in pack %d, want 2", r.packID)
	}
	if n := queryInt(t, s.meta, `SELECT count(*) FROM packs WHERE id = 1 AND sealed = 1 AND path = ?`,
		PackFileName(1, true)); n != 1 {
		t.Fatal("packs row 1 not recorded as sealed")
	}
	mustGet(t, s, ida, a)
}

// A missing pack file and a pack with a bad header make Get fail with
// ErrObjectCorrupt, and the cause stays matchable.
func TestObjectGetUnreadablePackIsCorrupt(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	c := []byte("content in a damaged pack")
	id := mustPut(t, s, c)
	path := openPackPath(dir, readObjectRow(t, s.meta, id))
	orig, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	bad := bytes.Clone(orig)
	copy(bad, "ZZZZ")
	if err := os.WriteFile(path, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(t.Context(), id); !errors.Is(err, ErrObjectCorrupt) || !errors.Is(err, ErrPackHeader) {
		t.Fatalf("Get from a pack with a bad header: %v, want ErrObjectCorrupt and ErrPackHeader", err)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(t.Context(), id); !errors.Is(err, ErrObjectCorrupt) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Get from a missing pack: %v, want ErrObjectCorrupt and fs.ErrNotExist", err)
	}
	if err := os.WriteFile(path, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	mustGet(t, s, id, c)
}

// An objects row that the bloom filter does not know (a commit that
// returned an error after it committed) makes Put a dedup hit, not a
// UNIQUE constraint error, and later Puts append nothing.
func TestObjectPutRowUnknownToBloomIsDedupHit(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	c := incompressible(3000)
	id := mustPut(t, s, c)
	live := queryInt(t, s.meta, `SELECT live_bytes FROM packs WHERE id = 1`)
	s.mu.Lock()
	s.bloom = newBloomFilter(bloomMinCapacity)
	s.mu.Unlock()

	if got, err := s.Put(t.Context(), c); err != nil || got != id {
		t.Fatalf("Put of content whose row the filter lacks: %x, %v; want the id and no error", got[:4], err)
	}
	recs := packRecords(t, dir)
	if recs > 2 {
		t.Fatalf("%d records after the dedup hit, want at most one unreferenced copy", recs)
	}
	for range 2 {
		if mustPut(t, s, c) != id {
			t.Fatal("id changed")
		}
		if n := packRecords(t, dir); n != recs {
			t.Fatalf("Put appended %d more records once the row was found", n-recs)
		}
	}
	if n := objectRows(t, s.meta); n != 1 {
		t.Fatalf("%d objects rows, want 1", n)
	}
	if n := queryInt(t, s.meta, `SELECT live_bytes FROM packs WHERE id = 1`); n != live {
		t.Fatalf("packs.live_bytes %d, want %d: an unreferenced copy is not live", n, live)
	}
	mustGet(t, s, id, c)
}

// The ids of a transaction go into the bloom filter before its commit, so
// a commit that fails (and might have committed) cannot leave a row the
// filter does not know.
func TestObjectFailedCommitKeepsIDInBloom(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	// A deferred foreign key fails the transaction at COMMIT, after every
	// statement succeeded.
	for _, q := range []string{
		`CREATE TABLE fail_parent(id INTEGER PRIMARY KEY)`,
		`CREATE TABLE fail_commit(parent INTEGER REFERENCES fail_parent(id) DEFERRABLE INITIALLY DEFERRED)`,
		`CREATE TRIGGER fail_commit AFTER INSERT ON objects BEGIN INSERT INTO fail_commit VALUES (1); END`,
	} {
		if _, err := s.meta.db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	c := []byte("commit fails")
	if _, err := s.Put(t.Context(), c); err == nil {
		t.Fatal("Put succeeded although its commit failed")
	}
	id := keyedID(t, s.keys.ObjectID, c)
	s.mu.Lock()
	inBloom := s.bloom.mayContain(id)
	s.mu.Unlock()
	if !inBloom {
		t.Fatal("the id of the failed commit is not in the bloom filter")
	}
	if n := objectRows(t, s.meta); n != 0 {
		t.Fatalf("%d objects rows after the failed commit, want 0", n)
	}
	if _, err := s.meta.db.ExecContext(t.Context(), `DROP TRIGGER fail_commit`); err != nil {
		t.Fatal(err)
	}
	// The false positive costs a lookup; the content is written again.
	if mustPut(t, s, c) != id {
		t.Fatal("id changed")
	}
	mustGet(t, s, id, c)
}

// An open pack that is not the newest is refused before recovery touches
// it: its torn tail is not cut.
func TestObjectOpenRefusesOpenPackNotNewest(t *testing.T) {
	dir := t.TempDir()
	keys := testKeys(1)
	c := mustCodec(t, keys.AEAD[:])
	var path1 string
	for seq := uint64(1); seq <= 2; seq++ {
		w, err := CreatePack(objPacksDir(dir), testStoreID, seq)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := w.Append(mustEncode(t, c, KindBlob, idFor(int(seq)), []byte("record"))); err != nil {
			t.Fatal(err)
		}
		if err := w.Sync(); err != nil {
			t.Fatal(err)
		}
		if seq == 1 {
			path1 = w.Path()
		}
		w.Close()
	}
	torn := mustEncode(t, c, KindBlob, idFor(9), []byte("torn"))
	f, err := os.OpenFile(path1, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(torn[:len(torn)/2]); err != nil {
		t.Fatal(err)
	}
	f.Close()
	before, err := os.ReadFile(path1)
	if err != nil {
		t.Fatal(err)
	}

	meta := mustOpen(t, dir)
	defer mustClose(t, meta)
	os2, err := OpenObjectStore(t.Context(), meta, objPacksDir(dir), testStoreID, keys)
	if err == nil {
		os2.Close()
		t.Fatal("OpenObjectStore accepted two open packs")
	}
	if !strings.Contains(err.Error(), "not the newest") {
		t.Fatalf("OpenObjectStore: %v, want the open pack 1 refused as not the newest", err)
	}
	after, err := os.ReadFile(path1)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) {
		t.Fatalf("pack 1 changed from %d to %d bytes, want it left alone", len(before), len(after))
	}
}

// A read-only open pack that is not the newest is a seal that stopped
// before its rename (after the footer, the fsync and the chmod) while a
// newer pack exists: the store opens, finishes the seal, and appends to
// the newest pack.
func TestObjectOpenFinishesReadOnlyOpenPackNotNewest(t *testing.T) {
	dir := t.TempDir()
	keys := testKeys(1)
	c := mustCodec(t, keys.AEAD[:])
	w, err := CreatePack(objPacksDir(dir), testStoreID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.Append(mustEncode(t, c, KindBlob, idFor(1), []byte("record"))); err != nil {
		t.Fatal(err)
	}
	if err := w.Seal(); err != nil {
		t.Fatal(err)
	}
	sealed := filepath.Join(objPacksDir(dir), PackFileName(1, true))
	if err := os.Rename(sealed, filepath.Join(objPacksDir(dir), PackFileName(1, false))); err != nil {
		t.Fatal(err)
	}
	w2, err := CreatePack(objPacksDir(dir), testStoreID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := w2.Append(mustEncode(t, c, KindBlob, idFor(2), []byte("record"))); err != nil {
		t.Fatal(err)
	}
	if err := w2.Sync(); err != nil {
		t.Fatal(err)
	}
	w2.Close()

	s := openObjStore(t, dir, keys)
	want := []string{PackFileName(1, true), PackFileName(2, false)}
	if got := packFiles(t, dir); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("pack files %v, want %v", got, want)
	}
	r, err := OpenPackReader(sealed, testStoreID)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Verify(); err != nil {
		t.Fatalf("pack 1 after the finished seal: %v", err)
	}
	r.Close()
	for seq, sealed := range map[int64]int64{1: 1, 2: 0} {
		if n := queryInt(t, s.meta, `SELECT sealed FROM packs WHERE id = ?`, seq); n != sealed {
			t.Errorf("packs row %d: sealed %d, want %d", seq, n, sealed)
		}
	}
	content := []byte("after the finished seal")
	id := mustPut(t, s, content)
	if r := readObjectRow(t, s.meta, id); r.packID != 2 {
		t.Fatalf("new object in pack %d, want the newest pack 2", r.packID)
	}
	mustGet(t, s, id, content)
}
