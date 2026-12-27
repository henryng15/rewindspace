package store

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// T1.6.6: rws key export and rws key import (phase 1 section 5.9).

// exportStoreID is the store id of the stores in these tests: the hex form
// of testStoreID, which the pack headers hold.
var exportStoreID = hex.EncodeToString(testStoreID[:])

// storeWithRecord makes a store in dataDir whose key lives in kc when kc
// works, else in keys/master.key, and puts one object in a workspace, so
// a key can be checked against a pack record. It returns the key.
func storeWithRecord(t *testing.T, dataDir string, kc Keychain) [MasterKeySize]byte {
	t.Helper()
	key, _, err := CreateMasterKey(dataDir, exportStoreID, kc)
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(dataDir, WorkspacesDirName, "00112233445566778899aabbccddeeff")
	s := openObjStore(t, ws, DeriveKeys(key))
	mustPut(t, s, []byte("history worth a key"))
	s.close()
	return key
}

// exportTo writes key with WriteKeyFile to a new file and returns its
// path.
func exportTo(t *testing.T, key [MasterKeySize]byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rewindspace.key")
	if err := WriteKeyFile(path, key); err != nil {
		t.Fatalf("WriteKeyFile: %v", err)
	}
	return path
}

func TestWriteKeyFile(t *testing.T) {
	var key [MasterKeySize]byte
	copy(key[:], seqBytes(3, MasterKeySize))
	path := exportTo(t, key)
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want a regular 0600 file", fi.Mode())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := append(encodeKey(key), '\n'); !bytes.Equal(b, want) {
		t.Errorf("content %q, want the key file encoding %q", b, want)
	}
	got, err := readKeyFile(path, os.Getuid())
	if err != nil || got != key {
		t.Errorf("readKeyFile: %v, same key %v", err, got == key)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".*tmp*")); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}

	// An existing path is never replaced, also a dangling symlink.
	var other [MasterKeySize]byte
	if err := WriteKeyFile(path, other); !errors.Is(err, fs.ErrExist) {
		t.Errorf("WriteKeyFile over an existing file: %v, want fs.ErrExist", err)
	}
	if b2, _ := os.ReadFile(path); !bytes.Equal(b2, b) {
		t.Error("the existing file was changed")
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), link); err != nil {
		t.Fatal(err)
	}
	if err := WriteKeyFile(link, other); !errors.Is(err, fs.ErrExist) {
		t.Errorf("WriteKeyFile over a dangling symlink: %v, want fs.ErrExist", err)
	}
}

// The key of each kind of store survives losing its key file or
// keychain item through an export and an import.
func TestImportMasterKeyRecovers(t *testing.T) {
	for _, tc := range []struct {
		name string
		kc   *fakeKeychain
		src  KeySource
	}{{"keychain store", availableKeychain(), KeyInKeychain}, {"key file store", unavailableKeychain(), KeyInFile}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newDataDir(t)
			key := storeWithRecord(t, dir, tc.kc)
			got, src, err := OpenMasterKey(dir, exportStoreID, tc.kc)
			if err != nil || got != key || src != tc.src {
				t.Fatalf("OpenMasterKey: %v, source %v", err, src)
			}
			export := exportTo(t, key)

			// Lose the key: the keychain item and the key file.
			delete(tc.kc.items, KeychainService+"\x00"+exportStoreID)
			os.Remove(keyPath(dir))
			if _, _, err := OpenMasterKey(dir, exportStoreID, tc.kc); !errors.Is(err, ErrKeyUnavailable) {
				t.Fatalf("OpenMasterKey after the loss: %v, want ErrKeyUnavailable", err)
			}

			if err := ImportMasterKey(dir, exportStoreID, tc.kc, export); err != nil {
				t.Fatalf("ImportMasterKey: %v", err)
			}
			got, src, err = OpenMasterKey(dir, exportStoreID, tc.kc)
			if err != nil || got != key || src != KeyInFile {
				t.Errorf("OpenMasterKey after the import: %v, same key %v, source %v; want the key from %s", err, got == key, src, KeyFileName)
			}
			if exists(t, markerPath(dir)) {
				t.Error("the keychain marker is still there")
			}
			fi, err := os.Lstat(keyPath(dir))
			if err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("key file: %v, mode %v, want 0600", err, fi.Mode())
			}
			if tc.kc.sets > 1 {
				t.Errorf("the import wrote to the keychain (%d sets)", tc.kc.sets)
			}
		})
	}
}

