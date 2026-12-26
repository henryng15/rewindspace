package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/zeebo/blake3"

	"github.com/henryng15/rewindspace/internal/failpoint"
)

// WorkspacesDirName is the directory of $DATA_DIR that holds one store
// directory per workspace (docs/02-architecture.md section 4).
const WorkspacesDirName = "workspaces"

// PackProblem is damage Fsck or Reindex found in a pack: a packs row
// without its file, a pack that cannot be opened, a sealed pack that
// fails Verify, bytes that hold no valid record (a *BadRegion), or a
// record that fails authentication or its id check (for Fsck, one that no
// objects row references: issue #86).
type PackProblem struct {
	Seq uint64
	Err error
}

// ObjectProblem is an objects row whose content did not verify.
type ObjectProblem struct {
	ID  [32]byte
	Err error // matches ErrObjectCorrupt
}

// FsckReport is what Fsck found.
type FsckReport struct {
	Packs   int // pack files read
	Records int // structurally valid records in them
	Objects int // objects rows checked
	// Corrupt lists the objects rows whose content did not verify; Fsck
	// set their objects.corrupt to 1 and cleared it on every other row.
	Corrupt []ObjectProblem
	// PackProblems lists damaged packs. A torn tail of an open pack is
	// not damage: it is counted in TornTails, and the next open cuts it
	// (a damaged pack keeps its tail until compaction).
	PackProblems []PackProblem
	TornTails    int
	// Orphans are records that no objects row references, such as those
	// of a failed commit. They are harmless and reclaimed by compaction.
	Orphans     int
	OrphanBytes int64
	// Unindexed lists the pack files that have no packs row. That is not
	// damage either: a crash can leave a new pack without its row, and
	// the next open of the store or rws fsck --reindex adds it. Its
	// records count as orphans unless objects rows point at them.
	Unindexed []uint64
}

// IOFailure reports whether err, from reading an object, is a failure to
// read stored data rather than damage to it (ioFailure).
func IOFailure(err error) bool { return ioFailure(err) }

// ioFailure reports whether err is a failure to read stored data, such as
// a permission or other I/O error, rather than damage to it. Such an error
// says nothing about the bytes, so Fsck stops instead of marking anything
// corrupt (PR #38 review). A missing file is damage, not an I/O failure.
func ioFailure(err error) bool {
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return false
	}
	var pe *fs.PathError
	var errno syscall.Errno
	return errors.As(err, &pe) || errors.As(err, &errno)
}

// damaged reports whether err from get is damage to the stored data: an
// authentication, decode or id failure, a mismatch with the row, or a
// missing or foreign pack.
func damaged(err error) bool { return errors.Is(err, ErrObjectCorrupt) && !ioFailure(err) }

// OK reports whether Fsck found no corruption. Orphans and torn tails
// are not corruption.
func (r FsckReport) OK() bool { return len(r.Corrupt) == 0 && len(r.PackProblems) == 0 }

// readStore is an object store over meta and the packs in dir that only
// reads: Get works, Put does not. It opens no pack for appends and runs no
// recovery, so Fsck and Reindex leave every pack byte as it is, a damaged
// open pack included.
func readStore(meta *Meta, dir string, storeID [16]byte, keys DerivedKeys) (*ObjectStore, error) {
	codec, err := NewRecordCodec(keys.AEAD[:])
	if err != nil {
		return nil, err
	}
	idHash, err := blake3.NewKeyed(keys.ObjectID[:])
	if err != nil {
		return nil, fmt.Errorf("object id key: %w", err)
	}
	return &ObjectStore{meta: meta, dir: dir, storeID: storeID, idHash: idHash, codec: codec}, nil
}

// listPackFiles returns the pack file names in dir by sequence. When a
// seal stopped between its link and its unlink, both names are one file
// and the sealed name is returned. A damaged pack has only its damaged
// name, since it is renamed, not linked.
func listPackFiles(dir string) (map[uint64]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("list packs: %w", err)
	}
	files := map[uint64]string{}
	for _, e := range ents {
		seq, ext, err := parsePackFileName(e.Name())
		if err != nil {
			continue // not a pack file
		}
		if _, ok := files[seq]; !ok || ext != OpenPackExt {
			files[seq] = e.Name()
		}
	}
	return files, nil
}

type packLoc struct {
	seq uint64
	off int64
}

