package store

import (
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"

	"golang.org/x/crypto/chacha20poly1305"
)

// PayloadVersion is the first byte of every encrypted event payload.
const PayloadVersion = 1

// Errors of PayloadCipher.Open. Every rejected payload matches exactly one of
// them with errors.Is. ErrPayloadAuth covers tampering, a wrong key and a
// payload of another row alike.
var (
	ErrPayloadMalformed = errors.New("event payload: malformed")
	ErrPayloadAuth      = errors.New("event payload: authentication failed")
)

// EventRow holds the columns of an events row that its payload is bound to:
// those set when the row is written and never changed.
type EventRow struct {
	Seq, Source, AtMS int64
}

// The associated data of a payload: a domain tag, the version, the workspace
// id and the three columns of its EventRow as little-endian u64.
const (
	payloadTag    = "RWSE"
	payloadADSize = len(payloadTag) + 1 + 16 + 3*8
	payloadHead   = 1 + chacha20poly1305.NonceSizeX
)

// PayloadCipher encrypts the events.payload column of one workspace
// (P1-FR-82, docs/02-architecture.md section 4.2).
type PayloadCipher struct {
	aead        cipher.AEAD
	workspaceID [16]byte
}

// NewPayloadCipher returns the cipher of the workspace workspaceID. key is the
// "payload" key of the key manager (DerivedKeys.Payload).
func NewPayloadCipher(key [MasterKeySize]byte, workspaceID [16]byte) (*PayloadCipher, error) {
	aead, err := chacha20poly1305.NewX(key[:])
	if err != nil {
		return nil, fmt.Errorf("event payload key: %w", err)
	}
	return &PayloadCipher{aead: aead, workspaceID: workspaceID}, nil
}

// Seal encrypts plaintext for row under a random 192-bit nonce. The plaintext
// is not compressed, so the length of the result depends on its length only.
func (c *PayloadCipher) Seal(row EventRow, plaintext []byte) []byte {
	b := make([]byte, payloadHead, payloadHead+len(plaintext)+chacha20poly1305.Overhead)
	b[0] = PayloadVersion
	rand.Read(b[1:]) // never returns an error; crashes the process if the OS has no randomness
	return c.aead.Seal(b, b[1:payloadHead], plaintext, c.associatedData(row))
}

// Open authenticates and decrypts a payload that Seal made for row.
func (c *PayloadCipher) Open(row EventRow, payload []byte) ([]byte, error) {
	if len(payload) < payloadHead+chacha20poly1305.Overhead || payload[0] != PayloadVersion {
		return nil, ErrPayloadMalformed
	}
	plain, err := c.aead.Open(nil, payload[1:payloadHead], payload[payloadHead:], c.associatedData(row))
	if err != nil {
		return nil, ErrPayloadAuth
	}
	return plain, nil
}

func (c *PayloadCipher) associatedData(row EventRow) []byte {
	ad := make([]byte, 0, payloadADSize)
	ad = append(ad, payloadTag...)
	ad = append(ad, PayloadVersion)
	ad = append(ad, c.workspaceID[:]...)
	for _, v := range [...]int64{row.Seq, row.Source, row.AtMS} {
		ad = binary.LittleEndian.AppendUint64(ad, uint64(v))
	}
	return ad
}
