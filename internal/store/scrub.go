package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// The scrubber (T1.5.5, P1-FR-37). A read that fails says nothing about the
// bytes, so it never marks anything.

// ScrubReport is what one Scrub run did.
type ScrubReport struct {
	Packs   int // packs checked and stamped
	Objects int // objects rows of those packs that were checked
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
// the chunk size, not the object. An object that fails is read once more
// holding the store lock, so no write, sweep or compaction runs; only if it
// fails again is it marked corrupt, with the manifests that list it as a
// chunk. An object that verifies loses a stale mark. Then, in the same
// transaction, packs.scrubbed_at_ms is set to now. Records that no row
// names are only covered by Verify.
//
// A permission or other I/O error while a pack or one of its objects is read
// leaves that pack as it was: no mark is set or cleared and it stays due.
// The run goes on and returns those errors joined at the end (issue #39).
// Any other error, a cancelled ctx included, stops the run.
//
// Scrub runs alongside Put, Get, GC and Compact.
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

// scrubbed is an object that Scrub found corrupt, or verified while its row
// at loc was marked.
type scrubbed struct {
	id  [32]byte
	loc packLoc
}

// scrubPack checks pack seq and writes what it found.
func (s *ObjectStore) scrubPack(ctx context.Context, seq uint64, now time.Time, rep *ScrubReport) error {
	problem, err := s.verifyPack(ctx, seq)
	if err != nil {
		return err
	}
	ids, rows, err := s.packObjects(ctx, seq)
	if err != nil {
		return err
	}
	sink := s.scrubSink
	if sink == nil {
		sink = io.Discard
	}
	var failed [][32]byte
	var verified []scrubbed
	for i, id := range ids {
		err := s.GetWriter(ctx, id, sink)
		switch {
		case err == nil:
			verified = append(verified, scrubbed{id, packLoc{seq, rows[i].offset.Int64}})
		case damaged(err):
			failed = append(failed, id)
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
	var corrupt []ObjectProblem
	for _, id := range failed {
		err := s.GetWriter(ctx, id, sink)
		switch {
		case damaged(err):
			corrupt = append(corrupt, ObjectProblem{ID: id, Err: err})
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
	for _, v := range verified {
		if _, err := tx.ExecContext(ctx, `UPDATE objects SET corrupt = 0 WHERE id = ? AND pack_id = ? AND offset = ?
			AND corrupt <> 0`, v.id[:], int64(v.loc.seq), v.loc.off); err != nil {
			return fmt.Errorf("clear mark: %w", err)
		}
	}
	for _, c := range corrupt {
		if _, err := tx.ExecContext(ctx, `UPDATE objects SET corrupt = 1 WHERE id = ?1 OR
			id IN (SELECT object_id FROM chunks WHERE chunk_id = ?1)`, c.ID[:]); err != nil {
			return fmt.Errorf("mark object: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE packs SET scrubbed_at_ms = ? WHERE id = ?`, now.UnixMilli(), int64(seq)); err != nil {
		return fmt.Errorf("record pack check: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	rep.Packs++
	rep.Objects += len(ids)
	rep.Corrupt = append(rep.Corrupt, corrupt...)
	if problem != nil {
		rep.PackProblems = append(rep.PackProblems, PackProblem{seq, problem})
	}
	return nil
}

// verifyPack verifies pack seq if it is sealed. problem is damage to the
// pack; err is a failure to read it.
func (s *ObjectStore) verifyPack(ctx context.Context, seq uint64) (problem, err error) {
	// No Compact removes the pack while it is read.
	s.moveMu.RLock()
	defer s.moveMu.RUnlock()
	r, err := s.openReader(ctx, seq)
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
