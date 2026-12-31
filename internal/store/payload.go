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
// payload of a row with other bound columns alike.
var (
	ErrPayloadMalformed = errors.New("event payload: malformed")
	ErrPayloadAuth      = errors.New("event payload: authentication failed")
)

// EventRow holds the columns of an events row that its payload is bound to:
// those set when the row is written and never changed.
type EventRow struct {
	Seq, Source, AtMS int64
}

// The associated data of a payload or label: a domain tag, the version,
// the workspace id and the row's bound columns as little-endian u64.
const (
	payloadTag  = "RWSE"
	labelTag    = "RWSA"
	payloadHead = 1 + chacha20poly1305.NonceSizeX
)

// sealer is the XChaCha20-Poly1305 layout that event payloads and action
// labels share: version(u8) | nonce(24) | ciphertext | tag(16), under a
// random nonce, with the row's columns in the associated data.
type sealer struct {
	aead        cipher.AEAD
	workspaceID [16]byte
	tag         string
}

func newSealer(key [MasterKeySize]byte, workspaceID [16]byte, tag string) (sealer, error) {
	aead, err := chacha20poly1305.NewX(key[:])
	if err != nil {
		return sealer{}, err
	}
	return sealer{aead: aead, workspaceID: workspaceID, tag: tag}, nil
}

func (s sealer) seal(cols []int64, plaintext []byte) []byte {
	b := make([]byte, payloadHead, payloadHead+len(plaintext)+chacha20poly1305.Overhead)
	b[0] = PayloadVersion
	rand.Read(b[1:]) // never returns an error; crashes the process if the OS has no randomness
	return s.aead.Seal(b, b[1:payloadHead], plaintext, s.associatedData(cols))
}

// open returns errMalformed for a value too short or of another version,
// and errAuth for any other value that fails.
func (s sealer) open(cols []int64, b []byte, errMalformed, errAuth error) ([]byte, error) {
	if len(b) < payloadHead+chacha20poly1305.Overhead || b[0] != PayloadVersion {
		return nil, errMalformed
	}
	plain, err := s.aead.Open(nil, b[1:payloadHead], b[payloadHead:], s.associatedData(cols))
	if err != nil {
		return nil, errAuth
	}
	return plain, nil
}

func (s sealer) associatedData(cols []int64) []byte {
	ad := make([]byte, 0, len(s.tag)+1+16+8*len(cols))
	ad = append(ad, s.tag...)
	ad = append(ad, PayloadVersion)
	ad = append(ad, s.workspaceID[:]...)
	for _, v := range cols {
		ad = binary.LittleEndian.AppendUint64(ad, uint64(v))
	}
	return ad
}

// PayloadCipher encrypts the events.payload column of one workspace
// (P1-FR-82, docs/02-architecture.md section 4.2).
type PayloadCipher struct{ s sealer }

// NewPayloadCipher returns the cipher of the workspace workspaceID. key is the
// "payload" key of the key manager (DerivedKeys.Payload).
func NewPayloadCipher(key [MasterKeySize]byte, workspaceID [16]byte) (*PayloadCipher, error) {
	s, err := newSealer(key, workspaceID, payloadTag)
	if err != nil {
		return nil, fmt.Errorf("event payload key: %w", err)
	}
	return &PayloadCipher{s: s}, nil
}

// Seal encrypts plaintext for row under a random 192-bit nonce. The plaintext
// is not compressed, so the length of the result depends on its length only.
func (c *PayloadCipher) Seal(row EventRow, plaintext []byte) []byte {
	return c.s.seal([]int64{row.Seq, row.Source, row.AtMS}, plaintext)
}

// Open authenticates and decrypts a payload that Seal made for row.
func (c *PayloadCipher) Open(row EventRow, payload []byte) ([]byte, error) {
	return c.s.open([]int64{row.Seq, row.Source, row.AtMS}, payload, ErrPayloadMalformed, ErrPayloadAuth)
}

// Errors of LabelCipher.Open, as for PayloadCipher.Open.
var (
	ErrLabelMalformed = errors.New("action label: malformed")
	ErrLabelAuth      = errors.New("action label: authentication failed")
)

// ActionRow holds the columns of an actions row that its label is bound
// to: those set when the row is written and never changed.
type ActionRow struct {
	ID, Kind, StartedSeq, StartedAtMS int64
}

// LabelCipher encrypts the actions.label column of one workspace (T1.3.7,
// docs/02-architecture.md section 4.2): a label can hold a command line or
// a commit message. It has the layout of PayloadCipher under its own key.
type LabelCipher struct{ s sealer }

// NewLabelCipher returns the cipher of the workspace workspaceID. key is
// the "label" key of the key manager (DerivedKeys.Label).
func NewLabelCipher(key [MasterKeySize]byte, workspaceID [16]byte) (*LabelCipher, error) {
	s, err := newSealer(key, workspaceID, labelTag)
	if err != nil {
		return nil, fmt.Errorf("action label key: %w", err)
	}
	return &LabelCipher{s: s}, nil
}

// Seal encrypts label for row under a random 192-bit nonce.
func (c *LabelCipher) Seal(row ActionRow, label string) []byte {
	return c.s.seal([]int64{row.ID, row.Kind, row.StartedSeq, row.StartedAtMS}, []byte(label))
}

// Open authenticates and decrypts a label that Seal made for row.
func (c *LabelCipher) Open(row ActionRow, sealed []byte) (string, error) {
	plain, err := c.s.open([]int64{row.ID, row.Kind, row.StartedSeq, row.StartedAtMS}, sealed, ErrLabelMalformed, ErrLabelAuth)
	return string(plain), err
}
