package store

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
)

// fakeKeychain is an in-memory Keychain. The real keychain is never used in
// tests.
type fakeKeychain struct {
	items          map[string]string // service + "\x00" + account
	getErr, setErr error
	gets, sets     int
}

func (f *fakeKeychain) Get(service, account string) (string, error) {
	f.gets++
	if f.getErr != nil {
		return "", f.getErr
	}
	v, ok := f.items[service+"\x00"+account]
	if !ok {
		return "", ErrNotInKeychain
	}
	return v, nil
}

func (f *fakeKeychain) Set(service, account, secret string) error {
	f.sets++
	if f.setErr != nil {
		return f.setErr
	}
	if f.items == nil {
		f.items = map[string]string{}
	}
	f.items[service+"\x00"+account] = secret
	return nil
}

var errNoBus = errors.New("no D-Bus session bus")

func availableKeychain() *fakeKeychain { return &fakeKeychain{items: map[string]string{}} }

func unavailableKeychain() *fakeKeychain {
	return &fakeKeychain{getErr: errNoBus, setErr: errNoBus}
}

const testKeyStoreID = "0b8f6d9e-2c41-4f7a-9d3e-5a1c7b2e8f60"

// newDataDir returns a $DATA_DIR path that does not exist yet.
func newDataDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "rewindspace")
}

func keyPath(dataDir string) string { return filepath.Join(dataDir, KeysDirName, KeyFileName) }
func markerPath(dataDir string) string {
	return filepath.Join(dataDir, KeysDirName, KeychainMarkerName)
}

