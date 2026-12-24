package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/zeebo/blake3"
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
)

// objectKindOf maps a record kind to its objects.kind value. Chunk records
// get theirs with chunking (T1.1.5).
func objectKindOf(k RecordKind) (int64, error) {
	switch k {
	case KindBlob:
		return objectKindBlob, nil
	case KindManifest:
		return objectKindManifest, nil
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
// the pack, then one transaction (spec section 3). Group commit, which
// shares one fsync and one transaction between many objects, is T1.1.6.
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
}

// OpenObjectStore opens the object store over the packs in dir and the
// objects and packs tables of meta, which stays owned by the caller. keys
// are the workspace store's derived keys (DeriveKeys).
//
// It reconciles the packs table with the pack files first: the newest open
// pack is recovered (OpenPackWriter) and takes the next appends, a pack
// with no row (every insert into it failed, or the process died first) gets
// one, and a row that still says open for a pack sealed on disk is updated.
// A row whose pack file is missing is an error matching fs.ErrNotExist, and
// an open pack that is not the newest pack is an error; neither is
// repaired. Then the bloom filter is built from the objects table.
func OpenObjectStore(ctx context.Context, meta *Meta, dir string, storeID [16]byte, keys DerivedKeys) (*ObjectStore, error) {
	codec, err := NewRecordCodec(keys.AEAD[:])
	if err != nil {
		return nil, err
	}
	idHash, err := blake3.NewKeyed(keys.ObjectID[:])
	if err != nil {
		return nil, fmt.Errorf("object id key: %w", err)
	}
	s := &ObjectStore{meta: meta, dir: dir, storeID: storeID, idHash: idHash, codec: codec}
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
	type packFile struct{ open, sealed bool }
	files := map[uint64]*packFile{}
	var newest uint64
	ents, err := os.ReadDir(s.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("object store: list packs: %w", err)
	}
	for _, e := range ents {
		seq, sealed, err := parsePackName(e.Name())
		if err != nil {
			continue // not a pack file
		}
		f := files[seq]
		if f == nil {
			f = &packFile{}
			files[seq] = f
		}
		if sealed {
			f.sealed = true
		} else {
			f.open = true
		}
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

	tx, err := s.meta.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("object store: %w", err)
	}
	defer tx.Rollback()
	seqs := make([]uint64, 0, len(files))
	for seq := range files {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs)
	for _, seq := range seqs {
		f := files[seq]
		sealed := !f.open
		var size int64
		if f.open {
			// Recovers a torn tail, or finishes a seal that stopped before
			// its rename (both names on one file included).
			w, err := OpenPackWriter(filepath.Join(s.dir, PackFileName(seq, false)), s.storeID)
			if err != nil {
				return fmt.Errorf("object store: %w", err)
			}
			if !w.Sealed() && seq != newest {
				w.Close()
				return fmt.Errorf("object store: open pack %d is not the newest pack %d", seq, newest)
			}
			sealed, size = w.Sealed(), w.Size()
			if !sealed {
				s.w = w
			}
		} else {
			fi, err := os.Stat(filepath.Join(s.dir, PackFileName(seq, true)))
			if err != nil {
				return fmt.Errorf("object store: %w", err)
			}
			size = fi.Size()
		}
		if r, ok := rows[seq]; ok && sealed && r.sealed && r.path == PackFileName(seq, true) {
			continue // a sealed pack already recorded as such
		}
		if err := upsertPack(ctx, tx, seq, PackFileName(seq, sealed), size, sealed); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("object store: record packs: %w", err)
	}
	s.nextSeq = newest + 1
	return nil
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

// Put stores content once per workspace and returns its object id, the
// keyed BLAKE3 of content. Content whose id is already in the objects
// table is not written again (P1-FR-30). A new object is appended to the
// open pack as a blob record, the pack is fsynced, and only then are its
// objects row and the pack's packs row written in one transaction, so no
// row ever references bytes that are not durable (spec section 3). If that
// transaction fails, the record stays in the pack unreferenced, which is
// harmless: Get does not see it and a later Put writes the object again.
func (s *ObjectStore) Put(ctx context.Context, content []byte) ([32]byte, error) {
	id := s.objectID(content)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return [32]byte{}, errors.New("object store: closed")
	}
	known, err := s.known(ctx, id)
	if err != nil {
		return [32]byte{}, err
	}
	if known {
		return id, nil
	}
	rec, err := s.codec.Encode(KindBlob, id, content)
	if err != nil {
		return [32]byte{}, err
	}
	w, off, err := s.append(ctx, rec)
	if err != nil {
		return [32]byte{}, err
	}
	// Step 1: the record is durable before anything references it. A new
	// pack's header and directory entry were synced when it was created
	// (step 2).
	if err := w.Sync(); err != nil {
		return [32]byte{}, err
	}
	// Step 3.
	if err := s.insert(ctx, id, w, off, rec); err != nil {
		return [32]byte{}, err
	}
	s.bloom.add(id)
	if s.bloom.full() {
		// The filter keeps no false negatives when full, only more false
		// positives, so a failed rebuild keeps it and is tried again on
		// the next new object.
		_ = s.rebuildBloom(ctx, 2*s.bloom.capacity)
	}
	return id, nil
}

// known reports whether the objects table has id. The bloom filter answers
// most new ids without a query; its false positives cost one lookup.
func (s *ObjectStore) known(ctx context.Context, id [32]byte) (bool, error) {
	if !s.bloom.mayContain(id) {
		return false, nil
	}
	var one int
	err := s.meta.db.QueryRowContext(ctx, `SELECT 1 FROM objects WHERE id = ?`, id[:]).Scan(&one)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("object store: look up object: %w", err)
	}
	return true, nil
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
		if err := upsertPack(ctx, s.meta.db, s.w.Seq(), filepath.Base(s.w.Path()), s.w.Size(), true); err != nil {
			return nil, err
		}
		s.w = nil
	}
	w, err := CreatePack(s.dir, s.storeID, s.nextSeq)
	if err != nil {
		return nil, fmt.Errorf("object store: %w", err)
	}
	s.w = w
	s.nextSeq++
	return w, nil
}

