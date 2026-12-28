// Package store holds the content-addressed object store: pack records,
// packs and the metadata journal (docs/02-architecture.md section 4).
package store

import (
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"

	"github.com/klauspost/compress/zstd"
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
	// recordMagic is the first four bytes of every record.
	recordMagic = "RWSR"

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
// errors.Is. ErrRecordAuth covers tampering and a wrong key alike.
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
// not authenticate anything; only Decode does. A pack reader uses it to
// learn a record's Size before reading the rest.
func ParseRecordHeader(b []byte) (RecordHeader, error) {
	var h RecordHeader
	if len(b) < RecordHeaderSize {
		return h, fmt.Errorf("%w: %d of %d header bytes", ErrRecordTruncated, len(b), RecordHeaderSize)
	}
	if string(b[0:4]) != recordMagic {
		return h, fmt.Errorf("%w: %q", ErrRecordMagic, b[0:4])
	}
	if b[4] != RecordVersion {
		return h, fmt.Errorf("%w: %d", ErrRecordVersion, b[4])
	}
	h.Kind = RecordKind(b[5])
	copy(h.ObjectID[:], b[6:38])
	h.PlainLen = binary.LittleEndian.Uint64(b[38:46])
	h.StoredLen = binary.LittleEndian.Uint32(b[46:50])
	h.Flags = b[50]
	copy(h.Nonce[:], b[recordADSize:RecordHeaderSize])
	switch {
	case h.Kind > KindManifest:
		return RecordHeader{}, fmt.Errorf("%w: unknown kind %d", ErrRecordMalformed, h.Kind)
	case h.Flags&^(FlagZstd|FlagEncrypted) != 0:
		return RecordHeader{}, fmt.Errorf("%w: unknown flags %#x", ErrRecordMalformed, h.Flags)
	case h.Flags&FlagEncrypted == 0:
		return RecordHeader{}, fmt.Errorf("%w: record is not encrypted", ErrRecordMalformed)
	case h.PlainLen > MaxPlainLen:
		return RecordHeader{}, fmt.Errorf("%w: plain_len %d exceeds %d", ErrRecordMalformed, h.PlainLen, uint64(MaxPlainLen))
	case h.Flags&FlagZstd == 0 && h.PlainLen != uint64(h.StoredLen):
		return RecordHeader{}, fmt.Errorf("%w: uncompressed plain_len %d differs from stored_len %d", ErrRecordMalformed, h.PlainLen, h.StoredLen)
	}
	return h, nil
}

// put writes the header into b[:RecordHeaderSize].
func (h RecordHeader) put(b []byte) {
	copy(b[0:4], recordMagic)
	b[4] = RecordVersion
	b[5] = byte(h.Kind)
	copy(b[6:38], h.ObjectID[:])
	binary.LittleEndian.PutUint64(b[38:46], h.PlainLen)
	binary.LittleEndian.PutUint32(b[46:50], h.StoredLen)
	b[50] = h.Flags
	copy(b[recordADSize:RecordHeaderSize], h.Nonce[:])
}

// RecordCodec encodes and decodes pack records with one AEAD key. It is
// safe for concurrent use.
type RecordCodec struct {
	aead cipher.AEAD
}

// NewRecordCodec returns a codec for a 32-byte XChaCha20-Poly1305 key (the
// "aead" key of the key manager, phase 1 section 5.9).
func NewRecordCodec(key []byte) (*RecordCodec, error) {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, fmt.Errorf("pack record key: %w", err)
	}
	return &RecordCodec{aead: aead}, nil
}

// Encode builds one record holding plaintext under a random 192-bit
// nonce. The payload is zstd-compressed when that saves at least 5%.
func (c *RecordCodec) Encode(kind RecordKind, id [32]byte, plaintext []byte) ([]byte, error) {
	var nonce [chacha20poly1305.NonceSizeX]byte
	rand.Read(nonce[:]) // never returns an error; crashes the process if the OS has no randomness
	return c.encode(kind, id, plaintext, nonce)
}

func (c *RecordCodec) encode(kind RecordKind, id [32]byte, plaintext []byte, nonce [chacha20poly1305.NonceSizeX]byte) ([]byte, error) {
	if kind > KindManifest {
		return nil, fmt.Errorf("pack record: unknown kind %d", kind)
	}
	if uint64(len(plaintext)) > MaxPlainLen {
		return nil, fmt.Errorf("pack record: %d plaintext bytes exceed %d", len(plaintext), uint64(MaxPlainLen))
	}
	h := RecordHeader{Kind: kind, ObjectID: id, PlainLen: uint64(len(plaintext)), Flags: FlagEncrypted, Nonce: nonce}
	payload := plaintext
	if len(plaintext) > 0 {
		enc, err := zstdEncoder()
		if err != nil {
			return nil, err
		}
		if comp := enc.EncodeAll(plaintext, nil); worthCompressing(len(plaintext), len(comp)) {
			payload = comp
			h.Flags |= FlagZstd
		}
	}
	h.StoredLen = uint32(len(payload))

	rec := make([]byte, RecordHeaderSize, h.Size())
	h.put(rec)
	// Seal appends after the header; the associated data is copied so it
	// does not alias the output buffer.
	var ad [recordADSize]byte
	copy(ad[:], rec[:recordADSize])
	return c.aead.Seal(rec, nonce[:], payload, ad[:]), nil
}

