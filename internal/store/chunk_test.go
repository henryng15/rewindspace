package store

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"testing"

	"github.com/zeebo/blake3"
)

// goldenInput is the seeded pseudo-random input of the golden boundaries.
func goldenInput(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte([]byte("rewindspace fastcdc golden input"))).Read(b)
	return b
}

// The gear table is derived from its documented seed and never changes:
// another table cuts other chunks and loses the dedup with stored data.
func TestFastCDCGearTable(t *testing.T) {
	for i, want := range map[int]uint64{0: 0x8778ccec3d5027c4, 1: 0x7f8d0f9384ff5e1c, 255: 0x3031f32940c68bba} {
		if gear[i] != want {
			t.Errorf("gear[%d] = %#x, want %#x", i, gear[i], want)
		}
	}
	if chunkThreshold != 1<<20 || chunkMin != 256<<10 || chunkAvg != 1<<20 || chunkMax != 4<<20 {
		t.Errorf("chunk sizes %d/%d/%d/%d differ from docs/02-architecture.md section 4.1.2",
			chunkThreshold, chunkMin, chunkAvg, chunkMax)
	}
}

// Chunk boundaries are deterministic and pinned: a change to the chunker
// that moves any boundary fails here.
func TestFastCDCGoldenBoundaries(t *testing.T) {
	want := []int{1190351, 2474176, 3343707, 4420840, 5647939, 6734259, 7397558, 8296056,
		10120210, 11185421, 12269255, 13366303, 14645631, 16278639, 16595524, 18594034,
		19649477, 20237549, 21406022, 21748548, 22077676, 23193603, 24787303, 25165824}
	if got := chunkEnds(goldenInput(24 << 20)); !slices.Equal(got, want) {
		t.Fatalf("chunk ends\ngot  %v\nwant %v", got, want)
	}
	if got := chunkEnds(make([]byte, 10<<20)); !slices.Equal(got, []int{4 << 20, 8 << 20, 10 << 20}) {
		t.Fatalf("chunk ends of 10 MiB of zeros: %v, want cuts at the maximum size", got)
	}
}

// Every chunk is between the minimum and maximum size, except the last,
// which is not empty and at most the maximum.
func TestFastCDCChunkSizes(t *testing.T) {
	inputs := map[string][]byte{
		"random":  goldenInput(24 << 20),
		"zeros":   make([]byte, 10<<20),
		"text":    compressible(10 << 20),
		"min":     goldenInput(chunkMin),
		"min+1":   goldenInput(chunkMin + 1),
		"max+1":   goldenInput(chunkMax + 1),
		"one":     {1},
		"nothing": nil,
	}
	for name, in := range inputs {
		ends := chunkEnds(in)
		if len(in) == 0 {
			if len(ends) != 0 {
				t.Errorf("%s: %d chunks of empty content", name, len(ends))
			}
			continue
		}
		if len(ends) == 0 {
			t.Errorf("%s: no chunks of %d bytes", name, len(in))
			continue
		}
		if ends[len(ends)-1] != len(in) {
			t.Errorf("%s: last chunk ends at %d, content has %d bytes", name, ends[len(ends)-1], len(in))
		}
		start := 0
		for i, end := range ends {
			n := end - start
			last := i == len(ends)-1
			if n <= 0 || n > chunkMax || (!last && n < chunkMin) {
				t.Errorf("%s: chunk %d of %d has %d bytes, want [%d, %d]", name, i, len(ends), n, chunkMin, chunkMax)
			}
			start = end
		}
	}
}

// Cutting starts afresh at every boundary: the chunks of a suffix that
// starts at a boundary are the remaining chunks of the whole. Chunk dedup
// and the manifest rule in chunkRecords rely on it.
func TestFastCDCRestartsAtBoundaries(t *testing.T) {
	in := goldenInput(24 << 20)
	ends := chunkEnds(in)
	if len(ends) < 16 {
		t.Fatalf("%d chunks of 24 MiB, want about 24", len(ends))
	}
	for _, i := range []int{0, 5, len(ends) - 2} {
		got := chunkEnds(in[ends[i]:])
		var want []int
		for _, e := range ends[i+1:] {
			want = append(want, e-ends[i])
		}
		if !slices.Equal(got, want) {
			t.Fatalf("chunks after boundary %d: %v, want %v", i, got, want)
		}
	}
}

// chunkSet is the set of chunk contents of b, by unkeyed BLAKE3.
func chunkSet(b []byte) map[[32]byte]bool {
	set := map[[32]byte]bool{}
	start := 0
	for _, end := range chunkEnds(b) {
		set[blake3.Sum256(b[start:end])] = true
		start = end
	}
	return set
}