func exists(t *testing.T, p string) bool {
	t.Helper()
	_, err := os.Lstat(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

type keyFunc func(dataDir, storeID string, kc Keychain) ([MasterKeySize]byte, KeySource, error)

func openKey(t *testing.T, dataDir string, kc Keychain, want KeySource) [MasterKeySize]byte {
	t.Helper()
	return checkKey(t, "OpenMasterKey", OpenMasterKey, dataDir, kc, want)
}

func createKey(t *testing.T, dataDir string, kc Keychain, want KeySource) [MasterKeySize]byte {
	t.Helper()
	return checkKey(t, "CreateMasterKey", CreateMasterKey, dataDir, kc, want)
}

func checkKey(t *testing.T, name string, f keyFunc, dataDir string, kc Keychain, want KeySource) [MasterKeySize]byte {
	t.Helper()
	key, src, err := f(dataDir, testKeyStoreID, kc)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if src != want {
		t.Fatalf("%s source %v, want %v", name, src, want)
	}
	if key == ([MasterKeySize]byte{}) {
		t.Fatalf("%s returned the zero key", name)
	}
	return key
}

// P1-FR-80, keychain path: the key is created once in the keychain under
// service rewindspace and account = store id, and reloaded from there.
func TestMasterKeyKeychainPath(t *testing.T) {
	dir := newDataDir(t)
	kc := availableKeychain()
	first := createKey(t, dir, kc, KeyInKeychain)
	if _, ok := kc.items[KeychainService+"\x00"+testKeyStoreID]; !ok || len(kc.items) != 1 {
		t.Fatalf("keychain items %v, want one under %q/%q", kc.items, KeychainService, testKeyStoreID)
	}
	if exists(t, keyPath(dir)) {
		t.Error("a key file was written although the keychain works")
	}
	if !exists(t, markerPath(dir)) {
		t.Error("no keychain marker: a later keychain failure could create a second key")
	}
	if m := mode(t, markerPath(dir)); m != 0o600 {
		t.Errorf("marker mode %v, want 0600", m)
	}
	if m := mode(t, filepath.Join(dir, KeysDirName)); m != 0o700 {
		t.Errorf("keys dir mode %v, want 0700", m)
	}
	sets := kc.sets
	if again := openKey(t, dir, kc, KeyInKeychain); again != first {
		t.Error("second open returned a different key")
	}
	if kc.sets != sets {
		t.Error("second open wrote to the keychain again")
	}
}

// P1-FR-80, file path: no keychain, so the key goes to a 0600 file in a
// 0700 directory and is reloaded from there.
func TestMasterKeyFilePath(t *testing.T) {
	dir := newDataDir(t)
	first := createKey(t, dir, unavailableKeychain(), KeyInFile)
	if m := mode(t, keyPath(dir)); m != 0o600 {
		t.Errorf("key file mode %v, want 0600", m)
	}
	if m := mode(t, filepath.Join(dir, KeysDirName)); m != 0o700 {
		t.Errorf("keys dir mode %v, want 0700", m)
	}
	if exists(t, markerPath(dir)) {
		t.Error("keychain marker written for a file key")
	}
	if again := openKey(t, dir, unavailableKeychain(), KeyInFile); again != first {
		t.Error("second open returned a different key")
	}
	ents, err := os.ReadDir(filepath.Join(dir, KeysDirName))
	if err != nil || len(ents) != 1 {
		t.Errorf("keys dir holds %v (%v), want only %s", ents, err, KeyFileName)
	}

	// The keychain appears later: the file key stays in use and the
	// keychain is not touched.
	kc := availableKeychain()
	if again := openKey(t, dir, kc, KeyInFile); again != first {
		t.Error("open with a keychain returned a different key")
	}
	if kc.gets != 0 || kc.sets != 0 {
		t.Errorf("keychain used %d gets, %d sets for a file key", kc.gets, kc.sets)
	}
}

// A keychain that answers Get but refuses Set (locked, read-only) on a new
// store falls back to the file.
func TestMasterKeyKeychainSetFails(t *testing.T) {
	dir := newDataDir(t)
	kc := availableKeychain()
	kc.setErr = errors.New("collection is locked")
	first := createKey(t, dir, kc, KeyInFile)
	if exists(t, markerPath(dir)) {
		t.Error("keychain marker written although Set failed")
	}
	if again := openKey(t, dir, kc, KeyInFile); again != first {
		t.Error("second open returned a different key")
	}
}

// Once the key is in the keychain, a failing or empty keychain is an error.
// It never falls back to a new key file: that key could not read the
// history written with the old one.
func TestMasterKeyKeychainFailsLater(t *testing.T) {
	dir := newDataDir(t)
	createKey(t, dir, availableKeychain(), KeyInKeychain)

	_, _, err := OpenMasterKey(dir, testKeyStoreID, unavailableKeychain())
	if !errors.Is(err, ErrKeyUnavailable) || !errors.Is(err, errNoBus) {
		t.Errorf("failing keychain: err %v, want ErrKeyUnavailable wrapping the keychain error", err)
	}
	_, _, err = OpenMasterKey(dir, testKeyStoreID, availableKeychain())
	if !errors.Is(err, ErrKeyUnavailable) {
		t.Errorf("keychain without the item: err %v, want ErrKeyUnavailable", err)
	}
	if exists(t, keyPath(dir)) {
		t.Error("a key file was created after the keychain failed")
	}
}

// A crash between storing the key in the keychain and writing the marker:
// the next open finds the key in the keychain and writes the marker.
func TestMasterKeyKeychainWithoutMarker(t *testing.T) {
	dir := newDataDir(t)
	kc := availableKeychain()
	first := createKey(t, dir, kc, KeyInKeychain)
	if err := os.Remove(markerPath(dir)); err != nil {
		t.Fatal(err)
	}
	// Opening an initialised store never guesses: the marker is gone.
	if _, _, err := OpenMasterKey(dir, testKeyStoreID, kc); !errors.Is(err, ErrKeyUnavailable) {
		t.Errorf("open without marker: err %v, want ErrKeyUnavailable", err)
	}
	// Store initialisation is retried after the crash and finds the key.
	if again := createKey(t, dir, kc, KeyInKeychain); again != first {
		t.Error("open without marker returned a different key")
	}
	if !exists(t, markerPath(dir)) {
		t.Error("marker not restored")
	}
}

func TestMasterKeyRandomPerStore(t *testing.T) {
	a := createKey(t, newDataDir(t), unavailableKeychain(), KeyInFile)
	b := createKey(t, newDataDir(t), unavailableKeychain(), KeyInFile)
	if a == b {
		t.Error("two new stores got the same key")
	}
}

func TestMasterKeyPermissions(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string)
	}{
		{"key file 0644", func(t *testing.T, dir string) { chmod(t, keyPath(dir), 0o644) }},
		{"key file 0640", func(t *testing.T, dir string) { chmod(t, keyPath(dir), 0o640) }},
		{"key file 0604", func(t *testing.T, dir string) { chmod(t, keyPath(dir), 0o604) }},
		{"keys dir 0755", func(t *testing.T, dir string) { chmod(t, filepath.Join(dir, KeysDirName), 0o755) }},
		{"keys dir 0710", func(t *testing.T, dir string) { chmod(t, filepath.Join(dir, KeysDirName), 0o710) }},
		{"key file is a symlink", func(t *testing.T, dir string) {
			target := filepath.Join(t.TempDir(), "elsewhere.key")
			if err := os.Rename(keyPath(dir), target); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, keyPath(dir)); err != nil {
				t.Fatal(err)
			}
		}},
		{"keys dir is a symlink", func(t *testing.T, dir string) {
			target := filepath.Join(t.TempDir(), "keys")
			if err := os.Rename(filepath.Join(dir, KeysDirName), target); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(dir, KeysDirName)); err != nil {
				t.Fatal(err)
			}
		}},
		{"key file is a directory", func(t *testing.T, dir string) {
			if err := os.Remove(keyPath(dir)); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(keyPath(dir), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := newDataDir(t)
			createKey(t, dir, unavailableKeychain(), KeyInFile)
			tc.setup(t, dir)
			_, _, err := OpenMasterKey(dir, testKeyStoreID, unavailableKeychain())
			if !errors.Is(err, ErrKeyPermissions) {
				t.Errorf("err %v, want ErrKeyPermissions", err)
			}
		})
	}
}

