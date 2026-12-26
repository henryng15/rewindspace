package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// The scrubber (T1.5.5, P1-FR-37). An I/O error says nothing about the
// bytes, so it never marks anything.

// ScrubReport is what one Scrub run did.
type ScrubReport struct {
	Packs   int // packs checked and stamped
	Objects int // objects rows checked
	// Corrupt lists the objects that failed verification twice; Scrub set
	// their objects.corrupt to 1.
	Corrupt []ObjectProblem
	// PackProblems lists damage to a pack itself.
	PackProblems []PackProblem
}

// Scrub checks every pack that is due: never checked, checked maxAge or
// longer before now, or checked after now (the clock was set back). A
// maxAge of 0 checks every pack. The packs checked longest ago come first.
//
// Each sealed pack is verified (Verify), and each object whose row names the
// pack is streamed through GetWriter into io.Discard, so memory grows with
// the chunk size, not the object. What failed is read once more holding the
// store lock, so no write, sweep or compaction runs: the object's record,
// or the one chunk that failed. Only if that fails too is the object marked
// corrupt, with the manifests that list it as a chunk. An object that
// verifies loses a stale mark. Then, in the same transaction,
// packs.scrubbed_at_ms is set to now. Records that no row names are only
// covered by Verify.
//
// A permission or other I/O error says nothing about the bytes. If Verify or
// the pack itself cannot be read, no mark of the pack changes. If an object
// cannot be read, a chunk in another pack included, its mark stays and the
// others are written. In both cases the pack gets no check time, so it stays
// due, and the run goes on and returns those errors joined at the end (issue
// #39). Any other error, a cancelled ctx included, stops the run.
//
// Scrub runs alongside Put, Get, GC and Compact. A pack that Compact
// retired during the run is skipped.
func (s *ObjectStore) Scrub(ctx context.Context, now time.Time, maxAge time.Duration) (ScrubReport, error) {
	var rep ScrubReport
	due, err := s.duePacks(ctx, now, maxAge)
	if err != nil {
		return rep, fmt.Errorf("scrub: %w", err)
	}
	var unreadable []error
	for _, seq := range due {
		err := ctx.Err()
		if err == nil {
			err = s.scrubPack(ctx, seq, now, &rep)
		}
		if err == nil {
			continue
		}
		err = fmt.Errorf("scrub pack %d: %w", seq, err)
		if !ioFailure(err) {
			return rep, errors.Join(append(unreadable, err)...)
		}
		unreadable = append(unreadable, err)
	}
	return rep, errors.Join(unreadable...)
}

// duePacks returns the sequences of the packs Scrub is to check.
func (s *ObjectStore) duePacks(ctx context.Context, now time.Time, maxAge time.Duration) ([]uint64, error) {
	q, err := s.meta.db.QueryContext(ctx, `SELECT id FROM packs WHERE id >= 0 AND
		(scrubbed_at_ms IS NULL OR scrubbed_at_ms <= ? OR scrubbed_at_ms > ?)
		ORDER BY scrubbed_at_ms, id`, now.Add(-maxAge).UnixMilli(), now.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("read packs: %w", err)
	}
	defer q.Close()
	var seqs []uint64
	for q.Next() {
		var id int64
		if err := q.Scan(&id); err != nil {
			return nil, fmt.Errorf("read packs: %w", err)
		}
		seqs = append(seqs, uint64(id))
	}
	return seqs, q.Err()
}

