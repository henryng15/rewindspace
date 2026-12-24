package store

import (
	"context"
	"errors"
	"sync"
)

// Object store errors, matched with errors.Is.
var (
	// ErrObjectNotFound: no objects row has the id.
	ErrObjectNotFound = errors.New("object: not found")
	// ErrObjectCorrupt: the record the objects row points to does not
	// yield the object. Record errors (pack_record.go) that caused it stay
	// matchable too.
	ErrObjectCorrupt = errors.New("object: corrupt")
)

var errNotImplemented = errors.New("not implemented")

// ObjectStore puts and gets the content-addressed objects of one workspace.
type ObjectStore struct {
	mu    sync.Mutex
	meta  *Meta
	codec *RecordCodec
	w     *PackWriter
	bloom *bloomFilter
}

// OpenObjectStore opens the object store over the packs in dir and the
// objects and packs tables of meta.
func OpenObjectStore(ctx context.Context, meta *Meta, dir string, storeID [16]byte, keys DerivedKeys) (*ObjectStore, error) {
	return nil, errNotImplemented
}

// Put stores content once and returns its object id.
func (s *ObjectStore) Put(ctx context.Context, content []byte) ([32]byte, error) {
	return [32]byte{}, errNotImplemented
}

// Get returns the content of the object id.
func (s *ObjectStore) Get(ctx context.Context, id [32]byte) ([]byte, error) {
	return nil, errNotImplemented
}

// Close closes the pack files.
func (s *ObjectStore) Close() error {
	return errNotImplemented
}

// bloomFilter is a set of object ids with false positives only.
type bloomFilter struct {
	bits []uint64
	k    int
}

// newBloomFilter returns a filter for capacity ids.
func newBloomFilter(capacity int) *bloomFilter {
	return &bloomFilter{bits: make([]uint64, 1), k: 1}
}

func (b *bloomFilter) add(id [32]byte) {}

func (b *bloomFilter) mayContain(id [32]byte) bool { return false }

// objectKindOf maps a record kind to its objects.kind value.
func objectKindOf(k RecordKind) (int64, error) { return -1, nil }

// recordKindOf maps an objects.kind value to its record kind.
func recordKindOf(k int64) (RecordKind, error) { return 255, nil }