func chmod(t *testing.T, p string, m fs.FileMode) {
	t.Helper()
	if err := os.Chmod(p, m); err != nil {
		t.Fatal(err)
	}
}

// Files owned by another user are refused. The test cannot chown, so it
// opens the store as if it ran under another uid.
func TestMasterKeyForeignOwner(t *testing.T) {
	for _, src := range []struct {
		name string
		kc   func() *fakeKeychain
		want KeySource
	}{{"file", unavailableKeychain, KeyInFile}, {"keychain", availableKeychain, KeyInKeychain}} {
		t.Run(src.name, func(t *testing.T) {
			dir := newDataDir(t)
			kc := src.kc()
			createKey(t, dir, kc, src.want)
			_, _, err := openMasterKey(dir, testKeyStoreID, kc, os.Getuid()+1, false)
			if !errors.Is(err, ErrKeyPermissions) || !strings.Contains(err.Error(), "owned by uid") {
				t.Errorf("err %v, want ErrKeyPermissions naming the owner", err)
			}
		})
	}
	// A foreign keys dir also stops a new store from writing its key there.
	dir := newDataDir(t)
	if err := os.MkdirAll(filepath.Join(dir, KeysDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	_, _, err := openMasterKey(dir, testKeyStoreID, unavailableKeychain(), os.Getuid()+1, true)
	if !errors.Is(err, ErrKeyPermissions) {
		t.Errorf("new store, foreign keys dir: err %v, want ErrKeyPermissions", err)
	}
	if exists(t, keyPath(dir)) {
		t.Error("key file written into a foreign keys dir")
	}
}

func TestMasterKeyCorruptFile(t *testing.T) {
	dir := newDataDir(t)
	createKey(t, dir, unavailableKeychain(), KeyInFile)
	good, err := os.ReadFile(keyPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	flip := func(i int) []byte {
		b := bytes.Clone(good)
		if b[i] == '0' {
			b[i] = '1'
		} else {
			b[i] = '0'
		}
		return b
	}
	keyStart := len("rewindspace-key-v1 ")
	cases := map[string][]byte{
		"empty":            {},
		"truncated":        good[:50],
		"no newline":       good[:len(good)-1],
		"trailing data":    append(bytes.Clone(good), "x\n"...),
		"key digit flip":   flip(keyStart + 10),
		"check digit flip": flip(len(good) - 3),
		"uppercase hex":    bytes.ToUpper(good),
		"other version":    bytes.Replace(good, []byte("v1"), []byte("v2"), 1),
		"raw 32 bytes":     bytes.Repeat([]byte{7}, 32),
		"not hex":          bytes.Replace(good, good[keyStart:keyStart+4], []byte("zzzz"), 1),
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(keyPath(dir), content, 0o600); err != nil {
				t.Fatal(err)
			}
			_, _, err := OpenMasterKey(dir, testKeyStoreID, availableKeychain())
			if !errors.Is(err, ErrKeyCorrupt) {
				t.Errorf("err %v, want ErrKeyCorrupt", err)
			}
		})
	}
}

// A corrupt keychain item is an error, never replaced by a new key.
func TestMasterKeyCorruptKeychainItem(t *testing.T) {
	dir := newDataDir(t)
	kc := availableKeychain()
	kc.items[KeychainService+"\x00"+testKeyStoreID] = "garbage"
	if _, _, err := CreateMasterKey(dir, testKeyStoreID, kc); !errors.Is(err, ErrKeyCorrupt) {
		t.Errorf("err %v, want ErrKeyCorrupt", err)
	}
	if kc.sets != 0 || exists(t, keyPath(dir)) {
		t.Error("a corrupt keychain item was replaced by a new key")
	}
}

// A key file and a keychain marker together are ambiguous: refuse.
func TestMasterKeyFileAndMarker(t *testing.T) {
	dir := newDataDir(t)
	createKey(t, dir, unavailableKeychain(), KeyInFile)
	if err := os.WriteFile(markerPath(dir), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := OpenMasterKey(dir, testKeyStoreID, availableKeychain()); !errors.Is(err, ErrKeyCorrupt) {
		t.Errorf("err %v, want ErrKeyCorrupt", err)
	}
}

// Neither path works: no keychain, and the keys dir cannot be created.
func TestMasterKeyNeitherPathWorks(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(file, "rewindspace")
	_, _, err := CreateMasterKey(dir, testKeyStoreID, unavailableKeychain())
	if !errors.Is(err, ErrKeyUnavailable) || !errors.Is(err, errNoBus) || !strings.Contains(err.Error(), dir) {
		t.Errorf("err %v, want ErrKeyUnavailable with the keychain error and the path", err)
	}
}

func TestMasterKeyRejectsEmptyStoreID(t *testing.T) {
	if _, _, err := OpenMasterKey(newDataDir(t), "", availableKeychain()); err == nil {
		t.Error("OpenMasterKey: empty store id accepted")
	}
	if _, _, err := CreateMasterKey(newDataDir(t), "", availableKeychain()); err == nil {
		t.Error("CreateMasterKey: empty store id accepted")
	}
}

// Review finding 1: opening a store whose key is gone is an error and
// writes nothing. Only CreateMasterKey, at store initialisation, makes a
// key; a new key could not read the existing history.
func TestOpenMasterKeyNeverCreates(t *testing.T) {
	keysDir := func(dir string) string { return filepath.Join(dir, KeysDirName) }
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string)
	}{
		{"no store yet", func(t *testing.T, dir string) {}},
		{"key file removed", func(t *testing.T, dir string) {
			createKey(t, dir, unavailableKeychain(), KeyInFile)
			if err := os.Remove(keyPath(dir)); err != nil {
				t.Fatal(err)
			}
		}},
		{"keys dir removed", func(t *testing.T, dir string) {
			createKey(t, dir, unavailableKeychain(), KeyInFile)
			if err := os.RemoveAll(keysDir(dir)); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := newDataDir(t)
			tc.setup(t, dir)
			before := exists(t, keysDir(dir))
			for _, kc := range []*fakeKeychain{availableKeychain(), unavailableKeychain()} {
				_, _, err := OpenMasterKey(dir, testKeyStoreID, kc)
				if !errors.Is(err, ErrKeyUnavailable) {
					t.Errorf("err %v, want ErrKeyUnavailable", err)
				}
				if kc.sets != 0 {
					t.Error("OpenMasterKey stored a new key in the keychain")
				}
			}
			if exists(t, keyPath(dir)) || exists(t, markerPath(dir)) || exists(t, keysDir(dir)) != before {
				t.Error("OpenMasterKey wrote to the keys dir")
			}
		})
	}
}

