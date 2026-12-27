package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

// smallPacks makes packs hold five 3000-byte blobs.
func smallPacks(t *testing.T) {
	t.Helper()
	old := MaxPackSize
	t.Cleanup(func() { MaxPackSize = old })
	MaxPackSize = PackHeaderSize + 5*int64(RecordHeaderSize+3000+64+RecordTagSize) + PackFooterSize
}

func blob(i int) []byte { return detBytes(uint64(1000+i), 3000) }

// putBlobs puts blobs 0 to n-1 and releases their holds.
func putBlobs(t *testing.T, s *objStore, n int) [][32]byte {
	t.Helper()
	var ids [][32]byte
	for i := range n {
		ids = append(ids, mustPut(t, s, blob(i)))
		s.Release(ids[i])
	}
	return ids
}

// sweptRows removes the objects rows of ids, as a sweep does.
func sweptRows(t *testing.T, s *objStore, ids ...[32]byte) {
	t.Helper()
	for _, id := range ids {
		if _, err := s.meta.db.ExecContext(t.Context(), `DELETE FROM objects WHERE id = ?`, id[:]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.meta.db.ExecContext(t.Context(), countLiveBytes, RecordHeaderSize+RecordTagSize); err != nil {
		t.Fatal(err)
	}
}

func compact(t *testing.T, o *ObjectStore) CompactReport {
	t.Helper()
	r, err := o.Compact(t.Context())
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	return r
}

func packExists(s *objStore, seq uint64, ext string) bool {
	_, err := os.Stat(filepath.Join(objPacksDir(s.dir), packName(seq, ext)))
	return err == nil
}

// checkFsck closes s and runs Fsck, which must find nothing but the
// corrupt objects in bad.
func checkFsck(t *testing.T, s *objStore, o *ObjectStore, bad ...[32]byte) {
	t.Helper()
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	rep, err := Fsck(t.Context(), s.meta, objPacksDir(s.dir), testStoreID, s.keys, gcNow)
	if err != nil {
		t.Fatalf("Fsck: %v", err)
	}
	if len(rep.PackProblems) != 0 || len(rep.Corrupt) != len(bad) {
		t.Fatalf("Fsck: pack problems %v, corrupt %v, want %d corrupt", rep.PackProblems, rep.Corrupt, len(bad))
	}
}

func TestCompactRewritesMostlyDeadSealedPacks(t *testing.T) {
	smallPacks(t)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	ids := putBlobs(t, s, 17) // packs 1 to 3 sealed, pack 4 open
	// Pack 1 keeps one of five, pack 2 none, pack 3 three.
	sweptRows(t, s, ids[1], ids[2], ids[3], ids[4])
	sweptRows(t, s, ids[5:10]...)
	sweptRows(t, s, ids[10], ids[11])
	r := compact(t, s.ObjectStore)
	if r.Packs != 2 || r.Moved != 1 || r.Kept != 0 || r.Lost != 0 || r.Bytes < 10*3000 {
		t.Fatalf("Compact = %+v, want packs 1 and 2 removed and one object moved", r)
	}
	for seq, want := range map[uint64]bool{1: false, 2: false, 3: true} {
		if got := packExists(s, seq, SealedPackExt); got != want {
			t.Errorf("sealed pack %d exists = %v, want %v", seq, got, want)
		}
	}
	if n := queryInt(t, s.meta, `SELECT count(*) FROM packs WHERE id IN (1, 2)`); n != 0 {
		t.Errorf("%d packs rows of removed packs", n)
	}
	for _, i := range []int{0, 12, 13, 14, 15, 16} {
		mustGet(t, s, ids[i], blob(i))
	}
	checkLiveBytes(t, s.meta)
	if r := compact(t, s.ObjectStore); r != (CompactReport{}) {
		t.Fatalf("second Compact = %+v, want nothing to do", r)
	}
	// A store opened again reads and writes.
	if err := s.ObjectStore.Close(); err != nil {
		t.Fatal(err)
	}
	o := reopen(t, s)
	got, err := o.Get(t.Context(), ids[0])
	if err != nil || !bytes.Equal(got, blob(0)) {
		t.Fatalf("moved object after reopen: %v", err)
	}
	checkFsck(t, s, o)
}

// CompactPaced paces once for each pack it opens, with the size of that
// pack, and not while it holds the store lock; a pack it skips from its
// rows alone is not paced; an error of the pace stops the run.
func TestCompactPaced(t *testing.T) {
	smallPacks(t)
	setup := func(t *testing.T) (*objStore, []int64) {
		s := openObjStore(t, t.TempDir(), testKeys(1))
		ids := putBlobs(t, s, 17) // packs 1 to 3 sealed, pack 4 open
		// Pack 1 keeps one of five, pack 2 none, pack 3 three.
		sweptRows(t, s, ids[1], ids[2], ids[3], ids[4])
		sweptRows(t, s, ids[5:10]...)
		sweptRows(t, s, ids[10], ids[11])
		var sizes []int64
		for _, seq := range []uint64{1, 2} {
			fi, err := os.Stat(filepath.Join(objPacksDir(s.dir), PackFileName(seq, true)))
			if err != nil {
				t.Fatal(err)
			}
			sizes = append(sizes, fi.Size())
		}
		return s, sizes
	}
	t.Run("paced", func(t *testing.T) {
		s, sizes := setup(t)
		var paced []int64
		r, err := s.CompactPaced(t.Context(), func(_ context.Context, n int64) error {
			if !s.mu.TryLock() {
				t.Error("pace called with the store lock held")
			} else {
				s.mu.Unlock()
			}
			paced = append(paced, n)
			return nil
		})
		if err != nil || r.Packs != 2 {
			t.Fatalf("CompactPaced = %+v, %v, want packs 1 and 2 removed", r, err)
		}
		if !slices.Equal(paced, sizes) {
			t.Errorf("paced %v, want the sizes of packs 1 and 2, %v", paced, sizes)
		}
	})
	t.Run("error", func(t *testing.T) {
		s, _ := setup(t)
		stop := errors.New("injected pace error")
		r, err := s.CompactPaced(t.Context(), func(context.Context, int64) error { return stop })
		if !errors.Is(err, stop) || r.Packs != 1 {
			t.Fatalf("CompactPaced = %+v, %v, want pack 1 removed and the pace error", r, err)
		}
		if !packExists(s, 2, SealedPackExt) {
			t.Error("pack 2 compacted after the pace failed")
		}
	})
}

// The newest pack of a store can be sealed or be removed entirely; new
// records still go to a new sequence or to one no row references.
func TestCompactAfterGC(t *testing.T) {
	smallPacks(t)
	g := newGCStore(t)
	var last []Committed
	for i := range 12 {
		last = append(last, g.content(t, "a", blob(i), ago(40-i)))
	}
	cur := g.content(t, "a", blob(12), ago(0))
	g.gc(t, 7*day)
	before := len(packFiles(t, g.dir))
	r := compact(t, g.ObjectStore)
	if r.Packs == 0 || len(packFiles(t, g.dir)) >= before {
		t.Fatalf("Compact = %+v, %d pack files before, %v after", r, before, packFiles(t, g.dir))
	}
	mustGet(t, g.objStore, last[11].ObjectID, blob(11))
	mustGet(t, g.objStore, cur.ObjectID, blob(12))
	checkLiveBytes(t, g.meta)
}

// Records of writes that have not committed yet have no objects row: a
// pack that holds one is not compacted.
func TestCompactKeepsPacksWithPendingRecords(t *testing.T) {
	smallPacks(t)
	setGroupLimits(t, 0x7fffffffffff, 1000)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	c := newCommitter(t, s)
	var pending []*Pending
	for i := range 7 { // pack 1 is sealed with five uncommitted records
		pending = append(pending, mustSubmit(t, c, Write{Content: blob(i)}))
	}
	if r := compact(t, s.ObjectStore); r.Packs != 0 {
		t.Fatalf("Compact with an uncommitted group = %+v, want nothing removed", r)
	}
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}
	for i, p := range pending {
		mustGet(t, s, mustWait(t, p).ObjectID, blob(i))
	}
}

// hookReader calls hook once, after the content has been read.
type hookReader struct {
	r    io.Reader
	hook func()
}

func (h *hookReader) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	if err == io.EOF && h.hook != nil {
		h.hook()
		h.hook = nil
	}
	return n, err
}

