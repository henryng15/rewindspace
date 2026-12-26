package store

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/zalando/go-keyring"
	ss "github.com/zalando/go-keyring/secret_service"
	"github.com/zeebo/blake3"
)

// Key manager (P1-FR-80, phase 1 section 5.9). The master key lives in the
// OS keychain when one works on the day the store is created, else in a
// 0600 file in $DATA_DIR/keys. The choice is made once: a store keeps its
// key where it was first put.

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
	ContextLabel    = "rewindspace 2026 label v1"
)

// Names inside $DATA_DIR/keys.
const (
	KeysDirName = "keys"
	// KeyFileName holds the master key when there is no keychain.
	KeyFileName = "master.key"
	// KeychainMarkerName records that the master key is in the keychain,
	// so a keychain failure later is an error, never a new key.
	KeychainMarkerName = "keychain"
)

// Key manager errors. Every failure of OpenMasterKey and CreateMasterKey
// matches one of them with errors.Is, except an invalid store id.
var (
	// ErrKeyUnavailable: the key is neither in a usable keychain nor in a
	// key file, and no new key could be stored.
	ErrKeyUnavailable = errors.New("master key: unavailable")
	// ErrKeyPermissions: the key file or keys directory is open to other
	// users, owned by another user, or not a plain file or directory.
	ErrKeyPermissions = errors.New("master key: unsafe permissions")
	// ErrKeyCorrupt: a stored key does not decode, or the keys directory
	// holds both a key file and a keychain marker.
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
	// KeyInFile needs the visible warning of P1-FR-80 (status reason
	// key_file).
	KeyInFile
)

func (s KeySource) String() string {
	switch s {
	case KeyInKeychain:
		return "keychain"
	case KeyInFile:
		return "file"
	}
	return "KeySource(" + strconv.Itoa(int(s)) + ")"
}

// OpenMasterKey returns the master key of an initialised store in dataDir
// ($DATA_DIR). It never creates a key: a store whose key is gone cannot be
// read with a new one.
//
//   - keys/master.key exists: the key is read from it. The keychain is not
//     asked, even when one works now.
//   - keys/keychain exists: the key is read from kc under KeychainService
//     and storeID. A failing keychain or a missing item is
//     ErrKeyUnavailable; it never falls back to a new key.
//   - neither: ErrKeyUnavailable, and nothing is written.
//
// The keys directory must be a 0700 directory and the key file a 0600
// regular file, both owned by this user; anything wider is
// ErrKeyPermissions and is never tightened silently (P1-FR-81).
func OpenMasterKey(dataDir, storeID string, kc Keychain) ([MasterKeySize]byte, KeySource, error) {
	return openMasterKey(dataDir, storeID, kc, os.Getuid(), false)
}

// CreateMasterKey makes the master key while a store is first initialised,
// before its store.toml is written. It is safe to retry: a key that already
// exists is opened as OpenMasterKey does. When there is none, a key already
// in kc is used (a crash after storing it and before writing the marker).
// Otherwise a new random key is stored in kc and the marker written; when kc
// fails, the key goes to keys/master.key instead. The caller holds the
// daemon lock, so no other process creates the key at the same time.
func CreateMasterKey(dataDir, storeID string, kc Keychain) ([MasterKeySize]byte, KeySource, error) {
	return openMasterKey(dataDir, storeID, kc, os.Getuid(), true)
}