// The whole keys directory lost: the import makes it again.
func TestImportMasterKeyWithoutKeysDir(t *testing.T) {
	dir := newDataDir(t)
	key := storeWithRecord(t, dir, unavailableKeychain())
	export := exportTo(t, key)
	if err := os.RemoveAll(filepath.Join(dir, KeysDirName)); err != nil {
		t.Fatal(err)
	}
	if err := ImportMasterKey(dir, exportStoreID, unavailableKeychain(), export); err != nil {
		t.Fatalf("ImportMasterKey: %v", err)
	}
	if got, _, err := OpenMasterKey(dir, exportStoreID, unavailableKeychain()); err != nil || got != key {
		t.Errorf("OpenMasterKey after the import: %v", err)
	}
}

// snapshotKeys returns the names and contents under keys/.
func snapshotKeys(t *testing.T, dataDir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	entries, err := os.ReadDir(filepath.Join(dataDir, KeysDirName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dataDir, KeysDirName, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = string(b)
	}
	return out
}

func TestImportMasterKeyRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		kc   func() *fakeKeychain
	}{{"keychain store", availableKeychain}, {"key file store", unavailableKeychain}} {
		t.Run(tc.name, func(t *testing.T) {
			kc := tc.kc()
			dir := newDataDir(t)
			key := storeWithRecord(t, dir, kc)
			good := exportTo(t, key)

			// The key works: nothing is changed.
			before := snapshotKeys(t, dir)
			if err := ImportMasterKey(dir, exportStoreID, kc, good); !errors.Is(err, ErrKeyNotLost) {
				t.Errorf("import on a store whose key works: %v, want ErrKeyNotLost", err)
			}
			if after := snapshotKeys(t, dir); !maps.Equal(before, after) {
				t.Errorf("keys/ changed: %v, was %v", after, before)
			}

			// Lose the key, then offer files that must be refused.
			delete(kc.items, KeychainService+"\x00"+exportStoreID)
			os.Remove(keyPath(dir))
			before = snapshotKeys(t, dir)

			b, err := os.ReadFile(good)
			if err != nil {
				t.Fatal(err)
			}
			damaged := bytes.Clone(b)
			damaged[len(keyHeader)+5] ^= 1 // a hex digit to another one
			var other [MasterKeySize]byte
			copy(other[:], seqBytes(0x40, MasterKeySize))
			cases := []struct {
				name    string
				content []byte
				want    error
			}{
				{"damaged", damaged, ErrKeyCorrupt},
				{"truncated", b[:40], ErrKeyCorrupt},
				{"no newline", b[:len(b)-1], ErrKeyCorrupt},
				{"empty", nil, ErrKeyCorrupt},
				{"key of another store", append(encodeKey(other), '\n'), ErrKeyMismatch},
			}
			for _, c := range cases {
				src := filepath.Join(t.TempDir(), "key")
				if err := os.WriteFile(src, c.content, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := ImportMasterKey(dir, exportStoreID, kc, src); !errors.Is(err, c.want) {
					t.Errorf("%s: %v, want %v", c.name, err, c.want)
				}
				if after := snapshotKeys(t, dir); !maps.Equal(before, after) {
					t.Errorf("%s: keys/ changed: %v, was %v", c.name, after, before)
				}
			}
			if err := ImportMasterKey(dir, exportStoreID, kc, filepath.Join(t.TempDir(), "missing")); err == nil {
				t.Error("a missing file was imported")
			}
		})
	}
}

