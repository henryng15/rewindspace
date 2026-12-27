package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeebo/blake3"
)

// shortReader yields at most n bytes per Read, so PutReader has to fill
// its buffer over many calls.
type shortReader struct {
	r io.Reader
	n int
}

func (r *shortReader) Read(p []byte) (int, error) {
	return r.r.Read(p[:min(len(p), r.n)])
}

// tableRows returns every row of the objects, chunks and packs tables,
// formatted, in a fixed order.
func tableRows(t *testing.T, m *Meta) []string {
	t.Helper()
	var out []string
	for _, q := range []string{
		`SELECT 'objects', hex(id), kind, plain_len, pack_id, offset, stored_len, corrupt FROM objects ORDER BY id`,
		`SELECT 'chunks', hex(object_id), idx, hex(chunk_id), 0, 0, 0, 0 FROM chunks ORDER BY object_id, idx`,
		`SELECT 'packs', path, id, size, live_bytes, sealed, 0, 0 FROM packs ORDER BY id`,
	} {
		rows, err := m.db.QueryContext(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var v [8]any
			ptrs := make([]any, len(v))
			for i := range v {
				ptrs[i] = &v[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprint(v[:]...))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	return out
}

func mustPutReader(t *testing.T, s *objStore, r io.Reader) [32]byte {
	t.Helper()
	id, err := s.PutReader(t.Context(), r)
	if err != nil {
		t.Fatalf("PutReader: %v", err)
	}
	return id
}

func mustGetWriter(t *testing.T, s *objStore, id [32]byte, want []byte) {
	t.Helper()
	var got bytes.Buffer
	if err := s.GetWriter(t.Context(), id, &got); err != nil {
		t.Fatalf("GetWriter(%x): %v", id[:4], err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("GetWriter(%x) wrote %d bytes, want the %d bytes put", id[:4], got.Len(), len(want))
	}
}

// T1.2.7 Done when: PutReader gives the same object id and the same rows
// as Put for each of the three content shapes, and GetWriter writes the
// content back.
func TestPutReaderSameAsPut(t *testing.T) {
	shapes := []struct {
		name    string
		content []byte
	}{
		{"empty blob", nil},
		{"blob under 1 MiB", incompressible(700_000)},
		{"compressible blob under 1 MiB", compressible(chunkThreshold - 1)},
		{"one-chunk blob of 1 MiB", make([]byte, chunkThreshold)},
		{"one-chunk blob of 3 MiB", make([]byte, 3<<20)},
		{"one-chunk blob of exactly the maximum chunk", make([]byte, chunkMax)},
		{"manifest", goldenInput(6 << 20)},
		{"manifest of the maximum chunk and one byte", goldenInput(chunkMax + 1)},
		{"manifest with a repeated chunk", make([]byte, 10<<20)},
		{"compressible manifest", compressible(5 << 20)},
	}
	for _, sh := range shapes {
		t.Run(sh.name, func(t *testing.T) {
			a := openObjStore(t, t.TempDir(), testKeys(1))
			b := openObjStore(t, t.TempDir(), testKeys(1))
			want := mustPut(t, a, sh.content)
			got := mustPutReader(t, b, &shortReader{bytes.NewReader(sh.content), 7919})
			if got != want {
				t.Fatalf("PutReader id %x, Put id %x", got[:4], want[:4])
			}
			if ra, rb := tableRows(t, a.meta), tableRows(t, b.meta); !slices.Equal(ra, rb) {
				t.Fatalf("rows differ:\nPut:       %q\nPutReader: %q", ra, rb)
			}
			checkStoredAs(t, b, got, sh.content)
			mustGet(t, b, got, sh.content)
			mustGetWriter(t, b, got, sh.content)
			mustGetWriter(t, a, want, sh.content)

			// The same content again is a dedup hit: nothing is written.
			before, recs := tableRows(t, b.meta), packRecords(t, b.dir)
			if again := mustPutReader(t, b, bytes.NewReader(sh.content)); again != got {
				t.Fatalf("second PutReader id %x, want %x", again[:4], got[:4])
			}
			if after := tableRows(t, b.meta); !slices.Equal(before, after) {
				t.Fatalf("second PutReader changed the rows:\nbefore: %q\nafter:  %q", before, after)
			}
			if n := packRecords(t, b.dir); n != recs {
				t.Fatalf("second PutReader appended %d records", n-recs)
			}
		})
	}
}

// failingReader yields the first n bytes of content, then fails with err.
type failingReader struct {
	content []byte
	n       int
	err     error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if r.n == 0 {
		return 0, r.err
	}
	k := copy(p[:min(len(p), r.n)], r.content)
	r.content, r.n = r.content[k:], r.n-k
	return k, nil
}

// T1.2.7 Done when: a PutReader whose reader fails halfway leaves no
// objects row. The records already appended stay unreferenced, and the
// same content put later is stored whole.
func TestPutReaderFailingReaderLeavesNoRow(t *testing.T) {
	errBoom := errors.New("boom")
	for _, c := range []struct {
		name    string
		content []byte
		at      int
	}{
		{"blob", incompressible(500_000), 250_000},
		{"manifest", goldenInput(12 << 20), 9 << 20},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := openObjStore(t, t.TempDir(), testKeys(1))
			_, err := s.PutReader(t.Context(), &failingReader{c.content, c.at, errBoom})
			if !errors.Is(err, errBoom) {
				t.Fatalf("PutReader with a failing reader: %v, want the reader's error", err)
			}
			if n := objectRows(t, s.meta); n != 0 {
				t.Fatalf("%d objects rows after a failed PutReader, want 0", n)
			}
			if n := queryInt(t, s.meta, `SELECT count(*) FROM chunks`); n != 0 {
				t.Fatalf("%d chunks rows after a failed PutReader, want 0", n)
			}
			id := mustPutReader(t, s, bytes.NewReader(c.content))
			mustGetWriter(t, s, id, c.content)
		})
	}
}

// T1.2.7 Done when: a damaged middle chunk makes GetWriter return
// ErrObjectCorrupt. Each chunk is written once it is checked, so the
// chunks before the damage were written and nothing after it.
func TestGetWriterDamagedMiddleChunk(t *testing.T) {
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	c := goldenInput(6 << 20)
	id := mustPutReader(t, s, bytes.NewReader(c))
	cids := chunkRows(t, s.meta, id)
	if len(cids) < 3 {
		t.Fatalf("%d chunks, want at least 3", len(cids))
	}
	r := readObjectRow(t, s.meta, cids[1])
	f, err := os.OpenFile(openPackPath(dir, r), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b := []byte{0}
	at := r.offset + RecordHeaderSize + 100
	if _, err := f.ReadAt(b, at); err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0x01
	if _, err := f.WriteAt(b, at); err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	err = s.GetWriter(t.Context(), id, &got)
	if !errors.Is(err, ErrObjectCorrupt) || !errors.Is(err, ErrRecordAuth) {
		t.Fatalf("GetWriter with a damaged middle chunk: %v, want ErrObjectCorrupt and ErrRecordAuth", err)
	}
	if first := readObjectRow(t, s.meta, cids[0]).plainLen; int64(got.Len()) != first || !bytes.Equal(got.Bytes(), c[:first]) {
		t.Fatalf("GetWriter wrote %d bytes before the damaged chunk, want the first chunk's %d", got.Len(), first)
	}
}

// GetWriter errors: an unknown id is ErrObjectNotFound, a failing
// writer's error is returned as it is, and a manifest whose chunks do not
// hash to its id and a missing chunk are ErrObjectCorrupt.
func TestGetWriterErrors(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	if err := s.GetWriter(t.Context(), idFor(1), io.Discard); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("GetWriter of an unknown id: %v, want ErrObjectNotFound", err)
	}

	c := goldenInput(6 << 20)
	id := mustPut(t, s, c)
	errFull := errors.New("disk full")
	w := &failingWriter{n: 1 << 20, err: errFull}
	if err := s.GetWriter(t.Context(), id, w); !errors.Is(err, errFull) || errors.Is(err, ErrObjectCorrupt) {
		t.Fatalf("GetWriter into a failing writer: %v, want the writer's error and not ErrObjectCorrupt", err)
	}

	// A manifest record of id that lists the intact chunks of other
	// content of the same length: every chunk checks out and is written,
	// but the whole content does not hash to id, so the bytes written are
	// not the object.
	other := slices.Clone(c)
	other[len(other)-1] ^= 0xff
	oid := mustPut(t, s, other)
	var entries []manifestEntry
	for _, cid := range chunkRows(t, s.meta, oid) {
		entries = append(entries, manifestEntry{id: cid, len: int(readObjectRow(t, s.meta, cid).plainLen)})
	}
	s.mu.Lock()
	placed, err := s.place(t.Context(), []newRecord{{id: id, kind: KindManifest, plain: encodeManifest(entries), objLen: int64(len(c))}})
	if err == nil {
		err = s.w.Sync()
	}
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.meta.db.ExecContext(t.Context(), `UPDATE objects SET pack_id = ?, offset = ?, stored_len = ? WHERE id = ?`,
		int64(placed[0].w.Seq()), placed[0].off, placed[0].storedLen, id[:]); err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if err := s.GetWriter(t.Context(), id, &got); !errors.Is(err, ErrObjectCorrupt) {
		t.Fatalf("GetWriter of a manifest whose chunks do not hash to its id: %v, want ErrObjectCorrupt", err)
	}
	if !bytes.Equal(got.Bytes(), other) {
		t.Fatalf("GetWriter wrote %d bytes, want the %d bytes of the chunks it checked", got.Len(), len(other))
	}

	cids := chunkRows(t, s.meta, oid)
	if _, err := s.meta.db.ExecContext(t.Context(), `DELETE FROM objects WHERE id = ?`, cids[len(cids)-1][:]); err != nil {
		t.Fatal(err)
	}
	if err := s.GetWriter(t.Context(), oid, io.Discard); !errors.Is(err, ErrObjectCorrupt) || errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("GetWriter with a missing chunk: %v, want ErrObjectCorrupt and not ErrObjectNotFound", err)
	}
}

// failingWriter takes n bytes, then fails with err.
type failingWriter struct {
	n   int
	err error
}

func (w *failingWriter) Write(p []byte) (int, error) {
	if len(p) > w.n {
		k := w.n
		w.n = 0
		return k, w.err
	}
	w.n -= len(p)
	return len(p), nil
}

// blockingReader yields content up to at, then waits for release before
// it yields the rest. blocked is closed when it starts to wait.
type blockingReader struct {
	content []byte
	at      int
	blocked chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *blockingReader) Read(p []byte) (int, error) {
	if r.at == 0 {
		r.once.Do(func() { close(r.blocked) })
		<-r.release
		r.at = -1
	}
	if len(r.content) == 0 {
		return 0, io.EOF
	}
	if r.at > 0 {
		p = p[:min(len(p), r.at)]
	}
	k := copy(p, r.content)
	r.content = r.content[k:]
	if r.at > 0 {
		r.at -= k
	}
	return k, nil
}

// T1.2.7, issue #39: PutReader reads outside the store lock, so while it
// waits for its reader, Put and group commit go on.
func TestPutReaderDoesNotHoldLockWhileReading(t *testing.T) {
	setGroupLimits(t, time.Hour, 256)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	c := goldenInput(9 << 20)
	r := &blockingReader{content: c, at: 5 << 20, blocked: make(chan struct{}), release: make(chan struct{})}
	type result struct {
		id  [32]byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		id, err := s.PutReader(context.Background(), r)
		done <- result{id, err}
	}()
	select {
	case <-r.blocked:
	case res := <-done:
		t.Fatalf("PutReader returned before it read 5 MiB: %v", res.err)
	case <-time.After(30 * time.Second):
		t.Fatal("PutReader did not read 5 MiB in 30 s")
	}

	others := make(chan error, 1)
	go func() {
		if _, err := s.Put(context.Background(), []byte("small")); err != nil {
			others <- err
			return
		}
		cm := NewCommitter(s.ObjectStore)
		defer cm.Close()
		p, err := cm.Submit(context.Background(), Write{Content: []byte("grouped")})
		if err != nil {
			others <- err
			return
		}
		if err := cm.Flush(); err != nil {
			others <- err
			return
		}
		_, err = p.Wait(context.Background())
		others <- err
	}()
	select {
	case err := <-others:
		if err != nil {
			t.Fatalf("Put or group commit while PutReader reads: %v", err)
		}
	case <-time.After(10 * time.Second):
		close(r.release)
		t.Fatal("Put and group commit waited for PutReader's reader: the store lock is held while reading")
	}
	close(r.release)
	res := <-done
	if res.err != nil {
		t.Fatalf("PutReader: %v", res.err)
	}
	mustGetWriter(t, s, res.id, c)
	mustGet(t, s, mustPut(t, s, []byte("small")), []byte("small"))
}

// lockedReader fails the test when PutReader reads its content while
// the lock runner runs.
type lockedReader struct {
	t     *testing.T
	r     io.Reader
	inRun *atomic.Bool
}

func (r *lockedReader) Read(p []byte) (int, error) {
	if r.inRun.Load() {
		r.t.Error("PutReader read its content inside the lock runner")
	}
	return r.r.Read(p)
}

// Review of T1.5.4, finding 2: under WithLockRunner, PutReader takes the
// store lock only inside the runner, and its pack sync and commit run
// there, while it reads its content outside it.
func TestPutReaderLockRunner(t *testing.T) {
	for _, c := range []struct {
		name    string
		content []byte
	}{
		{"blob", incompressible(700_000)},
		{"manifest", goldenInput(6 << 20)},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := openObjStore(t, t.TempDir(), testKeys(1))
			var inRun atomic.Bool
			var runs, syncs int
			run := func(f func()) {
				if !s.mu.TryLock() {
					t.Error("the store lock is held outside the lock runner")
				} else {
					s.mu.Unlock()
				}
				inRun.Store(true)
				defer inRun.Store(false)
				runs++
				f()
			}
			s.syncPack = func(w *PackWriter) error {
				if !inRun.Load() {
					t.Error("the pack synced outside the lock runner")
				}
				syncs++
				return w.Sync()
			}
			ctx := WithLockRunner(t.Context(), run)
			id, err := s.PutReader(ctx, &lockedReader{t: t, r: bytes.NewReader(c.content), inRun: &inRun})
			if err != nil {
				t.Fatalf("PutReader: %v", err)
			}
			// Look up, append and commit, and the end of the batch.
			if runs < 4 || syncs == 0 {
				t.Errorf("the lock runner ran %d times and the pack synced %d times, want at least 4 and 1", runs, syncs)
			}
			mustGetWriter(t, s, id, c.content)
		})
	}
}

