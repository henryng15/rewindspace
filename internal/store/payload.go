package store

import "errors"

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

// PayloadCipher encrypts the events.payload column of one workspace
// (P1-FR-82, docs/02-architecture.md section 4.2).
type PayloadCipher struct{}

// NewPayloadCipher returns the cipher of the workspace workspaceID. key is the
// "payload" key of the key manager (DerivedKeys.Payload).
func NewPayloadCipher(key [MasterKeySize]byte, workspaceID [16]byte) (*PayloadCipher, error) {
	return &PayloadCipher{}, nil
}

// Seal encrypts plaintext for row under a random 192-bit nonce.
func (c *PayloadCipher) Seal(row EventRow, plaintext []byte) ([]byte, error) {
	return nil, errors.New("not implemented")
}

// Open authenticates and decrypts a payload that Seal made for row.
func (c *PayloadCipher) Open(row EventRow, payload []byte) ([]byte, error) {
	return nil, errors.New("not implemented")
}
