// Package store holds the content-addressed object store: pack records,
// packs and the metadata journal (docs/02-architecture.md section 4).
package store

import (
	"errors"
	"math"

	"golang.org/x/crypto/chacha20poly1305"
)

// RecordKind says what a pack record holds.
type RecordKind uint8

// Record kinds, in the order of docs/02-architecture.md section 4.1.
const (
	KindBlob     RecordKind = 0
	KindChunk    RecordKind = 1
	KindManifest RecordKind = 2
)

// Record format constants (docs/02-architecture.md section 4.1).
const (
	RecordVersion = 1

	// FlagZstd marks a zstd-compressed payload.
	FlagZstd uint8 = 1 << 0
	// FlagEncrypted marks an XChaCha20-Poly1305 payload. Every version 1
	// record carries it (P1-FR-34); a record without it is rejected.
	FlagEncrypted uint8 = 1 << 1

	// recordADSize is the header before the nonce: magic, version, kind,
	// object_id, plain_len, stored_len and flags. It is the AEAD
	// associated data.
	recordADSize = 4 + 1 + 1 + 32 + 8 + 4 + 1

	// RecordHeaderSize is the header including the nonce.
	RecordHeaderSize = recordADSize + chacha20poly1305.NonceSizeX
	// RecordTagSize is the Poly1305 tag after the payload.
	RecordTagSize = chacha20poly1305.Overhead
	// MaxPlainLen bounds plain_len: a record must also fit uncompressed,
	// and stored_len is a u32.
	MaxPlainLen = math.MaxUint32
)

// Decode errors. Every rejected record matches exactly one of them with
// errors.Is.
var (
	ErrRecordTruncated = errors.New("pack record: truncated")
	ErrRecordMagic     = errors.New("pack record: bad magic")
	ErrRecordVersion   = errors.New("pack record: unsupported version")
	ErrRecordMalformed = errors.New("pack record: malformed")
	ErrRecordAuth      = errors.New("pack record: authentication failed")
)

// RecordHeader is the fixed-size part of a record before its payload.
type RecordHeader struct {
	Kind      RecordKind
	ObjectID  [32]byte
	PlainLen  uint64
	StoredLen uint32
	Flags     uint8
	Nonce     [chacha20poly1305.NonceSizeX]byte
}

// Size is the length of the whole record: header, payload and tag.
func (h RecordHeader) Size() int {
	return RecordHeaderSize + int(h.StoredLen) + RecordTagSize
}

// ParseRecordHeader reads and checks the header at the start of b. It does
// not authenticate anything; only Decode does.
func ParseRecordHeader(b []byte) (RecordHeader, error) {
	return RecordHeader{}, nil
}

// RecordCodec encodes and decodes pack records with one AEAD key. It is
// safe for concurrent use.
type RecordCodec struct{}

// NewRecordCodec returns a codec for a 32-byte XChaCha20-Poly1305 key.
func NewRecordCodec(key []byte) (*RecordCodec, error) {
	return &RecordCodec{}, nil
}

// Encode builds one record holding plaintext under a random nonce.
func (c *RecordCodec) Encode(kind RecordKind, id [32]byte, plaintext []byte) ([]byte, error) {
	return nil, nil
}

func (c *RecordCodec) encode(kind RecordKind, id [32]byte, plaintext []byte, nonce [chacha20poly1305.NonceSizeX]byte) ([]byte, error) {
	return nil, nil
}

// Decode authenticates and decodes exactly one record.
func (c *RecordCodec) Decode(rec []byte) (RecordHeader, []byte, error) {
	return RecordHeader{}, nil, nil
}

// worthCompressing reports whether a compressed size saves at least 5%
// of the plain size (P1-FR-33).
func worthCompressing(plainLen, compLen int) bool {
	return false
}