// Inserting bytes in the middle changes only the chunks near the insert.
func TestFastCDCInsertChangesOnlyNearbyChunks(t *testing.T) {
	base := goldenInput(24 << 20)
	at := 12<<20 + 7
	edited := slices.Concat(base[:at], bytes.Repeat([]byte("inserted"), 13), base[at:])
	old, cur := chunkSet(base), chunkSet(edited)
	if len(old) < 16 {
		t.Fatalf("%d chunks of 24 MiB, want about 24", len(old))
	}
	var added, removed int
	for c := range cur {
		if !old[c] {
			added++
		}
	}
	for c := range old {
		if !cur[c] {
			removed++
		}
	}
	if added < 1 || added > 2 || removed < 1 || removed > 2 {
		t.Fatalf("insert of 104 bytes added %d and removed %d of %d chunks, want 1 or 2 each", added, removed, len(old))
	}
}

// recordKinds counts the records of each kind in every pack.
func recordKinds(t *testing.T, dir string) map[RecordKind]int {
	t.Helper()
	n := map[RecordKind]int{}
	for _, name := range packFiles(t, dir) {
		r, err := OpenPackReader(filepath.Join(objPacksDir(dir), name), testStoreID)
		if err != nil {
			t.Fatalf("OpenPackReader(%s): %v", name, err)
		}
		for e, err := range r.Records() {
			if err != nil {
				t.Fatalf("records of %s: %v", name, err)
			}
			n[e.Header.Kind]++
		}
		r.Close()
	}
	return n
}

