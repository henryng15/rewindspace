package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/zeebo/blake3"
)

var scrubNow = time.UnixMilli(1_766_600_000_000)

const week = 7 * 24 * time.Hour

func scrub(t *testing.T, s *objStore, now time.Time, maxAge time.Duration) ScrubReport {
	t.Helper()
	r, err := s.Scrub(t.Context(), now, maxAge)
	if err != nil {
		t.Fatalf("Scrub: %v", err)
	}
	return r
}

func stamped(t *testing.T, m *Meta, now time.Time) int64 {
	t.Helper()
	return queryInt(t, m, `SELECT count(*) FROM packs WHERE scrubbed_at_ms = ?`, now.UnixMilli())
}

func wantMarked(t *testing.T, m *Meta, ids ...[32]byte) {
	t.Helper()
	got := markedCorrupt(t, m)
	if len(got) != len(ids) {
		t.Errorf("%d rows marked corrupt, want %d", len(got), len(ids))
	}
	for _, id := range ids {
		if !got[id] {
			t.Errorf("row %x not marked corrupt", id[:4])
		}
	}
}

// flipRecord damages the record of id in whichever pack holds it.
func flipRecord(t *testing.T, s *objStore, id [32]byte) {
	t.Helper()
	r := readObjectRow(t, s.meta, id)
	path := filepath.Join(objPacksDir(s.dir), PackFileName(uint64(r.packID), true))
	if _, err := os.Stat(path); err != nil {
		path = openPackPath(s.dir, r)
	} else if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	flipByte(t, path, r.offset+RecordHeaderSize+5)
}

// T1.5.5 Done when: injected corruption.
func TestScrubInjectedCorruption(t *testing.T) {
	smallPacks(t)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	ids := putBlobs(t, s, 12) // packs 1 and 2 sealed, pack 3 open
	flipRecord(t, s, ids[1])  // sealed
	flipRecord(t, s, ids[11]) // open
	r := scrub(t, s, scrubNow, week)
	if r.Packs != 3 || r.Objects != 12 || len(r.Corrupt) != 2 {
		t.Errorf("Scrub = %+v, want 3 packs, 12 objects, 2 corrupt", r)
	}
	// The sealed pack fails Verify as well.
	if len(r.PackProblems) != 1 || r.PackProblems[0].Seq != 1 || !errors.Is(r.PackProblems[0].Err, ErrPackCorrupt) {
		t.Errorf("pack problems %v, want pack 1 corrupt", r.PackProblems)
	}
	wantMarked(t, s.meta, ids[1], ids[11])
	if n := stamped(t, s.meta, scrubNow); n != 3 {
		t.Errorf("%d packs stamped, want 3", n)
	}
}

func TestScrubMarksManifestOfDamagedChunk(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	id := mustPut(t, s, goldenInput(6<<20))
	c := chunkRows(t, s.meta, id)[1]
	flipRecord(t, s, c)
	scrub(t, s, scrubNow, week)
	wantMarked(t, s.meta, id, c)
}

func TestScrubClearsStaleMark(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	id := mustPut(t, s, goldenInput(6<<20))
	markCorrupt(t, s, id, chunkRows(t, s.meta, id)[1])
	scrub(t, s, scrubNow, week)
	wantMarked(t, s.meta)
}

func TestScrubChecksOnlyDuePacks(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	mustPut(t, s, blob(0))
	for _, c := range []struct {
		name  string
		after time.Duration
		packs int
	}{
		{"never checked", 0, 1},
		{"checked a day ago", 24 * time.Hour, 0},
		{"checked a week ago", week, 1},
		{"clock set back", -time.Hour, 1},
	} {
		if r := scrub(t, s, scrubNow.Add(c.after), week); r.Packs != c.packs {
			t.Errorf("%s: %d packs checked, want %d", c.name, r.Packs, c.packs)
		}
	}
}

// A read error says nothing about the bytes: the pack it hits gets no mark
// and no check time, and the run goes on (issue #39 item 3). The pack file
// is replaced with a directory, whose reads fail with EISDIR.
func TestScrubReadErrorMarksNothing(t *testing.T) {
	smallPacks(t)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	ids := putBlobs(t, s, 12)
	markCorrupt(t, s, ids[0]) // stale: not cleared without a read
	flipRecord(t, s, ids[7])  // pack 2
	path := filepath.Join(objPacksDir(s.dir), PackFileName(1, true))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	r, err := s.Scrub(t.Context(), scrubNow, week)
	if !ioFailure(err) {
		t.Errorf("Scrub error = %v, want an I/O failure", err)
	}
	if r.Packs != 2 {
		t.Errorf("%d packs checked, want 2", r.Packs)
	}
	wantMarked(t, s.meta, ids[0], ids[7])
	if n := queryInt(t, s.meta, `SELECT count(*) FROM packs WHERE id = 1 AND scrubbed_at_ms IS NULL`); n != 1 {
		t.Errorf("the unread pack was stamped")
	}
}