func TestCompactKeepsPacksOfAStreamedPut(t *testing.T) {
	old := MaxPackSize
	t.Cleanup(func() { MaxPackSize = old })
	MaxPackSize = 1 << 20 // about one chunk a pack
	s := openObjStore(t, t.TempDir(), testKeys(1))
	content := detBytes(9, 6<<20)
	id, err := s.PutReader(t.Context(), &hookReader{r: bytes.NewReader(content), hook: func() {
		if r := compact(t, s.ObjectStore); r.Packs != 0 {
			t.Errorf("Compact during a PutReader = %+v, want nothing removed", r)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	mustGet(t, s, id, content)
}

// T1.5.2: a damaged pack is compacted whatever its live ratio: its intact
// live records are copied, its corrupt objects stay marked, and the file
// is retired.
func TestCompactDamagedPack(t *testing.T) {
	s, ids, contents, _ := holeStore(t)
	o := reopen(t, s)
	r := compact(t, o)
	if r.Packs != 1 || r.Moved != 4 || r.Lost != 3 || r.Kept != 0 {
		t.Fatalf("Compact = %+v, want 4 objects moved, 3 lost, pack 1 removed", r)
	}
	if packExists(s, 1, DamagedPackExt) {
		t.Fatal("the damaged pack is still there")
	}
	for i, id := range ids {
		got, err := o.Get(t.Context(), id)
		if i >= 2 && i <= 4 {
			if !errors.Is(err, ErrObjectCorrupt) {
				t.Errorf("lost object %d: %v, want ErrObjectCorrupt", i, err)
			}
			if n := queryInt(t, s.meta, `SELECT count(*) FROM objects WHERE id = ? AND corrupt = 1 AND pack_id IS NULL`, id[:]); n != 1 {
				t.Errorf("lost object %d is not marked corrupt without a location", i)
			}
		} else if err != nil || !bytes.Equal(got, contents[i]) {
			t.Errorf("intact object %d: %v", i, err)
		}
	}
	checkLiveBytes(t, s.meta)
	// Storing the content again repairs the row.
	if _, err := o.Put(t.Context(), contents[3]); err != nil {
		t.Fatal(err)
	}
	if got, err := o.Get(t.Context(), ids[3]); err != nil || !bytes.Equal(got, contents[3]) {
		t.Fatalf("object 3 after storing it again: %v", err)
	}
	checkFsck(t, s, o, ids[2], ids[4])
}

// A damaged pack in which no record authenticates may be a store opened
// with the wrong key: it is kept byte for byte.
func TestCompactKeepsPackNothingAuthenticates(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	ids := putBlobs(t, s, 3)
	if err := s.ObjectStore.Close(); err != nil {
		t.Fatal(err)
	}
	wrong := *s
	wrong.keys = testKeys(2)
	o := reopen(t, &wrong) // sets pack 1 aside
	want := readFile(t, damagedPackPath(s.dir, 1))
	if r := compact(t, o); r.Kept != 1 || r.Packs != 0 {
		t.Fatalf("Compact = %+v, want the pack kept", r)
	}
	if got := readFile(t, damagedPackPath(s.dir, 1)); !bytes.Equal(got, want) {
		t.Fatal("the pack changed")
	}
	if n := queryInt(t, s.meta, `SELECT count(*) FROM objects WHERE pack_id = 1`); n != int64(len(ids)) {
		t.Fatalf("%d rows point at pack 1, want %d", n, len(ids))
	}
}

// A sealed pack with a live record that does not read back is kept.
func TestCompactKeepsSealedPackWithBadLiveRecord(t *testing.T) {
	smallPacks(t)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	ids := putBlobs(t, s, 6)
	sweptRows(t, s, ids[1], ids[2], ids[3], ids[4])
	path := filepath.Join(objPacksDir(s.dir), PackFileName(1, true))
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	zeroBytes(t, path, readObjectRow(t, s.meta, ids[0]).offset+RecordHeaderSize+10, 20)
	want := readFile(t, path)
	if r := compact(t, s.ObjectStore); r.Kept != 1 || r.Packs != 0 || r.Moved != 0 {
		t.Fatalf("Compact = %+v, want the pack kept", r)
	}
	if got := readFile(t, path); !bytes.Equal(got, want) {
		t.Fatal("the pack changed")
	}
}

// Content that a version or a manifest names but that has no objects row
// may be in any pack: nothing is removed.
func TestCompactRefusesIncompleteIndex(t *testing.T) {
	smallPacks(t)
	g := newGCStore(t)
	var ids [][32]byte
	for i := range 7 {
		ids = append(ids, g.content(t, "a", blob(i), ago(0)).ObjectID)
	}
	sweptRows(t, g.objStore, ids[:4]...) // pack 1 is due
	before := len(packFiles(t, g.dir))
	if _, err := g.Compact(t.Context()); !errors.Is(err, errIndexIncomplete) {
		t.Fatalf("Compact of an incomplete index: %v, want errIndexIncomplete", err)
	}
	if len(packFiles(t, g.dir)) != before {
		t.Fatal("pack files changed")
	}
}

// An intact copy, in a pack to be removed, of an object whose own record
// is corrupt is kept and takes its place.
func TestCompactKeepsIntactCopyOfCorruptObject(t *testing.T) {
	smallPacks(t)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	ids := putBlobs(t, s, 6)
	sweptRows(t, s, ids[0])
	if got := mustPut(t, s, blob(0)); got != ids[0] { // a second copy, in pack 2
		t.Fatal("id changed")
	}
	// The row now names a record that does not exist.
	if _, err := s.meta.db.ExecContext(t.Context(), `UPDATE objects SET corrupt = 1, offset = offset + 1 WHERE id = ?`, ids[0][:]); err != nil {
		t.Fatal(err)
	}
	sweptRows(t, s, ids[1], ids[2], ids[3], ids[4])
	compact(t, s.ObjectStore)
	if packExists(s, 1, SealedPackExt) {
		t.Fatal("pack 1 is still there")
	}
	mustGet(t, s, ids[0], blob(0))
	checkLiveBytes(t, s.meta)
}

func TestCompactWithConcurrentGets(t *testing.T) {
	smallPacks(t)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	ids := putBlobs(t, s, 41)
	var live []int
	for i, id := range ids {
		if i%5 == 0 {
			live = append(live, i)
		} else {
			sweptRows(t, s, id)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	started := make(chan struct{}, 4)
	for range 4 {
		wg.Go(func() {
			started <- struct{}{}
			for ctx.Err() == nil {
				for _, i := range live {
					got, err := s.Get(t.Context(), ids[i])
					if err != nil || !bytes.Equal(got, blob(i)) {
						t.Errorf("Get of object %d during Compact: %v", i, err)
						return
					}
				}
			}
		})
	}
	defer wg.Wait()
	defer cancel()
	for range 4 {
		<-started
	}
	compact(t, s.ObjectStore)
}

// A pack that cannot be read is kept and reported; the others are still
// compacted.
func TestCompactGoesOnPastAnUnreadablePack(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file of mode 0")
	}
	smallPacks(t)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	ids := putBlobs(t, s, 16) // packs 1 to 3 sealed, pack 4 open
	sweptRows(t, s, ids[1:15]...)
	path := filepath.Join(objPacksDir(s.dir), PackFileName(1, true))
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	r, err := s.Compact(t.Context())
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("Compact: %v, want the permission error", err)
	}
	if r.Packs != 2 || r.Kept != 1 {
		t.Fatalf("Compact = %+v, want packs 2 and 3 removed and pack 1 kept", r)
	}
	if !packExists(s, 1, SealedPackExt) || packExists(s, 2, SealedPackExt) || packExists(s, 3, SealedPackExt) {
		t.Fatalf("pack files %v, want pack 1 and not packs 2 and 3", packFiles(t, s.dir))
	}
}

// A pack that another call removed is nothing to do.
func TestCompactPackAlreadyRemoved(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	var rep CompactReport
	if read, err := s.compactPack(t.Context(), 7, PackFileName(7, true), &rep, false); err != nil || read != 0 || rep != (CompactReport{}) {
		t.Fatalf("compactPack of a missing pack = %+v, %d bytes read, %v; want nothing", rep, read, err)
	}
}

// expireChunkedContent stores chunked content in one pack per record, puts
// a live blob beside the manifest, then lets GC expire the content.
func expireChunkedContent(t *testing.T) (g *gcStore, manifest [32]byte) {
	t.Helper()
	old := MaxPackSize
	t.Cleanup(func() { MaxPackSize = old })
	g = newGCStore(t)
	MaxPackSize = 1 // a pack per record
	manifest = g.content(t, "a", detBytes(7, 3<<20), ago(40)).ObjectID
	MaxPackSize = 64 << 20 // the live blob joins the manifest's pack
	g.content(t, "b", detBytes(8, 500_000), ago(0))
	MaxPackSize = 1
	g.content(t, "a", blob(1), ago(30))
	g.content(t, "a", blob(2), ago(0))
	g.gc(t, 7*day)
	return g, manifest
}

// Reindex finds the record of a swept manifest whose chunks compaction
// removed: it is not content the user has, so it gets no row.
func TestReindexAfterCompactSkipsDeadManifest(t *testing.T) {
	g, manifest := expireChunkedContent(t)
	if r := compact(t, g.ObjectStore); r.Packs == 0 {
		t.Fatalf("Compact = %+v, want the chunk packs removed", r)
	}
	if err := g.ObjectStore.Close(); err != nil {
		t.Fatal(err)
	}
	dir := objPacksDir(g.dir)
	for range 2 {
		if _, err := Reindex(t.Context(), g.meta, dir, testStoreID, g.keys); err != nil {
			t.Fatalf("Reindex: %v", err)
		}
		rep, err := Fsck(t.Context(), g.meta, dir, testStoreID, g.keys, gcNow)
		if err != nil || !rep.OK() {
			t.Fatalf("Fsck after Reindex: corrupt %v, pack problems %v, %v", rep.Corrupt, rep.PackProblems, err)
		}
		if n := queryInt(t, g.meta, `SELECT count(*) FROM objects WHERE id = ?`, manifest[:]) +
			queryInt(t, g.meta, `SELECT count(*) FROM chunks WHERE object_id = ?`, manifest[:]); n != 0 {
			t.Fatalf("%d rows of the dead manifest", n)
		}
	}
}

// A manifest that a version names is indexed with its chunks missing, so
// Fsck reports the content as damaged.
func TestReindexKeepsReferencedManifestWithoutChunks(t *testing.T) {
	old := MaxPackSize
	t.Cleanup(func() { MaxPackSize = old })
	MaxPackSize = 1
	g := newGCStore(t)
	manifest := g.content(t, "a", detBytes(7, 3<<20), ago(0)).ObjectID
	if err := g.ObjectStore.Close(); err != nil {
		t.Fatal(err)
	}
	dir := objPacksDir(g.dir)
	if err := os.Remove(filepath.Join(dir, PackFileName(1, true))); err != nil {
		t.Fatal(err)
	}
	g.exec(t, `DELETE FROM chunks`)
	g.exec(t, `PRAGMA foreign_keys = OFF`)
	g.exec(t, `DELETE FROM objects`)
	g.exec(t, `DELETE FROM packs`)
	if _, err := Reindex(t.Context(), g.meta, dir, testStoreID, g.keys); err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	rep, err := Fsck(t.Context(), g.meta, dir, testStoreID, g.keys, gcNow)
	if err != nil || len(rep.Corrupt) != 1 || rep.Corrupt[0].ID != manifest {
		t.Fatalf("Fsck: corrupt %v, %v; want the manifest", rep.Corrupt, err)
	}
}

// copyMeta writes a copy of the metadata database of s to a new file and
// returns its path, as a backup taken at that moment would.
func copyMeta(t *testing.T, s *objStore) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), MetaFileName)
	s.exec(t, `VACUUM INTO ?`, path)
	return path
}

// restoreMeta closes s, puts the copy at path in place of its metadata
// database and opens that again. s has no object store afterwards.
func restoreMeta(t *testing.T, s *objStore, path string) {
	t.Helper()
	s.close()
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(filepath.Join(s.dir, MetaFileName+suffix)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(s.dir, MetaFileName), readFile(t, path), 0o600); err != nil {
		t.Fatal(err)
	}
	m := mustOpen(t, s.dir)
	t.Cleanup(func() { mustClose(t, m) })
	s.meta, s.ObjectStore = m, nil
}

// A copy of meta.sqlite3 taken after GC and before a compaction names the
// packs compaction removed. Reindex repoints the moved object to its copy
// and drops the packs rows no objects row needs any more, so the store
// opens again (T1.5.6).
func TestReindexDropsGonePackRows(t *testing.T) {
	smallPacks(t)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	ids := putBlobs(t, s, 17)     // packs 1 to 3 sealed, pack 4 open
	sweptRows(t, s, ids[1:10]...) // pack 1 keeps object 0, pack 2 nothing
	backup := copyMeta(t, s)
	if r := compact(t, s.ObjectStore); r.Packs != 2 || r.Moved != 1 {
		t.Fatalf("Compact = %+v, want packs 1 and 2 removed and one object moved", r)
	}
	restoreMeta(t, s, backup)
	dir := objPacksDir(s.dir)
	if o, err := OpenObjectStore(t.Context(), s.meta, dir, testStoreID, s.keys); !errors.Is(err, fs.ErrNotExist) {
		if o != nil {
			o.Close()
		}
		t.Fatalf("OpenObjectStore over the old copy: %v, want a missing pack", err)
	}

	rep := runReindex(t, s)
	if rep.Dropped != 2 || rep.Repaired != 1 {
		t.Fatalf("Reindex = %+v, want 2 packs rows dropped and object 0 repaired", rep)
	}
	if n := queryInt(t, s.meta, `SELECT count(*) FROM packs WHERE id IN (1, 2)`); n != 0 {
		t.Fatalf("%d packs rows of removed packs", n)
	}
	checkLiveBytes(t, s.meta)
	if f := runFsck(t, s); !f.OK() {
		t.Fatalf("Fsck after Reindex: corrupt %v, pack problems %v", f.Corrupt, f.PackProblems)
	}
	o := reopen(t, s)
	for _, i := range []int{0, 10, 11, 12, 13, 14, 15, 16} {
		if got, err := o.Get(t.Context(), ids[i]); err != nil || !bytes.Equal(got, blob(i)) {
			t.Fatalf("Get object %d after Reindex: %v", i, err)
		}
	}
	if again := runReindex(t, s); again.Dropped != 0 {
		t.Fatalf("second Reindex dropped %d packs rows", again.Dropped)
	}
}

// A packs row whose file is gone is kept while an objects row names its
// pack: dropping it would hide the loss. Here the copy of meta.sqlite3 is
// older than the GC of pack 1's objects too, so it still has their rows,
// and compaction kept no copy of them. Fsck reports the missing pack and
// its objects.
func TestReindexKeepsNeededGonePackRow(t *testing.T) {
	smallPacks(t)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	ids := putBlobs(t, s, 17) // packs 1 to 3 sealed, pack 4 open
	sweptRows(t, s, ids[5:10]...)
	backup := copyMeta(t, s) // pack 1 all live, pack 2 nothing
	sweptRows(t, s, ids[1:5]...)
	if r := compact(t, s.ObjectStore); r.Packs != 2 || r.Moved != 1 {
		t.Fatalf("Compact = %+v, want packs 1 and 2 removed and one object moved", r)
	}
	restoreMeta(t, s, backup)

	rep := runReindex(t, s)
	if rep.Dropped != 1 || rep.Repaired != 1 {
		t.Fatalf("Reindex = %+v, want the packs row of pack 2 dropped and object 0 repaired", rep)
	}
	if queryInt(t, s.meta, `SELECT count(*) FROM packs WHERE id = 1`) != 1 ||
		queryInt(t, s.meta, `SELECT count(*) FROM packs WHERE id = 2`) != 0 {
		t.Fatalf("packs rows of removed packs: %v, want only pack 1", tableText(t, s.meta, packsDump))
	}
	f := runFsck(t, s)
	if len(f.PackProblems) != 1 || f.PackProblems[0].Seq != 1 || !errors.Is(f.PackProblems[0].Err, fs.ErrNotExist) {
		t.Fatalf("PackProblems = %+v, want pack 1 missing", f.PackProblems)
	}
	bad := corruptIDs(t, f)
	if len(bad) != 4 {
		t.Fatalf("%d corrupt objects, want objects 1 to 4", len(bad))
	}
	for _, id := range ids[1:5] {
		if bad[id] == nil {
			t.Fatalf("object %x is not reported corrupt", id[:4])
		}
	}
	if _, err := OpenObjectStore(t.Context(), s.meta, objPacksDir(s.dir), testStoreID, s.keys); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("OpenObjectStore with a needed pack missing: %v, want a missing pack", err)
	}
}

