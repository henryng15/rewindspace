package store

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// damagedPackPath is the path of pack seq once it is set aside.
func damagedPackPath(dir string, seq uint64) string {
	return filepath.Join(objPacksDir(dir), packName(seq, DamagedPackExt))
}

// holeStore puts seven 3000-byte blobs into the open pack 1, closes the
// object store and zeroes the bytes from inside record 2's payload to
// inside record 4's header, so record 3 starts a hole that ends at record
// 5. It returns the store (meta still open), the ids and contents, and
// the pack bytes after the damage.
func holeStore(t *testing.T) (*objStore, [][32]byte, [][]byte, []byte) {
	t.Helper()
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	var ids [][32]byte
	var contents [][]byte
	for i := range 7 {
		c := detBytes(uint64(40+i), 3000)
		contents = append(contents, c)
		ids = append(ids, mustPut(t, s, c))
	}
	if err := s.ObjectStore.Close(); err != nil {
		t.Fatal(err)
	}
	r2, r4 := readObjectRow(t, s.meta, ids[2]), readObjectRow(t, s.meta, ids[4])
	path := openPackPath(dir, r2)
	from := r2.offset + RecordHeaderSize + 100
	zeroBytes(t, path, from, int(r4.offset+10-from))
	return s, ids, contents, readFile(t, path)
}

// reopen opens another object store over s's metadata and packs.
func reopen(t *testing.T, s *objStore) *ObjectStore {
	t.Helper()
	o, err := OpenObjectStore(t.Context(), s.meta, objPacksDir(s.dir), testStoreID, s.keys)
	if err != nil {
		t.Fatalf("OpenObjectStore: %v", err)
	}
	t.Cleanup(func() { o.Close() })
	return o
}

// holeItems are the objects of holeStore whose records overlap the hole.
var holeItems = []int{2, 3, 4}

// checkDamaged checks the store after damage was found in pack 1: the
// pack is set aside unchanged, the objects that bad names (for holeStore,
// holeItems) are marked corrupt and fail Get, and the others read back,
// by Get and by offset.
func checkDamaged(t *testing.T, s *objStore, o *ObjectStore, ids [][32]byte, contents [][]byte, damaged []byte, bad []int) {
	t.Helper()
	path := damagedPackPath(s.dir, 1)
	if got := readFile(t, path); !bytes.Equal(got, damaged) {
		t.Fatalf("damaged pack has %d bytes that differ from the %d after the damage: it was changed", len(got), len(damaged))
	}
	if _, err := os.Stat(filepath.Join(objPacksDir(s.dir), PackFileName(1, false))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("open name of the damaged pack: %v, want it gone", err)
	}
	var name string
	var sealed int
	if err := s.meta.db.QueryRowContext(t.Context(), `SELECT path, sealed FROM packs WHERE id = 1`).Scan(&name, &sealed); err != nil {
		t.Fatal(err)
	}
	if name != packName(1, DamagedPackExt) || sealed != 0 {
		t.Fatalf("packs row of pack 1: path %q, sealed %d; want the damaged name, not sealed", name, sealed)
	}
	want := map[[32]byte]bool{}
	for _, i := range bad {
		want[ids[i]] = true
	}
	if got := markedCorrupt(t, s.meta); !maps.Equal(got, want) {
		t.Fatalf("%d objects marked corrupt, want the %d damaged ones %v", len(got), len(want), bad)
	}
	r := mustReader(t, path)
	defer r.Close()
	for i, id := range ids {
		got, err := o.Get(t.Context(), id)
		if want[id] {
			if !errors.Is(err, ErrObjectCorrupt) {
				t.Errorf("Get(damaged object %d): %v, want ErrObjectCorrupt", i, err)
			}
			continue
		}
		if err != nil || !bytes.Equal(got, contents[i]) {
			t.Errorf("Get(object %d): %d bytes, %v; want its content", i, len(got), err)
		}
		rec, err := r.ReadRecord(readObjectRow(t, s.meta, id).offset)
		if err != nil {
			t.Errorf("record %d by offset: %v", i, err)
			continue
		}
		if h, plain, err := mustCodec(t, s.keys.AEAD[:]).Decode(rec); err != nil || h.ObjectID != id || !bytes.Equal(plain, contents[i]) {
			t.Errorf("record %d by offset does not decode to its object: %v", i, err)
		}
	}
}