// heapSampler records the highest live heap (runtime/metrics heap
// objects) it sees, from its own goroutine every millisecond and at
// every sample call.
type heapSampler struct {
	peak    atomic.Uint64
	collect bool // collect garbage every collectEvery bytes of content
	since   int  // content bytes since the last collection
	stop    chan struct{}
	done    chan struct{}
}

const heapMetric = "/memory/classes/heap/objects:bytes"

func heapNow() uint64 {
	s := []metrics.Sample{{Name: heapMetric}}
	metrics.Read(s)
	return s[0].Value.Uint64()
}

func startHeapSampler(collect bool) *heapSampler {
	h := &heapSampler{collect: collect, stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(h.done)
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			h.sample()
			select {
			case <-tick.C:
			case <-h.stop:
				return
			}
		}
	}()
	return h
}

func (h *heapSampler) sample() {
	for n := heapNow(); ; {
		p := h.peak.Load()
		if n <= p || h.peak.CompareAndSwap(p, n) {
			return
		}
	}
}

// collectEvery is the content between two forced collections.
const collectEvery = chunkMax

// step samples at a Read or Write of n bytes. With collect, after every
// collectEvery bytes it also collects and samples again, so the garbage
// in a peak is at most what that much content leaves behind, at points
// set by the content and not by how busy the machine is.
func (h *heapSampler) step(n int) {
	h.sample()
	if h.since += n; h.collect && h.since >= collectEvery {
		h.since = 0
		runtime.GC()
		h.sample()
	}
}

