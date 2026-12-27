package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/zeebo/blake3"

	"github.com/henryng15/rewindspace/internal/failpoint"
)

// Object store errors, matched with errors.Is.
var (
	// ErrObjectNotFound: no objects row has the id.
	ErrObjectNotFound = errors.New("object: not found")
	// ErrObjectCorrupt: the record the objects row points to does not
	// yield the object: it cannot be read or authenticated, or it holds
	// another kind, id or length, or its plaintext does not hash to the id.
	// The record error (pack_record.go) that caused it, if any, stays
	// matchable too, so ErrRecordAuth tells tampering or a wrong key apart.
	ErrObjectCorrupt = errors.New("object: corrupt")
)

// objects.kind values (docs/02-architecture.md section 4.2). They are not
// the record kinds of section 4.1; objectKindOf and recordKindOf map them.
const (
	objectKindBlob     int64 = 0
	objectKindManifest int64 = 1
	objectKindChunk    int64 = 2
)

// objectKindOf maps a record kind to its objects.kind value.
func objectKindOf(k RecordKind) (int64, error) {
	switch k {
	case KindBlob:
		return objectKindBlob, nil
	case KindManifest:
		return objectKindManifest, nil
	case KindChunk:
		return objectKindChunk, nil
	}
	return 0, fmt.Errorf("object: record kind %d has no objects.kind", k)
}

// recordKindOf maps an objects.kind value to its record kind.
func recordKindOf(k int64) (RecordKind, error) {
	switch k {
	case objectKindBlob:
		return KindBlob, nil
	case objectKindManifest:
		return KindManifest, nil
	case objectKindChunk:
		return KindChunk, nil
	}
	return 0, fmt.Errorf("object: unknown objects.kind %d", k)
}

// ObjectStore puts and gets the content-addressed objects of one workspace:
// records in the packs of one directory, indexed by the objects and packs
// tables of its metadata database. One process owns a workspace's store
// (the daemon holds the store lock). It is safe for concurrent use: Put
// calls run one at a time, Get calls run alongside them.
//
// Each Put that stores a new object is durable on its own: append, fsync
// the pack, then one transaction (spec section 3). The group commit
// coordinator (Committer, commit.go) shares one fsync per pack and one
// transaction between many writes, through the same stage and commit.
//
// A failed pack fsync, or a failed step of a seal, breaks the pack writer
// for good (the page cache state is unknown), so every later Put returns
// that error until the store is closed and opened again; opening recovers
// the open pack.
type ObjectStore struct {
	meta    *Meta
	dir     string
	storeID [16]byte
	idHash  *blake3.Hasher // keyed with the object-id key; cloned per id
	codec   *RecordCodec

	mu      sync.Mutex
	w       *PackWriter // the newest pack: open, or sealed by its last Append; nil before the first
	nextSeq uint64      // sequence of the next pack to create
	bloom   *bloomFilter
	closed  bool
	held    map[[32]byte]int // objects GC must keep, by hold count (gc.go)
	// claimed says a restore is about to start (SetRestoreClaim, gc.go).
	claimed atomic.Pointer[func() bool]
	// pending counts, by pack, the records of batches that have not ended:
	// no row names them yet, so Compact keeps their packs.
	pending map[uint64]int
	// moveMu keeps Compact from removing a pack between a Get reading an
	// objects row and opening the pack it names (compact.go).
	moveMu sync.RWMutex
	// dirSynced: dir and its entry in its parent were synced since the
	// store opened (mkdirAllSync), so new packs skip that step.
	dirSynced bool

	// syncPack syncs a pack before its rows commit; nil is
	// (*PackWriter).Sync. Tests wrap it to check the durability order.
	syncPack func(*PackWriter) error
	// scrubSink takes the content Scrub streams; nil is io.Discard. Tests
	// sample the heap in it.
	scrubSink io.Writer
}

// PackDir is the pack directory of the workspace store directory
// workspaceDir: packs/00/ in the layout of docs/02-architecture.md
// section 4.
func PackDir(workspaceDir string) string { return filepath.Join(workspaceDir, "packs", "00") }