// scrubPack checks pack seq and writes what it found. An object it could not
// read does not stop it: its error is returned after the marks are written.
func (s *ObjectStore) scrubPack(ctx context.Context, seq uint64, now time.Time, rep *ScrubReport) error {
	problem, err := s.verifyPack(ctx, seq)
	if err != nil {
		return err
	}
	ids, rows, err := s.packObjects(ctx, seq)
	if err != nil {
		return err
	}
	marked, err := s.markedObjects(ctx, seq)
	if err != nil {
		return err
	}
	sink := s.scrubSink
	if sink == nil {
		sink = io.Discard
	}
	type failure struct {
		id  [32]byte
		err error
	}
	var failed []failure
	var stale []int // indexes of marked objects that verify
	var unread []error
	for i, id := range ids {
		err := s.GetWriter(ctx, id, sink)
		switch {
		case err == nil:
			if marked[id] {
				stale = append(stale, i)
			}
		case damaged(err):
			failed = append(failed, failure{id, err})
		case ioFailure(err):
			unread = append(unread, err)
		case !errors.Is(err, ErrObjectNotFound): // else swept since
			return err
		}
	}

	// Nothing moves or repairs a row while the lock is held, so what fails
	// now is the row as it is.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errStoreClosed
	}
	var here bool
	if err := s.meta.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM packs WHERE id = ?)`, int64(seq)).Scan(&here); err != nil {
		return fmt.Errorf("look up pack: %w", err)
	}
	if !here {
		return nil // Compact retired it
	}
	var corrupt []ObjectProblem
	chunks := map[manifestEntry]error{} // each failing chunk is read once
	for _, f := range failed {
		err := s.confirm(ctx, f.id, f.err, chunks, sink)
		switch {
		case damaged(err):
			corrupt = append(corrupt, ObjectProblem{ID: f.id, Err: err})
		case ioFailure(err):
			unread = append(unread, err)
		case err != nil && !errors.Is(err, ErrObjectNotFound):
			return err
		}
	}
	tx, err := s.meta.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Clear first: a chunk marked below marks its manifests again.
	for _, i := range stale {
		if _, err := tx.ExecContext(ctx, `UPDATE objects SET corrupt = 0 WHERE id = ? AND pack_id = ? AND offset = ?`,
			ids[i][:], int64(seq), rows[i].offset.Int64); err != nil {
			return fmt.Errorf("clear mark: %w", err)
		}
	}
	for _, c := range corrupt {
		if _, err := tx.ExecContext(ctx, `UPDATE objects SET corrupt = 1 WHERE id = ?1 OR
			id IN (SELECT object_id FROM chunks WHERE chunk_id = ?1)`, c.ID[:]); err != nil {
			return fmt.Errorf("mark object: %w", err)
		}
	}
	if len(unread) == 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE packs SET scrubbed_at_ms = ? WHERE id = ?`, now.UnixMilli(), int64(seq)); err != nil {
			return fmt.Errorf("record pack check: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	if len(unread) == 0 {
		rep.Packs++
	}
	rep.Objects += len(ids) - len(unread)
	rep.Corrupt = append(rep.Corrupt, corrupt...)
	if problem != nil {
		rep.PackProblems = append(rep.PackProblems, PackProblem{seq, problem})
	}
	if len(unread) > 0 {
		return fmt.Errorf("%d objects not read, the first: %w", len(unread), unread[0])
	}
	return nil
}

// markedObjects returns the ids of the rows of pack seq marked corrupt.
func (s *ObjectStore) markedObjects(ctx context.Context, seq uint64) (map[[32]byte]bool, error) {
	q, err := s.meta.db.QueryContext(ctx, `SELECT id FROM objects WHERE pack_id = ? AND corrupt <> 0`, int64(seq))
	if err != nil {
		return nil, fmt.Errorf("read marks: %w", err)
	}
	defer q.Close()
	ids := map[[32]byte]bool{}
	for q.Next() {
		var id []byte
		if err := q.Scan(&id); err != nil {
			return nil, fmt.Errorf("read marks: %w", err)
		}
		ids[[32]byte(padID(id))] = true
	}
	return ids, q.Err()
}

// confirm reads again what made id fail with first: its record and, for a
// failed chunk, that chunk, kept in chunks. A manifest whose chunks each
// read but do not make up its content is streamed to sink again. The caller
// holds s.mu.
func (s *ObjectStore) confirm(ctx context.Context, id [32]byte, first error, chunks map[manifestEntry]error, sink io.Writer) error {
	kind, _, _, err := s.getRecord(ctx, id, false)
	if err != nil {
		return err
	}
	var ce *chunkError
	if !errors.As(first, &ce) {
		if kind != KindManifest {
			return nil
		}
		return s.GetWriter(ctx, id, sink)
	}
	err, read := chunks[ce.chunk]
	if !read {
		_, _, c, cerr := s.getRecord(ctx, ce.chunk.id, true)
		switch {
		case errors.Is(cerr, ErrObjectNotFound):
			err = fmt.Errorf("%w: a chunk has no objects row", ErrObjectCorrupt)
		case cerr != nil:
			err = cerr
		case len(c) != ce.chunk.len:
			err = fmt.Errorf("%w: a chunk has %d bytes, manifest says %d", ErrObjectCorrupt, len(c), ce.chunk.len)
		}
		chunks[ce.chunk] = err
	}
	if err != nil {
		return fmt.Errorf("object %x: %w", id, err)
	}
	return nil
}

// verifyPack verifies pack seq if it is sealed. problem is damage to the
// pack; err is a failure to read it.
func (s *ObjectStore) verifyPack(ctx context.Context, seq uint64) (problem, err error) {
	// No Compact removes the pack before it is open. An open file outlives
	// its removal, so Compact and Get do not wait for Verify.
	s.moveMu.RLock()
	r, err := s.openReader(ctx, seq)
	s.moveMu.RUnlock()
	switch {
	case errors.Is(err, ErrObjectCorrupt) && !ioFailure(err):
		return err, nil
	case err != nil:
		return nil, err
	}
	defer r.Close()
	if !r.Sealed() {
		return nil, nil
	}
	if err := r.Verify(); ioFailure(err) {
		return nil, err
	} else if err != nil {
		return err, nil
	}
	return nil, nil
}