// Fsck checks the object store of one workspace (P1-FR-36): the packs in
// dir and the objects and packs tables of meta. It needs the store's keys
// and its id; the caller must own the store (no daemon writes it), since
// Fsck writes the results to meta.
//
//   - Every packs row must have its file. Every pack is read in full: a
//     sealed pack is verified (Verify), and the records of every pack are
//     scanned past any bad region (PackReader.Scan), so damage in the
//     middle of a pack does not hide the records after it.
//   - Every objects row is read back as Get does: its record is
//     authenticated and decoded, checked against the row and against the
//     keyed BLAKE3 of its plaintext, and a manifest is reassembled from
//     its chunks. A row that fails is corrupt.
//   - Every record that no objects row points to is read back and checked
//     as Reindex checks it, in every pack: Verify proves only that a
//     sealed pack did not change after its seal (PR #87 review). One that
//     fails is a PackProblem (issue #86), also in a sealed pack that failed
//     Verify, which is reported as well (issue #88). A record a row points
//     to is checked once, through the row.
//   - Unreferenced records that pass are orphans: harmless records of
//     failed commits, reported but not corruption. Pack files
//     without a packs row are listed in Unindexed, also not corruption.
//   - A permission or other I/O error is not damage: Fsck returns it,
//     wrapped, and writes nothing, so no intact object is marked corrupt.
//
// In one transaction at the end Fsck sets objects.corrupt to the result of
// every row it checked (1 corrupt, 0 verified, so a stale mark is cleared)
// and packs.scrubbed_at_ms to now for every pack it read; rws doctor
// builds its integrity summary from these two columns (issue #23). It
// never changes a pack file. A pack problem that touches no object, such
// as a damaged footer, is in the report only.
//
// Get holds the whole content of an object in memory (issue #34).
func Fsck(ctx context.Context, meta *Meta, dir string, storeID [16]byte, keys DerivedKeys, now time.Time) (FsckReport, error) {
	var rep FsckReport
	s, err := readStore(meta, dir, storeID, keys)
	if err != nil {
		return rep, err
	}
	files, err := listPackFiles(dir)
	if err != nil {
		return rep, err
	}
	rowSeqs, err := packRowSeqs(ctx, meta)
	if err != nil {
		return rep, err
	}
	problem := func(seq uint64, err error) { rep.PackProblems = append(rep.PackProblems, PackProblem{seq, err}) }
	for _, seq := range rowSeqs {
		if _, ok := files[seq]; !ok {
			problem(seq, fmt.Errorf("pack %d is in the index but not in %s: %w", seq, dir, fs.ErrNotExist))
		}
	}
	for _, seq := range slices.Sorted(maps.Keys(files)) {
		if !slices.Contains(rowSeqs, seq) {
			rep.Unindexed = append(rep.Unindexed, seq)
		}
	}
	ioErr := func(seq uint64, err error) error { return fmt.Errorf("fsck: pack %d: %w", seq, err) }

	records := map[packLoc]int64{} // every record found, by location, with its size
	var checked []uint64
	for _, seq := range slices.Sorted(maps.Keys(files)) {
		r, err := OpenPackReader(filepath.Join(dir, files[seq]), storeID)
		if ioFailure(err) {
			return rep, ioErr(seq, err)
		}
		if err != nil {
			problem(seq, err)
			continue
		}
		rep.Packs++
		verifyFailed := false
		if r.Sealed() {
			err := r.Verify()
			if ioFailure(err) {
				r.Close()
				return rep, ioErr(seq, err)
			}
			if err != nil {
				problem(seq, err)
				verifyFailed = true
			}
		}
		for e, err := range r.Scan() {
			var region *BadRegion
			switch {
			case err == nil:
				rep.Records++
				records[packLoc{seq, e.Offset}] = int64(len(e.Raw))
			case !errors.As(err, &region):
				r.Close()
				return rep, ioErr(seq, err)
			case region.Tail && !r.Sealed():
				rep.TornTails++
			case !verifyFailed:
				// A sealed pack that failed Verify is reported once.
				problem(seq, err)
			}
		}
		r.Close()
		checked = append(checked, seq)
	}

	type objRow struct {
		id  [32]byte
		loc packLoc
	}
	var objs []objRow
	rows, err := meta.db.QueryContext(ctx, `SELECT id, pack_id, offset FROM objects ORDER BY id`)
	if err != nil {
		return rep, fmt.Errorf("fsck: read objects: %w", err)
	}
	for rows.Next() {
		var id []byte
		var packID, off sql.NullInt64
		if err := rows.Scan(&id, &packID, &off); err != nil {
			rows.Close()
			return rep, fmt.Errorf("fsck: read objects: %w", err)
		}
		o := objRow{id: [32]byte(padID(id))}
		if packID.Valid && off.Valid && packID.Int64 >= 0 {
			o.loc = packLoc{uint64(packID.Int64), off.Int64}
		}
		objs = append(objs, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return rep, fmt.Errorf("fsck: read objects: %w", err)
	}
	corrupt := make([]bool, len(objs))
	for i, o := range objs {
		rep.Objects++
		delete(records, o.loc)
		_, err := s.get(ctx, o.id)
		switch {
		case damaged(err):
			corrupt[i] = true
			rep.Corrupt = append(rep.Corrupt, ObjectProblem{ID: o.id, Err: err})
		case err != nil:
			return rep, fmt.Errorf("fsck: object %x: %w", o.id, err)
		}
	}
	// The records left are the unreferenced ones. Each is read back and
	// checked as Reindex checks it, in sealed packs too: Verify proves
	// only that a pack did not change after its seal (issue #86, PR #87
	// review). In a pack that failed Verify too, so a damaged record there
	// is reported with its offset, not counted as an orphan (issue #88).
	orphans := slices.SortedFunc(maps.Keys(records), func(a, b packLoc) int {
		return cmp.Or(cmp.Compare(a.seq, b.seq), cmp.Compare(a.off, b.off))
	})
	for i := 0; i < len(orphans); {
		seq, j := orphans[i].seq, i
		for j < len(orphans) && orphans[j].seq == seq {
			j++
		}
		bad, err := s.verifyOrphans(filepath.Join(dir, files[seq]), seq, orphans[i:j])
		if err != nil {
			return rep, ioErr(seq, err)
		}
		for _, loc := range orphans[i:j] {
			if err := bad[loc.off]; err != nil {
				problem(seq, err)
				delete(records, loc)
			}
		}
		i = j
	}
	for _, size := range records {
		rep.Orphans++
		rep.OrphanBytes += size
	}

	tx, err := meta.db.BeginTx(ctx, nil)
	if err != nil {
		return rep, fmt.Errorf("fsck: %w", err)
	}
	defer tx.Rollback()
	for i, o := range objs {
		if _, err := tx.ExecContext(ctx, `UPDATE objects SET corrupt = ? WHERE id = ? AND corrupt IS NOT ?`,
			corrupt[i], o.id[:], corrupt[i]); err != nil {
			return rep, fmt.Errorf("fsck: mark object: %w", err)
		}
	}
	for _, seq := range checked {
		if _, err := tx.ExecContext(ctx, `UPDATE packs SET scrubbed_at_ms = ? WHERE id = ?`, now.UnixMilli(), int64(seq)); err != nil {
			return rep, fmt.Errorf("fsck: record pack check: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return rep, fmt.Errorf("fsck: commit: %w", err)
	}
	return rep, nil
}

// padID returns id as 32 bytes; a row with an id of another length is
// read as an id that no record has, so Get reports it.
func padID(id []byte) []byte {
	if len(id) == 32 {
		return id
	}
	b := make([]byte, 32)
	copy(b, id)
	return b
}

// packRowSeqs returns the ids of the packs rows.
func packRowSeqs(ctx context.Context, meta *Meta) ([]uint64, error) {
	rows, err := meta.db.QueryContext(ctx, `SELECT id FROM packs ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("read packs: %w", err)
	}
	defer rows.Close()
	var seqs []uint64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read packs: %w", err)
		}
		if id >= 0 {
			seqs = append(seqs, uint64(id))
		}
	}
	return seqs, rows.Err()
}

// ReindexReport is what Reindex did.
type ReindexReport struct {
	Packs   int // pack files read
	Records int // records that authenticated and were indexed or already were
	Added   int // objects rows added
	// Repaired counts objects rows repointed from a damaged record to an
	// intact copy of the same id, and rows that pointed at an intact
	// record but disagreed with it on kind or a length, set from it.
	Repaired int
	// Cleared counts stale corrupt marks cleared on rows whose own
	// record Reindex authenticated (issue #39).
	Cleared int
	// Dropped counts packs rows removed because their file is gone and no
	// objects row names their pack (T1.5.6).
	Dropped int
	// Skipped lists the bytes that hold no valid record and the records
	// that failed authentication or their id check.
	Skipped []PackProblem
}

// Reindex rebuilds the objects, chunks and packs rows from the packs in
// dir (P1-FR-36, rws fsck --reindex), without trusting meta: records are
// self-describing (docs/02-architecture.md section 4.1). Every pack is
// scanned past any bad region (PackReader.Scan), so the records after a
// hole in the middle of a pack are found (issue #35). Each record is
// authenticated and decoded; a blob or chunk must hash to its id, and a
// manifest must decode. Records that fail are skipped and reported, never
// indexed.
//
// A record that fails is reported, and the scan resumes at the next
// record header after its start, not after its claimed length: a damaged
// length that still parses can span intact records (PR #38 review).
//
// Rows are added: a record whose id has no objects row gets one (the
// first record of an id wins), with the chunks rows of a manifest. An
// existing row is kept unless its own record is damaged and this record
// is an intact copy of the same id; then the row is repointed to the copy
// and its corrupt mark cleared (Repaired). A row with no intact copy stays
// for Fsck to report. A row that points at an authenticated record but
// disagrees with it on kind, plain_len or stored_len, which Get rejects,
// is set from the record (repoint, Repaired). A row that already points
// at a record this scan authenticated loses a stale corrupt mark, such as
// one Fsck set while the row's packs row was lost (Cleared, issue #39); a
// manifest's mark is cleared only when none of its chunks is missing or
// still marked. Every pack file gets its packs row (path, size, sealed),
// and live_bytes is recomputed from the objects rows. A manifest that no
// versions row names and whose chunks are not all indexed gets no row
// (dropDeadManifests). A packs row whose file is gone is removed when no
// objects row names its pack (dropGonePacks), and kept for Fsck to report
// when one does. Each pack is fsynced before the transaction that indexes
// it, so no row ever references bytes that are not durable (spec section
// 3). Pack files are not changed. The caller must own the store (no daemon
// writes it).
func Reindex(ctx context.Context, meta *Meta, dir string, storeID [16]byte, keys DerivedKeys) (ReindexReport, error) {
	var rep ReindexReport
	s, err := readStore(meta, dir, storeID, keys)
	if err != nil {
		return rep, err
	}
	files, err := listPackFiles(dir)
	if err != nil {
		return rep, err
	}
	var here []authRecord
	added := map[[32]byte]bool{} // objects rows this run added
	for _, seq := range slices.Sorted(maps.Keys(files)) {
		if err := s.reindexPack(ctx, seq, files[seq], &rep, &here, added); err != nil {
			return rep, err
		}
	}
	if err := dropDeadManifests(ctx, meta, added, &rep); err != nil {
		return rep, err
	}
	if err := dropGonePacks(ctx, meta, files, &rep); err != nil {
		return rep, err
	}
	if err := clearStaleMarks(ctx, meta, here, &rep); err != nil {
		return rep, err
	}
	if _, err := meta.db.ExecContext(ctx, countLiveBytes,
		RecordHeaderSize+RecordTagSize); err != nil {
		return rep, fmt.Errorf("reindex: live bytes: %w", err)
	}
	return rep, nil
}

// authRecord is a record Reindex authenticated that its objects row
// already pointed at.
type authRecord struct {
	id   [32]byte
	kind int64 // objects.kind
	seq  uint64
	off  int64
}

// clearStaleMarks clears corrupt = 1 on the rows in here that still point
// at the record the scan authenticated: blobs and chunks first, then the
// manifests none of whose chunks is missing or still marked.
func clearStaleMarks(ctx context.Context, meta *Meta, here []authRecord, rep *ReindexReport) error {
	tx, err := meta.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("reindex: %w", err)
	}
	defer tx.Rollback()
	for _, manifests := range []bool{false, true} {
		for _, p := range here {
			if (p.kind == objectKindManifest) != manifests {
				continue
			}
			q := `UPDATE objects SET corrupt = 0 WHERE id = ?1 AND pack_id = ?2 AND offset = ?3 AND corrupt <> 0`
			if manifests {
				q += ` AND NOT EXISTS (SELECT 1 FROM chunks c LEFT JOIN objects o ON o.id = c.chunk_id
					WHERE c.object_id = ?1 AND (o.id IS NULL OR o.corrupt <> 0))`
			}
			res, err := tx.ExecContext(ctx, q, p.id[:], int64(p.seq), p.off)
			if err != nil {
				return fmt.Errorf("reindex: clear corrupt mark: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("reindex: clear corrupt mark: %w", err)
			}
			rep.Cleared += int(n)
		}
	}
	if err := failpoint.Inject("reindex-clear-commit"); err != nil {
		return fmt.Errorf("reindex: commit: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("reindex: commit: %w", err)
	}
	return nil
}

// dropDeadManifests removes the rows of the manifests that no versions row
// names and that list a chunk with no objects row. Such a record is left
// over from content GC swept and compaction removed the chunks of: indexed,
// it would read as damage, and its chunks rows would stop Compact. The
// record stays in its pack, so a later Reindex that finds the chunks adds
// it.
func dropDeadManifests(ctx context.Context, meta *Meta, added map[[32]byte]bool, rep *ReindexReport) error {
	tx, err := meta.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("reindex: %w", err)
	}
	defer tx.Rollback()
	q, err := tx.QueryContext(ctx, `SELECT id FROM objects o WHERE kind = ?
		AND NOT EXISTS (SELECT 1 FROM versions v WHERE v.object_id = o.id)
		AND EXISTS (SELECT 1 FROM chunks c WHERE c.object_id = o.id AND c.chunk_id NOT IN (SELECT id FROM objects))`,
		objectKindManifest)
	if err != nil {
		return fmt.Errorf("reindex: read manifests: %w", err)
	}
	defer q.Close()
	var dead [][32]byte
	for q.Next() {
		var id []byte
		if err := q.Scan(&id); err != nil {
			return fmt.Errorf("reindex: read manifests: %w", err)
		}
		dead = append(dead, [32]byte(padID(id)))
	}
	if err := q.Err(); err != nil {
		return fmt.Errorf("reindex: read manifests: %w", err)
	}
	for _, id := range dead {
		for _, query := range []string{`DELETE FROM chunks WHERE object_id = ?`, `DELETE FROM objects WHERE id = ?`} {
			if _, err := tx.ExecContext(ctx, query, id[:]); err != nil {
				return fmt.Errorf("reindex: drop manifest: %w", err)
			}
		}
		if added[id] {
			rep.Added--
		}
	}
	if err := failpoint.Inject("reindex-prune-commit"); err != nil {
		return fmt.Errorf("reindex: commit: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("reindex: commit: %w", err)
	}
	return nil
}

// dropGonePacks removes the packs rows whose file is not in files and
// whose pack no objects row names (T1.5.6). Compaction removes a pack's
// row before its file, so such a row is left in a copy of meta.sqlite3
// older than the compaction, once Reindex has repointed the moved objects
// to their copies; OpenObjectStore refuses a row without its file. A row
// that an objects row needs is kept: the objects in that pack are lost, and
// Fsck reports the pack and them. It runs after dropDeadManifests, so the
// manifest rows that removes do not keep a pack.
func dropGonePacks(ctx context.Context, meta *Meta, files map[uint64]string, rep *ReindexReport) error {
	seqs, err := packRowSeqs(ctx, meta)
	if err != nil {
		return fmt.Errorf("reindex: %w", err)
	}
	for _, seq := range seqs {
		if _, ok := files[seq]; ok {
			continue
		}
		res, err := meta.db.ExecContext(ctx, `DELETE FROM packs WHERE id = ?1
			AND NOT EXISTS (SELECT 1 FROM objects WHERE pack_id = ?1)`, int64(seq))
		if err != nil {
			return fmt.Errorf("reindex: drop packs row %d: %w", seq, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("reindex: drop packs row %d: %w", seq, err)
		}
		rep.Dropped += int(n)
	}
	return nil
}

// verifyOrphans reads the records at locs back from the pack at path and
// checks each with verifyRecord. It returns the failures by offset, and an
// error only for an I/O failure, which is not damage.
func (s *ObjectStore) verifyOrphans(path string, seq uint64, locs []packLoc) (map[int64]error, error) {
	r, err := OpenPackReader(path, s.storeID)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	end, err := r.recordsEnd()
	if err != nil {
		return nil, err
	}
	bad := map[int64]error{}
	for _, loc := range locs {
		h, rec, err := readRecordAt(r.f, loc.off, end)
		if ioFailure(err) {
			return nil, err
		}
		if err == nil {
			_, _, _, _, err = s.verifyRecord(seq, PackEntry{Offset: loc.off, Header: h, Raw: rec})
		}
		if err != nil {
			bad[loc.off] = err
		}
	}
	return bad, nil
}

// verifyRecord authenticates and decodes the record e of pack seq and
// checks it: its kind must be known, a blob or chunk must hash to its id
// and a manifest must decode. Reindex indexes only the records that pass;
// Fsck reports an unreferenced record of any pack that fails (issue #86).
func (s *ObjectStore) verifyRecord(seq uint64, e PackEntry) (h RecordHeader, kind int64, plain []byte, entries []manifestEntry, err error) {
	h, plain, err = s.codec.Decode(e.Raw)
	if err != nil {
		return h, 0, nil, nil, fmt.Errorf("pack %d: record at offset %d: %w", seq, e.Offset, err)
	}
	if kind, err = objectKindOf(h.Kind); err != nil {
		return h, 0, nil, nil, err
	}
	if h.Kind == KindManifest {
		if entries, err = decodeManifest(plain); err != nil {
			return h, 0, nil, nil, fmt.Errorf("pack %d: manifest at offset %d: %w: %v", seq, e.Offset, ErrRecordMalformed, err)
		}
	} else if s.objectID(plain) != h.ObjectID {
		return h, 0, nil, nil, fmt.Errorf("pack %d: record at offset %d: plaintext does not hash to its id", seq, e.Offset)
	}
	return h, kind, plain, entries, nil
}

// reindexPack indexes the records of pack seq in one transaction, and adds
// to here the records whose existing row already points at them.
func (s *ObjectStore) reindexPack(ctx context.Context, seq uint64, name string, rep *ReindexReport, here *[]authRecord,
	added map[[32]byte]bool) error {
	skip := func(err error) { rep.Skipped = append(rep.Skipped, PackProblem{seq, err}) }
	r, err := OpenPackReader(filepath.Join(s.dir, name), s.storeID)
	if err != nil {
		skip(err)
		return nil
	}
	defer r.Close()
	rep.Packs++
	var placed []placedRecord
	var manifests []manifestRows
	check := func(e PackEntry) error {
		h, kind, plain, entries, err := s.verifyRecord(seq, e)
		if err != nil {
			return err
		}
		plainLen := int64(len(plain))
		if h.Kind == KindManifest {
			plainLen = 0
			for _, me := range entries {
				plainLen += int64(me.len)
			}
			manifests = append(manifests, manifestRows{id: h.ObjectID, entries: entries})
		}
		placed = append(placed, placedRecord{id: h.ObjectID, kind: kind, plainLen: plainLen, off: e.Offset,
			storedLen: int64(h.StoredLen), size: int64(len(e.Raw))})
		return nil
	}
	for _, err := range r.scan(check) {
		if err != nil {
			skip(err)
		}
	}
	// Step 1 of spec section 3: the records are durable before any row
	// references them.
	if err := failpoint.Inject("reindex-sync"); err != nil {
		return fmt.Errorf("reindex: sync pack %d: %w", seq, err)
	}
	if err := r.sync(); err != nil {
		return err
	}
	fi, err := os.Stat(filepath.Join(s.dir, name))
	if err != nil {
		return fmt.Errorf("reindex: %w", err)
	}

	tx, err := s.meta.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("reindex: %w", err)
	}
	defer tx.Rollback()
	if err := upsertPack(ctx, tx, seq, name, fi.Size(), r.Sealed()); err != nil {
		return err
	}
	for _, p := range placed {
		res, err := tx.ExecContext(ctx, `INSERT INTO objects(id, kind, plain_len, pack_id, offset, stored_len)
			VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO NOTHING`,
			p.id[:], p.kind, p.plainLen, int64(seq), p.off, p.storedLen)
		if err != nil {
			return fmt.Errorf("reindex: insert object: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("reindex: insert object: %w", err)
		}
		rep.Records++
		rep.Added += int(n)
		if n == 1 {
			added[p.id] = true
		}
		if n == 0 {
			repaired, pointsHere, err := s.repoint(ctx, tx, seq, p)
			if err != nil {
				return err
			}
			if repaired {
				rep.Repaired++
			}
			if pointsHere {
				*here = append(*here, authRecord{p.id, p.kind, seq, p.off})
			}
		}
	}
	for _, m := range manifests {
		for i, e := range m.entries {
			if _, err := tx.ExecContext(ctx, `INSERT INTO chunks(object_id, idx, chunk_id) VALUES (?, ?, ?)
				ON CONFLICT DO NOTHING`, m.id[:], i, e.id[:]); err != nil {
				return fmt.Errorf("reindex: insert chunk: %w", err)
			}
		}
	}
	if err := failpoint.Inject("reindex-commit"); err != nil {
		return fmt.Errorf("reindex: commit: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("reindex: commit: %w", err)
	}
	return nil
}

// repoint points the existing objects row of p.id at p, an intact record
// in pack seq, when the record the row points at is damaged, and reports
// whether it did, and whether the row already pointed at p. A row that
// points at p but disagrees with it on kind, plain_len or stored_len,
// which Get rejects, is repaired from p, since p authenticated (PR #41
// review): only then may a stale mark be cleared. The row's record is read
// through the committed state, so a row added earlier in tx (an intact
// record of this pack) is not found there and is kept.
func (s *ObjectStore) repoint(ctx context.Context, tx *sql.Tx, seq uint64, p placedRecord) (repaired, pointsHere bool, err error) {
	var packID, off, kind, plainLen, storedLen sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT pack_id, offset, kind, plain_len, stored_len FROM objects WHERE id = ?`,
		p.id[:]).Scan(&packID, &off, &kind, &plainLen, &storedLen); err != nil {
		return false, false, fmt.Errorf("reindex: look up object: %w", err)
	}
	if packID.Valid && off.Valid && packID.Int64 == int64(seq) && off.Int64 == p.off {
		if kind.Int64 == p.kind && plainLen.Int64 == p.plainLen && storedLen.Int64 == p.storedLen &&
			kind.Valid && plainLen.Valid && storedLen.Valid {
			return false, true, nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE objects SET kind = ?, plain_len = ?, stored_len = ? WHERE id = ?`,
			p.kind, p.plainLen, p.storedLen, p.id[:]); err != nil {
			return false, false, fmt.Errorf("reindex: repair object: %w", err)
		}
		return true, true, nil
	}
	_, _, _, err = s.getRecord(ctx, p.id, false)
	switch {
	case err == nil, errors.Is(err, ErrObjectNotFound):
		return false, false, nil
	case !damaged(err):
		return false, false, fmt.Errorf("reindex: object %x: %w", p.id, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE objects SET kind = ?, plain_len = ?, pack_id = ?, offset = ?, stored_len = ?,
		corrupt = 0 WHERE id = ?`, p.kind, p.plainLen, int64(seq), p.off, p.storedLen, p.id[:]); err != nil {
		return false, false, fmt.Errorf("reindex: repoint object: %w", err)
	}
	return true, false, nil
}

// Integrity is the store integrity summary of one workspace, for rws
// doctor.
type Integrity struct {
	Packs      int       // packs rows
	Unverified int       // packs never checked (scrubbed_at_ms NULL)
	Corrupt    int64     // objects rows with corrupt = 1
	LastCheck  time.Time // newest scrubbed_at_ms; zero if none
}

// ReadIntegrity reads the integrity summary of the workspace store in dir
// from objects.corrupt and packs.scrubbed_at_ms, which Fsck and the
// scrubber (T1.5.5) write (issue #23). It opens the database read-only:
// no database is created or migrated (SQLite may still create the -shm
// file of a WAL database), so it also reads a version 2 database that no
// daemon has migrated to version 3 yet. A missing database is an error
// matching fs.ErrNotExist.
func ReadIntegrity(ctx context.Context, dir string) (Integrity, error) {
	var in Integrity
	m, err := openMetaReadOnly(ctx, dir, rootVersion)
	if err != nil {
		return in, err
	}
	defer m.Close()
	tx, err := m.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return in, fmt.Errorf("read integrity: %w", err)
	}
	defer tx.Rollback()
	var last sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT count(*), count(*) - count(scrubbed_at_ms), max(scrubbed_at_ms) FROM packs`).
		Scan(&in.Packs, &in.Unverified, &last); err != nil {
		return in, fmt.Errorf("read integrity: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM objects WHERE corrupt <> 0`).Scan(&in.Corrupt); err != nil {
		return in, fmt.Errorf("read integrity: %w", err)
	}
	if last.Valid {
		in.LastCheck = time.UnixMilli(last.Int64)
	}
	return in, nil
}
