package store

import (
	"errors"
	"iter"
)

// Pack file format constants (docs/02-architecture.md section 4.1).
const (
	PackVersion = 1
	// PackHeaderSize is magic, version, store_id and sequence.
	PackHeaderSize = 4 + 1 + 16 + 8
	// PackFooterSize is magic, record count and the BLAKE3 of the file.
	PackFooterSize = 4 + 8 + 32

	// OpenPackExt names a pack that still takes appends; SealedPackExt
	// names a sealed, read-only pack.
	OpenPackExt   = ".pack.open"
	SealedPackExt = ".pack"
)

// MaxPackSize is the size at which a pack is sealed (P1-FR-31), footer
// included. It is a variable only so tests can lower it.
var MaxPackSize int64 = 64 << 20

// Pack errors, matched with errors.Is.
var (
	ErrPackHeader  = errors.New("pack: bad header")
	ErrPackStoreID = errors.New("pack: store id mismatch")
	ErrPackFull    = errors.New("pack: full")
	ErrPackSealed  = errors.New("pack: sealed")
	ErrPackCorrupt = errors.New("pack: sealed pack failed verification")
)

var errNotImplemented = errors.New("not implemented")

// PackFileName is the file name of pack seq: open or sealed.
func PackFileName(seq uint64, sealed bool) string {
	return ""
}

// PackWriter appends records to one pack. It is not safe for concurrent
// use; readers may read the same file at the same time.
type PackWriter struct{}

// CreatePack creates dir/PackFileName(seq, false).
func CreatePack(dir string, storeID [16]byte, seq uint64) (*PackWriter, error) {
	return nil, errNotImplemented
}

// OpenPackWriter reopens an open pack and recovers it.
func OpenPackWriter(path string, storeID [16]byte) (*PackWriter, error) {
	return nil, errNotImplemented
}

// Append writes one record and returns its offset and length.
func (w *PackWriter) Append(rec []byte) (int64, int, error) { return 0, 0, errNotImplemented }

// Sync makes every appended record durable.
func (w *PackWriter) Sync() error { return errNotImplemented }

// Seal writes the footer and makes the pack read-only.
func (w *PackWriter) Seal() error { return errNotImplemented }

// Sealed reports whether the pack is sealed.
func (w *PackWriter) Sealed() bool { return false }

// Path is the current path of the pack file.
func (w *PackWriter) Path() string { return "" }

// Seq is the pack sequence.
func (w *PackWriter) Seq() uint64 { return 0 }

// Size is the file size.
func (w *PackWriter) Size() int64 { return 0 }

// Count is the number of records.
func (w *PackWriter) Count() uint64 { return 0 }

// Close closes the file without sealing.
func (w *PackWriter) Close() error { return errNotImplemented }

// PackEntry is one record found by PackReader.Records.
type PackEntry struct {
	Offset int64
	Header RecordHeader
	Raw    []byte
}

// PackReader reads records from an open or sealed pack.
type PackReader struct{}

// OpenPackReader opens a pack for reading.
func OpenPackReader(path string, storeID [16]byte) (*PackReader, error) {
	return nil, errNotImplemented
}

// Seq is the pack sequence.
func (r *PackReader) Seq() uint64 { return 0 }

// Sealed reports whether the pack is sealed.
func (r *PackReader) Sealed() bool { return false }

// Count is the footer record count of a sealed pack.
func (r *PackReader) Count() uint64 { return 0 }

// ReadRecord reads the raw record at off.
func (r *PackReader) ReadRecord(off int64) ([]byte, error) { return nil, errNotImplemented }

// Records yields every record in file order.
func (r *PackReader) Records() iter.Seq2[PackEntry, error] {
	return func(yield func(PackEntry, error) bool) { yield(PackEntry{}, errNotImplemented) }
}

// Verify checks the footer of a sealed pack.
func (r *PackReader) Verify() error { return errNotImplemented }

// Close closes the file.
func (r *PackReader) Close() error { return errNotImplemented }
