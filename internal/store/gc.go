package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Retention, object liveness and sweep (T1.5.1, docs/phases
// phase-1-workspace-protection.md section 5.8 steps 1-3). Whenever the
// rules leave a doubt, the data is kept.

// checkpointRetention is how long the state at a checkpoint is kept.
const checkpointRetention = 30 * 24 * time.Hour

// GCReport is what one GC run removed.
type GCReport struct {
	Versions int   // versions rows expired
	Objects  int   // objects rows swept
	Bytes    int64 // record bytes no longer live, which compaction frees
	Busy     bool  // a restore was unfinished, so the run stopped there
}

// The bounds of one GC transaction, so the write lock is never held long
// (review of T1.5.3: one transaction for a store of 500k versions held it
// for 7 s, past the busy timeout of the other writers).
var (
	// gcBatchRows bounds the versions rows one transaction reads and
	// expires; the rows of one path always go in one transaction. A var,
	// as gcBatchObjects, so tests can make many transactions.
	gcBatchRows = 2000
	// gcBatchObjects bounds the objects one transaction sweeps.
	gcBatchObjects = 1000
)

const (
	// gcPauseMin is the least time GC leaves the write lock free between
	// two of its transactions, so a writer waiting for it gets it: SQLite
	// tries again after waits of 1 to 25 ms for the first 128 ms, then of
	// 50 and 100 ms. GC also waits at least as long as the transaction
	// took, so it holds the lock at most half of the time.
	gcPauseMin = 25 * time.Millisecond
)

// gcPause waits, after a transaction that took d, before the next one.
func gcPause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(max(d, gcPauseMin))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// GC expires the versions that retention no longer needs and removes the
// objects nothing references from the index. It changes no pack file:
// Compact frees the disk space.
//
// A version is kept while it was current at some time within retention:
// it, or the next version of its path, was captured within retention. Also
// kept, whatever their age:
//   - the newest version of every path that may still exist (its newest
//     row is not a tombstone), and the newest version with content;
//   - the content before every tombstone captured within retention;
//   - the state at every checkpoint younger than checkpointRetention;
//   - the newest row of every path, a tombstone too, so a deleted path
//     keeps one row, and the rows with the highest seq and id, which
//     capture goes on from.
//
// "The newest version with content" is both the newest one and the newest
// one not marked corrupt. While any restore is unfinished nothing is
// removed, since its plan may need any version.
//
// An object stays while a versions row references it, directly or as a
// chunk of a manifest that is not removed, or a writer of this store holds
// it (hold).
//
// GC reads what it may remove outside the store lock and any transaction,
// then removes it in short transactions, each holding the store lock, so
// writes wait for one transaction at a time, with a pause between them
// (gcPauseMin). Each transaction applies the
// rules again to the rows as they are then: the versions of a path in one
// transaction, and an object only when no versions row and no manifest
// needs it and no writer holds it. A run that stops part way, on an error
// or a restore that started, keeps what it removed; the store is
// consistent after each transaction.
// SetRestoreClaim gives GC a check of a restore that is about to start
// but not recorded yet (restore.apply's claim, T1.4.6): while it says
// true, GC removes nothing, as for an unfinished restore.
func (s *ObjectStore) SetRestoreClaim(claimed func() bool) {
	s.claimed.Store(&claimed)
}

// WaitGC returns once no GC transaction runs: after a restore claim, every
// later one sees it (SetRestoreClaim).
func (s *ObjectStore) WaitGC() {
	s.mu.Lock()
	//lint:ignore SA2001 the wait for the lock is the point
	s.mu.Unlock()
}

// restoring reports whether a restore is unfinished or claimed.
func (s *ObjectStore) restoring(ctx context.Context, q queryer) (bool, error) {
	if claimed := s.claimed.Load(); claimed != nil && *claimed != nil && (*claimed)() {
		return true, nil
	}
	return restoring(ctx, q)
}

func (s *ObjectStore) GC(ctx context.Context, now time.Time, retention time.Duration) (GCReport, error) {
	var rep GCReport
	if retention <= 0 {
		return rep, fmt.Errorf("gc: retention %v is not positive", retention)
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return rep, errStoreClosed
	}
	if busy, err := s.restoring(ctx, s.meta.db); err != nil {
		return rep, fmt.Errorf("gc: %w", err)
	} else if busy {
		rep.Busy = true
		return rep, nil
	}
	r := gcRules{cutoff: now.Add(-retention).UnixMilli(), checkpointCutoff: now.Add(-checkpointRetention).UnixMilli()}
	paths, err := r.candidates(ctx, s.meta.db)
	if err != nil {
		return rep, fmt.Errorf("gc: %w", err)
	}
	for len(paths) > 0 {
		i, rows := 1, paths[0].rows
		for i < len(paths) && rows+paths[i].rows <= gcBatchRows {
			rows += paths[i].rows
			i++
		}
		start := time.Now()
		n, busy, err := s.expireBatch(ctx, &r, paths[:i])
		rep.Versions += n
		if err != nil {
			return rep, fmt.Errorf("gc: %w", err)
		}
		if busy {
			rep.Busy = true
			return rep, nil
		}
		if paths = paths[i:]; len(paths) > 0 {
			if err := gcPause(ctx, time.Since(start)); err != nil {
				return rep, fmt.Errorf("gc: %w", err)
			}
		}
	}
	// A second pass removes the chunks of the manifests the first one
	// removed in the same transaction.
	for pass := 0; pass < 2; pass++ {
		dead, err := deadObjects(ctx, s.meta.db)
		if err != nil {
			return rep, fmt.Errorf("gc: sweep: %w", err)
		}
		manifests := 0
		for len(dead) > 0 {
			batch := dead[:min(gcBatchObjects, len(dead))]
			start := time.Now()
			n, m, size, busy, err := s.sweepBatch(ctx, batch)
			rep.Objects += n
			rep.Bytes += size
			manifests += m
			if err != nil {
				return rep, fmt.Errorf("gc: sweep: %w", err)
			}
			if busy {
				rep.Busy = true
				return rep, nil
			}
			if dead = dead[len(batch):]; len(dead) > 0 {
				if err := gcPause(ctx, time.Since(start)); err != nil {
					return rep, fmt.Errorf("gc: sweep: %w", err)
				}
			}
		}
		if manifests == 0 {
			break
		}
	}
	return rep, nil
}

// rowsQueryer is a database or a transaction.
type rowsQueryer interface {
	queryer
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// Restoring reports whether a restore is unfinished, so GC removes
// nothing (the release of Git object links asks it before each removal,
// T1.5.7).
func (m *Meta) Restoring(ctx context.Context) (bool, error) {
	return restoring(ctx, m.db)
}

// restoring reports whether a restore is unfinished.
func restoring(ctx context.Context, q queryer) (bool, error) {
	var unfinished int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM restores WHERE state NOT IN (?, ?)`,
		RestoreCommitted, RestoreRolledBack).Scan(&unfinished); err != nil {
		return false, fmt.Errorf("read restores: %w", err)
	}
	return unfinished > 0, nil
}

// gcRow is a versions row as the retention rules read it.
type gcRow struct {
	id, path, seq, kind, at int64
	content, readable       bool // it names an object; and that object is not marked corrupt
}

// gcRowsQuery reads versions rows for the rules; a WHERE clause may follow.
const gcRowsQuery = `SELECT v.id, v.path_id, v.seq, v.kind, v.captured_at_ms,
	v.object_id IS NOT NULL, coalesce(o.corrupt = 0, 0)
	FROM versions v LEFT JOIN objects o ON o.id = v.object_id`

// gcPath is a path with rows to expire, and how many rows it has.
type gcPath struct {
	id   int64
	rows int
}

// gcRules are the retention rules of one GC run. Versions captured at or
// after cutoff, and checkpoints taken at or after checkpointCutoff, are
// within their retention.
type gcRules struct {
	cutoff, checkpointCutoff int64
	// maxSeq and maxID were the highest seq and id when the run started.
	// Neither goes down while the store is open (GC keeps those rows), so
	// a row at or above them is kept: it is the highest, or newer.
	maxSeq, maxID int64
	checkpoints   []int64 // their seqs, in order
	lastCP        int64   // the highest checkpoints id read
}

// candidates reads the rules and returns the paths with rows the rules do
// not keep, in path order.
func (r *gcRules) candidates(ctx context.Context, q rowsQueryer) ([]gcPath, error) {
	if err := q.QueryRowContext(ctx, `SELECT coalesce(max(seq), 0), coalesce(max(id), 0) FROM versions`).
		Scan(&r.maxSeq, &r.maxID); err != nil {
		return nil, fmt.Errorf("read versions: %w", err)
	}
	if err := r.readCheckpoints(ctx, q); err != nil {
		return nil, err
	}
	var out []gcPath
	err := r.scan(ctx, q, gcRowsQuery+` ORDER BY v.path_id, v.seq`, nil, func(path []gcRow, expired []int64) {
		if len(expired) > 0 {
			out = append(out, gcPath{id: path[0].path, rows: len(path)})
		}
	})
	return out, err
}

// readCheckpoints adds the checkpoints within retention taken since the
// last call. A checkpoint removed since stays, which only keeps more.
func (r *gcRules) readCheckpoints(ctx context.Context, q rowsQueryer) error {
	rows, err := q.QueryContext(ctx, `SELECT id, seq FROM checkpoints WHERE id > ? AND at_ms >= ? ORDER BY id`,
		r.lastCP, r.checkpointCutoff)
	if err != nil {
		return fmt.Errorf("read checkpoints: %w", err)
	}
	defer rows.Close()
	added := false
	for rows.Next() {
		var id, seq int64
		if err := rows.Scan(&id, &seq); err != nil {
			return fmt.Errorf("read checkpoints: %w", err)
		}
		r.checkpoints, r.lastCP, added = append(r.checkpoints, seq), id, true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read checkpoints: %w", err)
	}
	if added {
		slices.Sort(r.checkpoints)
	}
	return nil
}

// scan runs query, which reads gcRowsQuery rows ordered by path and seq,
// and calls fn with the rows of each path and the ids of those the rules
// do not keep.
func (r *gcRules) scan(ctx context.Context, q rowsQueryer, query string, args []any, fn func(path []gcRow, expired []int64)) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("read versions: %w", err)
	}
	defer rows.Close()
	var path []gcRow // the rows of one path, by seq
	for rows.Next() {
		var row gcRow
		if err := rows.Scan(&row.id, &row.path, &row.seq, &row.kind, &row.at, &row.content, &row.readable); err != nil {
			return fmt.Errorf("read versions: %w", err)
		}
		if len(path) > 0 && path[0].path != row.path {
			fn(path, r.expire(path))
			path = path[:0]
		}
		path = append(path, row)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read versions: %w", err)
	}
	if len(path) > 0 {
		fn(path, r.expire(path))
	}
	return nil
}

// expire returns the ids of the rows of one path, by seq, that the rules
// do not keep.
func (r *gcRules) expire(path []gcRow) []int64 {
	keep := make([]bool, len(path))
	content, readable := -1, -1 // the newest so far
	keepContent := func() {
		for _, i := range []int{content, readable} {
			if i >= 0 {
				keep[i] = true
			}
		}
	}
	for i, row := range path {
		if row.content {
			content = i
		}
		if row.readable {
			readable = i
		}
		last := i == len(path)-1
		if row.at >= r.cutoff || !last && path[i+1].at >= r.cutoff || row.seq >= r.maxSeq || row.id >= r.maxID {
			keep[i] = true
		}
		if row.kind == VersionTombstone && row.at >= r.cutoff {
			keepContent()
		}
		if last && row.kind != VersionTombstone {
			keep[i] = true
			keepContent()
		}
		// row is the state at a checkpoint taken before the next row.
		if c, _ := slices.BinarySearch(r.checkpoints, row.seq); c < len(r.checkpoints) && (last || r.checkpoints[c] < path[i+1].seq) {
			keep[i] = true
			keepContent()
		}
	}
	// The newest row stays, a tombstone too (T1.5.8): a deleted path keeps
	// one row, so a file recreated later has a row before its new version.
	keep[len(path)-1] = true
	var expired []int64
	for i, row := range path {
		if !keep[i] {
			expired = append(expired, row.id)
		}
	}
	return expired
}

// expireBatch expires, in one transaction holding the store lock, the rows
// that the rules do not keep of the paths in batch, read again. It reports
// busy, and removes nothing, when a restore is unfinished.
func (s *ObjectStore) expireBatch(ctx context.Context, r *gcRules, batch []gcPath) (n int, busy bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, false, errStoreClosed
	}
	tx, err := s.meta.db.BeginTx(ctx, nil) // BEGIN IMMEDIATE, see metaDSN
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	if busy, err := s.restoring(ctx, tx); err != nil || busy {
		return 0, busy, err
	}
	if err := r.readCheckpoints(ctx, tx); err != nil {
		return 0, false, err
	}
	args := make([]any, len(batch))
	for i, p := range batch {
		args[i] = p.id
	}
	query := gcRowsQuery + ` WHERE v.path_id IN (?` + strings.Repeat(`, ?`, len(batch)-1) + `) ORDER BY v.path_id, v.seq`
	var expired []int64
	if err := r.scan(ctx, tx, query, args, func(_ []gcRow, ids []int64) { expired = append(expired, ids...) }); err != nil {
		return 0, false, err
	}
	del, err := tx.PrepareContext(ctx, `DELETE FROM versions WHERE id = ?`)
	if err != nil {
		return 0, false, fmt.Errorf("expire versions: %w", err)
	}
	defer del.Close()
	for _, id := range expired {
		if _, err := del.ExecContext(ctx, id); err != nil {
			return 0, false, fmt.Errorf("expire version %d: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, false, fmt.Errorf("commit: %w", err)
	}
	return len(expired), false, nil
}

// deadObjects returns the objects that no versions row needs, directly or
// as a chunk of a manifest one names: the manifests first, so a chunk
// comes after the manifests that list it.
func deadObjects(ctx context.Context, q rowsQueryer) ([][32]byte, error) {
	rows, err := q.QueryContext(ctx, `SELECT o.id FROM objects o
		WHERE NOT EXISTS (SELECT 1 FROM versions v WHERE v.object_id = o.id)
		AND NOT EXISTS (SELECT 1 FROM chunks c JOIN versions v ON v.object_id = c.object_id WHERE c.chunk_id = o.id)
		ORDER BY EXISTS (SELECT 1 FROM chunks c WHERE c.object_id = o.id) DESC`)
	if err != nil {
		return nil, fmt.Errorf("read objects: %w", err)
	}
	defer rows.Close()
	var out [][32]byte
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, fmt.Errorf("read objects: %w", err)
		}
		if len(b) == 32 {
			out = append(out, [32]byte(b))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read objects: %w", err)
	}
	return out, nil
}

// sweepBatch removes, in one transaction holding the store lock, the
// objects of ids that no writer holds and no versions row or manifest
// needs now, with their chunks rows, and takes their records out of the
// live bytes of their packs. A chunk of a manifest removed by the same
// transaction stays, for the next pass. It reports how many it removed
// and how many of those were manifests, and busy, removing nothing, when
// a restore is unfinished.
func (s *ObjectStore) sweepBatch(ctx context.Context, ids [][32]byte) (objects, manifests int, size int64, busy bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, 0, 0, false, errStoreClosed
	}
	tx, err := s.meta.db.BeginTx(ctx, nil) // BEGIN IMMEDIATE, see metaDSN
	if err != nil {
		return 0, 0, 0, false, err
	}
	defer tx.Rollback()
	if busy, err := s.restoring(ctx, tx); err != nil || busy {
		return 0, 0, 0, busy, err
	}
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		if s.held[id] == 0 {
			args = append(args, id[:])
		}
	}
	if len(args) == 0 {
		return 0, 0, 0, false, nil
	}
	marks := `?` + strings.Repeat(`, ?`, len(args)-1)
	rows, err := tx.QueryContext(ctx, `DELETE FROM objects AS o WHERE id IN (`+marks+`)
		AND NOT EXISTS (SELECT 1 FROM versions WHERE object_id = o.id)
		AND NOT EXISTS (SELECT 1 FROM chunks WHERE chunk_id = o.id)
		RETURNING id, kind, pack_id, coalesce(stored_len, 0)`, args...)
	if err != nil {
		return 0, 0, 0, false, fmt.Errorf("remove objects: %w", err)
	}
	var gone []any
	live := map[int64]int64{} // bytes no longer live, by pack
	for rows.Next() {
		var id []byte
		var kind, stored int64
		var pack sql.NullInt64
		if err := rows.Scan(&id, &kind, &pack, &stored); err != nil {
			rows.Close()
			return 0, 0, 0, false, fmt.Errorf("remove objects: %w", err)
		}
		gone = append(gone, id)
		if kind == objectKindManifest {
			manifests++
		}
		rec := stored + RecordHeaderSize + RecordTagSize
		size += rec
		if pack.Valid {
			live[pack.Int64] += rec
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, 0, false, fmt.Errorf("remove objects: %w", err)
	}
	if len(gone) > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM chunks WHERE object_id IN (?`+strings.Repeat(`, ?`, len(gone)-1)+`)`, gone...); err != nil {
			return 0, 0, 0, false, fmt.Errorf("remove chunks: %w", err)
		}
	}
	for pack, n := range live {
		if _, err := tx.ExecContext(ctx, `UPDATE packs SET live_bytes = max(live_bytes - ?, 0) WHERE id = ?`, n, pack); err != nil {
			return 0, 0, 0, false, fmt.Errorf("count live bytes: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, 0, false, fmt.Errorf("commit: %w", err)
	}
	return len(gone), manifests, size, false, nil
}

// countLiveBytes sets every packs.live_bytes from the objects rows; its
// argument is the size of a record beyond stored_len.
const countLiveBytes = `UPDATE packs SET live_bytes =
	(SELECT coalesce(sum(stored_len + ?), 0) FROM objects WHERE pack_id = packs.id)`

// hold keeps id from GC: its row, or the row that references it, may not be
// committed yet. Each hold has one owner, which releases it: the batch for
// the records of one commit (batch.holds), or the caller of the store for an
// object it was given (Release). The caller of hold holds s.mu.
func (s *ObjectStore) hold(id [32]byte) {
	if s.held == nil {
		s.held = map[[32]byte]int{}
	}
	s.held[id]++
}

// release undoes one hold of id, if it has one. The caller holds s.mu.
func (s *ObjectStore) release(id [32]byte) {
	switch n := s.held[id]; {
	case n > 1:
		s.held[id] = n - 1
	case n == 1:
		delete(s.held, id)
	}
}

// Release gives up the hold on id that Put, PutReader or a committed write
// without a version took for its caller. The caller calls it once it has
// committed a versions row of id (Write.Object), or will not. A hold that is
// never released keeps its object until the store is closed.
func (s *ObjectStore) Release(id [32]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.release(id)
}

// endBatch releases the holds that b owns, and, when b failed, also those
// that its callers would have got. The caller holds s.mu.
func (s *ObjectStore) endBatch(b *batch, failed bool) {
	for _, id := range b.holds {
		s.release(id)
	}
	if failed {
		for _, id := range b.kept {
			s.release(id)
		}
	}
	for _, p := range b.placed {
		if s.pending[p.w.Seq()]--; s.pending[p.w.Seq()] == 0 {
			delete(s.pending, p.w.Seq())
		}
	}
	b.holds, b.kept, b.placed = nil, nil, nil
}

// errObjectGone: a versions row would name an object with no objects row.
var errObjectGone = errors.New("object store: the object of a version is not stored")