// T1.1.9 Done when, issue #26 and #35: a hole in the middle of the open
// pack. The store opens, sets the pack aside as damaged without cutting
// anything, marks the objects in the hole, and new records go to a new
// open pack; after a close and reopen nothing of that changes; Reindex
// finds the records after the hole.
func TestObjectOpenSetsAsideDamagedOpenPack(t *testing.T) {
	s, ids, contents, damaged := holeStore(t)
	o := reopen(t, s)
	checkDamaged(t, s, o, ids, contents, damaged, holeItems)

	extra := [][]byte{detBytes(90, 2000)}
	newID, err := o.Put(t.Context(), extra[0])
	if err != nil {
		t.Fatalf("Put after the hole: %v", err)
	}
	if r := readObjectRow(t, s.meta, newID); r.packID != 2 {
		t.Fatalf("new record in pack %d, want the new open pack 2", r.packID)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}

	// Close and reopen: still damaged, marks kept, appends go on in pack 2.
	o = reopen(t, s)
	checkDamaged(t, s, o, ids, contents, damaged, holeItems)
	extra = append(extra, detBytes(91, 2000))
	id2, err := o.Put(t.Context(), extra[1])
	if err != nil {
		t.Fatalf("Put after reopen: %v", err)
	}
	if r := readObjectRow(t, s.meta, id2); r.packID != 2 {
		t.Fatalf("record after reopen in pack %d, want pack 2 again", r.packID)
	}
	if got := packFiles(t, s.dir); !slices.Equal(got, []string{packName(1, DamagedPackExt), PackFileName(2, false)}) {
		t.Fatalf("pack files %q, want the damaged pack 1 and the open pack 2", got)
	}
	for i, id := range []([32]byte){newID, id2} {
		if got, err := o.Get(t.Context(), id); err != nil || !bytes.Equal(got, extra[i]) {
			t.Fatalf("Get(new object %d): %v", i, err)
		}
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}

	// Reindex without rows finds the records before and after the hole.
	if _, err := s.meta.db.ExecContext(t.Context(), `DELETE FROM objects`); err != nil {
		t.Fatal(err)
	}
	rep := runReindex(t, s)
	if rep.Added != 6 {
		t.Fatalf("Reindex: %+v, want objects 0, 1, 5, 6 and the two new ones added", rep)
	}
	for _, i := range []int{0, 1, 5, 6} {
		if r := readObjectRow(t, s.meta, ids[i]); r.packID != 1 {
			t.Errorf("object %d reindexed into pack %d, want 1", i, r.packID)
		}
	}
	if got := readFile(t, damagedPackPath(s.dir, 1)); !bytes.Equal(got, damaged) {
		t.Fatal("Reindex changed the damaged pack")
	}
}

// A crash after the rename but before the transaction that records it
// leaves a damaged pack whose row still has the open name and no marks:
// the next open records the name and marks the objects.
func TestObjectOpenMarksDamagedPackAfterCrash(t *testing.T) {
	s, ids, contents, damaged := holeStore(t)
	if err := os.Rename(filepath.Join(objPacksDir(s.dir), PackFileName(1, false)), damagedPackPath(s.dir, 1)); err != nil {
		t.Fatal(err)
	}
	o := reopen(t, s)
	checkDamaged(t, s, o, ids, contents, damaged, holeItems)
}