// hookWriter runs f at its first Write and counts the bytes.
type hookWriter struct {
	f    func()
	once sync.Once
	n    int
}

func (w *hookWriter) Write(p []byte) (int, error) {
	if w.f != nil {
		w.once.Do(w.f)
	}
	w.n += len(p)
	return len(p), nil
}

// A chunk that cannot be read holds back the check time of the pack with
// its manifest, not the marks proved there.
func TestScrubReadErrorInAChunkPack(t *testing.T) {
	old := MaxPackSize
	t.Cleanup(func() { MaxPackSize = old })
	MaxPackSize = PackHeaderSize + 1 // a pack for each record
	s := openObjStore(t, t.TempDir(), testKeys(1))
	id := mustPut(t, s, goldenInput(6<<20))
	MaxPackSize = old
	bad := mustPut(t, s, blob(0)) // in the manifest's pack
	seq := readObjectRow(t, s.meta, id).packID
	if readObjectRow(t, s.meta, bad).packID != seq {
		t.Fatal("the blob is not in the manifest's pack")
	}
	flipRecord(t, s, bad)
	chunk := readObjectRow(t, s.meta, chunkRows(t, s.meta, id)[0])
	path := filepath.Join(objPacksDir(s.dir), PackFileName(uint64(chunk.packID), true))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	r, err := s.Scrub(t.Context(), scrubNow, week)
	if !ioFailure(err) {
		t.Errorf("Scrub error = %v, want an I/O failure", err)
	}
	wantMarked(t, s.meta, bad)
	if len(r.Corrupt) != 1 {
		t.Errorf("%d corrupt in the report, want 1", len(r.Corrupt))
	}
	if n := queryInt(t, s.meta, `SELECT count(*) FROM packs WHERE scrubbed_at_ms IS NULL AND id IN (?, ?)`,
		chunk.packID, seq); n != 2 {
		t.Errorf("%d of the two packs left unstamped, want 2", n)
	}
}

// A pack that Compact retires during a run is not damage.
func TestScrubPackRetiredDuringRun(t *testing.T) {
	smallPacks(t)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	ids := putBlobs(t, s, 12) // packs 1 and 2 sealed, pack 3 open
	sweptRows(t, s, ids[5:10]...)
	s.scrubSink = &hookWriter{f: func() { compact(t, s.ObjectStore) }}
	r := scrub(t, s, scrubNow, week)
	if packExists(s, 2, SealedPackExt) {
		t.Fatal("pack 2 was not compacted")
	}
	if len(r.PackProblems) != 0 || r.Packs != 2 {
		t.Errorf("Scrub = %+v, want 2 packs and no problem", r)
	}
}

// The read under the store lock covers the failing record only, so writes
// do not wait for the whole content to be streamed again.
func TestScrubSecondReadIsTheFailingRecord(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	const size = 6 << 20
	id := mustPut(t, s, goldenInput(size))
	chunks := chunkRows(t, s.meta, id)
	last := chunks[len(chunks)-1]
	n := int(readObjectRow(t, s.meta, last).plainLen)
	flipRecord(t, s, last)
	w := &hookWriter{}
	s.scrubSink = w
	scrub(t, s, scrubNow, week)
	wantMarked(t, s.meta, id, last)
	// Each healthy chunk once, and once through the manifest.
	if want := 2 * (size - n); w.n != want {
		t.Errorf("Scrub streamed %d bytes, want %d", w.n, want)
	}
}