// OpenObjectStore opens the object store over the packs in dir and the
// objects and packs tables of meta, which stays owned by the caller. keys
// are the workspace store's derived keys (DeriveKeys).
//
// It reconciles the packs table with the pack files first: the newest open
// pack is recovered (OpenPackWriter) and takes the next appends, a pack
// with no row (every insert into it failed, or the process died first) gets
// one, and a row that still says open for a pack sealed on disk is updated.
// A row whose pack file is missing is an error matching fs.ErrNotExist,
// and a writable open pack that is not the newest pack is an error; both
// are refused before any pack is changed. Then the bloom filter is built
// from the objects table.
//
// A newest open pack with a hole in the middle is never cut: it is set
// aside as damaged (setAsideDamaged, T1.1.9) and the next Put creates a
// new open pack. So is a newest open pack with a record that is whole in
// structure but fails authentication: recovery has no key, so
// OpenObjectStore reads every record of the pack once more and
// authenticates it (authenticate, issue #88), and no damaged record is
// sealed in later. A permission or other I/O error in that pass fails the
// open. In one transaction its packs row gets the damaged name,
// every objects row whose record in it does not read back as Get reads it
// gets corrupt = 1, and so does every manifest that lists one of those as
// a chunk. A damaged pack whose row does not have the damaged name yet (a
// crash came between the rename and that transaction) is checked the
// same way.
func OpenObjectStore(ctx context.Context, meta *Meta, dir string, storeID [16]byte, keys DerivedKeys) (*ObjectStore, error) {
	s, err := readStore(meta, dir, storeID, keys)
	if err != nil {
		return nil, err
	}
	if err := s.openPacks(ctx); err != nil {
		s.Close()
		return nil, err
	}
	if err := s.rebuildBloom(ctx, 0); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// objectID is the keyed BLAKE3-256 of content (P1-FR-30).
func (s *ObjectStore) objectID(content []byte) [32]byte {
	h := s.idHash.Clone()
	h.Write(content)
	var id [32]byte
	h.Sum(id[:0])
	return id
}

// openPacks reconciles the packs table with the files in s.dir and opens
// the newest open pack for appends.
func (s *ObjectStore) openPacks(ctx context.Context) error {
	type packFile struct{ open, sealed, damaged bool }
	files := map[uint64]*packFile{}
	var newest uint64
	ents, err := os.ReadDir(s.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("object store: list packs: %w", err)
	}
	for _, e := range ents {
		seq, ext, err := parsePackFileName(e.Name())
		if err != nil {
			continue // not a pack file
		}
		f := files[seq]
		if f == nil {
			f = &packFile{}
			files[seq] = f
		}
		switch ext {
		case SealedPackExt:
			f.sealed = true
		case DamagedPackExt:
			f.damaged = true
		default:
			f.open = true
		}
		// Damaged packs count too. Compact may remove the newest pack, and
		// then its sequence is used again: no row names it by then.
		newest = max(newest, seq)
	}

	type packRow struct {
		path   string
		sealed bool
	}
	rows := map[uint64]packRow{}
	q, err := s.meta.db.QueryContext(ctx, `SELECT id, path, sealed FROM packs`)
	if err != nil {
		return fmt.Errorf("object store: read packs: %w", err)
	}
	defer q.Close()
	for q.Next() {
		var id, sealed int64
		var path string
		if err := q.Scan(&id, &path, &sealed); err != nil {
			return fmt.Errorf("object store: read packs: %w", err)
		}
		if id < 0 {
			return fmt.Errorf("object store: packs row with id %d", id)
		}
		rows[uint64(id)] = packRow{path, sealed != 0}
	}
	if err := q.Err(); err != nil {
		return fmt.Errorf("object store: read packs: %w", err)
	}
	for id, r := range rows {
		if files[id] == nil {
			return fmt.Errorf("object store: pack %d (%s) is in the index but not in %s: %w", id, r.path, s.dir, fs.ErrNotExist)
		}
	}

	// A writable open pack that is not the newest is refused before
	// recovery could cut its tail. A read-only one is a seal that stopped
	// before its rename, which OpenPackWriter finishes. A damaged pack is
	// renamed, never linked, so it has no other name.
	for seq, f := range files {
		if f.damaged && (f.open || f.sealed) {
			return fmt.Errorf("object store: pack %d has a damaged name and another name", seq)
		}
		if !f.open || f.sealed || seq == newest {
			continue
		}
		fi, err := os.Stat(filepath.Join(s.dir, PackFileName(seq, false)))
		if err != nil {
			return fmt.Errorf("object store: %w", err)
		}
		if fi.Mode().Perm()&0o200 != 0 {
			return fmt.Errorf("object store: open pack %d is not the newest pack %d", seq, newest)
		}
	}

	// Recovery and setting aside change files; the rows follow in one
	// transaction.
	type update struct {
		seq    uint64
		name   string
		size   int64
		sealed bool
		check  bool // a damaged pack whose objects are to be checked
	}
	var ups []update
	for _, seq := range slices.Sorted(maps.Keys(files)) {
		f := files[seq]
		row, hasRow := rows[seq]
		switch {
		case f.damaged:
			name := packName(seq, DamagedPackExt)
			if hasRow && row.path == name {
				continue // set aside and recorded
			}
			fi, err := os.Stat(filepath.Join(s.dir, name))
			if err != nil {
				return fmt.Errorf("object store: %w", err)
			}
			ups = append(ups, update{seq, name, fi.Size(), false, true})
		case f.open:
			// Recovers a torn tail, or finishes a seal that stopped before
			// its rename (both names on one file included).
			path := filepath.Join(s.dir, PackFileName(seq, false))
			w, err := OpenPackWriter(path, s.storeID)
			if err == nil && !w.Sealed() {
				// Recovery checks structure only, since the pack layer has
				// no key: the records are authenticated here (issue #88).
				if err = s.authenticate(w); err != nil {
					w.Close()
				}
			}
			if errors.Is(err, errPackHole) || errors.Is(err, errPackUnauthenticated) {
				// Only the newest pack gets here: an older writable one was
				// refused above.
				damaged, err := setAsideDamaged(path)
				if err != nil {
					return fmt.Errorf("object store: %w", err)
				}
				fi, err := os.Stat(damaged)
				if err != nil {
					return fmt.Errorf("object store: %w", err)
				}
				ups = append(ups, update{seq, filepath.Base(damaged), fi.Size(), false, true})
				continue
			}
			if err != nil {
				return fmt.Errorf("object store: %w", err)
			}
			if !w.Sealed() && seq != newest {
				w.Close()
				return fmt.Errorf("object store: open pack %d is not the newest pack %d", seq, newest)
			}
			if !w.Sealed() {
				s.w = w
			}
			ups = append(ups, update{seq, filepath.Base(w.Path()), w.Size(), w.Sealed(), false})
		default:
			name := PackFileName(seq, true)
			if hasRow && row.sealed && row.path == name {
				continue // a sealed pack already recorded as such
			}
			fi, err := os.Stat(filepath.Join(s.dir, name))
			if err != nil {
				return fmt.Errorf("object store: %w", err)
			}
			ups = append(ups, update{seq, name, fi.Size(), true, false})
		}
	}
	var corrupt [][32]byte
	for _, u := range ups {
		if u.check {
			ids, err := s.damagedObjects(ctx, u.seq, u.name)
			if err != nil {
				return err
			}
			corrupt = append(corrupt, ids...)
		}
	}

	tx, err := s.meta.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("object store: %w", err)
	}
	defer tx.Rollback()
	for _, u := range ups {
		if err := upsertPack(ctx, tx, u.seq, u.name, u.size, u.sealed); err != nil {
			return err
		}
	}
	for _, id := range corrupt {
		// The object, and every manifest that lists it as a chunk.
		if _, err := tx.ExecContext(ctx, `UPDATE objects SET corrupt = 1 WHERE corrupt = 0 AND
			(id = ?1 OR id IN (SELECT object_id FROM chunks WHERE chunk_id = ?1))`, id[:]); err != nil {
			return fmt.Errorf("object store: mark damaged object: %w", err)
		}
	}
	if err := failpoint.Inject("object-open-commit"); err != nil {
		return fmt.Errorf("object store: record packs: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("object store: record packs: %w", err)
	}
	s.nextSeq = newest + 1
	return nil
}

// errPackUnauthenticated: a record of the open pack the object store
// reopened fails authentication, though its structure is whole (issue
// #88). It also matches ErrPackCorrupt; the pack is set aside as damaged,
// as a pack with a hole is.
var errPackUnauthenticated = errors.New("object store: open pack record fails authentication")

// authenticate reads every record of the open pack w, which recovery has
// just checked for structure, and authenticates it with the store's AEAD
// key, as Decode does, without decompressing it: the cost is bounded by
// the pack size, not by the plaintext, and a record that authenticates was
// written with the key, so accidental damage cannot pass. The first record
// that fails is returned, matching errPackUnauthenticated and
// ErrPackCorrupt. Any other error, such as a permission or other I/O
// error, is not damage and is returned as it is. It changes nothing.
func (s *ObjectStore) authenticate(w *PackWriter) error {
	var buf []byte
	for off := int64(PackHeaderSize); off < w.size; {
		_, rec, err := readRecordAt(w.f, off, w.size)
		if err != nil && !isRecordError(err) {
			return fmt.Errorf("object store: authenticate open pack %d: %w", w.seq, err)
		}
		if err == nil {
			_, buf, err = s.codec.open(buf[:0], rec)
		}
		if err != nil {
			return fmt.Errorf("%w: %w: %s: record at offset %d: %w", ErrPackCorrupt, errPackUnauthenticated, w.path, off, err)
		}
		off += int64(len(rec))
	}
	return nil
}

// damagedObjects returns the ids of the objects rows that point into the
// damaged pack seq, the file name, and whose record does not read back as
// Get reads it (its kind, id and lengths checked against the row,
// authenticated and hashed). It reads the file by its name, not through
// the packs row, which may be missing or name the open file (PR #41
// review). A manifest's chunks are not read here. A failure to read the
// pack, such as a permission or other I/O error, is returned, not taken
// for damage, as in Fsck.
func (s *ObjectStore) damagedObjects(ctx context.Context, seq uint64, name string) ([][32]byte, error) {
	ids, rows, err := s.packObjects(ctx, seq)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	r, err := OpenPackReader(filepath.Join(s.dir, name), s.storeID)
	if ioFailure(err) {
		return nil, fmt.Errorf("object store: check damaged pack %d: %w", seq, err)
	}
	if err != nil {
		return ids, nil // no record of a pack that does not open reads back
	}
	defer r.Close()
	var bad [][32]byte
	for i, id := range ids {
		_, _, _, err := s.checkRecord(ctx, id, rows[i], false, r)
		switch {
		case err == nil:
		case damaged(err):
			bad = append(bad, id)
		default:
			return nil, fmt.Errorf("object store: check damaged pack %d: %w", seq, err)
		}
	}
	return bad, nil
}

// packObjects returns the objects rows that point into pack seq, by offset.
func (s *ObjectStore) packObjects(ctx context.Context, seq uint64) ([][32]byte, []objRow, error) {
	q, err := s.meta.db.QueryContext(ctx, `SELECT id, kind, plain_len, pack_id, offset, stored_len FROM objects
		WHERE pack_id = ? ORDER BY offset`, int64(seq))
	if err != nil {
		return nil, nil, fmt.Errorf("object store: read objects of pack %d: %w", seq, err)
	}
	defer q.Close()
	var ids [][32]byte
	var rows []objRow
	for q.Next() {
		var id []byte
		var row objRow
		if err := q.Scan(&id, &row.kind, &row.plainLen, &row.packID, &row.offset, &row.storedLen); err != nil {
			return nil, nil, fmt.Errorf("object store: read objects of pack %d: %w", seq, err)
		}
		ids = append(ids, [32]byte(padID(id)))
		rows = append(rows, row)
	}
	if err := q.Err(); err != nil {
		return nil, nil, fmt.Errorf("object store: read objects of pack %d: %w", seq, err)
	}
	return ids, rows, nil
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// upsertPack writes the packs row of pack seq: packs.id is the pack
// sequence and packs.path its file name inside the packs directory.
// live_bytes is kept; a new row starts at 0.
func upsertPack(ctx context.Context, db execer, seq uint64, path string, size int64, sealed bool) error {
	_, err := db.ExecContext(ctx, `INSERT INTO packs(id, path, size, live_bytes, sealed) VALUES (?, ?, ?, 0, ?)
		ON CONFLICT(id) DO UPDATE SET path = excluded.path, size = excluded.size, sealed = excluded.sealed`,
		int64(seq), path, size, sealed)
	if err != nil {
		return fmt.Errorf("object store: record pack %d: %w", seq, err)
	}
	return nil
}

// errStoreClosed: a write after Close.
var errStoreClosed = errors.New("object store: closed")

// Put stores content once per workspace and returns its object id, the
// keyed BLAKE3 of content. Content whose id is already in the objects
// table is not written again (P1-FR-30), unless that row is marked
// corrupt: then the content is stored again and the row repointed at the
// new record, with the mark cleared (issue #35). Content shorter than 1 MiB is one
// blob record; longer content is cut into FastCDC chunks, each stored once
// as a chunk record, plus a manifest record that lists them (P1-FR-35,
// chunk.go). New records are appended to the open pack, the pack is
// fsynced, and only then are their objects rows, the chunks rows and the
// packs rows written in one transaction, so no row ever references bytes
// that are not durable (spec section 3). If that transaction fails, the
// records stay in the pack unreferenced, which is harmless: Get does not
// see them and a later Put writes them again.
//
// Put is a group of one: it shares stage and commit with the group commit
// coordinator (commit.go), and commits at once.
//
// Put holds the whole content in memory, as Get returns it, so it is for
// small content only; the per-file size limit (P1-FR-05) is configurable
// up to 1 GiB, so it does not bound memory to the chunk size. Large files
// go through the streaming PutReader and GetWriter (T1.2.7, issue #34).
func (s *ObjectStore) Put(ctx context.Context, content []byte) ([32]byte, error) {
	id := s.objectID(content)
	s.mu.Lock()
	defer s.mu.Unlock()
	var b batch
	if err := s.stage(ctx, &b, id, content, true); err != nil {
		return [32]byte{}, err
	}
	if err := s.commit(ctx, &b); err != nil {
		return [32]byte{}, err
	}
	return id, nil
}

// PutReader stores the content that r yields until io.EOF, as Put stores
// it: the same object id and, for content not stored yet, the same
// records and rows (T1.2.7, issue #34). One case differs: when the
// content is stored already as a healthy manifest but one of its chunk
// rows is marked corrupt, PutReader, which looks each chunk up, stores
// that chunk again, while Put, which looks the whole content up first,
// writes nothing. It chunks the content as it reads (FastCDC, chunk.go) and
// appends each new chunk record before it reads on, so it holds at most
// one chunk of content, and its record, at a time, whatever the size.
//
// It reads, hashes, chunks and encodes outside the store lock, and takes
// the lock only to look ids up, to append records and to commit, so a
// large capture does not stall other writes or group commit (issue #39).
// Like Put, it commits once, at the end: the records are synced, then one
// transaction inserts every row. An error from r, which PutReader returns
// wrapped, or any other error before that leaves no objects row: the
// records appended so far stay unreferenced, as after a failed Put.
//
// Put looks the whole content up before it writes anything; PutReader
// knows the id only at the end, so it looks each chunk up as it goes. A
// chunk that is stored already is not written again, so content stored
// already costs no new record, as with Put.
func (s *ObjectStore) PutReader(ctx context.Context, r io.Reader) (_ [32]byte, err error) {
	whole := s.idHash.Clone()
	// One byte more than a chunk: FastCDC cuts within chunkMax bytes, and
	// the byte after them, or io.EOF, tells a one-chunk content from the
	// first chunk of a longer one.
	buf := make([]byte, 0, chunkMax+1)
	eof := false
	var b batch
	defer func() {
		failed := err != nil
		s.locked(ctx, func() { s.endBatch(&b, failed) })
	}()
	var entries []manifestEntry
	var total int64
	seen := map[[32]byte]bool{}
	for {
		for !eof && len(buf) < cap(buf) {
			n, err := r.Read(buf[len(buf):cap(buf)])
			buf = buf[:len(buf)+n]
			switch {
			case err == io.EOF:
				eof = true
			case err != nil:
				return [32]byte{}, fmt.Errorf("object store: read content: %w", err)
			}
		}
		if err := ctx.Err(); err != nil {
			return [32]byte{}, err
		}
		if entries == nil && eof && (len(buf) < chunkThreshold || fastcdcCut(buf) == len(buf)) {
			// The whole content is one blob, as Put stores it.
			whole.Write(buf)
			id := sumID(whole)
			if err := s.stageStreamed(ctx, &b, newRecord{id: id, kind: KindBlob, plain: buf}); err != nil {
				return [32]byte{}, err
			}
			return id, s.commitStreamed(ctx, &b)
		}
		if len(buf) == 0 {
			break
		}
		c := buf[:fastcdcCut(buf)]
		whole.Write(c)
		cid := s.objectID(c)
		entries = append(entries, manifestEntry{id: cid, len: len(c)})
		total += int64(len(c))
		if !seen[cid] {
			seen[cid] = true
			if err := s.stageStreamed(ctx, &b, newRecord{id: cid, kind: KindChunk, plain: c}); err != nil {
				return [32]byte{}, err
			}
		}
		buf = buf[:copy(buf, buf[len(c):])]
	}
	id := sumID(whole)
	placed := len(b.placed)
	if err := s.stageStreamed(ctx, &b, newRecord{id: id, kind: KindManifest, plain: encodeManifest(entries), objLen: total}); err != nil {
		return [32]byte{}, err
	}
	if len(b.placed) > placed {
		b.manifests = append(b.manifests, manifestRows{id: id, entries: entries})
	}
	return id, s.commitStreamed(ctx, &b)
}

// sumID is the id that h, a clone of s.idHash, has hashed.
func sumID(h *blake3.Hasher) [32]byte {
	var id [32]byte
	h.Sum(id[:0])
	return id
}

// stageStreamed adds r to b, as stage does, unless the objects table or b
// already has its id: a row marked corrupt does not count, and the new
// record replaces it. It takes s.mu (locked) to look the id up and to
// append, and encodes r outside it. Between the two another writer may
// store the same id; the record appended here then stays unreferenced, as
// after a bloom filter miss (insert).
func (s *ObjectStore) stageStreamed(ctx context.Context, b *batch, r newRecord) error {
	if b.ids[r.id] {
		return nil
	}
	known, corrupt, err := false, false, errStoreClosed
	s.locked(ctx, func() {
		if s.closed {
			return
		}
		// A chunk is held until b commits, which puts it in the manifest's
		// chunks rows; a whole content until its caller releases it.
		s.hold(r.id)
		if r.kind == KindChunk {
			b.holds = append(b.holds, r.id)
		} else {
			b.kept = append(b.kept, r.id)
		}
		known, corrupt, err = s.lookup(ctx, r.id)
	})
	if err != nil || known && !corrupt {
		return err
	}
	r.replace = corrupt
	e, err := s.encode(r)
	if err != nil {
		return err
	}
	s.locked(ctx, func() {
		if s.closed {
			err = errStoreClosed
			return
		}
		var p placedRecord
		if p, err = s.appendEncoded(ctx, e); err != nil {
			return
		}
		if b.ids == nil {
			b.ids = map[[32]byte]bool{}
		}
		b.ids[p.id] = true
		s.addPlaced(b, p)
	})
	return err
}

// lockRunnerKey is the context key of WithLockRunner.
type lockRunnerKey struct{}

// WithLockRunner returns a context under which PutReader runs each part
// that holds the store lock through run, which must call the function it
// gets once and return when it has returned. Reading and encoding the
// content stay on the caller's thread. The daemon hands those parts to a
// thread at the normal priority while an ingest read runs at low priority
// (T1.5.4), so a writer waiting for the lock never waits for a starved
// thread.
func WithLockRunner(ctx context.Context, run func(func())) context.Context {
	return context.WithValue(ctx, lockRunnerKey{}, run)
}

// locked runs f holding s.mu, through the lock runner of ctx if it has
// one.
func (s *ObjectStore) locked(ctx context.Context, f func()) {
	g := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		f()
	}
	if run, ok := ctx.Value(lockRunnerKey{}).(func(func())); ok {
		run(g)
		return
	}
	g()
}

// commitStreamed commits b, taking s.mu (locked).
func (s *ObjectStore) commitStreamed(ctx context.Context, b *batch) (err error) {
	s.locked(ctx, func() { err = s.commit(ctx, b) })
	return err
}

// batch holds what commits together: the records appended for one or
// more writes, waiting for their rows, the chunks rows of their manifests
// and the versions rows of the group commit coordinator.
type batch struct {
	placed    []placedRecord
	manifests []manifestRows
	versions  []batchVersion
	confirms  []int64           // versions rows whose young mark is cleared
	ids       map[[32]byte]bool // ids in placed: a batch stores an id once
	// holds are the holds (gc.go) that end with the batch, committed or
	// not: its chunks, and the contents its own versions rows reference.
	// kept are those of the contents its callers were given, which stay
	// with them when it commits.
	holds, kept [][32]byte
}

// manifestRows are the chunks rows of manifest id.
type manifestRows struct {
	id      [32]byte
	entries []manifestEntry
}

// batchVersion is a versions row waiting for its transaction.
type batchVersion struct {
	v      Version
	obj    [32]byte
	hasObj bool  // object_id is obj, else NULL
	rowID  int64 // set by insert
}

// stage appends the records of content, whose id is id, to the open pack
// and adds them to b, unless the objects table or b already has id. A row
// with corrupt = 1 does not count: the content is stored again and the
// row is pointed at the new record when b commits. It
// does not sync. On error b stores nothing more: any record already appended
// for content stays unreferenced. id is held for this write (gc.go), for
// the caller when keep, else until b ends. The caller holds s.mu.
func (s *ObjectStore) stage(ctx context.Context, b *batch, id [32]byte, content []byte, keep bool) (err error) {
	if s.closed {
		return errStoreClosed
	}
	s.hold(id)
	defer func() {
		switch {
		case err != nil:
			s.release(id)
		case keep:
			b.kept = append(b.kept, id)
		default:
			b.holds = append(b.holds, id)
		}
	}()
	if b.ids[id] {
		return nil
	}
	known, corrupt, err := s.lookup(ctx, id)
	if err != nil || known && !corrupt {
		return err
	}
	recs := []newRecord{{id: id, kind: KindBlob, plain: content}}
	var entries []manifestEntry
	if len(content) >= chunkThreshold {
		if recs, entries, err = s.chunkRecords(ctx, b, id, content); err != nil {
			return err
		}
	}
	// Chunks stored already are needed until the manifest's rows commit.
	for _, e := range entries {
		s.hold(e.id)
		b.holds = append(b.holds, e.id)
	}
	// The last record is id's own: a blob or the manifest. A row marked
	// corrupt is not a dedup hit; the new record replaces it (issue #35).
	recs[len(recs)-1].replace = corrupt
	placed, err := s.place(ctx, recs)
	if err != nil {
		return err
	}
	if b.ids == nil {
		b.ids = map[[32]byte]bool{}
	}
	for _, p := range placed {
		b.ids[p.id] = true
	}
	s.addPlaced(b, placed...)
	if len(entries) > 0 {
		b.manifests = append(b.manifests, manifestRows{id: id, entries: entries})
	}
	return nil
}

// addPlaced adds appended records to b. The caller holds s.mu; endBatch
// takes them off s.pending.
func (s *ObjectStore) addPlaced(b *batch, placed ...placedRecord) {
	if s.pending == nil {
		s.pending = map[uint64]int{}
	}
	for _, p := range placed {
		s.pending[p.w.Seq()]++
	}
	b.placed = append(b.placed, placed...)
}

// commit makes b durable in the order of spec section 3: it syncs every
// pack that b's records went to, once each, then inserts all of b's rows
// in one transaction. A pack that a rollover sealed was synced by its seal
// (Sync does nothing then), and a new pack's header and directory entry
// were synced when it was created (step 2). An empty batch commits
// nothing. The caller holds s.mu.
func (s *ObjectStore) commit(ctx context.Context, b *batch) (err error) {
	defer func() { s.endBatch(b, err != nil) }()
	if len(b.placed) == 0 && len(b.versions) == 0 && len(b.confirms) == 0 {
		return nil
	}
	if s.closed {
		return errStoreClosed
	}
	sync := (*PackWriter).Sync
	if s.syncPack != nil {
		sync = s.syncPack
	}
	// Step 1: the records are durable before anything references them.
	synced := map[*PackWriter]bool{}
	for _, p := range b.placed {
		if synced[p.w] {
			continue
		}
		synced[p.w] = true
		if err := sync(p.w); err != nil {
			return err
		}
	}
	// Step 3.
	if err := s.insert(ctx, b); err != nil {
		return err
	}
	if s.bloom.full() {
		// The filter keeps no false negatives when full, only more false
		// positives, so a failed rebuild keeps it and is tried again on
		// the next commit.
		_ = s.rebuildBloom(ctx, 2*s.bloom.capacity)
	}
	return nil
}

// newRecord is an object for place to store.
type newRecord struct {
	id    [32]byte
	kind  RecordKind
	plain []byte // the record plaintext
	// objLen is the objects.plain_len of a manifest: the length of the
	// whole content, not of the manifest. Other kinds use len(plain).
	objLen int64
	// replace: id has an objects row marked corrupt, which the new
	// record replaces.
	replace bool
}

// placedRecord is a record appended to a pack, waiting for its row.
type placedRecord struct {
	id        [32]byte
	kind      int64 // objects.kind
	plainLen  int64 // objects.plain_len
	w         *PackWriter
	off       int64
	storedLen int64
	size      int64 // whole record bytes, for packs.live_bytes
	replace   bool  // newRecord.replace
}

// place encodes recs and appends them to the open pack, without syncing.
// The caller holds s.mu.
func (s *ObjectStore) place(ctx context.Context, recs []newRecord) ([]placedRecord, error) {
	placed := make([]placedRecord, 0, len(recs))
	for _, r := range recs {
		e, err := s.encode(r)
		if err != nil {
			return nil, err
		}
		p, err := s.appendEncoded(ctx, e)
		if err != nil {
			return nil, err
		}
		placed = append(placed, p)
	}
	return placed, nil
}

// encodedRecord is a record for appendEncoded: its bytes and its row's
// fields, without a pack location yet.
type encodedRecord struct {
	rec []byte
	p   placedRecord
}

// encode encodes r. It needs no lock.
func (s *ObjectStore) encode(r newRecord) (encodedRecord, error) {
	kind, err := objectKindOf(r.kind)
	if err != nil {
		return encodedRecord{}, err
	}
	plainLen := int64(len(r.plain))
	if r.kind == KindManifest {
		plainLen = r.objLen
	}
	rec, err := s.codec.Encode(r.kind, r.id, r.plain)
	if err != nil {
		return encodedRecord{}, err
	}
	h, err := ParseRecordHeader(rec)
	if err != nil {
		return encodedRecord{}, err
	}
	return encodedRecord{rec: rec, p: placedRecord{id: r.id, kind: kind, plainLen: plainLen,
		storedLen: int64(h.StoredLen), size: int64(len(rec)), replace: r.replace}}, nil
}

// appendEncoded appends e to the open pack, without syncing, and returns
// it placed. The caller holds s.mu.
func (s *ObjectStore) appendEncoded(ctx context.Context, e encodedRecord) (placedRecord, error) {
	w, off, err := s.append(ctx, e.rec)
	if err != nil {
		return placedRecord{}, err
	}
	p := e.p
	p.w, p.off = w, off
	return p, nil
}

// lookup reports whether the objects table has id and whether that row is
// marked corrupt. The bloom filter answers most new ids without a query;
// its false positives cost one lookup.
func (s *ObjectStore) lookup(ctx context.Context, id [32]byte) (known, corrupt bool, err error) {
	if !s.bloom.mayContain(id) {
		return false, false, nil
	}
	err = s.meta.db.QueryRowContext(ctx, `SELECT corrupt <> 0 FROM objects WHERE id = ?`, id[:]).Scan(&corrupt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, false, nil
	case err != nil:
		return false, false, fmt.Errorf("object store: look up object: %w", err)
	}
	return true, corrupt, nil
}

// append writes rec to the open pack, rolling over to a new pack when the
// open one is full, and returns the pack and the record's offset. It does
// not sync.
func (s *ObjectStore) append(ctx context.Context, rec []byte) (*PackWriter, int64, error) {
	for range 2 {
		w, err := s.openPack(ctx)
		if err != nil {
			return nil, 0, err
		}
		off, _, err := w.Append(rec)
		if errors.Is(err, ErrPackFull) {
			continue // Append sealed w; openPack records it and creates the next
		}
		if err != nil {
			return nil, 0, err
		}
		return w, off, nil
	}
	// An empty pack takes a record of any size, so this is a bug.
	return nil, 0, errors.New("object store: a new pack refused a record")
}

// openPack returns the pack that takes appends. When the newest pack is
// sealed, its row is updated first, then the next pack is created; a
// failed update is retried on the next call, so at most the newest sealed
// pack can have a stale row (OpenObjectStore repairs it after a crash).
func (s *ObjectStore) openPack(ctx context.Context) (*PackWriter, error) {
	if s.w != nil && !s.w.Sealed() {
		return s.w, nil
	}
	if s.w != nil {
		if err := failpoint.Inject("object-rollover"); err != nil {
			return nil, fmt.Errorf("object store: record pack %d: %w", s.w.Seq(), err)
		}
		if err := upsertPack(ctx, s.meta.db, s.w.Seq(), filepath.Base(s.w.Path()), s.w.Size(), true); err != nil {
			return nil, err
		}
		s.w = nil
	}
	// The pack directory may exist from an earlier open, or an earlier
	// call, whose parent sync failed: its entry is synced once per open
	// before the first pack goes in (issue #42).
	if !s.dirSynced {
		if err := mkdirAllSync(s.dir); err != nil {
			return nil, fmt.Errorf("object store: %w", err)
		}
		s.dirSynced = true
	}
	w, err := createPack(s.dir, s.storeID, s.nextSeq)
	if err != nil {
		return nil, fmt.Errorf("object store: %w", err)
	}
	s.w = w
	s.nextSeq++
	return w, nil
}

// insert commits, in one transaction, the objects rows of b's records,
// the packs rows of their packs, the chunks rows of b's manifests and b's
// versions rows, whose ids it sets. An id that already has a row (one the
// bloom filter did not know) keeps it: its new record stays unreferenced,
// like the record of a failed transaction. A row marked corrupt is
// replaced instead (replaceCorrupt).
func (s *ObjectStore) insert(ctx context.Context, b *batch) error {
	tx, err := s.meta.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("object store: %w", err)
	}
	defer tx.Rollback()
	var packs []*PackWriter
	live := map[*PackWriter]int64{}
	for _, p := range b.placed {
		var n int64
		if p.replace {
			if n, err = replaceCorrupt(ctx, tx, p); err != nil {
				return err
			}
		}
		if n == 0 {
			res, err := tx.ExecContext(ctx, `INSERT INTO objects(id, kind, plain_len, pack_id, offset, stored_len)
				VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO NOTHING`,
				p.id[:], p.kind, p.plainLen, int64(p.w.Seq()), p.off, p.storedLen)
			if err != nil {
				return fmt.Errorf("object store: insert object: %w", err)
			}
			if n, err = res.RowsAffected(); err != nil {
				return fmt.Errorf("object store: insert object: %w", err)
			}
		}
		if _, ok := live[p.w]; !ok {
			packs = append(packs, p.w)
		}
		live[p.w] += n * p.size
	}
	for _, w := range packs {
		if err := addPackBytes(ctx, tx, w, live[w]); err != nil {
			return err
		}
	}
	for _, m := range b.manifests {
		for i, e := range m.entries {
			if _, err := tx.ExecContext(ctx, `INSERT INTO chunks(object_id, idx, chunk_id) VALUES (?, ?, ?)
				ON CONFLICT DO NOTHING`, m.id[:], i, e.id[:]); err != nil {
				return fmt.Errorf("object store: insert chunk: %w", err)
			}
		}
	}
	for i := range b.versions {
		bv := &b.versions[i]
		var obj any // NULL for a version without an object
		if bv.hasObj {
			obj = bv.obj[:]
			var stored bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM objects WHERE id = ?)`, obj).Scan(&stored); err != nil {
				return fmt.Errorf("object store: look up object: %w", err)
			}
			if !stored {
				return fmt.Errorf("%w: %x", errObjectGone, bv.obj)
			}
		}
		if err := insertVersion(ctx, tx, bv, obj); err != nil {
			return err
		}
	}
	for _, id := range b.confirms {
		if _, err := tx.ExecContext(ctx, `UPDATE versions SET young = 0 WHERE id = ?`, id); err != nil {
			return fmt.Errorf("object store: confirm version %d: %w", id, err)
		}
	}
	// The ids go into the filter before the commit: a commit that returns
	// an error may still have committed, and a filter that missed those
	// rows would make the next Put of the same content append it again.
	// An id whose commit did fail is a false positive, which costs one
	// lookup.
	for _, p := range b.placed {
		s.bloom.add(p.id)
	}
	if err := failpoint.Inject("object-commit"); err != nil {
		return fmt.Errorf("object store: commit: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("object store: commit: %w", err)
	}
	return nil
}

// addPackBytes writes the packs row of w, adding n to its live_bytes.
func addPackBytes(ctx context.Context, tx *sql.Tx, w *PackWriter, n int64) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO packs(id, path, size, live_bytes, sealed) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET size = excluded.size, live_bytes = live_bytes + excluded.live_bytes`,
		int64(w.Seq()), filepath.Base(w.Path()), w.Size(), n, w.Sealed()); err != nil {
		return fmt.Errorf("object store: record pack %d: %w", w.Seq(), err)
	}
	return nil
}