// A keychain that does not answer, for good or for now, is the case the
// export is for: the key is checked against the store's records, so it is
// the same key, and the import installs it as the key file (orchestrator
// answer of 2026-12-26). A key of another store is still refused.
func TestImportMasterKeyKeychainFailing(t *testing.T) {
	dir := newDataDir(t)
	kc := availableKeychain()
	key := storeWithRecord(t, dir, kc)
	export := exportTo(t, key)
	kc.getErr = errNoBus

	var other [MasterKeySize]byte
	copy(other[:], seqBytes(0x40, MasterKeySize))
	wrong := filepath.Join(t.TempDir(), "other.key")
	if err := os.WriteFile(wrong, append(encodeKey(other), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshotKeys(t, dir)
	if err := ImportMasterKey(dir, exportStoreID, kc, wrong); !errors.Is(err, ErrKeyMismatch) {
		t.Errorf("import of another store's key while the keychain fails: %v, want ErrKeyMismatch", err)
	}
	if after := snapshotKeys(t, dir); !maps.Equal(before, after) {
		t.Errorf("keys/ changed: %v, was %v", after, before)
	}

	if err := ImportMasterKey(dir, exportStoreID, kc, export); err != nil {
		t.Fatalf("import while the keychain fails: %v", err)
	}
	if exists(t, markerPath(dir)) {
		t.Error("the keychain marker is still there")
	}
	got, src, err := OpenMasterKey(dir, exportStoreID, kc)
	if err != nil || got != key || src != KeyInFile {
		t.Errorf("OpenMasterKey after the import: %v, same key %v, source %v; want the key from %s", err, got == key, src, KeyFileName)
	}
}

// A damaged key file or unsafe permissions are not a lost key: a damaged
// key is never replaced.
func TestImportMasterKeyDamagedStoreKey(t *testing.T) {
	dir := newDataDir(t)
	key := storeWithRecord(t, dir, unavailableKeychain())
	export := exportTo(t, key)
	if err := os.WriteFile(keyPath(dir), []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ImportMasterKey(dir, exportStoreID, unavailableKeychain(), export); !errors.Is(err, ErrKeyNotLost) {
		t.Errorf("import over a damaged key file: %v, want ErrKeyNotLost", err)
	}
	if b, _ := os.ReadFile(keyPath(dir)); string(b) != "garbage\n" {
		t.Error("the damaged key file was replaced")
	}
}

// A store with no pack record gives nothing to check the key against.
func TestImportMasterKeyNoRecord(t *testing.T) {
	dir := newDataDir(t)
	key, _, err := CreateMasterKey(dir, exportStoreID, unavailableKeychain())
	if err != nil {
		t.Fatal(err)
	}
	export := exportTo(t, key)
	os.Remove(keyPath(dir))
	err = ImportMasterKey(dir, exportStoreID, unavailableKeychain(), export)
	if !errors.Is(err, ErrKeyMismatch) || !strings.Contains(err.Error(), "no history to recover") {
		t.Errorf("import on a store without records: %v, want ErrKeyMismatch that says there is no history to recover", err)
	}
	if exists(t, keyPath(dir)) {
		t.Error("a key file was installed")
	}
}

// failLink makes the link step fail with errno until the test ends.
func failLink(t *testing.T, errno syscall.Errno) {
	t.Helper()
	old := linkFile
	t.Cleanup(func() { linkFile = old })
	linkFile = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: errno}
	}
}

// T1.6.6 review (5cee6e5) item 1: FAT and exFAT have no hard links, and
// link returns EPERM there. The export then writes the file in place with
// O_EXCL, and still never replaces an existing file.
func TestWriteKeyFileWithoutHardLinks(t *testing.T) {
	// ENOSYS: a FUSE filesystem with no link handler (review of 616cc49,
	// nit 1).
	for _, errno := range []syscall.Errno{syscall.EPERM, syscall.ENOTSUP, syscall.ENOSYS} {
		t.Run(errno.Error(), func(t *testing.T) {
			failLink(t, errno)
			var key [MasterKeySize]byte
			copy(key[:], seqBytes(9, MasterKeySize))
			path := filepath.Join(t.TempDir(), "rewindspace.key")
			if err := WriteKeyFile(path, key); err != nil {
				t.Fatalf("WriteKeyFile: %v", err)
			}
			if got, err := readKeyFile(path, os.Getuid()); err != nil || got != key {
				t.Errorf("readKeyFile: %v, same key %v", err, got == key)
			}
			if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".*tmp*")); len(left) != 0 {
				t.Errorf("temporary files left: %v", left)
			}
			b, _ := os.ReadFile(path)
			if err := WriteKeyFile(path, [MasterKeySize]byte{}); !errors.Is(err, fs.ErrExist) {
				t.Errorf("WriteKeyFile over an existing file: %v, want fs.ErrExist", err)
			}
			if b2, _ := os.ReadFile(path); !bytes.Equal(b, b2) {
				t.Error("the existing file was changed")
			}
		})
	}
	// Another link error is not a filesystem without hard links.
	failLink(t, syscall.EIO)
	path := filepath.Join(t.TempDir(), "rewindspace.key")
	if err := WriteKeyFile(path, [MasterKeySize]byte{}); !errors.Is(err, syscall.EIO) {
		t.Errorf("WriteKeyFile with a failing link: %v, want EIO", err)
	}
	if exists(t, path) {
		t.Error("a file was written after an I/O error")
	}
}

