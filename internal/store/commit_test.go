package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"
)

// setGroupLimits sets the group commit limits for one test; NewCommitter
// reads them, so set them before it.
func setGroupLimits(t *testing.T, window time.Duration, maxWrites int) {
	t.Helper()
	oldWindow, oldMax := GroupWindow, GroupMaxWrites
	GroupWindow, GroupMaxWrites = window, maxWrites
	t.Cleanup(func() { GroupWindow, GroupMaxWrites = oldWindow, oldMax })
}

// newCommitter starts a coordinator on s, closed before s is.
func newCommitter(t *testing.T, s *objStore) *Committer {
	t.Helper()
	c := NewCommitter(s.ObjectStore)
	t.Cleanup(func() { c.Close() })
	return c
}

// newPath inserts a paths row and returns its id.
func newPath(t *testing.T, m *Meta, rel string) int64 {
	t.Helper()
	res, err := m.db.ExecContext(t.Context(), `INSERT INTO paths(rel_path, first_seen_seq) VALUES (?, 0)`, rel)
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func nullInt(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }

// contentVersion is the versions row of content captured at path pathID.
func contentVersion(pathID, seq int64, content []byte) *Version {
	return &Version{PathID: pathID, Seq: seq, Kind: VersionContent, Size: nullInt(int64(len(content))),
		Mode: nullInt(0o644), MtimeNS: nullInt(seq * 1000), CapturedAtMS: 1_000 + seq}
}

func mustSubmit(t *testing.T, c *Committer, w Write) *Pending {
	t.Helper()
	p, err := c.Submit(t.Context(), w)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if p == nil {
		t.Fatal("Submit returned no Pending")
	}
	return p
}

// waitFor waits at most d for p.
func waitFor(p *Pending, d time.Duration) (Committed, error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return p.Wait(ctx)
}

func mustWait(t *testing.T, p *Pending) Committed {
	t.Helper()
	r, err := waitFor(p, 10*time.Second)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	return r
}

func versionRows(t *testing.T, m *Meta) int64 {
	return queryInt(t, m, `SELECT count(*) FROM versions`)
}

// countRows counts the rows of table without testing.T, for hooks that
// run outside the test goroutine.
func countRows(m *Meta, table string) (int64, error) {
	var n int64
	err := m.db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n)
	return n, err
}