// Fsck and Get on a store whose damaged pack row still has the open
// name (the crash above, before any open) find the file by its damaged
// name: the objects outside the hole are not reported corrupt.
func TestFsckFindsDamagedPackByName(t *testing.T) {
	s, ids, _, _ := holeStore(t)
	if err := os.Rename(filepath.Join(objPacksDir(s.dir), PackFileName(1, false)), damagedPackPath(s.dir, 1)); err != nil {
		t.Fatal(err)
	}
	rep := runFsck(t, s)
	want := map[[32]byte]bool{ids[2]: true, ids[3]: true, ids[4]: true}
	if got := corruptIDs(t, rep); len(got) != len(want) || got[ids[2]] == nil || got[ids[3]] == nil || got[ids[4]] == nil {
		t.Fatalf("Fsck found %d corrupt objects, want the 3 in the hole: %+v", len(got), rep.Corrupt)
	}
	if len(rep.PackProblems) != 1 || rep.PackProblems[0].Seq != 1 || !errors.Is(rep.PackProblems[0].Err, ErrPackCorrupt) {
		t.Fatalf("PackProblems %+v, want the hole in pack 1", rep.PackProblems)
	}
	if len(rep.Unindexed) != 0 {
		t.Fatalf("Unindexed %v, want none", rep.Unindexed)
	}
}