func (h *heapSampler) end() uint64 {
	close(h.stop)
	<-h.done
	h.sample()
	return h.peak.Load()
}

// sampledReader yields n deterministic incompressible bytes, hashes
// them (unkeyed BLAKE3) and samples the heap at every Read.
type sampledReader struct {
	src  *rand.ChaCha8
	n    int
	hash *blake3.Hasher
	h    *heapSampler
}

func (r *sampledReader) Read(p []byte) (int, error) {
	r.h.step(min(len(p), r.n))
	if r.n == 0 {
		return 0, io.EOF
	}
	p = p[:min(len(p), r.n)]
	_, _ = r.src.Read(p)
	r.hash.Write(p)
	r.n -= len(p)
	return len(p), nil
}

// sampledWriter hashes what it takes and samples the heap at every Write.
type sampledWriter struct {
	n    int
	hash *blake3.Hasher
	h    *heapSampler
}

func (w *sampledWriter) Write(p []byte) (int, error) {
	w.h.step(len(p))
	w.hash.Write(p)
	w.n += len(p)
	return len(p), nil
}

// streamRun stores size bytes from seed through PutReader and
// restores them through GetWriter with the collector's GC percent set to
// gcPercent, and returns the peak heap growth of each, over the heap live
// before it. A negative gcPercent turns the collector's own pacing off and
// collects only every collectEvery bytes, so an allocation stays in the
// heap, where a sample sees it, until one of those collections.
func streamRun(t *testing.T, s *objStore, size int, seed byte, gcPercent int) (put, get int64) {
	t.Helper()
	defer debug.SetGCPercent(debug.SetGCPercent(gcPercent))
	runtime.GC()
	runtime.GC()
	base := heapNow()
	h := startHeapSampler(gcPercent < 0)
	src := &sampledReader{src: rand.NewChaCha8([32]byte(seqBytes(seed, 32))), n: size, hash: blake3.New(), h: h}
	id, err := s.PutReader(t.Context(), src)
	putPeak := h.end()
	if err != nil {
		t.Fatalf("PutReader: %v", err)
	}

	runtime.GC()
	runtime.GC()
	base2 := heapNow()
	h = startHeapSampler(gcPercent < 0)
	dst := &sampledWriter{hash: blake3.New(), h: h}
	err = s.GetWriter(t.Context(), id, dst)
	getPeak := h.end()
	if err != nil {
		t.Fatalf("GetWriter: %v", err)
	}
	if dst.n != size || !bytes.Equal(dst.hash.Sum(nil), src.hash.Sum(nil)) {
		t.Fatalf("GetWriter wrote %d bytes that do not match the %d bytes put", dst.n, size)
	}
	return int64(putPeak) - int64(base), int64(getPeak) - int64(base2)
}

