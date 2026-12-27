package store

import (
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
	"time"
)

// fillGCStore adds n paths of two content versions each, captured 10 and
// 9 days before gcNow, to m in one transaction, with an object of 100
// bytes for each version spread over 50 packs. With a 1-day retention GC
// expires the first version of every path and sweeps its object.
func fillGCStore(t testing.TB, m *Meta, n int) {
	t.Helper()
	ctx := t.Context()
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	const packs = 50
	for p := 1; p <= packs; p++ {
		exec(`INSERT INTO packs(id, path, size, live_bytes, sealed) VALUES (?, ?, 0, 0, 1)`, p, fmt.Sprint("p", p))
	}
	path, err := tx.PrepareContext(ctx, `INSERT INTO paths(id, rel_path, first_seen_seq) VALUES (?, ?, 0)`)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := tx.PrepareContext(ctx, `INSERT INTO objects(id, kind, plain_len, pack_id, offset, stored_len) VALUES (?, 0, 100, ?, ?, 100)`)
	if err != nil {
		t.Fatal(err)
	}
	ver, err := tx.PrepareContext(ctx, `INSERT INTO versions(path_id, seq, kind, object_id, captured_at_ms) VALUES (?, ?, 0, ?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		if _, err := path.ExecContext(ctx, i+1, fmt.Sprint("f", i)); err != nil {
			t.Fatal(err)
		}
		for v := range 2 {
			var id [32]byte
			binary.BigEndian.PutUint64(id[:], uint64(2*i+v))
			if _, err := obj.ExecContext(ctx, id[:], 1+(2*i+v)%packs, (2*i+v)*200); err != nil {
				t.Fatal(err)
			}
			if _, err := ver.ExecContext(ctx, i+1, 2*i+v+1, id[:], ago(10-v)); err != nil {
				t.Fatal(err)
			}
		}
	}
	exec(countLiveBytes, RecordHeaderSize+RecordTagSize)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// Review of T1.5.3 round 2, finding 1: GC of a large store keeps each of
// its write transactions short and pauses between them, so the writers
// that do not take the store lock, a barrier's checkpoint and a missed
// marker, get the database within the busy timeout (1 s here) while it
// runs. The store is big enough that one transaction for the whole GC
// takes longer: 300k versions, 60k with the race detector, which slows
// the store tenfold.
//
// Only the writers have the 1 s timeout: they write through a Meta of
// their own. GC has a long one, as SQLite gives the lock to no waiter in
// turn: when a slow fsync makes each write take tens of ms, this loop
// holds the lock most of the time and could keep GC out for 1 s, a
// failure of the test, not of GC (a busy GC run stops and runs again).
func TestGCShortTransactions(t *testing.T) {
	old := busyTimeoutMS
	t.Cleanup(func() { busyTimeoutMS = old })
	busyTimeoutMS = 60_000
	g := newGCStore(t)
	busyTimeoutMS = 1000
	w := mustOpen(t, g.dir)
	t.Cleanup(func() { mustClose(t, w) })
	n := 150_000
	if raceDetector {
		n = 30_000
	}
	fillGCStore(t, g.meta, n)

	type result struct {
		rep GCReport
		err error
	}
	done := make(chan result, 1)
	began := time.Now()
	go func() {
		rep, err := g.GC(context.Background(), gcNow, day)
		done <- result{rep, err}
	}()
	var worst time.Duration
	writes := 0
	seq := int64(10 * n)
	for {
		select {
		case r := <-done:
			if r.err != nil {
				t.Fatalf("GC: %v", r.err)
			}
			if r.rep.Versions != n || r.rep.Objects != n {
				t.Errorf("GC removed %d versions and %d objects, want %d of each", r.rep.Versions, r.rep.Objects, n)
			}
			t.Logf("GC took %v; %d writes while it ran, the slowest took %v", time.Since(began), writes, worst)
			if writes == 0 {
				t.Error("no write while GC ran")
			}
			checkLiveBytes(t, g.meta)
			return
		default:
		}
		start := time.Now()
		seq++
		if _, err := w.AddCheckpoint(t.Context(), seq, gcNow.UnixMilli(), "test", true, nil); err != nil {
			t.Fatalf("AddCheckpoint while GC runs: %v", err)
		}
		seq++
		if err := w.AddMissed(t.Context(), []Missed{{Path: fmt.Sprint("m", seq), Seq: seq, AtMS: gcNow.UnixMilli()}}); err != nil {
			t.Fatalf("AddMissed while GC runs: %v", err)
		}
		worst = max(worst, time.Since(start))
		writes++
		time.Sleep(10 * time.Millisecond)
	}
}

// Migration 7: the lookups that GC and compaction make by pack, by the
// object a version names and by the chunk a manifest lists use an index.
func TestObjectLookupIndexes(t *testing.T) {
	m := mustOpen(t, t.TempDir())
	for _, tc := range []struct{ query, index string }{
		{`SELECT id FROM objects WHERE pack_id = ?`, "objects_pack"},
		{`SELECT 1 FROM versions WHERE object_id = ?`, "versions_object"},
		{`SELECT 1 FROM chunks WHERE chunk_id = ?`, "chunks_chunk"},
	} {
		var plan string
		if err := m.db.QueryRowContext(t.Context(), `EXPLAIN QUERY PLAN `+tc.query, 1).Scan(new(int), new(int), new(int), &plan); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan, tc.index) {
			t.Errorf("plan of %q is %q, want index %s", tc.query, plan, tc.index)
		}
	}
}

// Review of T1.5.3 round 2, finding 1: GC removes what it found dead in
// many transactions, and writes go on between them. A write of content
// whose object GC found dead (the object of an expired version: blobs, and
// manifests with their chunks) keeps that object or stores it again, so
// every committed version reads back and no row names a missing object.
func TestGCConcurrentWrites(t *testing.T) {
	rows, objects := gcBatchRows, gcBatchObjects
	gcBatchRows, gcBatchObjects = 20, 10
	t.Cleanup(func() { gcBatchRows, gcBatchObjects = rows, objects })
	g := newGCStore(t)
	const n = 60
	contents := make([][]byte, n)
	pids := make([]int64, n)
	for i := range n {
		size := 100
		if i%20 == 0 {
			size = 2 << 20 // a manifest with chunks
		}
		contents[i] = detBytes(uint64(i), size)
		rel := fmt.Sprint("f", i)
		g.content(t, rel, contents[i], ago(10))
		g.content(t, rel, detBytes(uint64(1000+i), 50), ago(9))
		pids[i] = newPath(t, g.meta, fmt.Sprint("g", i))
	}

	type written struct {
		id [32]byte
		i  int
	}
	stop := make(chan struct{})
	out := make(chan []written, 1)
	errs := make(chan error, 1)
	go func() {
		var ws []written
		defer func() { out <- ws }()
		for k := 0; ; k++ {
			select {
			case <-stop:
				return
			default:
			}
			i := (k * 7) % n
			p, err := g.c.Submit(context.Background(), Write{Content: contents[i], Version: &Version{
				PathID: pids[i], Seq: int64(1_000_000 + k), Kind: VersionContent, CapturedAtMS: gcNow.UnixMilli()}})
			if err == nil {
				err = g.c.Flush()
			}
			var res Committed
			if err == nil {
				res, err = waitFor(p, 10*time.Second)
			}
			if err != nil {
				errs <- err
				return
			}
			ws = append(ws, written{res.ObjectID, i})
		}
	}()
	rep, err := g.GC(t.Context(), gcNow, day)
	close(stop)
	ws := <-out
	select {
	case err := <-errs:
		t.Fatalf("write while GC ran: %v", err)
	default:
	}
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	if rep.Versions != n {
		t.Errorf("GC expired %d versions, want %d", rep.Versions, n)
	}
	t.Logf("%d writes while GC ran; it swept %d objects", len(ws), rep.Objects)
	if len(ws) == 0 {
		t.Error("no write while GC ran")
	}
	for _, q := range []string{
		`SELECT count(*) FROM versions WHERE object_id IS NOT NULL AND object_id NOT IN (SELECT id FROM objects)`,
		`SELECT count(*) FROM chunks WHERE chunk_id NOT IN (SELECT id FROM objects)`,
	} {
		if got := queryInt(t, g.meta, q); got != 0 {
			t.Errorf("%s = %d, want 0", q, got)
		}
	}
	for _, w := range ws {
		mustGet(t, g.objStore, w.id, contents[w.i])
	}
	checkLiveBytes(t, g.meta)
}
