package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/henryng15/rewindspace/internal/failpoint"
)

// Compaction (T1.5.2, docs/phases/phase-1-workspace-protection.md section
// 5.8 step 4). Whenever there is a doubt, the pack is kept.

// CompactReport is what one Compact run did.
type CompactReport struct {
	Packs int   // pack files retired and removed
	Kept  int   // packs due for compaction that were kept, to lose nothing
	Moved int   // objects whose record was copied into the open pack
	Lost  int   // corrupt objects of damaged packs, left without a record
	Bytes int64 // size of the removed pack files
}

// errIndexIncomplete: a version or a manifest names an object with no
// objects row. Its record may be in any pack, so none is removed.
var errIndexIncomplete = errors.New("compact: the index misses referenced objects; run rws fsck --reindex")

// sourceError is a failure to read the pack being compacted: that pack is
// kept and the run goes on.
type sourceError struct{ error }

func (e sourceError) Unwrap() error { return e.error }

// Compact removes every sealed pack whose records are less than half live,
// and every damaged pack whatever its live ratio, after copying the records
// that objects rows name into the open pack. It handles one pack at a time,
// holding the store lock, so writes wait for that pack; Get runs alongside.
//
// For each pack the copies are appended and fsynced first. One transaction
// then points the objects rows at them and removes the pack's packs row,
// which retires the pack, and only then is the file deleted. A crash before
// the commit leaves unreferenced copies; a crash after it leaves a pack no
// row names, which the next run removes.
//
// A pack stays as it is while it holds a record of a write that has not
// committed; a sealed pack when a record its rows name does not read back;
// a damaged pack when no record of it authenticates, which is what a wrong
// key looks like. The corrupt objects of a removed damaged pack stay marked
// corrupt, without a location.
//
// A pack that cannot be read is kept, counted in Kept, and the run goes on;
// those errors are returned joined at the end. Any other error stops the
// run.
// CompactPaced is Compact with a pace for its reads (P1-FR-72, T1.5.4):
// after each pack it read, and outside the store lock, it calls pace with
// the size of that pack, and stops with the error pace returns. A nil
// pace is Compact.
func (s *ObjectStore) CompactPaced(ctx context.Context, pace func(context.Context, int64) error) (CompactReport, error) {
	return s.compactPaced(ctx, pace, false)
}

// CompactAllPaced is CompactPaced that also compacts every sealed pack
// holding a record no objects row names, whatever its live ratio
// (storage.gc with aggressive, T1.5.9). A pack whose records are all live
// is left as it is.
func (s *ObjectStore) CompactAllPaced(ctx context.Context, pace func(context.Context, int64) error) (CompactReport, error) {
	return s.compactPaced(ctx, pace, true)
}

// compactPaced is CompactPaced, and with all CompactAllPaced.
func (s *ObjectStore) compactPaced(ctx context.Context, pace func(context.Context, int64) error, all bool) (CompactReport, error) {
	var rep CompactReport
	files, err := listPackFiles(s.dir)
	if err != nil {
		return rep, fmt.Errorf("compact: %w", err)
	}
	var unreadable []error
	for _, seq := range slices.Sorted(maps.Keys(files)) {
		if err := ctx.Err(); err != nil {
			return rep, errors.Join(append(unreadable, err)...)
		}
		read, err := s.compactPack(ctx, seq, files[seq], &rep, all)
		if err != nil {
			err = fmt.Errorf("compact pack %d: %w", seq, err)
			var source sourceError
			if !errors.As(err, &source) {
				return rep, errors.Join(append(unreadable, err)...)
			}
			rep.Kept++
			unreadable = append(unreadable, err)
		}
		if pace != nil && read > 0 {
			if err := pace(ctx, read); err != nil {
				return rep, errors.Join(append(unreadable, err)...)
			}
		}
	}
	return rep, errors.Join(unreadable...)
}

func (s *ObjectStore) Compact(ctx context.Context) (CompactReport, error) {
	return s.CompactPaced(ctx, nil)
}

// copyRecord is a record compactPack copies out of its pack.
type copyRecord struct {
	p   placedRecord // w and off are set once the copy is appended
	off int64        // in the pack being compacted
}