// Decode authenticates and decodes exactly one record: rec must be as long
// as the header says. The header, including both lengths, is associated
// data, so any change to it fails authentication. A compressed payload is
// decoded only after authentication and never past plain_len bytes.
func (c *RecordCodec) Decode(rec []byte) (RecordHeader, []byte, error) {
	h, payload, err := c.open(nil, rec)
	if err != nil {
		return RecordHeader{}, nil, err
	}
	if h.Flags&FlagZstd == 0 {
		return h, payload, nil
	}
	if err := oneZstdFrame(payload); err != nil {
		return RecordHeader{}, nil, fmt.Errorf("%w: zstd: %v", ErrRecordMalformed, err)
	}
	dec, err := zstdDecoder()
	if err != nil {
		return RecordHeader{}, nil, err
	}
	// With WithDecodeAllCapLimit, DecodeAll stops at cap(dst).
	plain, err := dec.DecodeAll(payload, make([]byte, 0, h.PlainLen))
	if err != nil {
		return RecordHeader{}, nil, fmt.Errorf("%w: zstd: %v", ErrRecordMalformed, err)
	}
	if uint64(len(plain)) != h.PlainLen {
		return RecordHeader{}, nil, fmt.Errorf("%w: decoded %d bytes, plain_len %d", ErrRecordMalformed, len(plain), h.PlainLen)
	}
	return h, plain, nil
}

// open checks the structure of exactly one record and authenticates it,
// as Decode does, and returns its header and its stored payload, appended
// to dst (which may be nil); a compressed payload is not decoded.
func (c *RecordCodec) open(dst, rec []byte) (RecordHeader, []byte, error) {
	h, err := ParseRecordHeader(rec)
	if err != nil {
		return RecordHeader{}, nil, err
	}
	switch size := h.Size(); {
	case len(rec) < size:
		return RecordHeader{}, nil, fmt.Errorf("%w: %d of %d bytes", ErrRecordTruncated, len(rec), size)
	case len(rec) > size:
		return RecordHeader{}, nil, fmt.Errorf("%w: %d bytes after the record", ErrRecordMalformed, len(rec)-size)
	}
	payload, err := c.aead.Open(dst, h.Nonce[:], rec[RecordHeaderSize:], rec[:recordADSize])
	if err != nil {
		return RecordHeader{}, nil, fmt.Errorf("%w: %v", ErrRecordAuth, err)
	}
	return h, payload, nil
}

// oneZstdFrame checks that b is exactly one zstd frame and not a
// skippable one, by walking the block headers (RFC 8878 section 3.1.1)
// without decoding. DecodeAll alone would accept concatenated frames.
func oneZstdFrame(b []byte) error {
	var h zstd.Header
	rest, err := h.DecodeAndStrip(b)
	if err != nil {
		return err
	}
	if h.Skippable {
		return errors.New("skippable frame")
	}
	for last := false; !last; {
		if len(rest) < 3 {
			return errors.New("truncated block header")
		}
		bh := uint32(rest[0]) | uint32(rest[1])<<8 | uint32(rest[2])<<16
		rest = rest[3:]
		last = bh&1 == 1
		size := int(bh >> 3)
		switch (bh >> 1) & 3 {
		case 1: // RLE block: one byte, repeated size times
			size = 1
		case 3:
			return errors.New("reserved block type")
		}
		if len(rest) < size {
			return errors.New("truncated block")
		}
		rest = rest[size:]
	}
	if h.HasCheckSum {
		if len(rest) < 4 {
			return errors.New("truncated checksum")
		}
		rest = rest[4:]
	}
	if len(rest) != 0 {
		return fmt.Errorf("%d bytes after the frame", len(rest))
	}
	return nil
}

// worthCompressing reports whether a compressed size saves at least 5%
// of the plain size (P1-FR-33).
func worthCompressing(plainLen, compLen int) bool {
	return plainLen > 0 && 20*uint64(compLen) <= 19*uint64(plainLen)
}

// codecConcurrency is the encoder and decoder concurrency of the zstd
// codec (T1.5.11: each encoder in use keeps its history). The benchmark
// of T1.5.4 builds with the rws_codec1 tag to measure 1 (codec1.go); the
// setting changes only with the owner's approval.
var codecConcurrency = 2

// zstdWindow is the encoder's window: content is cut into chunks of at
// most chunkMax, so a larger one finds nothing more.
const zstdWindow = chunkMax

// newZstdEncoder builds the codec's encoder.
func newZstdEncoder() (*zstd.Encoder, error) {
	enc, err := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(3)),
		zstd.WithWindowSize(zstdWindow),
		zstd.WithLowerEncoderMem(true),
		zstd.WithEncoderConcurrency(codecConcurrency))
	if err != nil {
		return nil, fmt.Errorf("pack record: zstd encoder: %w", err)
	}
	return enc, nil
}

// One zstd encoder and decoder for the process; EncodeAll and DecodeAll
// are safe for concurrent use.
var (
	zstdEncoder = sync.OnceValues(newZstdEncoder)
	zstdDecoder = sync.OnceValues(func() (*zstd.Decoder, error) {
		dec, err := zstd.NewReader(nil, zstd.WithDecodeAllCapLimit(true),
			zstd.WithDecoderConcurrency(codecConcurrency))
		if err != nil {
			return nil, fmt.Errorf("pack record: zstd decoder: %w", err)
		}
		return dec, nil
	})
)