// Every copy is synced before the rows that name the old pack change, and a
// failed sync changes nothing.
func TestCompactSyncsCopiesBeforeRetiring(t *testing.T) {
	smallPacks(t)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	ids := putBlobs(t, s, 16) // packs 1 to 3 sealed, pack 4 open
	sweptRows(t, s, ids[1:5]...)
	old := readObjectRow(t, s.meta, ids[0])
	path := filepath.Join(objPacksDir(s.dir), PackFileName(1, true))
	want := readFile(t, path)

	failed := errors.New("sync failed")
	s.syncPack = func(*PackWriter) error { return failed }
	if _, err := s.Compact(t.Context()); !errors.Is(err, failed) {
		t.Fatalf("Compact with a failed sync: %v", err)
	}
	if readObjectRow(t, s.meta, ids[0]) != old || !bytes.Equal(readFile(t, path), want) ||
		queryInt(t, s.meta, `SELECT count(*) FROM packs WHERE id = 1`) != 1 {
		t.Fatal("a failed sync changed the old pack or its rows")
	}

	synced := map[uint64]bool{}
	s.syncPack = func(w *PackWriter) error {
		if queryInt(t, s.meta, `SELECT count(*) FROM packs WHERE id = 1`) != 1 || !packExists(s, 1, SealedPackExt) {
			t.Error("a copy was synced after pack 1 was retired")
		}
		synced[w.Seq()] = true
		return w.Sync()
	}
	compact(t, s.ObjectStore)
	if to := readObjectRow(t, s.meta, ids[0]).packID; to == 1 || !synced[uint64(to)] {
		t.Fatalf("object 0 went to pack %d, synced packs %v", to, synced)
	}
}