// lostKeychainStore makes a keychain store with a record, loses its
// keychain item and returns the data dir, the keychain and the export.
func lostKeychainStore(t *testing.T) (string, *fakeKeychain, string, [MasterKeySize]byte) {
	t.Helper()
	dir := newDataDir(t)
	kc := availableKeychain()
	key := storeWithRecord(t, dir, kc)
	export := exportTo(t, key)
	delete(kc.items, KeychainService+"\x00"+exportStoreID)
	return dir, kc, export, key
}

// T1.6.6 review (5cee6e5) item 2: an import that fails after it removed
// the marker says so, and running it again finishes it.
func TestImportMasterKeyLinkFails(t *testing.T) {
	dir, kc, export, key := lostKeychainStore(t)
	failLink(t, syscall.EIO)
	err := ImportMasterKey(dir, exportStoreID, kc, export)
	if err == nil {
		t.Fatal("import with a failing link succeeded")
	}
	if exists(t, markerPath(dir)) {
		if errors.Is(err, ErrKeyImportUnfinished) {
			t.Errorf("the marker is still there, but the error says the import is unfinished: %v", err)
		}
	} else if !errors.Is(err, ErrKeyImportUnfinished) {
		t.Errorf("the marker is gone, but the error does not say so: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, KeysDirName, ".*tmp*")); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
	linkFile = os.Link
	if err := ImportMasterKey(dir, exportStoreID, kc, export); err != nil {
		t.Fatalf("import again: %v", err)
	}
	if got, _, err := OpenMasterKey(dir, exportStoreID, kc); err != nil || got != key {
		t.Errorf("OpenMasterKey after the second import: %v", err)
	}
}

// The temporary key file cannot be written: nothing is changed, and the
// marker stays.
func TestImportMasterKeyWriteFails(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes to a read-only folder")
	}
	dir, kc, export, _ := lostKeychainStore(t)
	keys := filepath.Join(dir, KeysDirName)
	if err := os.Chmod(keys, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(keys, 0o700) })
	err := ImportMasterKey(dir, exportStoreID, kc, export)
	if err == nil || errors.Is(err, ErrKeyImportUnfinished) {
		t.Errorf("import into a read-only keys folder: %v, want an error that changed nothing", err)
	}
	if !exists(t, markerPath(dir)) {
		t.Error("the marker was removed")
	}
}

// T1.6.6 review (5cee6e5) nit 4: a FIFO named as the file does not hang
// the import.
func TestImportMasterKeyFIFO(t *testing.T) {
	dir, kc, _, _ := lostKeychainStore(t)
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- ImportMasterKey(dir, exportStoreID, kc, fifo) }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrKeyCorrupt) {
			t.Errorf("import of a FIFO: %v, want ErrKeyCorrupt", err)
		}
	case <-time.After(5 * time.Second):
		os.WriteFile(fifo, nil, 0) // unblock the open
		t.Fatal("import of a FIFO hangs")
	}
}

// T1.6.6 review (616cc49) nit 2: the temporary key file is written before
// the marker is removed. With the disk full and keys/ writable, the
// import fails before any change: the marker stays, and the error is not
// ErrKeyImportUnfinished.
func TestImportMasterKeyTempFails(t *testing.T) {
	dir, kc, export, _ := lostKeychainStore(t)
	old := createTemp
	t.Cleanup(func() { createTemp = old })
	createTemp = func(dir, pattern string) (*os.File, error) {
		return nil, &fs.PathError{Op: "open", Path: filepath.Join(dir, pattern), Err: syscall.ENOSPC}
	}
	err := ImportMasterKey(dir, exportStoreID, kc, export)
	if !errors.Is(err, syscall.ENOSPC) || errors.Is(err, ErrKeyImportUnfinished) {
		t.Errorf("import with a full disk: %v, want ENOSPC and not ErrKeyImportUnfinished", err)
	}
	if !exists(t, markerPath(dir)) {
		t.Error("the marker was removed before the key was written")
	}
}