// The damaged name parses, is read like an open pack and takes no
// appends.
func TestDamagedPackName(t *testing.T) {
	name := packName(7, DamagedPackExt)
	if name != "0000000007.pack.damaged" {
		t.Fatalf("damaged name %q", name)
	}
	seq, ext, err := parsePackFileName(name)
	if err != nil || seq != 7 || ext != DamagedPackExt {
		t.Fatalf("parsePackFileName(%q) = %d, %q, %v", name, seq, ext, err)
	}
	if _, _, err := parsePackFileName("7.pack.damaged"); !errors.Is(err, ErrPackHeader) {
		t.Fatalf("non-canonical damaged name: %v, want ErrPackHeader", err)
	}

	c := mustCodec(t, testKey)
	dir := t.TempDir()
	w := mustCreate(t, dir, 7)
	recs := appendRecords(t, w, c, 0, 3)
	if err := w.Sync(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	path := filepath.Join(dir, name)
	if err := os.Rename(w.Path(), path); err != nil {
		t.Fatal(err)
	}
	if w, err := OpenPackWriter(path, testStoreID); !errors.Is(err, ErrPackCorrupt) {
		if err == nil {
			w.Close()
		}
		t.Fatalf("OpenPackWriter(damaged): %v, want ErrPackCorrupt", err)
	}
	r := mustReader(t, path)
	defer r.Close()
	if r.Sealed() {
		t.Fatal("damaged pack reads as sealed")
	}
	n := 0
	for e, err := range r.Records() {
		if err != nil || e.Offset != recs[n].off {
			t.Fatalf("record %d: offset %d, %v", n, e.Offset, err)
		}
		n++
	}
	if n != 3 {
		t.Fatalf("%d records, want 3", n)
	}
}

// Issue #35 item 4: a row marked corrupt is not a dedup hit. Put stores
// the content again, repoints the row and clears the mark, and the old
// record no longer counts in live_bytes.
func TestObjectPutStoresAgainOverCorruptRow(t *testing.T) {
	t.Run("blob", func(t *testing.T) {
		dir := t.TempDir()
		s := openObjStore(t, dir, testKeys(1))
		content := detBytes(7, 3000)
		id := mustPut(t, s, content)
		old := readObjectRow(t, s.meta, id)
		recSize := int64(RecordHeaderSize) + old.storedLen + RecordTagSize
		flipByte(t, openPackPath(dir, old), old.offset+RecordHeaderSize+5)
		if _, err := s.meta.db.ExecContext(t.Context(), `UPDATE objects SET corrupt = 1 WHERE id = ?`, id[:]); err != nil {
			t.Fatal(err)
		}

		if got := mustPut(t, s, content); got != id {
			t.Fatalf("Put returned another id")
		}
		r := readObjectRow(t, s.meta, id)
		if r.offset == old.offset || r.corrupt != 0 {
			t.Fatalf("row at offset %d corrupt %d, want a new record (old at %d) and the mark cleared", r.offset, r.corrupt, old.offset)
		}
		mustGet(t, s, id, content)
		if n := packRecords(t, dir); n != 2 {
			t.Fatalf("%d records, want the damaged one and the new one", n)
		}
		if live := queryInt(t, s.meta, `SELECT live_bytes FROM packs WHERE id = ?`, r.packID); live != recSize {
			t.Fatalf("live_bytes %d, want %d: only the new record is referenced", live, recSize)
		}
		// A row that is not marked stays a dedup hit.
		mustPut(t, s, content)
		if n := packRecords(t, dir); n != 2 {
			t.Fatalf("%d records after a third Put, want 2", n)
		}
	})
	t.Run("chunk", func(t *testing.T) {
		dir := t.TempDir()
		s := openObjStore(t, dir, testKeys(1))
		content := goldenInput(6 << 20)
		id := mustPut(t, s, content)
		cids := chunkRows(t, s.meta, id)
		before := packRecords(t, dir)
		old := readObjectRow(t, s.meta, cids[1])
		flipByte(t, openPackPath(dir, old), old.offset+RecordHeaderSize+5)
		// As Fsck marks them: the chunk and the manifest that lists it.
		if _, err := s.meta.db.ExecContext(t.Context(), `UPDATE objects SET corrupt = 1 WHERE id IN (?, ?)`, id[:], cids[1][:]); err != nil {
			t.Fatal(err)
		}

		mustPut(t, s, content)
		mustGet(t, s, id, content)
		if got := markedCorrupt(t, s.meta); len(got) != 0 {
			t.Fatalf("%d rows still marked corrupt", len(got))
		}
		if n := packRecords(t, dir); n != before+2 {
			t.Fatalf("%d records, want %d: the damaged chunk and the manifest stored again, the other chunks not", n, before+2)
		}
		if r := readObjectRow(t, s.meta, cids[1]); r.offset == old.offset {
			t.Fatal("chunk row still points at the damaged record")
		}
	})
}

// A manifest elsewhere that lists a chunk in the hole is marked too, so a
// later Put of that content is not a dedup hit.
func TestObjectOpenMarksManifestOfDamagedChunk(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	content := goldenInput(6 << 20)
	id := mustPut(t, s, content)
	cids := chunkRows(t, s.meta, id)
	small := mustPut(t, s, detBytes(3, 3000)) // a record after the hole
	if err := s.ObjectStore.Close(); err != nil {
		t.Fatal(err)
	}
	r1 := readObjectRow(t, s.meta, cids[1])
	zeroBytes(t, openPackPath(dir, r1), r1.offset, 64)

	o := reopen(t, s)
	got := markedCorrupt(t, s.meta)
	if !got[cids[1]] || !got[id] || got[small] {
		t.Fatalf("marked %d rows: chunk %v, manifest %v, record after the hole %v; want the chunk and its manifest only",
			len(got), got[cids[1]], got[id], got[small])
	}
	if _, err := o.Put(t.Context(), content); err != nil {
		t.Fatal(err)
	}
	if b, err := o.Get(t.Context(), id); err != nil || !bytes.Equal(b, content) {
		t.Fatalf("Get after storing the content again: %v", err)
	}
}

// Issue #39 item 1: Fsck marks the objects of a pack whose packs row was
// lost, a chunk and the manifest that lists it included. Reindex restores
// the row and clears every mark on a row whose record it authenticated,
// so Get and Fsck agree again.
func TestReindexClearsStaleCorruptMark(t *testing.T) {
	s, contents := multiPackStore(t)
	var blob, manifest [32]byte
	for id, c := range contents {
		switch {
		case len(c) > chunkThreshold:
			manifest = id
		case bytes.Equal(c, detBytes(200, 1000)): // the first blob, in pack 1 with two others
			blob = id
		}
	}
	chunk := chunkRows(t, s.meta, manifest)[0]
	lost := []int64{readObjectRow(t, s.meta, blob).packID, readObjectRow(t, s.meta, chunk).packID}
	if lost[0] == lost[1] {
		t.Fatal("the blob and the chunk share a pack")
	}
	for _, seq := range lost {
		if _, err := s.meta.db.ExecContext(t.Context(), `DELETE FROM packs WHERE id = ?`, seq); err != nil {
			t.Fatal(err)
		}
	}
	runFsck(t, s)
	marked := markedCorrupt(t, s.meta)
	if !marked[blob] || !marked[chunk] || !marked[manifest] {
		t.Fatalf("Fsck marked %d rows, want the blob, the chunk and its manifest among them", len(marked))
	}

	rep := runReindex(t, s)
	if rep.Cleared != len(marked) {
		t.Fatalf("Reindex cleared %d marks, want %d: %+v", rep.Cleared, len(marked), rep)
	}
	if got := markedCorrupt(t, s.meta); len(got) != 0 {
		t.Fatalf("%d rows still marked corrupt after reindex", len(got))
	}
	if rep := runFsck(t, s); !rep.OK() {
		t.Fatalf("Fsck after reindex: %+v, want clean", rep)
	}
}

// Reindex does not clear the mark of a manifest whose chunk is damaged,
// even though the manifest's own record authenticates.
func TestReindexKeepsMarkOfManifestWithDamagedChunk(t *testing.T) {
	s, contents := multiPackStore(t)
	var manifest [32]byte
	for id, c := range contents {
		if len(c) > chunkThreshold {
			manifest = id
		}
	}
	chunk := chunkRows(t, s.meta, manifest)[0]
	if err := s.ObjectStore.Close(); err != nil {
		t.Fatal(err)
	}
	r := readObjectRow(t, s.meta, chunk)
	path := packPath(t, s.dir, r)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	flipByte(t, path, r.offset+RecordHeaderSize+5)
	runFsck(t, s)
	if got := markedCorrupt(t, s.meta); !got[chunk] || !got[manifest] {
		t.Fatalf("Fsck did not mark the chunk and its manifest")
	}
	runReindex(t, s)
	if got := markedCorrupt(t, s.meta); !got[chunk] || !got[manifest] {
		t.Fatalf("after reindex: chunk marked %v, manifest marked %v; want both still marked", got[chunk], got[manifest])
	}
}

// PR #41 review, blocking 1: a row that points at an intact record but
// carries a wrong kind or length fails Get, and Fsck marks it. Reindex
// must not just clear that mark: it repairs the row from the record it
// authenticated, so Get reads the object back and the mark is honest.
func TestReindexRepairsRowOfAuthenticatedRecord(t *testing.T) {
	for _, tc := range []struct{ name, set string }{
		{"plain_len", `plain_len = plain_len + 1`},
		{"stored_len", `stored_len = stored_len + 1`},
		{"kind", `kind = 2`}, // a chunk, while the record is a blob
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openObjStore(t, t.TempDir(), testKeys(1))
			content := detBytes(11, 3000)
			id := mustPut(t, s, content)
			want := readObjectRow(t, s.meta, id)
			if _, err := s.meta.db.ExecContext(t.Context(), `UPDATE objects SET `+tc.set+` WHERE id = ?`, id[:]); err != nil {
				t.Fatal(err)
			}
			runFsck(t, s)
			if !markedCorrupt(t, s.meta)[id] {
				t.Fatal("Fsck did not mark the row")
			}

			runReindex(t, s)
			got := readObjectRow(t, s.meta, id)
			if got != want {
				t.Fatalf("row after reindex %+v, want it repaired to %+v", got, want)
			}
			mustGet(t, s, id, content)
		})
	}
}