// A sealed pack under half live is compacted, one over half is kept.
func TestCompactLiveRatioLimit(t *testing.T) {
	smallPacks(t)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	ids := putBlobs(t, s, 11)    // packs 1 and 2 sealed, five blobs each
	sweptRows(t, s, ids[:3]...)  // pack 1: two of five live
	sweptRows(t, s, ids[5:7]...) // pack 2: three of five live
	compact(t, s.ObjectStore)
	if packExists(s, 1, SealedPackExt) || !packExists(s, 2, SealedPackExt) {
		t.Fatalf("pack files %v, want pack 1 removed and pack 2 kept", packFiles(t, s.dir))
	}
}

// exec runs one statement on the metadata database of s.
func (s *objStore) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := s.meta.db.ExecContext(t.Context(), q, args...); err != nil {
		t.Fatal(err)
	}
}

func isCorrupt(t *testing.T, s *objStore, id [32]byte) bool {
	t.Helper()
	return queryInt(t, s.meta, `SELECT corrupt FROM objects WHERE id = ?`, id[:]) != 0
}

// flipPayload damages the record of id in the pack file at path.
func flipPayload(t *testing.T, s *objStore, path string, id [32]byte) {
	t.Helper()
	zeroBytes(t, path, readObjectRow(t, s.meta, id).offset+RecordHeaderSize+10, 20)
}

