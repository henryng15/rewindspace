package store

import (
	"errors"
	"time"
)

// Key manager (P1-FR-80, phase 1 section 5.9).

// MasterKeySize is the length of the master key and of every derived key.
const MasterKeySize = 32

// KeychainService is the keychain service name; the account is the store id.
const KeychainService = "rewindspace"

// BLAKE3 derive_key context strings (phase 1 section 5.9). They are part of
// the store format: changing one makes existing stores unreadable.
const (
	ContextObjectID = "rewindspace 2026 object-id v1"
	ContextAEAD     = "rewindspace 2026 aead v1"
	ContextPayload  = "rewindspace 2026 payload v1"
)

// Names inside $DATA_DIR/keys.
const (
	KeysDirName        = "keys"
	KeyFileName        = "master.key"
	KeychainMarkerName = "keychain"
)

// Key manager errors. Every failure of OpenMasterKey matches one of them
// with errors.Is, except an invalid store id.
var (
	// ErrKeyUnavailable: the key is neither in a usable keychain nor in a
	// key file, and no new key could be stored.
	ErrKeyUnavailable = errors.New("master key: unavailable")
	// ErrKeyPermissions: the key file or keys directory is open to other
	// users, owned by another user, or not a plain file or directory.
	ErrKeyPermissions = errors.New("master key: unsafe permissions")
	// ErrKeyCorrupt: a stored key does not decode.
	ErrKeyCorrupt = errors.New("master key: corrupt")
)

// ErrNotInKeychain is what a Keychain returns when it has no such item.
var ErrNotInKeychain = errors.New("keychain: no such item")

// Keychain stores secrets under a service and an account.
type Keychain interface {
	// Get returns the secret, ErrNotInKeychain when there is none, or
	// another error when the keychain cannot answer.
	Get(service, account string) (string, error)
	Set(service, account, secret string) error
}

// KeySource says where the master key lives.
type KeySource int

// Key sources.
const (
	KeyInKeychain KeySource = iota + 1
	KeyInFile
)

// OpenMasterKey returns the master key of the store in dataDir.
func OpenMasterKey(dataDir, storeID string, kc Keychain) ([MasterKeySize]byte, KeySource, error) {
	return [MasterKeySize]byte{}, 0, errors.New("not implemented")
}

func openMasterKey(dataDir, storeID string, kc Keychain, uid int) ([MasterKeySize]byte, KeySource, error) {
	return [MasterKeySize]byte{}, 0, errors.New("not implemented")
}

// DerivedKeys are the per-purpose keys of a store.
type DerivedKeys struct {
	ObjectID [MasterKeySize]byte // keyed BLAKE3 object ids (T1.1.4)
	AEAD     [MasterKeySize]byte // pack records (NewRecordCodec)
	Payload  [MasterKeySize]byte // event payloads (P1-FR-82)
}

// DeriveKeys derives the per-purpose keys from the master key.
func DeriveKeys(master [MasterKeySize]byte) DerivedKeys {
	return DerivedKeys{}
}

// OSKeychain is the OS keychain (Secret Service through go-keyring).
type OSKeychain struct{}

// Get implements Keychain.
func (OSKeychain) Get(service, account string) (string, error) {
	return "", errors.New("not implemented")
}

// Set implements Keychain.
func (OSKeychain) Set(service, account, secret string) error {
	return errors.New("not implemented")
}

// Probe reports whether the Secret Service answers.
func (OSKeychain) Probe() error {
	return errors.New("not implemented")
}

func haveSessionBus(getenv func(string) string, runUserDir string) bool {
	return false
}

func withTimeout(d time.Duration, f func() (string, error)) (string, error) {
	return "", nil
}
