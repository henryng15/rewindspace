package store

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fsckNow is the clock Fsck gets in tests.
var fsckNow = time.UnixMilli(1_766_600_000_123)

func runFsck(t *testing.T, s *objStore) FsckReport {
	t.Helper()
	r, err := Fsck(t.Context(), s.meta, objPacksDir(s.dir), testStoreID, s.keys, fsckNow)
	if err != nil {
		t.Fatalf("Fsck: %v", err)
	}
	return r
}

func runReindex(t *testing.T, s *objStore) ReindexReport {
	t.Helper()
	r, err := Reindex(t.Context(), s.meta, objPacksDir(s.dir), testStoreID, s.keys)
	if err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	return r
}

// flipByte flips one bit of the byte at off in the file at path.
func flipByte(t *testing.T, path string, off int64) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b := []byte{0}
	if _, err := f.ReadAt(b, off); err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0x01
	if _, err := f.WriteAt(b, off); err != nil {
		t.Fatal(err)
	}
}

// zeroBytes overwrites n bytes at off in the file at path with zeros.
func zeroBytes(t *testing.T, path string, off int64, n int) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(make([]byte, n), off); err != nil {
		t.Fatal(err)
	}
}

// packPath is the path of the pack file that holds the objects row r,
// open or sealed.
func packPath(t *testing.T, dir string, r objectRow) string {
	t.Helper()
	for _, sealed := range []bool{true, false} {
		p := filepath.Join(objPacksDir(dir), PackFileName(uint64(r.packID), sealed))
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	t.Fatalf("no file for pack %d", r.packID)
	return ""
}

// corruptIDs is the set of ids in rep.Corrupt; each error must match
// ErrObjectCorrupt.
func corruptIDs(t *testing.T, rep FsckReport) map[[32]byte]error {
	t.Helper()
	m := map[[32]byte]error{}
	for _, p := range rep.Corrupt {
		if !errors.Is(p.Err, ErrObjectCorrupt) {
			t.Errorf("corrupt object %x: %v, want ErrObjectCorrupt", p.ID[:4], p.Err)
		}
		m[p.ID] = p.Err
	}
	return m
}

// markedCorrupt is the set of ids whose objects.corrupt is 1.
func markedCorrupt(t *testing.T, m *Meta) map[[32]byte]bool {
	t.Helper()
	rows, err := m.db.QueryContext(t.Context(), `SELECT id FROM objects WHERE corrupt = 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	set := map[[32]byte]bool{}
	for rows.Next() {
		var id []byte
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		set[[32]byte(id)] = true
	}
	return set
}

// tableText dumps every row of a query, for before and after compares.
func tableText(t *testing.T, m *Meta, query string) []string {
	t.Helper()
	return rowsText(t, m.db, "", query)
}

const (
	objectsDump = `SELECT hex(id), kind, plain_len, pack_id, offset, stored_len, corrupt FROM objects ORDER BY id`
	chunksDump  = `SELECT hex(object_id), idx, hex(chunk_id) FROM chunks ORDER BY object_id, idx`
	packsDump   = `SELECT id, path, size, live_bytes, sealed FROM packs ORDER BY id`
)

// multiPackStore fills a store with ten 1000-byte blobs, three per pack,
// and one chunked object, each of whose records is too big to share a
// pack, so the store has sealed packs and an open one.
func multiPackStore(t *testing.T) (*objStore, map[[32]byte][]byte) {
	t.Helper()
	old := MaxPackSize
	t.Cleanup(func() { MaxPackSize = old })
	MaxPackSize = PackHeaderSize + 3*int64(RecordHeaderSize+1000+RecordTagSize) + PackFooterSize

	s := openObjStore(t, t.TempDir(), testKeys(1))
	contents := map[[32]byte][]byte{}
	for i := range 10 {
		c := detBytes(uint64(200+i), 1000)
		contents[mustPut(t, s, c)] = c
	}
	big := goldenInput(3 << 20)
	contents[mustPut(t, s, big)] = big
	return s, contents
}

// P1-FR-36: a clean store has no findings, and every pack is recorded as
// checked now.
func TestFsckCleanStore(t *testing.T) {
	s, _ := multiPackStore(t)
	rep := runFsck(t, s)
	if !rep.OK() || len(rep.Corrupt) != 0 || len(rep.PackProblems) != 0 || rep.Orphans != 0 || rep.TornTails != 0 {
		t.Fatalf("Fsck of a clean store: %+v", rep)
	}
	if want := len(packFiles(t, s.dir)); rep.Packs != want || rep.Packs < 3 {
		t.Errorf("Packs = %d, want %d (at least 3)", rep.Packs, want)
	}
	if want := packRecords(t, s.dir); rep.Records != want {
		t.Errorf("Records = %d, want %d", rep.Records, want)
	}
	if want := objectRows(t, s.meta); int64(rep.Objects) != want {
		t.Errorf("Objects = %d, want %d", rep.Objects, want)
	}
	if n := queryInt(t, s.meta, `SELECT count(*) FROM packs WHERE scrubbed_at_ms IS NOT ?`, fsckNow.UnixMilli()); n != 0 {
		t.Errorf("%d packs rows not marked as checked at %d", n, fsckNow.UnixMilli())
	}
	if n := queryInt(t, s.meta, `SELECT count(*) FROM objects WHERE corrupt <> 0`); n != 0 {
		t.Errorf("%d objects marked corrupt in a clean store", n)
	}
}

// P1-FR-36, spec section 3: a damaged record marks its object corrupt,
// and a damaged chunk marks the manifest that lists it too. A stale mark
// on a good object is cleared.
func TestFsckMarksCorruptObjects(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	a := mustPut(t, s, detBytes(1, 2000))
	b := mustPut(t, s, detBytes(2, 2000))
	big := goldenInput(6 << 20)
	m := mustPut(t, s, big)
	cids := chunkRows(t, s.meta, m)
	if len(cids) < 3 {
		t.Fatalf("%d chunks, want at least 3", len(cids))
	}
	ra, rc := readObjectRow(t, s.meta, a), readObjectRow(t, s.meta, cids[1])
	flipByte(t, packPath(t, dir, ra), ra.offset+RecordHeaderSize+10)
	flipByte(t, packPath(t, dir, rc), rc.offset+RecordHeaderSize+100)
	if _, err := s.meta.db.ExecContext(t.Context(), `UPDATE objects SET corrupt = 1 WHERE id = ?`, b[:]); err != nil {
		t.Fatal(err)
	}

	rep := runFsck(t, s)
	got := corruptIDs(t, rep)
	want := map[[32]byte]bool{a: true, cids[1]: true, m: true}
	if !maps.Equal(markedCorrupt(t, s.meta), want) || len(got) != len(want) {
		t.Fatalf("Fsck found %d corrupt objects, marked %d; want a, the chunk and its manifest", len(got), len(markedCorrupt(t, s.meta)))
	}
	for id := range want {
		if _, ok := got[id]; !ok {
			t.Errorf("object %x not reported corrupt", id[:4])
		}
	}
	if !errors.Is(got[a], ErrRecordAuth) {
		t.Errorf("object a: %v, want ErrRecordAuth", got[a])
	}
	if rep.OK() || len(rep.PackProblems) != 0 || rep.Orphans != 0 {
		t.Errorf("report %+v: want not OK, with no pack problem in an open pack whose records are whole", rep)
	}

	// Repaired, the next Fsck clears every mark.
	flipByte(t, packPath(t, dir, ra), ra.offset+RecordHeaderSize+10)
	flipByte(t, packPath(t, dir, rc), rc.offset+RecordHeaderSize+100)
	if rep := runFsck(t, s); !rep.OK() || len(markedCorrupt(t, s.meta)) != 0 {
		t.Errorf("Fsck after the repair: %+v, %d marked", rep, len(markedCorrupt(t, s.meta)))
	}
}

// A sealed pack that fails Verify is a pack problem, and its damaged
// object is corrupt.
func TestFsckSealedPackDamage(t *testing.T) {
	s, _ := multiPackStore(t)
	var id []byte
	if err := s.meta.db.QueryRowContext(t.Context(), `SELECT id FROM objects WHERE pack_id = 1 ORDER BY offset LIMIT 1`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	r := readObjectRow(t, s.meta, [32]byte(id))
	path := filepath.Join(objPacksDir(s.dir), PackFileName(1, true))
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	flipByte(t, path, r.offset+RecordHeaderSize+1)

	rep := runFsck(t, s)
	if len(rep.PackProblems) != 1 || rep.PackProblems[0].Seq != 1 || !errors.Is(rep.PackProblems[0].Err, ErrPackCorrupt) {
		t.Fatalf("PackProblems = %+v, want pack 1 with ErrPackCorrupt", rep.PackProblems)
	}
	if got := corruptIDs(t, rep); len(got) != 1 || got[[32]byte(id)] == nil {
		t.Fatalf("corrupt objects %d, want the one damaged record", len(got))
	}
}

// Records no row references are orphans, not corruption. A packs row
// whose file is gone is a pack problem and its objects are corrupt.
func TestFsckOrphansAndMissingPack(t *testing.T) {
	s, contents := multiPackStore(t)
	var orphan [32]byte
	for id, c := range contents {
		if len(c) == 1000 {
			orphan = id
			break
		}
	}
	r := readObjectRow(t, s.meta, orphan)
	if _, err := s.meta.db.ExecContext(t.Context(), `DELETE FROM objects WHERE id = ?`, orphan[:]); err != nil {
		t.Fatal(err)
	}
	rep := runFsck(t, s)
	if !rep.OK() || rep.Orphans != 1 || rep.OrphanBytes != int64(RecordHeaderSize)+r.storedLen+RecordTagSize {
		t.Fatalf("Fsck with one unreferenced record: %+v, want OK, 1 orphan of %d bytes", rep, int64(RecordHeaderSize)+r.storedLen+RecordTagSize)
	}

	inPack2 := queryInt(t, s.meta, `SELECT count(*) FROM objects WHERE pack_id = 2`)
	if err := os.Remove(filepath.Join(objPacksDir(s.dir), PackFileName(2, true))); err != nil {
		t.Fatal(err)
	}
	rep = runFsck(t, s)
	if len(rep.PackProblems) != 1 || rep.PackProblems[0].Seq != 2 || !errors.Is(rep.PackProblems[0].Err, fs.ErrNotExist) {
		t.Fatalf("PackProblems = %+v, want pack 2 missing", rep.PackProblems)
	}
	if len(rep.Corrupt) != int(inPack2) || inPack2 == 0 {
		t.Fatalf("%d corrupt objects, want the %d in the missing pack", len(rep.Corrupt), inPack2)
	}
}

// A torn tail of the open pack is what a crash leaves; the next open
// cuts it. Fsck counts it and finds no damage.
func TestFsckTornTailIsNotDamage(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	id := mustPut(t, s, detBytes(1, 3000))
	rec, err := s.codec.Encode(KindBlob, idFor(9), plainFor(9))
	if err != nil {
		t.Fatal(err)
	}
	path := packPath(t, dir, readObjectRow(t, s.meta, id))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(rec[:len(rec)/2]); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if rep := runFsck(t, s); !rep.OK() || rep.TornTails != 1 || rep.Orphans != 0 {
		t.Fatalf("Fsck with a torn tail: %+v, want OK and 1 torn tail", rep)
	}
}

// Bytes zeroed in the middle of an open pack: the records after the hole
// are still checked.
func TestFsckHoleInOpenPack(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	var ids [][32]byte
	for i := range 4 {
		ids = append(ids, mustPut(t, s, detBytes(uint64(10+i), 3000)))
	}
	r1 := readObjectRow(t, s.meta, ids[1])
	zeroBytes(t, packPath(t, dir, r1), r1.offset, 16)

	rep := runFsck(t, s)
	if len(rep.PackProblems) != 1 || !errors.Is(rep.PackProblems[0].Err, ErrPackCorrupt) {
		t.Fatalf("PackProblems = %+v, want the hole", rep.PackProblems)
	}
	if got := corruptIDs(t, rep); len(got) != 1 || got[ids[1]] == nil {
		t.Fatalf("corrupt objects %d, want only the one in the hole", len(got))
	}
	if rep.Records != 3 || rep.Orphans != 0 {
		t.Errorf("Records %d, Orphans %d; want the 3 records around the hole and no orphan", rep.Records, rep.Orphans)
	}
}

// P1-FR-36 acceptance: delete the objects rows (and the chunks and packs
// rows), reindex restores them exactly, and every object reads back.
func TestReindexRestoresDeletedRows(t *testing.T) {
	s, contents := multiPackStore(t)
	objects, chunks, packs := tableText(t, s.meta, objectsDump), tableText(t, s.meta, chunksDump), tableText(t, s.meta, packsDump)
	if len(chunks) == 0 || len(packs) < 3 {
		t.Fatalf("store has %d chunks rows and %d packs, want a chunked object and several packs", len(chunks), len(packs))
	}
	if err := s.ObjectStore.Close(); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"objects", "chunks", "packs"} {
		if _, err := s.meta.db.ExecContext(t.Context(), `DELETE FROM `+table); err != nil {
			t.Fatal(err)
		}
	}

	rep := runReindex(t, s)
	if rep.Added != len(objects) || rep.Records != len(objects) || len(rep.Skipped) != 0 || rep.Packs != len(packs) {
		t.Fatalf("Reindex: %+v, want %d objects added from %d packs", rep, len(objects), len(packs))
	}
	for _, tc := range []struct {
		name  string
		query string
		want  []string
	}{{"objects", objectsDump, objects}, {"chunks", chunksDump, chunks}, {"packs", packsDump, packs}} {
		if got := tableText(t, s.meta, tc.query); !slices.Equal(got, tc.want) {
			t.Errorf("%s after reindex:\n%q\nwant\n%q", tc.name, got, tc.want)
		}
	}
	if rep := runReindex(t, s); rep.Added != 0 || rep.Records != len(objects) {
		t.Errorf("second Reindex: %+v, want nothing added", rep)
	}

	s2, err := OpenObjectStore(t.Context(), s.meta, objPacksDir(s.dir), testStoreID, s.keys)
	if err != nil {
		t.Fatalf("OpenObjectStore after reindex: %v", err)
	}
	defer s2.Close()
	for id, c := range contents {
		got, err := s2.Get(t.Context(), id)
		if err != nil || string(got) != string(c) {
			t.Fatalf("Get(%x) after reindex: %d bytes, %v", id[:4], len(got), err)
		}
	}
}

// Issue #35 nit 5a, T1.1.9: reindex resumes after a hole in the middle of
// an open pack and indexes the records after it. A record that fails
// authentication is skipped, never indexed.
func TestReindexResumesAfterHole(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	var ids [][32]byte
	for i := range 5 {
		ids = append(ids, mustPut(t, s, detBytes(uint64(20+i), 3000)))
	}
	want := rowsText(t, s.meta.db, "", `SELECT hex(id), kind, plain_len, pack_id, offset, stored_len, corrupt FROM objects
		WHERE id IN (?, ?, ?) ORDER BY id`, ids[0][:], ids[2][:], ids[4][:])
	r1, r3 := readObjectRow(t, s.meta, ids[1]), readObjectRow(t, s.meta, ids[3])
	if err := s.ObjectStore.Close(); err != nil {
		t.Fatal(err)
	}
	path := packPath(t, dir, r1)
	zeroBytes(t, path, r1.offset+20, 40) // inside the header: no record starts there
	flipByte(t, path, r3.offset+RecordHeaderSize+5)
	if _, err := s.meta.db.ExecContext(t.Context(), `DELETE FROM objects`); err != nil {
		t.Fatal(err)
	}

	rep := runReindex(t, s)
	if rep.Added != 3 || rep.Records != 3 || len(rep.Skipped) != 2 {
		t.Fatalf("Reindex: %+v, want 3 records added and the hole and the bad record skipped", rep)
	}
	var region *BadRegion
	if !errors.As(rep.Skipped[0].Err, &region) || region.Start != r1.offset || region.End != r1.offset+int64(RecordHeaderSize)+r1.storedLen+RecordTagSize || region.Tail {
		t.Errorf("Skipped[0] = %v, want a bad region over record 1", rep.Skipped[0].Err)
	}
	if !errors.Is(rep.Skipped[1].Err, ErrRecordAuth) {
		t.Errorf("Skipped[1] = %v, want ErrRecordAuth", rep.Skipped[1].Err)
	}
	got := tableText(t, s.meta, objectsDump)
	if !slices.Equal(got, want) {
		t.Errorf("objects after reindex:\n%q\nwant the rows of records 0, 2 and 4:\n%q", got, want)
	}
	// Fsck reads them back through their rows.
	if rep := runFsck(t, s); len(rep.Corrupt) != 0 || rep.Objects != 3 {
		t.Errorf("Fsck after reindex: %+v, want the 3 objects verified", rep)
	}
}

// Scan yields the records around a bad region and the region itself.
func TestPackReaderScan(t *testing.T) {
	c := mustCodec(t, testKey)
	dir := t.TempDir()
	w := mustCreate(t, dir, 1)
	recs := appendRecords(t, w, c, 0, 5)
	w.Close()
	path := filepath.Join(dir, PackFileName(1, false))
	end := recs[4].off + int64(len(recs[4].rec))

	type item struct {
		off    int64
		region BadRegion
	}
	scan := func(t *testing.T, path string) []item {
		t.Helper()
		var out []item
		for e, err := range mustReader(t, path).Scan() {
			var br *BadRegion
			switch {
			case err == nil:
				out = append(out, item{off: e.Offset})
			case errors.As(err, &br):
				out = append(out, item{off: -1, region: BadRegion{Start: br.Start, End: br.End, Tail: br.Tail}})
			default:
				t.Fatalf("Scan: %v", err)
			}
		}
		return out
	}
	offs := func(idx ...int) []item {
		var out []item
		for _, i := range idx {
			out = append(out, item{off: recs[i].off})
		}
		return out
	}

	if got, want := scan(t, path), offs(0, 1, 2, 3, 4); !slices.Equal(got, want) {
		t.Fatalf("clean pack: %v, want %v", got, want)
	}

	zeroBytes(t, path, recs[2].off, 4) // the magic of record 2
	want := append(offs(0, 1), item{off: -1, region: BadRegion{Start: recs[2].off, End: recs[3].off}})
	want = append(want, offs(3, 4)...)
	if got := scan(t, path); !slices.Equal(got, want) {
		t.Fatalf("record 2 damaged: %v, want %v", got, want)
	}

	if err := os.Truncate(path, end-10); err != nil {
		t.Fatal(err)
	}
	want = append(want[:len(want)-1], item{off: -1, region: BadRegion{Start: recs[4].off, End: end - 10, Tail: true}})
	if got := scan(t, path); !slices.Equal(got, want) {
		t.Fatalf("record 2 damaged and a torn tail: %v, want %v", got, want)
	}

	// In a sealed pack every bad region is ErrPackCorrupt.
	sealed, b := sealedPack(t, c, t.TempDir(), 3)
	b[PackHeaderSize] = 0
	sealed = writePack(t, filepath.Base(sealed), b, 0o400)
	n := 0
	for _, err := range mustReader(t, sealed).Scan() {
		if err != nil {
			n++
			if !errors.Is(err, ErrPackCorrupt) {
				t.Errorf("sealed pack: %v, want ErrPackCorrupt", err)
			}
		}
	}
	if n != 1 {
		t.Errorf("sealed pack: %d errors, want 1", n)
	}
}

// Issue #23 item 5: the doctor summary comes from objects.corrupt and
// packs.scrubbed_at_ms; reading it changes nothing.
func TestReadIntegrity(t *testing.T) {
	dir := t.TempDir()
	if _, err := ReadIntegrity(t.Context(), dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadIntegrity without a database: %v, want fs.ErrNotExist", err)
	}
	if _, err := os.Stat(filepath.Join(dir, MetaFileName)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadIntegrity created %s: %v", MetaFileName, err)
	}

	m := mustOpen(t, dir)
	for _, q := range []string{
		`INSERT INTO packs(id, path, size, live_bytes, sealed, scrubbed_at_ms) VALUES
			(1, '0000000001.pack', 1, 1, 1, 1766500000000), (2, '0000000002.pack', 1, 1, 1, 1766600000000),
			(3, '0000000003.pack.open', 1, 1, 0, NULL)`,
		`INSERT INTO objects(id, kind, plain_len, pack_id, offset, stored_len, corrupt) VALUES
			(x'01', 0, 1, 1, 29, 1, 1), (x'02', 0, 1, 1, 29, 1, 0), (x'03', 0, 1, 2, 29, 1, 1)`,
	} {
		if _, err := m.db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	mustClose(t, m)
	got, err := ReadIntegrity(t.Context(), dir)
	want := Integrity{Packs: 3, Unverified: 1, Corrupt: 2, LastCheck: time.UnixMilli(1766600000000)}
	if err != nil || got.Packs != want.Packs || got.Unverified != want.Unverified || got.Corrupt != want.Corrupt || !got.LastCheck.Equal(want.LastCheck) {
		t.Fatalf("ReadIntegrity = %+v, %v; want %+v", got, err, want)
	}

	// After Fsck every pack has its check time.
	s := openObjStore(t, t.TempDir(), testKeys(1))
	mustPut(t, s, []byte("x"))
	runFsck(t, s)
	got, err = ReadIntegrity(t.Context(), s.dir)
	if err != nil || got.Packs != 1 || got.Unverified != 0 || got.Corrupt != 0 || !got.LastCheck.Equal(fsckNow.Truncate(time.Millisecond)) {
		t.Fatalf("ReadIntegrity after Fsck = %+v, %v", got, err)
	}
}

// PR #38 review should-fix 2: a pack Fsck cannot read for a reason that
// is not damage (here a permission error) fails Fsck; no intact object is
// marked corrupt and no pack is recorded as checked.
func TestFsckIOErrorMarksNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode 000 file")
	}
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	id := mustPut(t, s, detBytes(1, 2000))
	path := packPath(t, dir, readObjectRow(t, s.meta, id))
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(path, 0o600) })

	_, err := Fsck(t.Context(), s.meta, objPacksDir(dir), testStoreID, s.keys, fsckNow)
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("Fsck of an unreadable pack: %v, want an error matching fs.ErrPermission", err)
	}
	if n := len(markedCorrupt(t, s.meta)); n != 0 {
		t.Errorf("%d objects marked corrupt after a permission error, want 0", n)
	}
	if n := queryInt(t, s.meta, `SELECT count(*) FROM packs WHERE scrubbed_at_ms IS NOT NULL`); n != 0 {
		t.Errorf("%d packs recorded as checked after a failed Fsck", n)
	}
}

// PR #38 review should-fix 3: a damaged stored_len that still parses
// makes one record span the next. Reindex rescans after the record that
// fails to decode, so the intact record inside the span is indexed.
func TestReindexRescansInsideBadRecord(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	var ids [][32]byte
	for i := range 4 {
		ids = append(ids, mustPut(t, s, append(compressible(5000), byte(i))))
	}
	r0, r1 := readObjectRow(t, s.meta, ids[0]), readObjectRow(t, s.meta, ids[1])
	if r0.storedLen == r0.plainLen {
		t.Fatal("record 0 is not compressed, so its stored_len is bound by plain_len")
	}
	want := rowsText(t, s.meta.db, "", `SELECT hex(id), kind, plain_len, pack_id, offset, stored_len, corrupt FROM objects
		WHERE id IN (?, ?, ?) ORDER BY id`, ids[1][:], ids[2][:], ids[3][:])
	if err := s.ObjectStore.Close(); err != nil {
		t.Fatal(err)
	}
	// Widen record 0 over record 1.
	path := packPath(t, dir, r0)
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	b := binary.LittleEndian.AppendUint32(nil, uint32(r0.storedLen+int64(RecordHeaderSize)+r1.storedLen+RecordTagSize))
	if _, err := f.WriteAt(b, r0.offset+46); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := s.meta.db.ExecContext(t.Context(), `DELETE FROM objects`); err != nil {
		t.Fatal(err)
	}

	rep := runReindex(t, s)
	if rep.Added != 3 || len(rep.Skipped) != 1 || !errors.Is(rep.Skipped[0].Err, ErrRecordAuth) {
		t.Fatalf("Reindex: %+v, want records 1 to 3 added and record 0 skipped", rep)
	}
	if got := tableText(t, s.meta, objectsDump); !slices.Equal(got, want) {
		t.Errorf("objects after reindex:\n%q\nwant\n%q", got, want)
	}
}

// PR #38 review nit 4: a pack file without a packs row is listed, with
// no corruption claimed (the next open or a reindex adds the row).
func TestFsckListsUnindexedPack(t *testing.T) {
	s, _ := multiPackStore(t)
	if _, err := s.meta.db.ExecContext(t.Context(), `DELETE FROM packs WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	rep := runFsck(t, s)
	if !slices.Equal(rep.Unindexed, []uint64{2}) {
		t.Fatalf("Unindexed = %v, want [2]", rep.Unindexed)
	}
}

// PR #38 review nit 5: a row that points at a damaged record is repointed
// to an intact copy of the same id found in the packs.
func TestReindexRepointsToIntactCopy(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	content := detBytes(5, 3000)
	id := mustPut(t, s, content)
	first := readObjectRow(t, s.meta, id)
	if _, err := s.meta.db.ExecContext(t.Context(), `DELETE FROM objects WHERE id = ?`, id[:]); err != nil {
		t.Fatal(err)
	}
	mustPut(t, s, content) // a second record of the same id; the row points at it
	second := readObjectRow(t, s.meta, id)
	if second.offset == first.offset {
		t.Fatal("the second Put did not append a second record")
	}
	if err := s.ObjectStore.Close(); err != nil {
		t.Fatal(err)
	}
	flipByte(t, packPath(t, dir, second), second.offset+RecordHeaderSize+5)

	rep := runReindex(t, s)
	if rep.Repaired != 1 || rep.Added != 0 {
		t.Fatalf("Reindex: %+v, want the row repointed", rep)
	}
	if got := readObjectRow(t, s.meta, id); got.offset != first.offset || got.corrupt != 0 {
		t.Fatalf("row after reindex at offset %d corrupt %d, want the intact copy at %d", got.offset, got.corrupt, first.offset)
	}
	// The damaged copy is in the open pack, so Fsck authenticates it and
	// reports it as damage, not as an orphan (issue #86).
	if rep := runFsck(t, s); len(rep.Corrupt) != 0 || rep.Orphans != 0 || len(rep.PackProblems) != 1 {
		t.Fatalf("Fsck after reindex: %+v, want no corrupt object and the damaged copy as a pack problem", rep)
	}
}

// Issue #86 (P1-FR-36): Fsck authenticates every whole record of the open
// pack, orphans included. With the objects rows lost, a damaged record
// there is damage, not an orphan; a damaged record that a row references
// is that row's corruption only, not also a damaged pack.
func TestFsckAuthenticatesOpenPackOrphans(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	var ids [][32]byte
	for i := range 3 {
		ids = append(ids, mustPut(t, s, detBytes(uint64(20+i), 3000)))
	}
	r1 := readObjectRow(t, s.meta, ids[1])
	path := packPath(t, dir, r1)
	if !strings.HasSuffix(path, OpenPackExt) {
		t.Fatalf("pack %s, want the open pack", path)
	}
	flipByte(t, path, r1.offset+RecordHeaderSize+r1.storedLen) // its tag

	rep := runFsck(t, s)
	if got := corruptIDs(t, rep); len(got) != 1 || got[ids[1]] == nil || len(rep.PackProblems) != 0 {
		t.Fatalf("Fsck with a damaged referenced record: %+v, want only its row corrupt", rep)
	}

	if _, err := s.meta.db.ExecContext(t.Context(), `DELETE FROM objects`); err != nil {
		t.Fatal(err)
	}
	rep = runFsck(t, s)
	if rep.OK() || len(rep.PackProblems) != 1 || rep.PackProblems[0].Seq != uint64(r1.packID) {
		t.Fatalf("Fsck with a damaged unreferenced record: %+v, want one problem in pack %d", rep, r1.packID)
	}
	if msg := rep.PackProblems[0].Err.Error(); !strings.Contains(msg, fmt.Sprintf("offset %d", r1.offset)) {
		t.Errorf("problem %q, want it to name offset %d", msg, r1.offset)
	}
	if rep.Orphans != 2 || rep.Records != 3 {
		t.Errorf("Orphans %d, Records %d; want the 2 intact records as orphans of 3", rep.Orphans, rep.Records)
	}
}

// PR #87 review: a record damaged while the open pack had no writer was
// folded into the footer hash at the next seal, so Verify passes. Since
// issue #88 the object store sets such a pack aside instead, but a pack
// sealed by an older binary, or sealed through the pack layer alone,
// which has no key, can still hold one. Fsck authenticates it once its
// row is gone.
func TestFsckAuthenticatesSealedPackOrphans(t *testing.T) {
	dir := t.TempDir()
	keys := testKeys(1)
	s := openObjStore(t, dir, keys)
	var ids [][32]byte
	for i := range 3 {
		ids = append(ids, mustPut(t, s, detBytes(uint64(30+i), 3000)))
	}
	r1 := readObjectRow(t, s.meta, ids[1])
	path := packPath(t, dir, r1)
	s.close()
	flipByte(t, path, r1.offset+RecordHeaderSize+r1.storedLen) // its tag

	w, err := OpenPackWriter(path, testStoreID)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Seal(); err != nil {
		t.Fatal(err)
	}
	s = openObjStore(t, dir, keys)
	if p := packPath(t, dir, r1); !strings.HasSuffix(p, SealedPackExt) {
		t.Fatalf("pack %s, want it sealed", p)
	}
	if _, err := s.meta.db.ExecContext(t.Context(), `DELETE FROM objects`); err != nil {
		t.Fatal(err)
	}
	rep := runFsck(t, s)
	if rep.OK() || len(rep.PackProblems) != 1 || rep.Orphans != 2 {
		t.Fatalf("Fsck with a damaged record in a sealed pack: %+v, want one pack problem and 2 orphans", rep)
	}
	if msg := rep.PackProblems[0].Err.Error(); !strings.Contains(msg, fmt.Sprintf("offset %d", r1.offset)) {
		t.Errorf("problem %q, want it to name offset %d", msg, r1.offset)
	}
}

// rws doctor reads a version 2 database that no daemon of this binary has
// migrated yet: ReadIntegrity needs only version 1 columns and must not
// refuse it (T1.2.15).
func TestReadIntegrityV2Database(t *testing.T) {
	dir := t.TempDir()
	m, err := openMeta(t.Context(), dir, migrations[:2])
	if err != nil {
		t.Fatal(err)
	}
	mustClose(t, m)
	if got, err := ReadIntegrity(t.Context(), dir); err != nil || got.Packs != 0 {
		t.Fatalf("ReadIntegrity of a version 2 database = %+v, %v; want no packs and no error", got, err)
	}
}

// Issue #88 (PR #87 second review): a sealed pack that fails Verify still
// has its unreferenced records checked one by one. A damaged one is
// reported with its offset and is not an orphan; the intact ones are
// orphans.
func TestFsckChecksOrphansOfPackThatFailsVerify(t *testing.T) {
	dir := t.TempDir()
	keys := testKeys(1)
	s := openObjStore(t, dir, keys)
	var ids [][32]byte
	for i := range 3 {
		ids = append(ids, mustPut(t, s, detBytes(uint64(80+i), 3000)))
	}
	r1 := readObjectRow(t, s.meta, ids[1])
	var intact int64
	for _, i := range []int{0, 2} {
		r := readObjectRow(t, s.meta, ids[i])
		intact += RecordHeaderSize + r.storedLen + RecordTagSize
	}
	if err := s.w.Seal(); err != nil {
		t.Fatal(err)
	}
	s.close()
	path := filepath.Join(objPacksDir(dir), PackFileName(1, true))
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	flipByte(t, path, r1.offset+RecordHeaderSize+r1.storedLen) // its tag, after the seal
	s = openObjStore(t, dir, keys)
	if _, err := s.meta.db.ExecContext(t.Context(), `DELETE FROM objects`); err != nil {
		t.Fatal(err)
	}

	rep := runFsck(t, s)
	if rep.OK() || len(rep.PackProblems) != 2 || rep.Orphans != 2 || rep.Records != 3 {
		t.Fatalf("Fsck with a damaged record in a sealed pack that fails Verify: %+v, want 2 pack problems (Verify and the record), 2 orphans of 3 records", rep)
	}
	var verify, record int
	for _, p := range rep.PackProblems {
		msg := p.Err.Error()
		switch {
		case p.Seq != 1:
			t.Errorf("problem in pack %d: %v, want pack 1", p.Seq, p.Err)
		case strings.Contains(msg, "BLAKE3 mismatch"):
			verify++
		case strings.Contains(msg, fmt.Sprintf("offset %d", r1.offset)):
			record++
		default:
			t.Errorf("unexpected problem: %v", p.Err)
		}
	}
	if verify != 1 || record != 1 {
		t.Errorf("%d Verify problems and %d record problems, want one of each: %+v", verify, record, rep.PackProblems)
	}
	if rep.OrphanBytes != intact {
		t.Errorf("OrphanBytes %d, want the 2 intact records", rep.OrphanBytes)
	}
}