// insert commits the objects row of a blob record appended at off in w,
// and w's packs row, in one transaction.
func (s *ObjectStore) insert(ctx context.Context, id [32]byte, w *PackWriter, off int64, rec []byte) error {
	h, err := ParseRecordHeader(rec)
	if err != nil {
		return err
	}
	kind, err := objectKindOf(h.Kind)
	if err != nil {
		return err
	}
	tx, err := s.meta.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("object store: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO packs(id, path, size, live_bytes, sealed) VALUES (?, ?, ?, ?, 0)
		ON CONFLICT(id) DO UPDATE SET size = excluded.size, live_bytes = live_bytes + excluded.live_bytes`,
		int64(w.Seq()), filepath.Base(w.Path()), w.Size(), len(rec)); err != nil {
		return fmt.Errorf("object store: record pack %d: %w", w.Seq(), err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO objects(id, kind, plain_len, pack_id, offset, stored_len)
		VALUES (?, ?, ?, ?, ?, ?)`, id[:], kind, int64(h.PlainLen), int64(w.Seq()), off, int64(h.StoredLen)); err != nil {
		return fmt.Errorf("object store: insert object: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("object store: commit object: %w", err)
	}
	return nil
}

// Get returns the content of object id. It reads the record its objects
// row points to, authenticates and decodes it, and checks that the record
// matches the row (kind, id, lengths) and that the keyed BLAKE3 of the
// plaintext is id; any mismatch, and any failure to read or decode the
// record, is ErrObjectCorrupt. An id with no row is ErrObjectNotFound.
func (s *ObjectStore) Get(ctx context.Context, id [32]byte) ([]byte, error) {
	var kind, plainLen int64
	var packID, offset, storedLen sql.NullInt64
	err := s.meta.db.QueryRowContext(ctx, `SELECT kind, plain_len, pack_id, offset, stored_len FROM objects WHERE id = ?`,
		id[:]).Scan(&kind, &plainLen, &packID, &offset, &storedLen)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, fmt.Errorf("%w: %x", ErrObjectNotFound, id)
	case err != nil:
		return nil, fmt.Errorf("object store: look up object: %w", err)
	}
	corrupt := func(format string, args ...any) error {
		return fmt.Errorf("%w: object %x: %s", ErrObjectCorrupt, id, fmt.Sprintf(format, args...))
	}
	if !packID.Valid || !offset.Valid || !storedLen.Valid || packID.Int64 < 0 {
		return nil, corrupt("objects row has no pack location")
	}
	wantKind, err := recordKindOf(kind)
	if err != nil {
		return nil, corrupt("%v", err)
	}
	r, err := s.openReader(ctx, uint64(packID.Int64))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	rec, err := r.ReadRecord(offset.Int64)
	if err != nil {
		return nil, fmt.Errorf("%w: object %x in pack %d at offset %d: %w", ErrObjectCorrupt, id, packID.Int64, offset.Int64, err)
	}
	h, plain, err := s.codec.Decode(rec)
	if err != nil {
		return nil, fmt.Errorf("%w: object %x in pack %d at offset %d: %w", ErrObjectCorrupt, id, packID.Int64, offset.Int64, err)
	}
	switch {
	case h.Kind != wantKind:
		return nil, corrupt("record kind %d, objects row says %d", h.Kind, kind)
	case h.ObjectID != id:
		return nil, corrupt("record holds object %x", h.ObjectID)
	case h.PlainLen != uint64(plainLen) || int64(h.StoredLen) != storedLen.Int64:
		return nil, corrupt("record lengths %d/%d, objects row says %d/%d", h.PlainLen, h.StoredLen, plainLen, storedLen.Int64)
	case s.objectID(plain) != id:
		return nil, corrupt("plaintext does not hash to the id")
	}
	return plain, nil
}

// openReader opens pack seq by its packs row. It takes no lock: a pack is
// renamed from its open name to its sealed name once, and never back, so
// when the open name is gone the sealed one is tried.
func (s *ObjectStore) openReader(ctx context.Context, seq uint64) (*PackReader, error) {
	var name string
	err := s.meta.db.QueryRowContext(ctx, `SELECT path FROM packs WHERE id = ?`, int64(seq)).Scan(&name)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, fmt.Errorf("%w: objects row names pack %d, which has no packs row", ErrObjectCorrupt, seq)
	case err != nil:
		return nil, fmt.Errorf("object store: look up pack %d: %w", seq, err)
	}
	if name != PackFileName(seq, true) && name != PackFileName(seq, false) {
		return nil, fmt.Errorf("object store: packs row %d has path %q", seq, name)
	}
	r, err := OpenPackReader(filepath.Join(s.dir, name), s.storeID)
	if errors.Is(err, fs.ErrNotExist) && strings.HasSuffix(name, OpenPackExt) {
		r, err = OpenPackReader(filepath.Join(s.dir, PackFileName(seq, true)), s.storeID)
	}
	if err != nil {
		return nil, fmt.Errorf("object store: %w", err)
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