func openMasterKey(dataDir, storeID string, kc Keychain, uid int, create bool) ([MasterKeySize]byte, KeySource, error) {
	var zero [MasterKeySize]byte
	if storeID == "" {
		return zero, 0, errors.New("master key: empty store id")
	}
	keysDir := filepath.Join(dataDir, KeysDirName)
	keyFile := filepath.Join(keysDir, KeyFileName)
	marker := filepath.Join(keysDir, KeychainMarkerName)

	dirExists, err := checkPrivate(keysDir, true, uid)
	if err != nil {
		return zero, 0, err
	}
	if dirExists {
		haveFile, err := present(keyFile)
		if err != nil {
			return zero, 0, err
		}
		haveMarker, err := present(marker)
		if err != nil {
			return zero, 0, err
		}
		switch {
		case haveFile && haveMarker:
			return zero, 0, fmt.Errorf("%w: %s holds both %s and %s; one of them is not this store's", ErrKeyCorrupt, keysDir, KeyFileName, KeychainMarkerName)
		case haveFile:
			key, err := readKeyFile(keyFile, uid)
			return key, KeyInFile, err
		case haveMarker:
			key, err := keyFromKeychain(kc, storeID)
			return key, KeyInKeychain, err
		}
	}
	if !create {
		return zero, 0, fmt.Errorf("%w: %s holds neither %s nor %s; the key of this store is lost", ErrKeyUnavailable, keysDir, KeyFileName, KeychainMarkerName)
	}

	// A new store, or one whose marker a crash did not let us write.
	secret, kcErr := kc.Get(KeychainService, storeID)
	if kcErr == nil {
		key, err := decodeKey([]byte(secret))
		if err != nil {
			return zero, 0, fmt.Errorf("%w: keychain item %s/%s: %v", ErrKeyCorrupt, KeychainService, storeID, err)
		}
		if err := writeMarker(keysDir, marker, storeID, uid); err != nil {
			return zero, 0, err
		}
		return key, KeyInKeychain, nil
	}

	var key [MasterKeySize]byte
	rand.Read(key[:]) // never returns an error; crashes the process if the OS has no randomness
	if errors.Is(kcErr, ErrNotInKeychain) {
		kcErr = kc.Set(KeychainService, storeID, string(encodeKey(key)))
		if kcErr == nil {
			if err := writeMarker(keysDir, marker, storeID, uid); err != nil {
				return zero, 0, err
			}
			return key, KeyInKeychain, nil
		}
	}

	// No usable keychain: fall back to the key file.
	if err := makePrivateDir(keysDir, uid); err != nil {
		return zero, 0, fallbackErr(kcErr, keyFile, err)
	}
	err = writeNew(keysDir, keyFile, append(encodeKey(key), '\n'))
	if errors.Is(err, fs.ErrExist) {
		// Not expected under the daemon lock; use the file that won.
		key, err := readKeyFile(keyFile, uid)
		return key, KeyInFile, err
	}
	if err != nil {
		return zero, 0, fallbackErr(kcErr, keyFile, err)
	}
	return key, KeyInFile, nil
}

func fallbackErr(kcErr error, keyFile string, fileErr error) error {
	return fmt.Errorf("%w: no keychain (%w) and cannot write %s (%w)", ErrKeyUnavailable, kcErr, keyFile, fileErr)
}

func keyFromKeychain(kc Keychain, storeID string) ([MasterKeySize]byte, error) {
	secret, err := kc.Get(KeychainService, storeID)
	if errors.Is(err, ErrNotInKeychain) {
		return [MasterKeySize]byte{}, fmt.Errorf("%w: the keychain has no item %s/%s, but this store keeps its key there", ErrKeyUnavailable, KeychainService, storeID)
	}
	if err != nil {
		return [MasterKeySize]byte{}, fmt.Errorf("%w: this store keeps its key in the keychain, which failed: %w", ErrKeyUnavailable, err)
	}
	key, err := decodeKey([]byte(secret))
	if err != nil {
		return [MasterKeySize]byte{}, fmt.Errorf("%w: keychain item %s/%s: %v", ErrKeyCorrupt, KeychainService, storeID, err)
	}
	return key, nil
}

// Key encoding, the same in the key file (plus a newline) and the keychain:
// "rewindspace-key-v1 <64 hex digits> <16 hex digits>". The second number is
// the first 8 bytes of the BLAKE3-256 hash of the key, so a damaged key is
// refused instead of failing every record later.
const keyHeader = "rewindspace-key-v1 "

func encodeKey(key [MasterKeySize]byte) []byte {
	sum := blake3.Sum256(key[:])
	return []byte(keyHeader + hex.EncodeToString(key[:]) + " " + hex.EncodeToString(sum[:8]))
}