// replaceCorrupt points the objects row of p.id at p if that row is
// marked corrupt, clears the mark, and takes the old record out of its
// pack's live_bytes. It returns 1 if it replaced the row, 0 if the row is
// gone or no longer marked.
func replaceCorrupt(ctx context.Context, tx *sql.Tx, p placedRecord) (int64, error) {
	var oldPack, oldStored sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT pack_id, stored_len FROM objects WHERE id = ? AND corrupt <> 0`, p.id[:]).
		Scan(&oldPack, &oldStored)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return 0, nil
	case err != nil:
		return 0, fmt.Errorf("object store: look up corrupt object: %w", err)
	}
	if oldPack.Valid && oldStored.Valid {
		if _, err := tx.ExecContext(ctx, `UPDATE packs SET live_bytes = max(live_bytes - ?, 0) WHERE id = ?`,
			oldStored.Int64+RecordHeaderSize+RecordTagSize, oldPack.Int64); err != nil {
			return 0, fmt.Errorf("object store: record pack %d: %w", oldPack.Int64, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE objects SET kind = ?, plain_len = ?, pack_id = ?, offset = ?, stored_len = ?,
		corrupt = 0 WHERE id = ?`, p.kind, p.plainLen, int64(p.w.Seq()), p.off, p.storedLen, p.id[:]); err != nil {
		return 0, fmt.Errorf("object store: replace corrupt object: %w", err)
	}
	return 1, nil
}