// A chunk lost with a damaged pack marks the manifests that list it.
func TestCompactMarksManifestOfLostChunk(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	other := mustPut(t, s, blob(0))
	manifest := mustPut(t, s, detBytes(7, 3<<20))
	chunk := chunkRows(t, s.meta, manifest)[0]
	if err := s.ObjectStore.Close(); err != nil {
		t.Fatal(err)
	}
	flipPayload(t, s, filepath.Join(objPacksDir(s.dir), PackFileName(1, false)), other)
	o := reopen(t, s) // sets pack 1 aside
	if isCorrupt(t, s, manifest) {
		t.Fatal("the manifest is marked before its chunk is damaged")
	}
	flipPayload(t, s, damagedPackPath(s.dir, 1), chunk)
	if r := compact(t, o); r.Lost != 2 {
		t.Fatalf("Compact = %+v, want the blob and the chunk lost", r)
	}
	if !isCorrupt(t, s, chunk) || !isCorrupt(t, s, manifest) {
		t.Fatal("the lost chunk or its manifest is not marked corrupt")
	}
}

// A manifest repaired from another copy stays marked while a chunk is.
func TestCompactRepairedManifestKeepsMarkOfCorruptChunk(t *testing.T) {
	old := MaxPackSize
	t.Cleanup(func() { MaxPackSize = old })
	MaxPackSize = 1 // a pack per record
	s := openObjStore(t, t.TempDir(), testKeys(1))
	manifest := mustPut(t, s, detBytes(7, 3<<20))
	chunk := chunkRows(t, s.meta, manifest)[0]
	seq := uint64(readObjectRow(t, s.meta, manifest).packID)
	mustPut(t, s, blob(0)) // seals the manifest's pack
	s.exec(t, `UPDATE objects SET corrupt = 1 WHERE id = ?`, chunk[:])
	s.exec(t, `UPDATE objects SET corrupt = 1, pack_id = NULL, offset = NULL, stored_len = NULL WHERE id = ?`, manifest[:])
	compact(t, s.ObjectStore)
	if packExists(s, seq, SealedPackExt) {
		t.Fatal("the pack with the copy of the manifest is still there")
	}
	if n := queryInt(t, s.meta, `SELECT count(*) FROM objects WHERE id = ? AND pack_id IS NOT NULL AND corrupt = 1`, manifest[:]); n != 1 {
		t.Fatal("the manifest is not repointed and still marked")
	}
}

// A manifest that names a chunk with no objects row stops compaction.
func TestCompactRefusesMissingChunk(t *testing.T) {
	old := MaxPackSize
	t.Cleanup(func() { MaxPackSize = old })
	MaxPackSize = 1 // a pack per record
	s := openObjStore(t, t.TempDir(), testKeys(1))
	manifest := mustPut(t, s, detBytes(7, 3<<20))
	sweptRows(t, s, chunkRows(t, s.meta, manifest)[0]) // its pack is due
	before := len(packFiles(t, s.dir))
	if _, err := s.Compact(t.Context()); !errors.Is(err, errIndexIncomplete) {
		t.Fatalf("Compact: %v, want errIndexIncomplete", err)
	}
	if len(packFiles(t, s.dir)) != before {
		t.Fatal("pack files changed")
	}
}