// compactPack compacts pack seq, the file name, if it is due: a sealed
// pack less than half live, or with all any sealed pack not all live, and
// a damaged pack. read is the size of the pack when it was opened to be
// read, else 0.
func (s *ObjectStore) compactPack(ctx context.Context, seq uint64, name string, rep *CompactReport, all bool) (int64, error) {
	var read int64
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return read, errStoreClosed
	}
	isDamaged := name == packName(seq, DamagedPackExt)
	if !isDamaged && name != PackFileName(seq, true) || s.w != nil && s.w.Seq() == seq || s.pending[seq] > 0 {
		return read, nil
	}
	path := filepath.Join(s.dir, name)
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return read, nil // another call removed it
	}
	if err != nil {
		return read, sourceError{err}
	}
	ids, rows, err := s.packObjects(ctx, seq)
	if err != nil {
		return read, err
	}
	if !isDamaged {
		var live int64
		for _, row := range rows {
			live += row.storedLen.Int64 + RecordHeaderSize + RecordTagSize
		}
		records := fi.Size() - PackHeaderSize - PackFooterSize
		if len(rows) > 0 && (!all && live*2 >= records || all && live >= records) {
			return read, nil
		}
	}
	var incomplete bool
	if err := s.meta.db.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM versions WHERE object_id IS NOT NULL AND object_id NOT IN (SELECT id FROM objects))
		OR EXISTS (SELECT 1 FROM chunks WHERE chunk_id NOT IN (SELECT id FROM objects))`).Scan(&incomplete); err != nil {
		return read, fmt.Errorf("check the index: %w", err)
	}
	if incomplete {
		return read, errIndexIncomplete
	}
	r, err := OpenPackReader(path, s.storeID)
	if ioFailure(err) {
		return read, sourceError{err}
	}
	if err != nil {
		rep.Kept++
		return read, nil
	}
	defer r.Close()
	read = fi.Size()

	// Every record is checked before any is copied, so a pack that is kept
	// adds nothing to the open pack.
	var moves []copyRecord
	var lost [][32]byte
	for i, id := range ids {
		kind, plainLen, _, err := s.checkRecord(ctx, id, rows[i], false, r)
		switch {
		case err == nil:
			k, err := objectKindOf(kind)
			if err != nil {
				return read, err
			}
			moves = append(moves, copyRecord{off: rows[i].offset.Int64, p: placedRecord{id: id, kind: k, plainLen: plainLen,
				storedLen: rows[i].storedLen.Int64, size: rows[i].storedLen.Int64 + RecordHeaderSize + RecordTagSize}})
		case !damaged(err):
			return read, sourceError{err}
		case !isDamaged:
			rep.Kept++
			return read, nil
		default:
			lost = append(lost, id)
		}
	}
	repairs, intact, err := s.intactCopies(ctx, seq, r, moves, lost)
	if err != nil {
		return read, err
	}
	if isDamaged && len(moves) == 0 && !intact {
		rep.Kept++
		return read, nil
	}

	for _, list := range [][]copyRecord{moves, repairs} {
		for i := range list {
			rec, err := r.ReadRecord(list[i].off)
			if err != nil {
				return read, sourceError{err}
			}
			if list[i].p.w, list[i].p.off, err = s.append(ctx, rec); err != nil {
				return read, err
			}
		}
	}
	sync := (*PackWriter).Sync
	if s.syncPack != nil {
		sync = s.syncPack
	}
	synced := map[*PackWriter]bool{}
	for _, c := range slices.Concat(moves, repairs) {
		if !synced[c.p.w] {
			synced[c.p.w] = true
			if err := sync(c.p.w); err != nil {
				return read, err
			}
		}
	}

	// No Get reads a row and opens its pack while the pack goes away.
	s.moveMu.Lock()
	defer s.moveMu.Unlock()
	nLost, err := s.retire(ctx, seq, moves, repairs, lost)
	if err != nil {
		return read, err
	}
	err = failpoint.Inject("compact-remove")
	if err == nil {
		err = os.Remove(path)
	}
	if err != nil {
		return read, fmt.Errorf("remove the retired pack: %w", err)
	}
	if err := syncDirAt(s.dir, "compact-syncdir"); err != nil {
		return read, err
	}
	rep.Packs++
	rep.Moved += len(moves) + len(repairs)
	rep.Lost += nLost
	rep.Bytes += fi.Size()
	return read, nil
}

// intactCopies returns the records of pack seq, read by r, that hold an
// object whose own row is corrupt, or one in lost: removing the pack would
// remove the copy that repairs it. intact reports that some record of the
// pack authenticates. The pack is only scanned when one of the two answers
// is needed.
func (s *ObjectStore) intactCopies(ctx context.Context, seq uint64, r *PackReader, moves []copyRecord, lost [][32]byte) (repairs []copyRecord, intact bool, err error) {
	want := map[[32]byte]bool{}
	for _, id := range lost {
		want[id] = true
	}
	q, err := s.meta.db.QueryContext(ctx, `SELECT id FROM objects WHERE corrupt <> 0`)
	if err != nil {
		return nil, false, fmt.Errorf("read corrupt objects: %w", err)
	}
	defer q.Close()
	for q.Next() {
		var id []byte
		if err := q.Scan(&id); err != nil {
			return nil, false, fmt.Errorf("read corrupt objects: %w", err)
		}
		want[[32]byte(padID(id))] = true
	}
	if err := q.Err(); err != nil {
		return nil, false, fmt.Errorf("read corrupt objects: %w", err)
	}
	for _, m := range moves {
		delete(want, m.p.id)
	}
	if len(want) == 0 && len(moves) > 0 {
		return nil, true, nil
	}
	check := func(e PackEntry) error {
		h, kind, plain, entries, err := s.verifyRecord(seq, e)
		if err != nil {
			return err
		}
		intact = true
		if !want[h.ObjectID] {
			return nil
		}
		delete(want, h.ObjectID)
		plainLen := int64(len(plain))
		if h.Kind == KindManifest {
			plainLen = 0
			for _, me := range entries {
				plainLen += int64(me.len)
			}
		}
		repairs = append(repairs, copyRecord{off: e.Offset, p: placedRecord{id: h.ObjectID, kind: kind, plainLen: plainLen,
			storedLen: int64(h.StoredLen), size: int64(len(e.Raw)), replace: true}})
		return nil
	}
	for _, err := range r.scan(check) {
		if ioFailure(err) {
			return nil, false, sourceError{err}
		}
	}
	return repairs, intact, nil
}

// retire commits, in one transaction, the new locations of the copied
// records of pack seq, the corrupt marks of the objects that are lost with
// it, and the removal of its packs row. It returns how many are lost. The
// caller holds s.mu.
func (s *ObjectStore) retire(ctx context.Context, seq uint64, moves, repairs []copyRecord, lost [][32]byte) (int, error) {
	tx, err := s.meta.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	exec := func(query string, args ...any) (n int64) {
		if err != nil {
			return 0
		}
		var res sql.Result
		if res, err = tx.ExecContext(ctx, query, args...); err == nil {
			n, err = res.RowsAffected()
		}
		return n
	}
	live := map[*PackWriter]int64{}
	for _, m := range moves {
		exec(`UPDATE objects SET pack_id = ?, offset = ? WHERE id = ?`, int64(m.p.w.Seq()), m.p.off, m.p.id[:])
		live[m.p.w] += m.p.size
	}
	for _, id := range lost {
		exec(`UPDATE objects SET corrupt = 1 WHERE id = ?`, id[:])
	}
	for _, c := range repairs {
		if err != nil {
			break
		}
		var n int64
		n, err = replaceCorrupt(ctx, tx, c.p)
		live[c.p.w] += n * c.p.size
	}
	nLost := 0
	for _, id := range lost {
		// A repaired row no longer names pack seq.
		if exec(`UPDATE objects SET pack_id = NULL, offset = NULL, stored_len = NULL WHERE id = ? AND pack_id = ?`,
			id[:], int64(seq)) == 1 {
			nLost++
			exec(`UPDATE objects SET corrupt = 1 WHERE id IN (SELECT object_id FROM chunks WHERE chunk_id = ?)`, id[:])
		}
	}
	// A repaired manifest stays marked while one of its chunks is.
	for _, c := range repairs {
		exec(`UPDATE objects SET corrupt = 1 WHERE id = ?1 AND EXISTS (SELECT 1 FROM chunks c
			JOIN objects o ON o.id = c.chunk_id WHERE c.object_id = ?1 AND o.corrupt <> 0)`, c.p.id[:])
	}
	for w, n := range live {
		if err == nil {
			err = addPackBytes(ctx, tx, w, n)
		}
	}
	exec(`DELETE FROM packs WHERE id = ?`, int64(seq))
	if err == nil {
		err = failpoint.Inject("compact-commit")
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		return 0, fmt.Errorf("retire: %w", err)
	}
	return nLost, nil
}