// Review finding 2: the key went to the keychain but the marker cannot be
// written ($DATA_DIR is read-only). The error matches ErrKeyUnavailable,
// and the next CreateMasterKey recovers the key from the keychain.
func TestMasterKeyMarkerWriteFails(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory modes")
	}
	dir := newDataDir(t)
	if err := os.Mkdir(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	kc := availableKeychain()
	_, _, err := CreateMasterKey(dir, testKeyStoreID, kc)
	if !errors.Is(err, ErrKeyUnavailable) || kc.sets != 1 {
		t.Fatalf("err %v after %d sets, want ErrKeyUnavailable after storing the key", err, kc.sets)
	}
	stored, err := decodeKey([]byte(kc.items[KeychainService+"\x00"+testKeyStoreID]))
	if err != nil {
		t.Fatal(err)
	}
	chmod(t, dir, 0o700)
	if got := createKey(t, dir, kc, KeyInKeychain); got != stored {
		t.Error("retry did not recover the key stored in the keychain")
	}
}

// Golden vectors: master key 00 01 .. 1f. Cross-checked with the BLAKE3
// reference implementation (Python blake3 1.x, derive_key_context).
func TestDeriveKeysGolden(t *testing.T) {
	var master [MasterKeySize]byte
	for i := range master {
		master[i] = byte(i)
	}
	got := DeriveKeys(master)
	want := map[string]struct {
		key [MasterKeySize]byte
		hex string
	}{
		ContextObjectID: {got.ObjectID, "5cf91683b26bafa61261aa5b420034034ad8a1ee46a89e4c1307171c2a19fc54"},
		ContextAEAD:     {got.AEAD, "a896413da865da6a87bf557a05b4d8fcce680553e51c3f152def6957fb7231b6"},
		ContextPayload:  {got.Payload, "d5ccd2a8f4370b51aead15b3e55ab12be77bfbefbb02b29c93fd03c988bdbab8"},
		ContextLabel:    {got.Label, "4890c306cf0a903d745583f5bef30c02ea04a3bb187808f6b05dc6dc6b75a78c"},
	}
	for ctx, w := range want {
		if h := hex.EncodeToString(w.key[:]); h != w.hex {
			t.Errorf("%q: %s, want %s", ctx, h, w.hex)
		}
	}
	keys := [][MasterKeySize]byte{got.ObjectID, got.AEAD, got.Payload, got.Label}
	for i := range keys {
		for j := range i {
			if keys[i] == keys[j] {
				t.Error("two contexts derived the same key")
			}
		}
	}
	if DeriveKeys(master) != got {
		t.Error("DeriveKeys is not deterministic")
	}
	master[0] ^= 1
	if other := DeriveKeys(master); other.ObjectID == got.ObjectID || other.AEAD == got.AEAD || other.Payload == got.Payload || other.Label == got.Label {
		t.Error("a different master key derived an equal key")
	}
}