// insertVersion inserts bv's versions row with object_id obj and sets its
// row id. versions is keyed by UNIQUE(path_id, seq), so the same row
// submitted again, as after a COMMIT that returned an error but did
// commit, adds nothing and gets the id of the row that is there. A row
// with the same path and seq but other fields is a caller error.
func insertVersion(ctx context.Context, tx *sql.Tx, bv *batchVersion, obj any) error {
	if bv.v.PathID == 0 && bv.v.Rel != "" {
		id, err := pathID(ctx, tx, bv.v.Rel, bv.v.Seq)
		if err != nil {
			return fmt.Errorf("object store: %w", err)
		}
		bv.v.PathID = id
	}
	v := bv.v
	args := []any{v.PathID, v.Seq, v.Kind, obj, v.Size, v.Mode, v.MtimeNS, v.CtimeNS, v.Inode, v.CapturedAtMS, v.EventID, v.ActionID, v.RestoreID}
	res, err := tx.ExecContext(ctx, `INSERT INTO versions(path_id, seq, kind, object_id, size, mode, mtime_ns,
		ctime_ns, inode, captured_at_ms, event_id, action_id, restore_id, young, no_event) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(path_id, seq) DO NOTHING`, append(slices.Clip(args), v.Young, v.NoEvent)...)
	if err != nil {
		return fmt.Errorf("object store: insert version: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("object store: insert version: %w", err)
	}
	if n == 1 {
		if bv.rowID, err = res.LastInsertId(); err != nil {
			return fmt.Errorf("object store: insert version: %w", err)
		}
		return nil
	}
	err = tx.QueryRowContext(ctx, `SELECT id FROM versions WHERE path_id = ? AND seq = ? AND kind = ? AND object_id IS ?
		AND size IS ? AND mode IS ? AND mtime_ns IS ? AND ctime_ns IS ? AND inode IS ? AND captured_at_ms = ? AND event_id IS ? AND action_id IS ? AND restore_id IS ?`,
		args...).Scan(&bv.rowID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("object store: path %d already has a version with seq %d and other fields", v.PathID, v.Seq)
	case err != nil:
		return fmt.Errorf("object store: look up version: %w", err)
	}
	return nil
}

// Get returns the content of object id. It reads the record its objects
// row points to, authenticates and decodes it, and checks that the record
// matches the row (kind, id, lengths) and that the keyed BLAKE3 of the
// plaintext is id. A manifest is reassembled from its chunks, each read
// and checked the same way, and the whole content is checked against id.
// Any mismatch, a missing chunk, and any failure to open the pack or to
// read or decode a record is ErrObjectCorrupt; the cause, such as
// fs.ErrNotExist, ErrPackHeader or ErrRecordAuth, stays matchable. Only an
// id with no row is ErrObjectNotFound: a manifest whose chunk has no row
// is ErrObjectCorrupt and does not match it.
func (s *ObjectStore) Get(ctx context.Context, id [32]byte) ([]byte, error) {
	return s.get(ctx, id)
}

// GetWriter writes the content of object id to w, checked as Get checks
// it, without holding it whole (T1.2.7, issue #34): a blob is written
// once it is checked, a manifest chunk by chunk, each chunk once it is
// read and checked, and the whole content is checked against id after the
// last chunk. It returns the errors of Get, and an error of w as w
// returned it. After an error the bytes already written are not the
// object: a later chunk may be damaged, or the whole content may not hash
// to id, so the caller discards them.
func (s *ObjectStore) GetWriter(ctx context.Context, id [32]byte, w io.Writer) error {
	return s.each(ctx, id, func(p []byte, _ int64) error {
		_, err := w.Write(p)
		return err
	})
}

// get is Get. It allocates the plain length of chunked content once, at
// the first chunk, so Get and Fsck hold the object and nothing more.
func (s *ObjectStore) get(ctx context.Context, id [32]byte) ([]byte, error) {
	var out []byte
	err := s.each(ctx, id, func(p []byte, plainLen int64) error {
		switch {
		case int64(len(p)) == plainLen && out == nil:
			out = p // a blob, or the only chunk; each hands over fresh bytes
		case out == nil:
			out = append(make([]byte, 0, plainLen), p...)
		default:
			out = append(out, p...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// each passes the content of object id to emit, as Get checks it: a blob
// in one call, a manifest one chunk at a time, each chunk once it is read
// and checked. The whole content is checked against id after the last
// chunk, so an error may come after emit took bytes that are not the
// object. Each call of emit gets bytes of its own, and the plain length
// of the whole object as its objects row gives it. A chunk of a manifest
// must be a blob or chunk object: FastCDC never cuts a chunk equal to
// content it cuts into more than one chunk (chunk.go), so a manifest
// there is corruption.
func (s *ObjectStore) each(ctx context.Context, id [32]byte, emit func(p []byte, plainLen int64) error) error {
	kind, plainLen, plain, err := s.getRecord(ctx, id, false)
	if err != nil {
		return err
	}
	if kind != KindManifest {
		return emit(plain, plainLen)
	}
	corrupt := func(format string, args ...any) error {
		return fmt.Errorf("%w: object %x: %s", ErrObjectCorrupt, id, fmt.Sprintf(format, args...))
	}
	entries, err := decodeManifest(plain)
	if err != nil {
		return corrupt("%v", err)
	}
	var total int64
	for _, e := range entries {
		total += int64(e.len)
	}
	if total != plainLen {
		return corrupt("manifest chunks hold %d bytes, objects row says %d", total, plainLen)
	}
	whole := s.idHash.Clone()
	for i, e := range entries {
		_, _, c, err := s.getRecord(ctx, e.id, true)
		if errors.Is(err, ErrObjectNotFound) {
			// A known id with a missing chunk is damaged, not unknown: it
			// must not match ErrObjectNotFound.
			return &chunkError{e, corrupt("chunk %d: %v", i, err)}
		}
		if errors.Is(err, ErrObjectCorrupt) {
			return &chunkError{e, fmt.Errorf("%w: object %x: chunk %d: %w", ErrObjectCorrupt, id, i, err)}
		}
		if err != nil {
			// A failed lookup or a cancelled ctx, not damage.
			return &chunkError{e, fmt.Errorf("object %x: chunk %d: %w", id, i, err)}
		}
		if len(c) != e.len {
			return &chunkError{e, corrupt("chunk %d has %d bytes, manifest says %d", i, len(c), e.len)}
		}
		whole.Write(c)
		if err := emit(c, plainLen); err != nil {
			return err
		}
	}
	if sumID(whole) != id {
		return corrupt("reassembled content does not hash to the id")
	}
	return nil
}

// chunkError is the failure of one chunk of a manifest: Scrub reads that
// chunk again.
type chunkError struct {
	chunk manifestEntry
	err   error
}

func (e *chunkError) Error() string { return e.err.Error() }
func (e *chunkError) Unwrap() error { return e.err }

// getRecord reads and checks the record that id's objects row points to,
// as get does, and returns its kind, the row's plain_len and the record
// plaintext. A manifest is not reassembled: its chunks are not read.
func (s *ObjectStore) getRecord(ctx context.Context, id [32]byte, inManifest bool) (RecordKind, int64, []byte, error) {
	s.moveMu.RLock()
	defer s.moveMu.RUnlock()
	var row objRow
	err := s.meta.db.QueryRowContext(ctx, `SELECT kind, plain_len, pack_id, offset, stored_len FROM objects WHERE id = ?`,
		id[:]).Scan(&row.kind, &row.plainLen, &row.packID, &row.offset, &row.storedLen)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return 0, 0, nil, fmt.Errorf("%w: %x", ErrObjectNotFound, id)
	case err != nil:
		return 0, 0, nil, fmt.Errorf("object store: look up object: %w", err)
	}
	return s.checkRecord(ctx, id, row, inManifest, nil)
}

// objRow is the location and lengths of an objects row.
type objRow struct {
	kind, plainLen            int64
	packID, offset, storedLen sql.NullInt64
}

// checkRecord reads and checks the record that row, the objects row of
// id, points to, as getRecord does. It reads from r when r is not nil,
// else from the pack the packs row names.
func (s *ObjectStore) checkRecord(ctx context.Context, id [32]byte, row objRow, inManifest bool, r *PackReader) (RecordKind, int64, []byte, error) {
	kind, plainLen, packID, offset, storedLen := row.kind, row.plainLen, row.packID, row.offset, row.storedLen
	corrupt := func(format string, args ...any) error {
		return fmt.Errorf("%w: object %x: %s", ErrObjectCorrupt, id, fmt.Sprintf(format, args...))
	}
	if !packID.Valid || !offset.Valid || !storedLen.Valid || packID.Int64 < 0 {
		return 0, 0, nil, corrupt("objects row has no pack location")
	}
	wantKind, err := recordKindOf(kind)
	if err != nil {
		return 0, 0, nil, corrupt("%v", err)
	}
	if wantKind == KindManifest && inManifest {
		return 0, 0, nil, corrupt("a manifest lists it as a chunk, but it is a manifest")
	}
	if r == nil {
		if r, err = s.openReader(ctx, uint64(packID.Int64)); err != nil {
			return 0, 0, nil, fmt.Errorf("object %x: %w", id, err)
		}
		defer r.Close()
	}
	rec, err := r.ReadRecord(offset.Int64)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("%w: object %x in pack %d at offset %d: %w", ErrObjectCorrupt, id, packID.Int64, offset.Int64, err)
	}
	h, plain, err := s.codec.Decode(rec)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("%w: object %x in pack %d at offset %d: %w", ErrObjectCorrupt, id, packID.Int64, offset.Int64, err)
	}
	switch {
	case h.Kind != wantKind:
		return 0, 0, nil, corrupt("record kind %d, objects row says %d", h.Kind, kind)
	case h.ObjectID != id:
		return 0, 0, nil, corrupt("record holds object %x", h.ObjectID)
	case int64(h.StoredLen) != storedLen.Int64:
		return 0, 0, nil, corrupt("record stored_len %d, objects row says %d", h.StoredLen, storedLen.Int64)
	case wantKind == KindManifest:
		return KindManifest, plainLen, plain, nil
	case h.PlainLen != uint64(plainLen):
		return 0, 0, nil, corrupt("record plain_len %d, objects row says %d", h.PlainLen, plainLen)
	case s.objectID(plain) != id:
		return 0, 0, nil, corrupt("plaintext does not hash to the id")
	}
	return wantKind, plainLen, plain, nil
}

// openReader opens pack seq by its packs row. It takes no lock: a pack is
// renamed from its open name to its sealed or its damaged name once, and
// never back, so when the open name is gone those are tried. A pack that
// cannot be opened (missing, bad header, another store) is
// ErrObjectCorrupt.
func (s *ObjectStore) openReader(ctx context.Context, seq uint64) (*PackReader, error) {
	var name string
	err := s.meta.db.QueryRowContext(ctx, `SELECT path FROM packs WHERE id = ?`, int64(seq)).Scan(&name)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, fmt.Errorf("%w: objects row names pack %d, which has no packs row", ErrObjectCorrupt, seq)
	case err != nil:
		return nil, fmt.Errorf("object store: look up pack %d: %w", seq, err)
	}
	if name != PackFileName(seq, true) && name != PackFileName(seq, false) && name != packName(seq, DamagedPackExt) {
		return nil, fmt.Errorf("%w: packs row %d has path %q", ErrObjectCorrupt, seq, name)
	}
	r, err := OpenPackReader(filepath.Join(s.dir, name), s.storeID)
	for _, ext := range []string{SealedPackExt, DamagedPackExt} {
		if !errors.Is(err, fs.ErrNotExist) || !strings.HasSuffix(name, OpenPackExt) {
			break
		}
		r, err = OpenPackReader(filepath.Join(s.dir, packName(seq, ext)), s.storeID)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: pack %d: %w", ErrObjectCorrupt, seq, err)
	}
	return r, nil
}

// Close closes the open pack without sealing it; the next OpenObjectStore
// appends to it again. It does not close the metadata database.
func (s *ObjectStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.w == nil {
		return nil
	}
	err := s.w.Close()
	s.w = nil
	return err
}

// rebuildBloom replaces the bloom filter with one built from the objects
// table, sized for twice the objects there and at least minCapacity, so it
// fills up only after the store doubles.
func (s *ObjectStore) rebuildBloom(ctx context.Context, minCapacity int) error {
	var n int
	if err := s.meta.db.QueryRowContext(ctx, `SELECT count(*) FROM objects`).Scan(&n); err != nil {
		return fmt.Errorf("object store: count objects: %w", err)
	}
	b := newBloomFilter(max(2*n, minCapacity, bloomMinCapacity))
	rows, err := s.meta.db.QueryContext(ctx, `SELECT id FROM objects`)
	if err != nil {
		return fmt.Errorf("object store: read object ids: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id []byte
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("object store: read object ids: %w", err)
		}
		if len(id) != 32 {
			return fmt.Errorf("object store: objects row with a %d-byte id", len(id))
		}
		b.add([32]byte(id))
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("object store: read object ids: %w", err)
	}
	s.bloom = b
	return nil
}

// Bloom filter parameters: 10 bits and 7 probes per id give about 0.8%
// false positives at capacity.
const (
	bloomBitsPerID   = 10
	bloomProbes      = 7
	bloomMinCapacity = 1024
)

// bloomFilter is a set of object ids with false positives but no false
// negatives. It is not safe for concurrent use.
type bloomFilter struct {
	bits     []uint64
	m        uint64 // number of bits
	n        int    // ids added
	capacity int
}

// newBloomFilter returns an empty filter sized for capacity ids.
func newBloomFilter(capacity int) *bloomFilter {
	capacity = max(capacity, 1)
	words := (uint64(capacity)*bloomBitsPerID + 63) / 64
	return &bloomFilter{bits: make([]uint64, words), m: words * 64, capacity: capacity}
}

// probes returns the two hashes of id that the probe positions combine
// (double hashing). Object ids are keyed BLAKE3 outputs, already uniform,
// so their bytes are used directly; h2 is odd so the probes differ.
func probes(id [32]byte) (h1, h2 uint64) {
	return binary.LittleEndian.Uint64(id[0:8]), binary.LittleEndian.Uint64(id[8:16]) | 1
}

func (b *bloomFilter) add(id [32]byte) {
	h1, h2 := probes(id)
	for i := range uint64(bloomProbes) {
		p := (h1 + i*h2) % b.m
		b.bits[p/64] |= 1 << (p % 64)
	}
	b.n++
}

func (b *bloomFilter) mayContain(id [32]byte) bool {
	h1, h2 := probes(id)
	for i := range uint64(bloomProbes) {
		p := (h1 + i*h2) % b.m
		if b.bits[p/64]&(1<<(p%64)) == 0 {
			return false
		}
	}
	return true
}

// full reports whether more ids were added than the filter is sized for.
func (b *bloomFilter) full() bool { return b.n > b.capacity }