// chunkRows returns the chunk ids of object id from the chunks table, in
// order.
func chunkRows(t *testing.T, m *Meta, id [32]byte) [][32]byte {
	t.Helper()
	rows, err := m.db.QueryContext(t.Context(), `SELECT idx, chunk_id FROM chunks WHERE object_id = ? ORDER BY idx`, id[:])
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids [][32]byte
	for rows.Next() {
		var idx int
		var cid []byte
		if err := rows.Scan(&idx, &cid); err != nil {
			t.Fatal(err)
		}
		if idx != len(ids) || len(cid) != 32 {
			t.Fatalf("chunks row idx %d with a %d-byte id after %d rows", idx, len(cid), len(ids))
		}
		ids = append(ids, [32]byte(cid))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

// checkStoredAs checks how content, put as object id, is stored: a blob
// below the threshold or when FastCDC cuts one chunk, else a manifest whose
// chunks rows list the keyed ids of its chunks in order, each with an
// objects row.
func checkStoredAs(t *testing.T, s *objStore, id [32]byte, content []byte) {
	t.Helper()
	r := readObjectRow(t, s.meta, id)
	if r.plainLen != int64(len(content)) {
		t.Errorf("%d bytes: objects.plain_len %d", len(content), r.plainLen)
	}
	ends := chunkEnds(content)
	if len(content) < chunkThreshold || len(ends) < 2 {
		if r.kind != 0 {
			t.Errorf("%d bytes in %d chunks: objects.kind %d, want 0 blob", len(content), len(ends), r.kind)
		}
		if n := len(chunkRows(t, s.meta, id)); n != 0 {
			t.Errorf("%d bytes: blob with %d chunks rows", len(content), n)
		}
		return
	}
	if r.kind != 1 {
		t.Fatalf("%d bytes in %d chunks: objects.kind %d, want 1 manifest", len(content), len(ends), r.kind)
	}
	var want [][32]byte
	start := 0
	for _, end := range ends {
		cid := keyedID(t, s.keys.ObjectID, content[start:end])
		want = append(want, cid)
		if k := readObjectRow(t, s.meta, cid).kind; k != 2 && k != 0 {
			t.Errorf("chunk at %d: objects.kind %d, want 2 chunk (or 0, a blob with the same content)", start, k)
		}
		start = end
	}
	if got := chunkRows(t, s.meta, id); !slices.Equal(got, want) {
		t.Errorf("%d bytes: %d chunks rows, want the %d chunk ids in order", len(content), len(got), len(want))
	}
}

// Round trip around the 1 MiB threshold and beyond, before and after a
// reopen.
func TestChunkedPutGetAroundThreshold(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	var contents [][]byte
	for _, n := range []int{chunkThreshold - 1, chunkThreshold, chunkThreshold + 1, 3<<20 + 5, 9<<20 + 123} {
		c := goldenInput(n + 1)[1:] // shifted, so not a prefix of the golden input
		contents = append(contents, c, compressible(n))
	}
	contents = append(contents, make([]byte, 3<<20)) // one chunk: a blob
	ids := make([][32]byte, len(contents))
	for i, c := range contents {
		ids[i] = mustPut(t, s, c)
		if ids[i] != keyedID(t, s.keys.ObjectID, c) {
			t.Fatalf("content %d: id is not the keyed BLAKE3 of the whole content", i)
		}
		checkStoredAs(t, s, ids[i], c)
		mustGet(t, s, ids[i], c)
	}
	if n := queryInt(t, s.meta, `SELECT count(*) FROM objects WHERE kind = 1`); n < 4 {
		t.Fatalf("%d manifests, want at least the 4 contents of 3 MiB and more", n)
	}
	s.close()
	s = openObjStore(t, dir, testKeys(1))
	for i, c := range contents {
		mustGet(t, s, ids[i], c)
	}
}

// P1-FR-35: appending 1 KiB to a 100 MiB file stores about one new chunk
// and one manifest.
func TestChunkedAppendStoresAboutOneChunk(t *testing.T) {
	const size = 100 << 20
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	// Keep the heap near its live 100-200 MiB, also under the race
	// detector, whose shadow memory grows with the heap.
	defer debug.SetGCPercent(debug.SetGCPercent(10))
	v2 := make([]byte, size+1024) // v1 is its prefix: one buffer for both
	_, _ = rand.NewChaCha8([32]byte(seqBytes(0x35, 32))).Read(v2)
	mustPut(t, s, v2[:size])
	if n := len(packFiles(t, dir)); n < 2 {
		t.Errorf("100 MiB in %d pack files, want it spread over a rollover", n)
	}
	before := recordKinds(t, dir)
	rowsBefore := objectRows(t, s.meta)
	id2 := mustPut(t, s, v2)
	after := recordKinds(t, dir)
	newChunks := after[KindChunk] - before[KindChunk]
	if newChunks < 1 || newChunks > 2 {
		t.Errorf("appending 1 KiB added %d chunk records, want 1 or 2 (of %d)", newChunks, after[KindChunk])
	}
	if n := after[KindManifest] - before[KindManifest]; n != 1 {
		t.Errorf("appending 1 KiB added %d manifest records, want 1", n)
	}
	if after[KindBlob] != 0 {
		t.Errorf("%d blob records, want none", after[KindBlob])
	}
	if n := objectRows(t, s.meta) - rowsBefore; n != int64(newChunks)+1 {
		t.Errorf("%d new objects rows, want %d", n, newChunks+1)
	}
	checkStoredAs(t, s, id2, v2)
	// Compare by hash, so the 100 MiB input and Get's 100 MiB result are
	// not live at the same time.
	want := blake3.Sum256(v2)
	v2 = nil
	runtime.GC()
	got, err := s.Get(t.Context(), id2)
	if err != nil {
		t.Fatalf("Get of the 100 MiB file: %v", err)
	}
	if len(got) != size+1024 || blake3.Sum256(got) != want {
		t.Fatalf("Get returned %d bytes that differ from the %d put", len(got), size+1024)
	}
}

// An identical large file costs nothing: no record, no row, also after a
// reopen.
func TestChunkedIdenticalFileCostsNothing(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	c := goldenInput(8 << 20)
	id := mustPut(t, s, c)
	recs, rows := packRecords(t, dir), objectRows(t, s.meta)
	chunks := queryInt(t, s.meta, `SELECT count(*) FROM chunks`)
	if recs < 3 {
		t.Fatalf("%d records for 8 MiB, want chunks and a manifest", recs)
	}
	for range 2 {
		if mustPut(t, s, bytes.Clone(c)) != id {
			t.Fatal("id changed")
		}
		if n := packRecords(t, dir); n != recs {
			t.Fatalf("identical file added %d records", n-recs)
		}
		if n := objectRows(t, s.meta); n != rows {
			t.Fatalf("identical file added %d objects rows", n-rows)
		}
		if n := queryInt(t, s.meta, `SELECT count(*) FROM chunks`); n != chunks {
			t.Fatalf("identical file added %d chunks rows", n-chunks)
		}
		s.close()
		s = openObjStore(t, dir, testKeys(1))
	}
}

// A chunk that repeats inside one file is stored once.
func TestChunkedRepeatedChunkStoredOnce(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	c := make([]byte, 10<<20) // chunks of 4, 4 and 2 MiB
	id := mustPut(t, s, c)
	if k := recordKinds(t, dir); k[KindChunk] != 2 || k[KindManifest] != 1 {
		t.Fatalf("records %v, want 2 chunks and 1 manifest", k)
	}
	if n := len(chunkRows(t, s.meta, id)); n != 3 {
		t.Fatalf("%d chunks rows, want 3", n)
	}
	checkStoredAs(t, s, id, c)
	mustGet(t, s, id, c)
}

// A tampered chunk record, a missing chunk and a manifest row whose length
// disagrees with the manifest all make Get of the manifest fail with
// ErrObjectCorrupt.
func TestChunkedGetDetectsCorruptChunk(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	c := goldenInput(6 << 20)
	id := mustPut(t, s, c)
	cids := chunkRows(t, s.meta, id)
	if len(cids) < 3 {
		t.Fatalf("%d chunks, want at least 3", len(cids))
	}

	// Flip one payload byte of chunk 1.
	r := readObjectRow(t, s.meta, cids[1])
	f, err := os.OpenFile(openPackPath(dir, r), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	b := []byte{0}
	at := r.offset + RecordHeaderSize + 100
	if _, err := f.ReadAt(b, at); err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0x01
	if _, err := f.WriteAt(b, at); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(t.Context(), id); !errors.Is(err, ErrObjectCorrupt) || !errors.Is(err, ErrRecordAuth) {
		t.Fatalf("Get with a tampered chunk: %v, want ErrObjectCorrupt and ErrRecordAuth", err)
	}
	b[0] ^= 0x01
	if _, err := f.WriteAt(b, at); err != nil {
		t.Fatal(err)
	}
	f.Close()
	mustGet(t, s, id, c)

	// A manifest row whose length disagrees with its manifest.
	if _, err := s.meta.db.ExecContext(t.Context(), `UPDATE objects SET plain_len = plain_len + 1 WHERE id = ?`, id[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(t.Context(), id); !errors.Is(err, ErrObjectCorrupt) {
		t.Fatalf("Get with a wrong manifest plain_len: %v, want ErrObjectCorrupt", err)
	}
	if _, err := s.meta.db.ExecContext(t.Context(), `UPDATE objects SET plain_len = plain_len - 1 WHERE id = ?`, id[:]); err != nil {
		t.Fatal(err)
	}
	mustGet(t, s, id, c)

	// A chunk without its objects row.
	if _, err := s.meta.db.ExecContext(t.Context(), `DELETE FROM objects WHERE id = ?`, cids[2][:]); err != nil {
		t.Fatal(err)
	}
	// A known id whose chunk is gone is damaged, not missing: it never
	// matches ErrObjectNotFound, which means an unknown id.
	if _, err := s.Get(t.Context(), id); !errors.Is(err, ErrObjectCorrupt) || errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("Get with a missing chunk: %v, want ErrObjectCorrupt and not ErrObjectNotFound", err)
	}
}

// The manifest plaintext round trips, and a malformed one is refused.
func TestManifestCodec(t *testing.T) {
	entries := []manifestEntry{{id: idFor(1), len: chunkMin}, {id: idFor(2), len: 7}}
	m := encodeManifest(entries)
	if len(m) != 2*manifestEntrySize || !bytes.Equal(m[:32], entries[0].id[:]) || m[32] != 0 || m[34] != 4 {
		t.Fatalf("manifest bytes %x", m)
	}
	got, err := decodeManifest(m)
	if err != nil || !slices.Equal(got, entries) {
		t.Fatalf("decodeManifest = %v, %v; want %v", got, err, entries)
	}
	empty := slices.Clone(m)
	copy(empty[manifestEntrySize+32:], []byte{0, 0, 0, 0})
	tooLong := encodeManifest([]manifestEntry{{id: idFor(1), len: chunkMin}, {id: idFor(2), len: chunkMax + 1}})
	maxLen := encodeManifest([]manifestEntry{{id: idFor(1), len: chunkMin}, {id: idFor(2), len: chunkMax}})
	if _, err := decodeManifest(maxLen); err != nil {
		t.Fatalf("decodeManifest refused a chunk of the maximum length: %v", err)
	}
	for name, b := range map[string][]byte{
		"one entry":      m[:manifestEntrySize],
		"cut short":      m[:len(m)-1],
		"empty chunk":    empty,
		"chunk over max": tooLong,
		"nothing":        nil,
	} {
		if _, err := decodeManifest(b); err == nil {
			t.Errorf("%s: decodeManifest accepted it", name)
		}
	}
}