// PR #41 review, nit 1: a damaged pack whose packs row is missing marks
// only the objects in the hole, not every object that points into it.
func TestObjectOpenDamagedPackWithoutRowMarksOnlyHole(t *testing.T) {
	s, ids, contents, damaged := holeStore(t)
	if _, err := s.meta.db.ExecContext(t.Context(), `DELETE FROM packs WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	o := reopen(t, s)
	checkDamaged(t, s, o, ids, contents, damaged, holeItems)
}

// Issue #88 (owner decision of 2026-12-25, option a): a record of the open
// pack damaged while the store was closed has a valid structure, so
// recovery keeps it. The object store authenticates the records of the
// pack when it reopens it: the record fails, so the pack is set aside as
// damaged, unchanged, like a pack with a hole. Its object is marked
// corrupt and fails Get, the other objects read back from the damaged
// pack, new records go to a new open pack, and the damaged record is
// never sealed in: sealing the new pack leaves pack 1 as it is, and Fsck
// finds only the one corrupt object. A Put of the damaged content stores
// it again.
func TestObjectOpenSetsAsideOpenPackThatFailsAuthentication(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	var ids [][32]byte
	var contents [][]byte
	for i := range 5 {
		c := detBytes(uint64(60+i), 3000)
		contents = append(contents, c)
		ids = append(ids, mustPut(t, s, c))
	}
	if err := s.ObjectStore.Close(); err != nil {
		t.Fatal(err)
	}
	r2 := readObjectRow(t, s.meta, ids[2])
	path := openPackPath(dir, r2)
	flipByte(t, path, r2.offset+RecordHeaderSize+r2.storedLen) // its tag
	damaged := readFile(t, path)

	o := reopen(t, s)
	if got := packFiles(t, dir); !slices.Equal(got, []string{packName(1, DamagedPackExt)}) {
		t.Fatalf("pack files after reopen %q, want only the damaged pack 1", got)
	}
	checkDamaged(t, s, o, ids, contents, damaged, []int{2})

	newID, err := o.Put(t.Context(), detBytes(99, 2000))
	if err != nil {
		t.Fatalf("Put after reopen: %v", err)
	}
	if r := readObjectRow(t, s.meta, newID); r.packID != 2 {
		t.Fatalf("new record in pack %d, want the new open pack 2", r.packID)
	}
	o.mu.Lock()
	err = o.w.Seal()
	o.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if got := packFiles(t, dir); !slices.Equal(got, []string{packName(1, DamagedPackExt), PackFileName(2, true)}) {
		t.Fatalf("pack files after the seal %q, want the damaged pack 1 and the sealed pack 2", got)
	}
	if got := readFile(t, damagedPackPath(dir, 1)); !bytes.Equal(got, damaged) {
		t.Fatal("the damaged pack changed")
	}
	rep := runFsck(t, s)
	if got := corruptIDs(t, rep); len(got) != 1 || got[ids[2]] == nil || len(rep.PackProblems) != 0 {
		t.Fatalf("Fsck: %+v, want only object 2 corrupt", rep)
	}

	if id, err := o.Put(t.Context(), contents[2]); err != nil || id != ids[2] {
		t.Fatalf("Put of the damaged content: %v", err)
	}
	if got, err := o.Get(t.Context(), ids[2]); err != nil || !bytes.Equal(got, contents[2]) {
		t.Fatalf("Get after the content was stored again: %v", err)
	}
}

// Issue #88: a torn tail is still only cut. A store whose open pack ends
// in part of a record, and whose whole records all authenticate, opens
// with the tail cut and the same open pack taking appends; nothing is set
// aside or marked.
func TestObjectOpenCutsTornTailWithoutSettingAside(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	var ids [][32]byte
	var contents [][]byte
	for i := range 3 {
		c := detBytes(uint64(70+i), 3000)
		contents = append(contents, c)
		ids = append(ids, mustPut(t, s, c))
	}
	if err := s.ObjectStore.Close(); err != nil {
		t.Fatal(err)
	}
	r2 := readObjectRow(t, s.meta, ids[2])
	path := openPackPath(dir, r2)
	whole := readFile(t, path)
	rec := whole[r2.offset:]
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(rec[:len(rec)/2]); err != nil { // half a copy: a torn write
		t.Fatal(err)
	}
	f.Close()

	o := reopen(t, s)
	if got := packFiles(t, dir); !slices.Equal(got, []string{PackFileName(1, false)}) {
		t.Fatalf("pack files after reopen %q, want the open pack 1 only", got)
	}
	if got := readFile(t, path); !bytes.Equal(got, whole) {
		t.Fatalf("open pack has %d bytes, want the %d before the torn write", len(got), len(whole))
	}
	if got := markedCorrupt(t, s.meta); len(got) != 0 {
		t.Fatalf("%d objects marked corrupt, want none", len(got))
	}
	for i, id := range ids {
		if got, err := o.Get(t.Context(), id); err != nil || !bytes.Equal(got, contents[i]) {
			t.Errorf("Get(object %d): %v", i, err)
		}
	}
	newID, err := o.Put(t.Context(), detBytes(98, 2000))
	if err != nil {
		t.Fatal(err)
	}
	if r := readObjectRow(t, s.meta, newID); r.packID != 1 {
		t.Fatalf("new record in pack %d, want the open pack 1", r.packID)
	}
}