// A group with fewer than GroupMaxWrites writes commits when the window
// has passed since its first write, all of it in one fsync and one
// transaction.
func TestCommitFlushesAfterWindow(t *testing.T) {
	// Long enough that 3 Submits and a query finish inside it on a slow
	// runner.
	const window = 500 * time.Millisecond
	setGroupLimits(t, window, 256)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	pid := newPath(t, s.meta, "a.txt")
	var mu sync.Mutex
	syncs := 0
	s.syncPack = func(w *PackWriter) error {
		mu.Lock()
		syncs++
		mu.Unlock()
		return w.Sync()
	}
	c := newCommitter(t, s)

	start := time.Now()
	var ps []*Pending
	var contents [][]byte
	for i := range 3 {
		content := detBytes(uint64(10+i), 500)
		contents = append(contents, content)
		ps = append(ps, mustSubmit(t, c, Write{Content: content, Version: contentVersion(pid, int64(i+1), content)}))
	}
	if n := versionRows(t, s.meta); n != 0 {
		t.Fatalf("%d versions rows right after Submit, want 0 until the window passes", n)
	}
	for i, p := range ps {
		r := mustWait(t, p)
		mustGet(t, s, r.ObjectID, contents[i])
	}
	if elapsed := time.Since(start); elapsed < window {
		t.Fatalf("the group committed after %v, before the %v window", elapsed, window)
	}
	if n := versionRows(t, s.meta); n != 3 {
		t.Fatalf("%d versions rows, want 3", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if syncs != 1 {
		t.Fatalf("%d pack syncs, want 1 for the one group", syncs)
	}
}

// A group commits as soon as it holds GroupMaxWrites writes, without
// waiting for the window; Flush commits a smaller one at once.
func TestCommitFlushesAtMaxWrites(t *testing.T) {
	setGroupLimits(t, time.Hour, 4)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	pid := newPath(t, s.meta, "a.txt")
	syncs := 0
	s.syncPack = func(w *PackWriter) error { syncs++; return w.Sync() } // called under s.mu
	c := newCommitter(t, s)

	submit := func(from, n int) []*Pending {
		var ps []*Pending
		for i := from; i < from+n; i++ {
			content := detBytes(uint64(i), 300)
			ps = append(ps, mustSubmit(t, c, Write{Content: content, Version: contentVersion(pid, int64(i), content)}))
		}
		return ps
	}
	for _, p := range submit(1, 4) {
		mustWait(t, p) // within 10 s, not the hour of the window
	}
	if n := versionRows(t, s.meta); n != 4 {
		t.Fatalf("%d versions rows after a full group, want 4", n)
	}

	ps := submit(5, 3)
	if _, err := waitFor(ps[0], 200*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait on a group of 3 of 4: %v, want it still pending", err)
	}
	if n := versionRows(t, s.meta); n != 4 {
		t.Fatalf("%d versions rows while 3 writes are pending, want 4", n)
	}
	if err := c.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	for _, p := range ps {
		if _, err := waitFor(p, time.Millisecond); err != nil {
			t.Fatalf("Wait after Flush: %v", err)
		}
	}
	if n := versionRows(t, s.meta); n != 7 {
		t.Fatalf("%d versions rows after Flush, want 7", n)
	}
	if err := c.Flush(); err != nil {
		t.Fatalf("Flush with nothing pending: %v", err)
	}
	c.Close()
	if syncs != 2 {
		t.Fatalf("%d pack syncs, want 2 for the two groups", syncs)
	}
}

// Durability order (spec section 3): every pack a group touched is synced
// once, and before any of the group's rows is visible. The single Put
// path shares it.
func TestCommitSyncsEveryPackBeforeRows(t *testing.T) {
	defer func(old int64) { MaxPackSize = old }(MaxPackSize)
	const plain = 1000
	recSize := int64(RecordHeaderSize + plain + RecordTagSize) // incompressible: stored as is
	MaxPackSize = PackHeaderSize + 3*recSize + PackFooterSize
	setGroupLimits(t, time.Hour, 8)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	pid := newPath(t, s.meta, "a.txt")

	type syncEvent struct {
		seq               uint64
		objects, versions int64
	}
	var events []syncEvent // appended under s.mu, read after Wait
	var hookErr error
	s.syncPack = func(w *PackWriter) error {
		objects, err := countRows(s.meta, "objects")
		if err != nil {
			hookErr = err
		}
		versions, err := countRows(s.meta, "versions")
		if err != nil {
			hookErr = err
		}
		events = append(events, syncEvent{w.Seq(), objects, versions})
		return w.Sync()
	}
	c := newCommitter(t, s)

	var ps []*Pending
	var contents [][]byte
	for i := range 8 {
		content := detBytes(uint64(100+i), plain)
		contents = append(contents, content)
		ps = append(ps, mustSubmit(t, c, Write{Content: content, Version: contentVersion(pid, int64(i+1), content)}))
	}
	for i, p := range ps {
		r := mustWait(t, p)
		mustGet(t, s, r.ObjectID, contents[i])
	}
	if hookErr != nil {
		t.Fatal(hookErr)
	}
	// 8 records, 3 per pack: packs 1, 2 and 3.
	var seqs []uint64
	for _, e := range events {
		seqs = append(seqs, e.seq)
		if e.objects != 0 || e.versions != 0 {
			t.Errorf("pack %d synced with %d objects and %d versions rows visible, want none of the group", e.seq, e.objects, e.versions)
		}
	}
	slices.Sort(seqs)
	if fmt.Sprint(seqs) != "[1 2 3]" {
		t.Fatalf("synced packs %v, want each of 1, 2 and 3 once", seqs)
	}
	if n := versionRows(t, s.meta); n != 8 {
		t.Fatalf("%d versions rows, want 8", n)
	}

	events = nil
	id := mustPut(t, s, detBytes(200, plain))
	if len(events) != 1 || events[0].objects != 8 {
		t.Fatalf("Put synced %v, want one sync before its objects row (8 rows before it)", events)
	}
	mustGet(t, s, id, detBytes(200, plain))
}

// A failed pack sync commits nothing: every write of the group fails and
// no row references the appended records.
func TestCommitSyncFailureCommitsNothing(t *testing.T) {
	setGroupLimits(t, time.Hour, 3)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	pid := newPath(t, s.meta, "a.txt")
	errSync := errors.New("injected sync failure")
	s.syncPack = func(*PackWriter) error { return errSync }
	c := newCommitter(t, s)

	var ps []*Pending
	for i := range 3 {
		content := detBytes(uint64(i), 400)
		ps = append(ps, mustSubmit(t, c, Write{Content: content, Version: contentVersion(pid, int64(i+1), content)}))
	}
	for i, p := range ps {
		if _, err := waitFor(p, 10*time.Second); !errors.Is(err, errSync) {
			t.Fatalf("write %d: %v, want the sync failure", i, err)
		}
	}
	if n := objectRows(t, s.meta); n != 0 {
		t.Fatalf("%d objects rows after a failed sync, want 0", n)
	}
	if n := versionRows(t, s.meta); n != 0 {
		t.Fatalf("%d versions rows after a failed sync, want 0", n)
	}
}

// A transaction that fails, at a statement or at COMMIT, fails every write
// of its group and commits none of it; the records it appended stay
// unreferenced. The next group works and can store the same content.
func TestCommitFailedTransactionFailsWholeGroup(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup []string // SQL that makes the commit fail
		bad   bool     // one write names a path that has no paths row
	}{
		{name: "statement fails", bad: true},
		{name: "commit fails", setup: []string{
			// A deferred foreign key fails the transaction at COMMIT,
			// after every statement succeeded.
			`CREATE TABLE fail_parent(id INTEGER PRIMARY KEY)`,
			`CREATE TABLE fail_commit(parent INTEGER REFERENCES fail_parent(id) DEFERRABLE INITIALLY DEFERRED)`,
			`CREATE TRIGGER fail_commit AFTER INSERT ON versions BEGIN INSERT INTO fail_commit VALUES (1); END`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setGroupLimits(t, time.Hour, 4)
			dir := t.TempDir()
			s := openObjStore(t, dir, testKeys(1))
			pid := newPath(t, s.meta, "a.txt")
			for _, q := range tc.setup {
				if _, err := s.meta.db.ExecContext(t.Context(), q); err != nil {
					t.Fatal(err)
				}
			}
			c := newCommitter(t, s)

			contents := [][]byte{detBytes(1, 300), detBytes(2, 300), detBytes(3, 300), detBytes(4, 300)}
			var ps []*Pending
			for i, content := range contents {
				v := contentVersion(pid, int64(i+1), content)
				if tc.bad && i == 2 {
					v.PathID = pid + 99
				}
				ps = append(ps, mustSubmit(t, c, Write{Content: content, Version: v}))
			}
			for i, p := range ps {
				if _, err := waitFor(p, 10*time.Second); err == nil {
					t.Fatalf("write %d succeeded although its group's transaction failed", i)
				}
			}
			if n := objectRows(t, s.meta); n != 0 {
				t.Fatalf("%d objects rows after the failed transaction, want 0", n)
			}
			if n := versionRows(t, s.meta); n != 0 {
				t.Fatalf("%d versions rows after the failed transaction, want 0", n)
			}
			if n := packRecords(t, dir); n != 4 {
				t.Fatalf("%d pack records, want the 4 appended", n)
			}
			for _, content := range contents {
				if _, err := s.Get(t.Context(), keyedID(t, s.keys.ObjectID, content)); !errors.Is(err, ErrObjectNotFound) {
					t.Fatalf("Get of an object of the failed group: %v, want ErrObjectNotFound", err)
				}
			}
			if _, err := s.meta.db.ExecContext(t.Context(), `DROP TRIGGER IF EXISTS fail_commit`); err != nil {
				t.Fatal(err)
			}

			ps = ps[:0]
			for i, content := range contents {
				ps = append(ps, mustSubmit(t, c, Write{Content: content, Version: contentVersion(pid, int64(10+i), content)}))
			}
			for i, p := range ps {
				r := mustWait(t, p)
				mustGet(t, s, r.ObjectID, contents[i])
			}
			if n := versionRows(t, s.meta); n != 4 {
				t.Fatalf("%d versions rows after the next group, want 4", n)
			}
		})
	}
}

// Close commits the pending group, then refuses new writes.
func TestCommitCloseFlushesPending(t *testing.T) {
	setGroupLimits(t, time.Hour, 256)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	pid := newPath(t, s.meta, "a.txt")
	c := NewCommitter(s.ObjectStore)

	var ps []*Pending
	for i := range 3 {
		content := detBytes(uint64(i), 200)
		ps = append(ps, mustSubmit(t, c, Write{Content: content, Version: contentVersion(pid, int64(i+1), content)}))
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for _, p := range ps {
		if _, err := waitFor(p, time.Millisecond); err != nil {
			t.Fatalf("Wait after Close: %v", err)
		}
	}
	if n := versionRows(t, s.meta); n != 3 {
		t.Fatalf("%d versions rows after Close, want 3", n)
	}
	if _, err := c.Submit(t.Context(), Write{Content: []byte("late")}); !errors.Is(err, ErrCommitterClosed) {
		t.Fatalf("Submit after Close: %v, want ErrCommitterClosed", err)
	}
	if err := c.Flush(); !errors.Is(err, ErrCommitterClosed) {
		t.Fatalf("Flush after Close: %v, want ErrCommitterClosed", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// The versions row holds the given fields and the id of the write's
// content; a tombstone has no object, content already stored costs no
// record, and a write without a version stores only its object.
func TestCommitVersionRows(t *testing.T) {
	setGroupLimits(t, time.Hour, 256)
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	pid := newPath(t, s.meta, "a.txt")
	c := newCommitter(t, s)

	content := []byte("version content")
	full := &Version{PathID: pid, Seq: 7, Kind: VersionContent, Size: nullInt(int64(len(content))), Mode: nullInt(0o755),
		MtimeNS: nullInt(123_456_789), CapturedAtMS: 1_700_000_000_000, EventID: nullInt(11), ActionID: nullInt(12)}
	tomb := &Version{PathID: pid, Seq: 8, Kind: VersionTombstone, CapturedAtMS: 1_700_000_000_001}
	again := contentVersion(pid, 9, content)
	only := []byte("object without a version")

	pFull := mustSubmit(t, c, Write{Content: content, Version: full})
	pTomb := mustSubmit(t, c, Write{Version: tomb})
	pAgain := mustSubmit(t, c, Write{Content: content, Version: again}) // same content, same group
	pOnly := mustSubmit(t, c, Write{Content: only})
	if _, err := c.Submit(t.Context(), Write{Content: []byte("x"), Version: &Version{PathID: pid, Seq: 10, Kind: VersionTombstone}}); err == nil {
		t.Fatal("Submit accepted a tombstone with content")
	}
	if _, err := c.Submit(t.Context(), Write{Version: &Version{PathID: pid, Seq: 11, Kind: 9}}); err == nil {
		t.Fatal("Submit accepted an unknown version kind")
	}
	if err := c.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	id := keyedID(t, s.keys.ObjectID, content)
	rFull, rTomb, rAgain, rOnly := mustWait(t, pFull), mustWait(t, pTomb), mustWait(t, pAgain), mustWait(t, pOnly)
	if rFull.ObjectID != id || rAgain.ObjectID != id || rTomb.ObjectID != ([32]byte{}) {
		t.Fatalf("object ids %x %x %x, want the content's id twice and none for the tombstone", rFull.ObjectID[:4], rAgain.ObjectID[:4], rTomb.ObjectID[:4])
	}
	if rOnly.VersionID != 0 || rOnly.ObjectID != keyedID(t, s.keys.ObjectID, only) {
		t.Fatalf("object-only write: %+v", rOnly)
	}
	mustGet(t, s, rOnly.ObjectID, only)
	if n := packRecords(t, dir); n != 2 {
		t.Fatalf("%d pack records, want 2: the content once, and the object-only write", n)
	}

	for _, tc := range []struct {
		r    Committed
		want *Version
		obj  []byte
	}{{rFull, full, id[:]}, {rTomb, tomb, nil}, {rAgain, again, id[:]}} {
		var got Version
		var obj []byte
		err := s.meta.db.QueryRowContext(t.Context(), `SELECT path_id, seq, kind, object_id, size, mode, mtime_ns,
			captured_at_ms, event_id, action_id FROM versions WHERE id = ?`, tc.r.VersionID).Scan(&got.PathID, &got.Seq,
			&got.Kind, &obj, &got.Size, &got.Mode, &got.MtimeNS, &got.CapturedAtMS, &got.EventID, &got.ActionID)
		if err != nil {
			t.Fatalf("versions row %d: %v", tc.r.VersionID, err)
		}
		if got != *tc.want || !slices.Equal(obj, tc.obj) {
			t.Errorf("versions row %d = %+v object %x, want %+v object %x", tc.r.VersionID, got, obj, *tc.want, tc.obj)
		}
	}
	if n := versionRows(t, s.meta); n != 3 {
		t.Fatalf("%d versions rows, want 3", n)
	}

	// Content that is already durable, with no version, has nothing to
	// commit: its Pending is done without waiting for the window.
	p := mustSubmit(t, c, Write{Content: content})
	if r, err := waitFor(p, time.Second); err != nil || r.ObjectID != id {
		t.Fatalf("Wait for stored content: %+v, %v", r, err)
	}
}

// Many goroutines submit at once, alongside direct Puts: every write is
// committed once, with its own version row and the right object, and
// content shared between writes is stored once.
func TestCommitConcurrentCallers(t *testing.T) {
	setGroupLimits(t, 5*time.Millisecond, 16)
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	c := newCommitter(t, s)
	const goroutines, perG, distinct, puts = 8, 40, 50, 20
	paths := make([]int64, goroutines)
	for g := range paths {
		paths[g] = newPath(t, s.meta, fmt.Sprintf("f%d", g))
	}

	type result struct {
		seq int64
		r   Committed
	}
	results := make(chan result, goroutines*perG)
	errs := make(chan error, goroutines+1)
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Go(func() {
			var ps []*Pending
			var seqs []int64
			for i := range perG {
				seq := int64(g*1000 + i)
				content := detBytes(uint64((g*perG+i)%distinct), 700)
				p, err := c.Submit(context.Background(), Write{Content: content, Version: contentVersion(paths[g], seq, content)})
				if err != nil {
					errs <- err
					return
				}
				ps = append(ps, p)
				seqs = append(seqs, seq)
			}
			for i, p := range ps {
				r, err := waitFor(p, 10*time.Second)
				if err != nil {
					errs <- err
					return
				}
				results <- result{seqs[i], r}
			}
		})
	}
	wg.Go(func() {
		for i := range puts {
			if _, err := s.Put(context.Background(), detBytes(uint64(5000+i), 900)); err != nil {
				errs <- err
				return
			}
		}
	})
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	got := map[int64]Committed{}
	for r := range results {
		got[r.seq] = r.r
	}
	if len(got) != goroutines*perG {
		t.Fatalf("%d results, want %d", len(got), goroutines*perG)
	}
	rows, err := s.meta.db.QueryContext(t.Context(), `SELECT id, seq, object_id FROM versions`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var id, seq int64
		var obj []byte
		if err := rows.Scan(&id, &seq, &obj); err != nil {
			t.Fatal(err)
		}
		n++
		g, i := int(seq/1000), int(seq%1000)
		want := keyedID(t, s.keys.ObjectID, detBytes(uint64((g*perG+i)%distinct), 700))
		if r := got[seq]; r.VersionID != id || r.ObjectID != want || !slices.Equal(obj, want[:]) {
			t.Errorf("seq %d: row %d object %x, result %+v, want object %x", seq, id, obj[:4], r, want[:4])
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n != goroutines*perG {
		t.Fatalf("%d versions rows, want %d", n, goroutines*perG)
	}
	if n := objectRows(t, s.meta); n != distinct+puts {
		t.Fatalf("%d objects rows, want %d", n, distinct+puts)
	}
	if n := packRecords(t, dir); n != distinct+puts {
		t.Fatalf("%d pack records, want %d: shared content stored once", n, distinct+puts)
	}
}

// s3VersionsPerSecond is spike S3's group commit rate at batch 256 with
// the pack fsync (docs/spikes/S3.md, pack+sqlite, median).
const s3VersionsPerSecond = 37663

// commitRun commits n versions of 4 KiB of fresh content (like S3) through
// one coordinator with the S3 limits, from one submitter, and returns the
// versions per second and the number of groups.
func commitRun(t *testing.T, n int) (float64, int) {
	t.Helper()
	s := openObjStore(t, t.TempDir(), testKeys(1))
	pid := newPath(t, s.meta, "bench")
	groups := 0
	s.syncPack = func(w *PackWriter) error { groups++; return w.Sync() } // one pack: one sync per group
	c := NewCommitter(s.ObjectStore)
	rng := rand.NewChaCha8([32]byte{1})
	content := make([]byte, 4096)
	ps := make([]*Pending, 0, n)
	start := time.Now()
	for i := range n {
		_, _ = rng.Read(content) // Submit has staged content when it returns
		ps = append(ps, mustSubmit(t, c, Write{Content: content, Version: contentVersion(pid, int64(i+1), content)}))
	}
	for _, p := range ps {
		mustWait(t, p)
	}
	elapsed := time.Since(start)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if got := versionRows(t, s.meta); got != int64(n) {
		t.Fatalf("%d versions rows, want %d", got, n)
	}
	s.close()
	return float64(n) / elapsed.Seconds(), groups
}

// Throughput against spike S3 (T1.1.6 Done when). The short part checks
// that a fast submitter fills whole groups; the full part, skipped with
// -short or -race, measures versions per second, median of 5 runs, and
// compares it with S3. S3 timed only the pack append, fsync and
// transaction; this also hashes, compresses and encrypts each version.
func TestCommitThroughput(t *testing.T) {
	setGroupLimits(t, 20*time.Millisecond, 256)
	rate, groups := commitRun(t, 1024)
	t.Logf("1024 versions: %.0f versions/s in %d groups", rate, groups)
	if groups > 1024/16 {
		t.Fatalf("%d groups for 1024 versions, want them grouped (at most 64)", groups)
	}
	if testing.Short() {
		t.Skip("throughput runs skipped in -short mode")
	}
	if raceDetector {
		t.Skip("throughput runs skipped under -race: the race detector, not the store, sets the rate")
	}
	const n, runs = 10_000, 5
	var rates []float64
	for range runs {
		r, g := commitRun(t, n)
		t.Logf("%d versions: %.0f versions/s in %d groups", n, r, g)
		rates = append(rates, r)
	}
	sort.Float64s(rates)
	median := rates[runs/2]
	t.Logf("median %.0f versions/s (min %.0f, max %.0f); spike S3: %d versions/s at batch 256 (%.2fx)",
		median, rates[0], rates[runs-1], s3VersionsPerSecond, median/s3VersionsPerSecond)
	if floor := float64(s3VersionsPerSecond) / throughputFactor; median < floor {
		t.Fatalf("median %.0f versions/s, below S3/%d = %.0f", median, throughputFactor, floor)
	}
}

// throughputFactor: the measured rate must be at least the S3 rate
// divided by this.
const throughputFactor = 10

// PR #36 should-fix 1: a versions row is keyed by UNIQUE(path_id, seq),
// so submitting the same write again, as a caller does after a COMMIT
// that returned an error but committed, adds no second row and reports
// the row that is there.
func TestCommitRetryDoesNotDuplicateVersion(t *testing.T) {
	setGroupLimits(t, time.Hour, 256)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	pid := newPath(t, s.meta, "a.txt")
	c := newCommitter(t, s)
	content := []byte("x")
	w := Write{Content: content, Version: contentVersion(pid, 1, content)}

	first := mustSubmit(t, c, w)
	if err := c.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	r1 := mustWait(t, first)
	again := mustSubmit(t, c, w)
	if err := c.Flush(); err != nil {
		t.Fatalf("Flush of the retry: %v", err)
	}
	r2 := mustWait(t, again)
	if n := versionRows(t, s.meta); n != 1 {
		t.Fatalf("%d versions rows for (path %d, seq 1) after a retry, want 1", n, pid)
	}
	if r2 != r1 {
		t.Fatalf("retry committed %+v, want the first write's %+v", r2, r1)
	}

	// The same write twice in one group is one row too.
	w2 := Write{Content: content, Version: contentVersion(pid, 2, content)}
	pa, pb := mustSubmit(t, c, w2), mustSubmit(t, c, w2)
	if err := c.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if ra, rb := mustWait(t, pa), mustWait(t, pb); ra != rb || versionRows(t, s.meta) != 2 {
		t.Fatalf("one write twice in a group: %+v and %+v, %d rows; want one row", ra, rb, versionRows(t, s.meta))
	}
}

// Another row with the same path and seq is a caller bug, not a retry:
// the group fails and the row that is there stays as it was.
func TestCommitConflictingVersionFails(t *testing.T) {
	setGroupLimits(t, time.Hour, 256)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	pid := newPath(t, s.meta, "a.txt")
	c := newCommitter(t, s)
	p := mustSubmit(t, c, Write{Content: []byte("one"), Version: contentVersion(pid, 1, []byte("one"))})
	if err := c.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	r := mustWait(t, p)

	other := mustSubmit(t, c, Write{Content: []byte("two"), Version: contentVersion(pid, 1, []byte("two"))})
	if err := c.Flush(); err == nil {
		t.Fatal("Flush committed a second row for (path, seq 1) with other content")
	}
	if _, err := mustWaitErr(t, other); err == nil {
		t.Fatal("Wait reported the conflicting write durable")
	}
	var obj []byte
	if err := s.meta.db.QueryRowContext(t.Context(), `SELECT object_id FROM versions WHERE path_id = ? AND seq = 1`, pid).Scan(&obj); err != nil {
		t.Fatal(err)
	}
	if n := versionRows(t, s.meta); n != 1 || [32]byte(obj) != r.ObjectID {
		t.Fatalf("%d versions rows, object %x; want the first row unchanged", n, obj[:4])
	}
}

func mustWaitErr(t *testing.T, p *Pending) (Committed, error) {
	t.Helper()
	return waitFor(p, 10*time.Second)
}

// PR #36 should-fix 3: chunks shared by two writes of one group are
// appended once.
func TestCommitDedupsChunksInGroup(t *testing.T) {
	setGroupLimits(t, time.Hour, 256)
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	c := newCommitter(t, s)
	a := goldenInput(3 << 20)
	b := append(slices.Clone(a), detBytes(7, 1000)...)
	chunks := chunkSet(a)
	maps.Copy(chunks, chunkSet(b))
	if len(chunks) >= len(chunkEnds(a))+len(chunkEnds(b)) {
		t.Fatalf("the two contents share no chunk: %d distinct of %d", len(chunks), len(chunkEnds(a))+len(chunkEnds(b)))
	}

	pa := mustSubmit(t, c, Write{Content: a})
	pb := mustSubmit(t, c, Write{Content: b})
	if err := c.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	ra, rb := mustWait(t, pa), mustWait(t, pb)
	if n, want := packRecords(t, dir), len(chunks)+2; n != want {
		t.Fatalf("%d pack records, want %d: each distinct chunk once and two manifests", n, want)
	}
	mustGet(t, s, ra.ObjectID, a)
	mustGet(t, s, rb.ObjectID, b)
}

// PR #36 nit: the timer of a group that already committed must not commit
// the next group early. The test fires the stale timer by hand.
func TestCommitStaleTimerDoesNotCommitNextGroup(t *testing.T) {
	setGroupLimits(t, time.Hour, 256)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	pid := newPath(t, s.meta, "a.txt")
	c := newCommitter(t, s)
	var fire []func()
	c.afterFunc = func(d time.Duration, f func()) *time.Timer {
		fire = append(fire, f) // called under c.mu
		return time.AfterFunc(time.Hour, func() {})
	}
	submit := func(seq int64) *Pending {
		content := detBytes(uint64(seq), 100)
		return mustSubmit(t, c, Write{Content: content, Version: contentVersion(pid, seq, content)})
	}

	mustWait(t, func() *Pending { p := submit(1); c.Flush(); return p }())
	p := submit(2)
	if len(fire) != 2 {
		t.Fatalf("%d timers started, want one per group", len(fire))
	}
	fire[0]() // the first group's timer, late
	if _, err := waitFor(p, 100*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait after a stale timer: %v, want the second group still pending", err)
	}
	fire[1]()
	mustWait(t, p)
}

// PR #38 review nit 7: a retried tombstone (object_id NULL) is found by
// the lookup in insertVersion too.
func TestCommitRetryTombstone(t *testing.T) {
	setGroupLimits(t, time.Hour, 256)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	pid := newPath(t, s.meta, "a.txt")
	c := newCommitter(t, s)
	w := Write{Version: &Version{PathID: pid, Seq: 1, Kind: VersionTombstone, CapturedAtMS: 1_000}}
	var rs []Committed
	for range 2 {
		p := mustSubmit(t, c, w)
		if err := c.Flush(); err != nil {
			t.Fatalf("Flush: %v", err)
		}
		rs = append(rs, mustWait(t, p))
	}
	if n := versionRows(t, s.meta); n != 1 || rs[0] != rs[1] || rs[0].VersionID == 0 {
		t.Fatalf("tombstone retried: %d rows, results %+v; want one row and the same id", n, rs)
	}
}