func decodeKey(b []byte) ([MasterKeySize]byte, error) {
	var key [MasterKeySize]byte
	const size = len(keyHeader) + 2*MasterKeySize + 1 + 16
	if len(b) != size {
		return key, fmt.Errorf("%d bytes, want %d", len(b), size)
	}
	if _, err := hex.Decode(key[:], b[len(keyHeader):len(keyHeader)+2*MasterKeySize]); err != nil {
		return key, errors.New("not a version 1 key")
	}
	// Comparing with the canonical encoding also rejects another header,
	// upper-case digits and a wrong check value.
	if !bytes.Equal(b, encodeKey(key)) {
		return key, errors.New("not a version 1 key, or a damaged one")
	}
	return key, nil
}

// readKeyFile reads a key file without following a symlink and checks the
// open file itself, so it cannot be swapped between check and read.
func readKeyFile(path string, uid int) ([MasterKeySize]byte, error) {
	var zero [MasterKeySize]byte
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return zero, fmt.Errorf("%w: %s is a symlink", ErrKeyPermissions, path)
	}
	if err != nil {
		return zero, fmt.Errorf("%w: %w", ErrKeyUnavailable, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return zero, fmt.Errorf("%w: %w", ErrKeyUnavailable, err)
	}
	if err := checkInfo(path, fi, false, uid); err != nil {
		return zero, err
	}
	b, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return zero, fmt.Errorf("%w: %w", ErrKeyUnavailable, err)
	}
	key, err := decodeKey(bytes.TrimSuffix(b, []byte("\n")))
	if err == nil && (len(b) == 0 || b[len(b)-1] != '\n') {
		err = errors.New("no newline at the end")
	}
	if err != nil {
		return zero, fmt.Errorf("%w: %s: %v", ErrKeyCorrupt, path, err)
	}
	return key, nil
}

// checkPrivate checks that path, if it exists, is a directory (dir) or a
// regular file owned by uid with no group or other permission bits.
func checkPrivate(path string, dir bool, uid int) (bool, error) {
	fi, err := os.Lstat(path)
	if notExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrKeyUnavailable, err)
	}
	return true, checkInfo(path, fi, dir, uid)
}

func checkInfo(path string, fi fs.FileInfo, dir bool, uid int) error {
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("%w: %s is a symlink", ErrKeyPermissions, path)
	case dir && !fi.IsDir():
		return fmt.Errorf("%w: %s is not a directory", ErrKeyPermissions, path)
	case !dir && !fi.Mode().IsRegular():
		return fmt.Errorf("%w: %s is not a regular file", ErrKeyPermissions, path)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != uid {
		return fmt.Errorf("%w: %s is owned by uid %d, not by this user", ErrKeyPermissions, path, st.Uid)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		want := "0600"
		if dir {
			want = "0700"
		}
		return fmt.Errorf("%w: %s has mode %04o, wider than %s", ErrKeyPermissions, path, perm, want)
	}
	return nil
}

// present reports whether path exists, without following a symlink.
func present(path string) (bool, error) {
	_, err := os.Lstat(path)
	if notExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrKeyUnavailable, err)
	}
	return true, nil
}

// notExist also counts a path below a regular file (ENOTDIR) as missing;
// creating it fails later with a clear error.
func notExist(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// makePrivateDir creates dir (and missing parents) with mode 0700 and checks
// the result.
func makePrivateDir(dir string, uid int) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_, err := checkPrivate(dir, true, uid)
	return err
}

// writeMarker writes the keychain marker. Its errors match
// ErrKeyUnavailable (or ErrKeyPermissions for an unsafe keys dir); the key
// stays in the keychain, and a retried CreateMasterKey finds it there.
func writeMarker(keysDir, marker, storeID string, uid int) error {
	err := makePrivateDir(keysDir, uid)
	if errors.Is(err, ErrKeyPermissions) {
		return err
	}
	if err == nil {
		text := "The master key of this store is in the OS keychain: service " + KeychainService + ", account " + storeID + ".\n"
		err = writeNew(keysDir, marker, []byte(text))
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
	}
	if err != nil {
		return fmt.Errorf("%w: key stored in the keychain, but cannot write %s: %w", ErrKeyUnavailable, marker, err)
	}
	return nil
}