// T1.2.7 Done when (owner decision of 2026-12-25 in PR #72, option A,
// measurement changed for issue #121, docs/spikes/stream-memory.md): with
// the zstd codec made first and a collection every chunkMax bytes of
// content and at no other time, the peak heap growth of PutReader and of GetWriter rises by less
// than 16 MiB from a 100 MiB file to a 400 MiB file, and the restored bytes
// match. Memory that grew with the file would rise by about 300 MiB there;
// 16 MiB catches a slope of 5.3% or more. With the collector left to
// itself the peak is mostly garbage not yet reclaimed, which depends on
// how busy the machine is, and a longer file has more chances to hit a
// high one, so the check failed under load. What is still referenced stays
// in the peak, so memory that grows with the file is not hidden. Each size
// runs twice and the lower figure counts. 32 MiB and a GC percent of 10
// are logged, not checked. Heap is not RSS: the daemon's RSS is T1.5.4.
func TestStreamMemoryTrend(t *testing.T) {
	if testing.Short() {
		t.Skip("400 MiB memory test skipped in -short mode")
	}
	s := openObjStore(t, t.TempDir(), testKeys(1))
	const mib, limit = 1 << 20, 16 << 20
	// The zstd encoder and decoder are made once per process, on first
	// use: a fixed cost, not growth with the file, so they are made first.
	if err := s.GetWriter(t.Context(), mustPut(t, s, compressible(chunkMax)), io.Discard); err != nil {
		t.Fatal(err)
	}
	seed := byte(0x70)
	low := func(size int) (put, get int64, all string) {
		put, get = math.MaxInt64, math.MaxInt64
		for range 2 {
			seed++
			p, g := streamRun(t, s, size, seed, -1)
			put, get = min(put, p), min(get, g)
			all += fmt.Sprintf(" %.1f/%.1f", float64(p)/mib, float64(g)/mib)
		}
		return put, get, all
	}
	put32, get32 := streamRun(t, s, 32<<20, 0x60, -1)
	put100, get100, all100 := low(100 << 20)
	put400, get400, all400 := low(400 << 20)
	t.Logf("collected every %d MiB, codec warm, PutReader/GetWriter MiB: 32 MiB %.1f/%.1f (not checked); 100 MiB runs%s, lower %.1f/%.1f; 400 MiB runs%s, lower %.1f/%.1f; rise %.1f/%.1f (limit %d)",
		collectEvery/mib, float64(put32)/mib, float64(get32)/mib, all100, float64(put100)/mib, float64(get100)/mib,
		all400, float64(put400)/mib, float64(get400)/mib, float64(put400-put100)/mib, float64(get400-get100)/mib, limit/mib)
	put10, get10 := streamRun(t, s, 100<<20, 0x61, 10)
	t.Logf("GC percent 10, codec warm, 100 MiB: PutReader %.1f MiB, GetWriter %.1f MiB (supplementary, not checked)",
		float64(put10)/mib, float64(get10)/mib)
	if d := put400 - put100; d >= limit {
		t.Errorf("PutReader peak heap growth rose by %.1f MiB from 100 MiB to 400 MiB, want less than %d MiB", float64(d)/mib, limit/mib)
	}
	if d := get400 - get100; d >= limit {
		t.Errorf("GetWriter peak heap growth rose by %.1f MiB from 100 MiB to 400 MiB, want less than %d MiB", float64(d)/mib, limit/mib)
	}
}