// An object that reads well again under the store lock is not marked.
func TestScrubRepairedBeforeSecondRead(t *testing.T) {
	for name, content := range map[string][]byte{"blob": blob(0), "chunk": goldenInput(6 << 20)} {
		t.Run(name, func(t *testing.T) {
			s := openObjStore(t, t.TempDir(), testKeys(1))
			id := mustPut(t, s, content)
			bad := id
			if name == "chunk" {
				chunks := chunkRows(t, s.meta, id)
				bad = chunks[len(chunks)-1]
			}
			later := mustPut(t, s, blob(1))
			r := readObjectRow(t, s.meta, bad)
			flip := func() { flipByte(t, openPackPath(s.dir, r), r.offset+RecordHeaderSize+5) }
			flip()
			// The first Write after bad and its manifest failed is later's.
			var repaired bool
			s.scrubSink = writerFunc(func(p []byte) (int, error) {
				if !repaired && bytes.Equal(p, blob(1)) {
					repaired = true
					flip()
				}
				return len(p), nil
			})
			rep := scrub(t, s, scrubNow, week)
			if !repaired || len(rep.Corrupt) != 0 {
				t.Errorf("repaired %v, corrupt %v", repaired, rep.Corrupt)
			}
			wantMarked(t, s.meta)
			mustGet(t, s, later, blob(1))
		})
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// cancelWriter cancels a context at its first Write.
type cancelWriter struct{ cancel context.CancelFunc }

func (w cancelWriter) Write(p []byte) (int, error) {
	w.cancel()
	return len(p), nil
}

// A cancelled read of a chunk is not damage: GetWriter reported it as
// ErrObjectCorrupt.
func TestGetWriterCancelledIsNotCorrupt(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	id := mustPut(t, s, goldenInput(6<<20))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := s.GetWriter(ctx, id, cancelWriter{cancel})
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrObjectCorrupt) {
		t.Fatalf("GetWriter = %v, want context.Canceled and not ErrObjectCorrupt", err)
	}
}

func TestScrubCancelledMarksNothing(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	mustPut(t, s, goldenInput(6<<20))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.scrubSink = cancelWriter{cancel}
	if _, err := s.Scrub(ctx, scrubNow, week); !errors.Is(err, context.Canceled) {
		t.Errorf("Scrub = %v, want context.Canceled", err)
	}
	wantMarked(t, s.meta)
	if n := stamped(t, s.meta, scrubNow); n != 0 {
		t.Errorf("%d packs stamped", n)
	}
}

// Writes, sweeps and compaction run alongside without a mark.
func TestScrubAlongsideGCAndCompact(t *testing.T) {
	smallPacks(t)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	ids := putBlobs(t, s, 30)
	done := make(chan error, 1)
	go func() {
		defer close(done)
		for i := range ids {
			if i%5 == 0 {
				continue
			}
			if _, err := s.meta.db.ExecContext(context.Background(), `DELETE FROM objects WHERE id = ?`, ids[i][:]); err != nil {
				done <- err
				return
			}
		}
		_, err := s.Compact(context.Background())
		done <- err
	}()
	for range 5 {
		if r := scrub(t, s, scrubNow, 0); len(r.Corrupt) != 0 || len(r.PackProblems) != 0 {
			t.Errorf("corrupt %v, pack problems %v", r.Corrupt, r.PackProblems)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	wantMarked(t, s.meta)
}

// scrubRun stores one object of size bytes and returns the peak heap growth
// of scrubbing the store, collected as in streamRun.
func scrubRun(t *testing.T, size int, seed byte) int64 {
	t.Helper()
	s := openObjStore(t, t.TempDir(), testKeys(1))
	defer s.close()
	h := &heapSampler{}
	src := &sampledReader{src: rand.NewChaCha8([32]byte(seqBytes(seed, 32))), n: size, hash: blake3.New(), h: h}
	if _, err := s.PutReader(t.Context(), src); err != nil {
		t.Fatal(err)
	}
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	runtime.GC()
	runtime.GC()
	base := heapNow()
	h = startHeapSampler(true)
	dst := &sampledWriter{hash: blake3.New(), h: h}
	s.scrubSink = dst
	r, err := s.Scrub(t.Context(), scrubNow, week)
	peak := h.end()
	if err != nil || len(r.Corrupt) != 0 {
		t.Fatalf("Scrub = %+v, %v", r, err)
	}
	// The chunks once each and once more through the manifest.
	if dst.n != 2*size {
		t.Fatalf("Scrub streamed %d bytes of a %d byte object", dst.n, size)
	}
	return int64(peak) - int64(base)
}

// T1.5.5 Done when: the T1.2.7 trend check for the scrubber's GetWriter
// path (docs/spikes/stream-memory.md).
func TestScrubMemoryTrend(t *testing.T) {
	if testing.Short() {
		t.Skip("400 MiB memory test skipped in -short mode")
	}
	const mib, limit = 1 << 20, 16 << 20
	warm := openObjStore(t, t.TempDir(), testKeys(1))
	if err := warm.GetWriter(t.Context(), mustPut(t, warm, compressible(chunkMax)), io.Discard); err != nil {
		t.Fatal(err)
	}
	low := func(size int, seed byte) int64 {
		m := int64(math.MaxInt64)
		for i := range byte(2) {
			m = min(m, scrubRun(t, size, seed+i))
		}
		return m
	}
	g100, g400 := low(100<<20, 0x71), low(400<<20, 0x73)
	t.Logf("Scrub peak heap growth: 100 MiB %.1f, 400 MiB %.1f, rise %.1f MiB (limit %d)",
		float64(g100)/mib, float64(g400)/mib, float64(g400-g100)/mib, limit/mib)
	if g400-g100 >= limit {
		t.Errorf("Scrub peak heap growth rose by %.1f MiB from a 100 MiB to a 400 MiB object", float64(g400-g100)/mib)
	}
}

// T1.5.10: ScrubPaced calls pace outside the store lock with the size of
// each sealed pack file Verify reads and then each blob it streams, and
// stops with the error pace returns: the packs checked before keep their
// check time.
func TestScrubPaced(t *testing.T) {
	smallPacks(t)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	putBlobs(t, s, 12) // packs 1 and 2 sealed, pack 3 open
	stop := errors.New("stop")
	var sizes []int64
	pace := func(ctx context.Context, n int64) error {
		if !s.mu.TryLock() {
			t.Error("pace called holding the store lock")
		} else {
			s.mu.Unlock()
		}
		if stamped(t, s.meta, scrubNow) == 1 {
			return stop // the first read after pack 1
		}
		sizes = append(sizes, n)
		return nil
	}
	r, err := s.ScrubPaced(t.Context(), scrubNow, week, pace)
	if !errors.Is(err, stop) {
		t.Fatalf("ScrubPaced: %v, want the pace's error", err)
	}
	if r.Packs != 1 {
		t.Errorf("ScrubPaced = %+v, want 1 pack", r)
	}
	if n := stamped(t, s.meta, scrubNow); n != 1 {
		t.Errorf("%d packs stamped, want 1", n)
	}
	fi, err := os.Stat(filepath.Join(objPacksDir(s.dir), PackFileName(1, true)))
	if err != nil {
		t.Fatal(err)
	}
	want := []int64{fi.Size(), 3000, 3000, 3000, 3000, 3000}
	if !slices.Equal(sizes, want) {
		t.Errorf("paced %v for pack 1, want %v (the file, then its 5 blobs)", sizes, want)
	}
}

// Review of T1.5.10, blocking 1: the reads of chunked content are paced
// too. Versions of a file that share most of their chunks stream every
// chunk again for each manifest, wherever the chunk is stored, so the pace
// gets at least the bytes streamed and the pack files Verify reads, and no
// one call of it takes more than a chunk or a pack file.
func TestScrubPacedChunks(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	base := goldenInput(6 << 20)
	for i := range 4 {
		v := bytes.Clone(base)
		v[len(v)/2+i] ^= 0xff // a small edit: the other chunks are shared
		s.Release(mustPut(t, s, v))
	}
	var streamed int64
	s.scrubSink = writerFunc(func(p []byte) (int, error) {
		streamed += int64(len(p))
		return len(p), nil
	})
	var paced, largest int64
	pace := func(ctx context.Context, n int64) error {
		paced += n
		largest = max(largest, n)
		return nil
	}
	if _, err := s.ScrubPaced(t.Context(), scrubNow, week, pace); err != nil {
		t.Fatalf("ScrubPaced: %v", err)
	}
	var files, biggest int64
	entries, err := os.ReadDir(objPacksDir(s.dir))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		files += fi.Size()
		biggest = max(biggest, fi.Size())
	}
	if streamed < 4*int64(len(base)) {
		t.Fatalf("streamed %d bytes, want at least the 4 versions of %d", streamed, len(base))
	}
	if paced < streamed {
		t.Errorf("paced %d bytes, streamed %d (and the pack files hold %d)", paced, streamed, files)
	}
	if limit := max(biggest, chunkMax); largest > limit {
		t.Errorf("one pace took %d bytes, want at most %d (a chunk or a pack file)", largest, limit)
	}
}