// writeNew creates path with mode 0600 holding data, or fails with
// fs.ErrExist and leaves an existing file alone. A crash leaves either no
// file or the whole file: data goes to a temporary file that is synced and
// then hard-linked into place, and the directory is synced after.
func writeNew(dir, path string, data []byte) (err error) {
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Link(tmp.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// DerivedKeys are the per-purpose keys of a store.
type DerivedKeys struct {
	ObjectID [MasterKeySize]byte // keyed BLAKE3 object ids (T1.1.4)
	AEAD     [MasterKeySize]byte // pack records (NewRecordCodec)
	Payload  [MasterKeySize]byte // event payloads (P1-FR-82)
	Label    [MasterKeySize]byte // action labels (T1.3.7)
}

// DeriveKeys derives the per-purpose keys from the master key with BLAKE3
// derive_key mode, one fixed context string per purpose, 32 bytes each.
func DeriveKeys(master [MasterKeySize]byte) DerivedKeys {
	var k DerivedKeys
	blake3.DeriveKey(ContextObjectID, master[:], k.ObjectID[:])
	blake3.DeriveKey(ContextAEAD, master[:], k.AEAD[:])
	blake3.DeriveKey(ContextPayload, master[:], k.Payload[:])
	blake3.DeriveKey(ContextLabel, master[:], k.Label[:])
	return k
}

// keychainTimeout bounds one keychain call. Unlocking the login keyring may
// show a prompt; go-keyring waits for its answer without a limit.
const keychainTimeout = 30 * time.Second

// OSKeychain is the OS keychain: Secret Service over the D-Bus session bus,
// through go-keyring. Without a session bus address it fails at once, so
// D-Bus never autolaunches a bus (it would start dbus-launch).
type OSKeychain struct{}

// Get implements Keychain.
func (OSKeychain) Get(service, account string) (string, error) {
	if err := sessionBus(); err != nil {
		return "", err
	}
	return withTimeout(keychainTimeout, func() (string, error) {
		s, err := keyring.Get(service, account)
		if errors.Is(err, keyring.ErrNotFound) {
			return "", ErrNotInKeychain
		}
		return s, err
	})
}

// Set implements Keychain.
func (OSKeychain) Set(service, account, secret string) error {
	if err := sessionBus(); err != nil {
		return err
	}
	_, err := withTimeout(keychainTimeout, func() (string, error) {
		return "", keyring.Set(service, account, secret)
	})
	return err
}

// Probe reports whether the Secret Service answers on the session bus. It
// opens and closes a session and reads no item, so it shows no unlock
// prompt (rws doctor).
func (OSKeychain) Probe() error {
	if err := sessionBus(); err != nil {
		return err
	}
	_, err := withTimeout(5*time.Second, func() (string, error) {
		svc, err := ss.NewSecretService()
		if err != nil {
			return "", err
		}
		session, err := svc.OpenSession()
		if err != nil {
			return "", err
		}
		return "", svc.Close(session)
	})
	return err
}

func sessionBus() error {
	if !haveSessionBus(os.Getenv, "/run/user/"+strconv.Itoa(os.Getuid())) {
		return errors.New("no D-Bus session bus")
	}
	return nil
}

// haveSessionBus reports whether godbus finds a session bus address without
// autolaunching one: DBUS_SESSION_BUS_ADDRESS, or a bus or dbus-session
// file in the user's runtime directory /run/user/<uid>.
func haveSessionBus(getenv func(string) string, runUserDir string) bool {
	if a := getenv("DBUS_SESSION_BUS_ADDRESS"); a != "" && a != "autolaunch:" {
		return true
	}
	for _, name := range []string{"bus", "dbus-session"} {
		if _, err := os.Stat(filepath.Join(runUserDir, name)); err == nil {
			return true
		}
	}
	return false
}

// withTimeout runs f and gives up after d. f keeps running in the
// background; its result is dropped.
func withTimeout(d time.Duration, f func() (string, error)) (string, error) {
	type result struct {
		s   string
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := f()
		done <- result{s, err}
	}()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case r := <-done:
		return r.s, r.err
	case <-t.C:
		return "", fmt.Errorf("keychain did not answer within %v", d)
	}
}
