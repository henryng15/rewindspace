package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Retention, object liveness and sweep (T1.5.1, docs/phases
// phase-1-workspace-protection.md section 5.8 steps 1-3). Whenever the
// rules leave a doubt, the data is kept.

// checkpointRetention is how long the state at a checkpoint is kept.
const checkpointRetention = 30 * 24 * time.Hour

// restores.state values (docs/02-architecture.md section 4.2): committed
// and rolled back restores are over, any other value is an unfinished one.
const (
	restoreApplying   = 1
	restoreCommitted  = 2
	restoreRolledBack = 3
)

// GCReport is what one GC run removed.
type GCReport struct {
	Versions int   // versions rows expired
	Objects  int   // objects rows swept
	Bytes    int64 // record bytes no longer live, which compaction frees
}

// GC expires the versions that retention no longer needs and removes the
// objects nothing references from the index, in one transaction. It changes
// no pack file: Compact frees the disk space.
//
// A version is kept while it was current at some time within retention:
// it, or the next version of its path, was captured within retention. Also
// kept, whatever their age:
//   - the newest version of every path that may still exist (its newest
//     row is not a tombstone), and the newest version with content;
//   - the content before every tombstone captured within retention;
//   - the state at every checkpoint younger than checkpointRetention;
//   - the newest row of a path that keeps any row, and the rows with the
//     highest seq and id, which capture goes on from.
//
// "The newest version with content" is both the newest one and the newest
// one not marked corrupt. While any restore is unfinished nothing is
// removed, since its plan may need any version.
//
// An object stays while a kept version, directly or as a chunk, references
// it, or a writer of this store holds it (hold). GC holds the store lock, so
// writes wait for it.
func (s *ObjectStore) GC(ctx context.Context, now time.Time, retention time.Duration) (GCReport, error) {
	var rep GCReport
	if retention <= 0 {
		return rep, fmt.Errorf("gc: retention %v is not positive", retention)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return rep, errStoreClosed
	}
	tx, err := s.meta.db.BeginTx(ctx, nil) // BEGIN IMMEDIATE, see metaDSN
	if err != nil {
		return rep, fmt.Errorf("gc: %w", err)
	}
	defer tx.Rollback()

	var unfinished int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM restores WHERE state NOT IN (?, ?)`,
		restoreCommitted, restoreRolledBack).Scan(&unfinished); err != nil {
		return rep, fmt.Errorf("gc: read restores: %w", err)
	}
	if unfinished > 0 {
		return rep, nil
	}

	expired, err := expiredVersions(ctx, tx, now.Add(-retention).UnixMilli(), now.Add(-checkpointRetention).UnixMilli())
	if err != nil {
		return rep, fmt.Errorf("gc: %w", err)
	}
	for _, id := range expired {
		if _, err := tx.ExecContext(ctx, `DELETE FROM versions WHERE id = ?`, id); err != nil {
			return rep, fmt.Errorf("gc: expire version %d: %w", id, err)
		}
	}
	rep.Versions = len(expired)
	if rep.Objects, rep.Bytes, err = s.sweep(ctx, tx); err != nil {
		return GCReport{}, fmt.Errorf("gc: sweep: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return GCReport{}, fmt.Errorf("gc: commit: %w", err)
	}
	return rep, nil
}

// gcRow is a versions row as the retention rules read it.
type gcRow struct {
	id, path, seq, kind, at int64
	content, readable       bool // it names an object; and that object is not marked corrupt
}

// expiredVersions returns the ids of the versions rows the rules of GC do
// not keep. Versions captured at or after cutoff, and checkpoints taken at
// or after checkpointCutoff, are within their retention.
func expiredVersions(ctx context.Context, tx *sql.Tx, cutoff, checkpointCutoff int64) ([]int64, error) {
	var maxSeq, maxID int64
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(seq), 0), coalesce(max(id), 0) FROM versions`).
		Scan(&maxSeq, &maxID); err != nil {
		return nil, fmt.Errorf("read versions: %w", err)
	}
	var checkpoints []int64 // their seqs, in order
	q, err := tx.QueryContext(ctx, `SELECT seq FROM checkpoints WHERE at_ms >= ? ORDER BY seq`, checkpointCutoff)
	if err != nil {
		return nil, fmt.Errorf("read checkpoints: %w", err)
	}
	defer q.Close()
	for q.Next() {
		var seq int64
		if err := q.Scan(&seq); err != nil {
			return nil, fmt.Errorf("read checkpoints: %w", err)
		}
		checkpoints = append(checkpoints, seq)
	}
	if err := q.Err(); err != nil {
		return nil, fmt.Errorf("read checkpoints: %w", err)
	}

	rows, err := tx.QueryContext(ctx, `SELECT v.id, v.path_id, v.seq, v.kind, v.captured_at_ms,
		v.object_id IS NOT NULL, coalesce(o.corrupt = 0, 0)
		FROM versions v LEFT JOIN objects o ON o.id = v.object_id ORDER BY v.path_id, v.seq`)
	if err != nil {
		return nil, fmt.Errorf("read versions: %w", err)
	}
	defer rows.Close()
	var expired []int64
	var path []gcRow // the rows of one path, by seq
	flush := func() {
		if len(path) == 0 {
			return
		}
		keep := make([]bool, len(path))
		content, readable := -1, -1 // the newest so far
		keepContent := func() {
			for _, i := range []int{content, readable} {
				if i >= 0 {
					keep[i] = true
				}
			}
		}
		for i, r := range path {
			if r.content {
				content = i
			}
			if r.readable {
				readable = i
			}
			last := i == len(path)-1
			if r.at >= cutoff || !last && path[i+1].at >= cutoff || r.seq == maxSeq || r.id == maxID {
				keep[i] = true
			}
			if r.kind == VersionTombstone && r.at >= cutoff {
				keepContent()
			}
			if last && r.kind != VersionTombstone {
				keep[i] = true
				keepContent()
			}
			// r is the state at a checkpoint taken before the next row.
			if c, _ := slices.BinarySearch(checkpoints, r.seq); c < len(checkpoints) && (last || checkpoints[c] < path[i+1].seq) {
				keep[i] = true
				keepContent()
			}
		}
		if slices.Contains(keep, true) {
			keep[len(path)-1] = true
		}
		for i, r := range path {
			if !keep[i] {
				expired = append(expired, r.id)
			}
		}
		path = path[:0]
	}
	for rows.Next() {
		var r gcRow
		if err := rows.Scan(&r.id, &r.path, &r.seq, &r.kind, &r.at, &r.content, &r.readable); err != nil {
			return nil, fmt.Errorf("read versions: %w", err)
		}
		if len(path) > 0 && path[0].path != r.path {
			flush()
		}
		path = append(path, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read versions: %w", err)
	}
	flush()
	return expired, nil
}

// sweep removes the objects and chunks rows that neither a versions row nor
// a writer of s needs, and counts live_bytes again. The caller holds s.mu.
func (s *ObjectStore) sweep(ctx context.Context, tx *sql.Tx) (objects int, size int64, err error) {
	exec := func(query string, args ...any) {
		if err == nil {
			_, err = tx.ExecContext(ctx, query, args...)
		}
	}
	exec(`CREATE TEMP TABLE live(id BLOB PRIMARY KEY) WITHOUT ROWID`)
	exec(`INSERT OR IGNORE INTO temp.live SELECT object_id FROM versions WHERE object_id IS NOT NULL`)
	for id := range s.held {
		exec(`INSERT OR IGNORE INTO temp.live VALUES (?)`, id[:])
	}
	exec(`INSERT OR IGNORE INTO temp.live SELECT chunk_id FROM chunks WHERE object_id IN (SELECT id FROM temp.live)`)
	if err == nil {
		err = tx.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(coalesce(stored_len, 0) + ?), 0) FROM objects
			WHERE id NOT IN (SELECT id FROM temp.live)`, RecordHeaderSize+RecordTagSize).Scan(&objects, &size)
	}
	exec(`DELETE FROM chunks WHERE object_id NOT IN (SELECT id FROM temp.live)`)
	exec(`DELETE FROM objects WHERE id NOT IN (SELECT id FROM temp.live)`)
	exec(countLiveBytes, RecordHeaderSize+RecordTagSize)
	exec(`DROP TABLE temp.live`)
	return objects, size, err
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