// PR #72 review should-fix 2: Get preallocates the exact plain length of
// chunked content, so its result buffer is the object and nothing more,
// and it allocates no more than a few times the object in total.
func TestGetAllocatesPlainLength(t *testing.T) {
	s := openObjStore(t, t.TempDir(), testKeys(1))
	const size = 16 << 20
	content := goldenInput(size)
	id := mustPut(t, s, content)
	mustGet(t, s, id, content) // the codec is made once, outside the count
	runtime.GC()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	got, err := s.Get(t.Context(), id)
	runtime.ReadMemStats(&m1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != size || cap(got) != size {
		t.Fatalf("Get returned len %d cap %d, want both %d", len(got), cap(got), size)
	}
	if alloc := m1.TotalAlloc - m0.TotalAlloc; alloc > 4*size {
		t.Fatalf("Get allocated %d bytes for a %d byte object, want at most %d", alloc, size, 4*size)
	}
}

// PR #72 review should-fix 3: PutReader, like Put, treats a row marked
// corrupt as no dedup hit: it stores the content again, repoints the row
// and clears the mark, for every content shape.
func TestPutReaderStoresAgainOverCorruptRow(t *testing.T) {
	cases := []struct {
		name    string
		content []byte
		damage  func(t *testing.T, s *objStore, id [32]byte) [][32]byte // the ids it damaged and marked
	}{
		{"blob", detBytes(7, 3000), damageWhole},
		{"one-chunk blob", make([]byte, chunkThreshold), damageWhole},
		{"manifest", goldenInput(6 << 20), damageWhole},
		{"chunk of a manifest", goldenInput(6 << 20), func(t *testing.T, s *objStore, id [32]byte) [][32]byte {
			c := chunkRows(t, s.meta, id)[1]
			damageRecord(t, s, c)
			// As Fsck marks them: the chunk and the manifest that lists it.
			markCorrupt(t, s, id, c)
			return [][32]byte{id, c}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := openObjStore(t, t.TempDir(), testKeys(1))
			id := mustPut(t, s, c.content)
			damaged := c.damage(t, s, id)
			old := map[[32]byte]int64{}
			for _, d := range damaged {
				old[d] = readObjectRow(t, s.meta, d).offset
			}
			if got := mustPutReader(t, s, bytes.NewReader(c.content)); got != id {
				t.Fatalf("PutReader returned another id")
			}
			if got := markedCorrupt(t, s.meta); len(got) != 0 {
				t.Fatalf("%d rows still marked corrupt", len(got))
			}
			for _, d := range damaged {
				if readObjectRow(t, s.meta, d).offset == old[d] {
					t.Fatalf("row %x still points at the damaged record", d[:4])
				}
			}
			mustGetWriter(t, s, id, c.content)
			mustGet(t, s, id, c.content)
		})
	}
}

// damageWhole damages the record of id and marks its row corrupt.
func damageWhole(t *testing.T, s *objStore, id [32]byte) [][32]byte {
	damageRecord(t, s, id)
	markCorrupt(t, s, id)
	return [][32]byte{id}
}

func damageRecord(t *testing.T, s *objStore, id [32]byte) {
	t.Helper()
	r := readObjectRow(t, s.meta, id)
	flipByte(t, openPackPath(s.dir, r), r.offset+RecordHeaderSize+5)
}

func markCorrupt(t *testing.T, s *objStore, ids ...[32]byte) {
	t.Helper()
	for _, id := range ids {
		if _, err := s.meta.db.ExecContext(t.Context(), `UPDATE objects SET corrupt = 1 WHERE id = ?`, id[:]); err != nil {
			t.Fatal(err)
		}
	}
}