// The AEAD key works with the record codec.
func TestDerivedAEADKeyOpensCodec(t *testing.T) {
	k := DeriveKeys(createKey(t, newDataDir(t), unavailableKeychain(), KeyInFile))
	if _, err := NewRecordCodec(k.AEAD[:]); err != nil {
		t.Fatal(err)
	}
}

// OSKeychain maps go-keyring results. go-keyring's mock replaces the
// Secret Service, and the bus address only has to look present.
func TestOSKeychainWithMock(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("macOS does not use the Keychain: TestOSKeychainNotUsedOnMacOS")
	}
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent/rewindspace-test-bus")
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)

	var kc OSKeychain
	if _, err := kc.Get(KeychainService, testKeyStoreID); !errors.Is(err, ErrNotInKeychain) {
		t.Errorf("Get of a missing item: %v, want ErrNotInKeychain", err)
	}
	if err := kc.Set(KeychainService, "other-store", "secret"); err != nil {
		t.Fatal(err)
	}
	if got, err := kc.Get(KeychainService, "other-store"); err != nil || got != "secret" {
		t.Errorf("Get = %q, %v", got, err)
	}

	// The whole key manager over OSKeychain.
	dir := newDataDir(t)
	first := createKey(t, dir, kc, KeyInKeychain)
	if again := openKey(t, dir, kc, KeyInKeychain); again != first {
		t.Error("second open returned a different key")
	}

	locked := errors.New("collection is locked")
	keyring.MockInitWithError(locked)
	if _, err := kc.Get(KeychainService, testKeyStoreID); !errors.Is(err, locked) || errors.Is(err, ErrNotInKeychain) {
		t.Errorf("failing keychain: Get err %v", err)
	}
}

// Without a session bus address OSKeychain fails at once instead of letting
// D-Bus autolaunch a bus.
func TestHaveSessionBus(t *testing.T) {
	env := func(addr string) func(string) string {
		return func(k string) string {
			if k == "DBUS_SESSION_BUS_ADDRESS" {
				return addr
			}
			return ""
		}
	}
	empty := t.TempDir()
	withBus := t.TempDir()
	if err := os.WriteFile(filepath.Join(withBus, "bus"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	withSession := t.TempDir()
	if err := os.WriteFile(filepath.Join(withSession, "dbus-session"), []byte("DBUS_SESSION_BUS_ADDRESS=unix:abstract=/tmp/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, addr, dir string
		want            bool
	}{
		{"address set", "unix:path=/run/user/1000/bus", empty, true},
		{"no address, no bus socket", "", empty, false},
		{"autolaunch is not an address", "autolaunch:", empty, false},
		{"bus socket in the user runtime dir", "", withBus, true},
		{"dbus-session file in the user runtime dir", "", withSession, true},
	}
	for _, tc := range cases {
		if got := haveSessionBus(env(tc.addr), tc.dir); got != tc.want {
			t.Errorf("%s: haveSessionBus = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A keychain call that never returns (an unlock prompt nobody answers)
// times out.
func TestKeychainTimeout(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	start := time.Now()
	_, err := withTimeout(20*time.Millisecond, func() (string, error) {
		<-block
		return "late", nil
	})
	if err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Errorf("err %v, want a timeout", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v", d)
	}
	if got, err := withTimeout(time.Second, func() (string, error) { return "ok", nil }); got != "ok" || err != nil {
		t.Errorf("fast call = %q, %v", got, err)
	}
}
