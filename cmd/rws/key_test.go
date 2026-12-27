package main

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/henryng15/rewindspace/internal/store"
)

// memKeychain is an in-memory keychain for the key commands; tests never
// reach the user's real one.
type memKeychain struct{ items map[string]string }

func (m *memKeychain) Get(service, account string) (string, error) {
	v, ok := m.items[service+"\x00"+account]
	if !ok {
		return "", store.ErrNotInKeychain
	}
	return v, nil
}

func (m *memKeychain) Set(service, account, secret string) error {
	m.items[service+"\x00"+account] = secret
	return nil
}

// keyStore is a store with one protected folder holding stored copies.
type keyStore struct {
	e    env
	root string
	sid  string
	kc   *memKeychain
	key  [store.MasterKeySize]byte
	// inKeychain: the key is in kc and keys/ holds the marker, else it is
	// in keys/master.key.
	inKeychain bool
}

// newKeyStore registers a folder with a daemon, which stops after, and
// stores two objects in its workspace. The daemon finds no keychain, so
// the key goes to keys/master.key; with inKeychain the test then moves it
// to kc and writes the marker, as a store made with a keychain has.
func newKeyStore(t *testing.T, inKeychain bool) keyStore {
	t.Helper()
	e := newEnv(t)
	d := startDaemon(t, e)
	root := fsckRoot(t)
	id := registerRoot(t, e, root)
	d.kill()
	putObjects(t, e, id, 2)
	s := keyStore{e: e, root: root, sid: storeID(t, e), kc: &memKeychain{items: map[string]string{}}, inKeychain: inKeychain}
	var err error
	s.key, _, err = store.OpenMasterKey(e.dataDir(), s.sid, noKeychain{})
	if err != nil {
		t.Fatal(err)
	}
	if inKeychain {
		b, err := os.ReadFile(s.keyFile())
		if err != nil {
			t.Fatal(err)
		}
		s.kc.items[store.KeychainService+"\x00"+s.sid] = strings.TrimSuffix(string(b), "\n")
		if err := os.Remove(s.keyFile()); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(s.marker(), []byte("in the keychain\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got, _, err := store.OpenMasterKey(e.dataDir(), s.sid, s.kc); err != nil || got != s.key {
		t.Fatalf("OpenMasterKey of the test store: %v", err)
	}
	return s
}

func (s keyStore) keysDir() string { return filepath.Join(s.e.dataDir(), store.KeysDirName) }
func (s keyStore) keyFile() string { return filepath.Join(s.keysDir(), store.KeyFileName) }
func (s keyStore) marker() string  { return filepath.Join(s.keysDir(), store.KeychainMarkerName) }

// lose removes the keychain item and the key file, as a lost keychain or
// a deleted file does; the marker of a keychain store stays.
func (s keyStore) lose(t *testing.T) {
	t.Helper()
	delete(s.kc.items, store.KeychainService+"\x00"+s.sid)
	if err := os.Remove(s.keyFile()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if _, _, err := store.OpenMasterKey(s.e.dataDir(), s.sid, s.kc); !errors.Is(err, store.ErrKeyUnavailable) {
		t.Fatalf("OpenMasterKey after the loss: %v, want ErrKeyUnavailable", err)
	}
}

// files returns the names and contents under keys/.
func (s keyStore) files(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	entries, err := os.ReadDir(s.keysDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, en := range entries {
		b, err := os.ReadFile(filepath.Join(s.keysDir(), en.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[en.Name()] = string(b)
	}
	return out
}

// key runs rws key in this process with s.kc as the keychain and, when
// terminal is set, a terminal on stdin that types answer.
func (s keyStore) run(t *testing.T, terminal bool, answer string, args ...string) result {
	t.Helper()
	for _, kv := range []string{"XDG_RUNTIME_DIR=run", "XDG_STATE_HOME=state", "XDG_DATA_HOME=data", "HOME=home"} {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, s.e.root+"/"+v)
	}
	oldIn, oldTerm, oldKC := stdin, isTerminal, keychain
	t.Cleanup(func() { stdin, isTerminal, keychain = oldIn, oldTerm, oldKC })
	stdin, isTerminal, keychain = strings.NewReader(answer), func() bool { return terminal }, s.kc
	var stdout, stderr bytes.Buffer
	code := run(append([]string{"key"}, args...), &stdout, &stderr)
	r := result{stdout: stdout.String(), stderr: stderr.String(), code: code}
	if k := hex.EncodeToString(s.key[:]); strings.Contains(r.stdout, k) || strings.Contains(r.stderr, k) {
		t.Errorf("rws key %v printed the key", args)
	}
	return r
}

func storeKinds() []struct {
	name       string
	inKeychain bool
} {
	return []struct {
		name       string
		inKeychain bool
	}{{"keychain store", true}, {"key file store", false}}
}

func absent(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err != nil
}

// T1.6.6: rws key export writes the key after an interactive yes, and
// rws key import of that file recovers a store whose key was lost.
func TestKeyExportImport(t *testing.T) {
	for _, kind := range storeKinds() {
		t.Run(kind.name, func(t *testing.T) {
			s := newKeyStore(t, kind.inKeychain)
			out := t.TempDir()
			dest := filepath.Join(out, "rewindspace.key")

			if r := s.run(t, false, "yes\n", "export", dest); r.code != 1 || !strings.Contains(r.stderr, "terminal") || !absent(t, dest) {
				t.Errorf("export without a terminal: %+v", r)
			}
			for _, answer := range []string{"", "\n", "y\n", "no\n"} {
				r := s.run(t, true, answer, "export", dest)
				if r.code != 1 || !strings.Contains(r.stdout, "Nothing was written") || !absent(t, dest) {
					t.Errorf("export, answer %q: %+v", answer, r)
				}
				if !strings.Contains(r.stdout, "Anyone who has this file can read the history") {
					t.Errorf("export, answer %q: the confirmation does not say what the file allows:\n%s", answer, r.stdout)
				}
			}

			existing := filepath.Join(out, "existing")
			if err := os.WriteFile(existing, []byte("keep\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if r := s.run(t, true, "yes\n", "export", existing); r.code != 1 || !strings.Contains(r.stderr, "already exists") {
				t.Errorf("export to an existing file: %+v", r)
			}
			if b, _ := os.ReadFile(existing); string(b) != "keep\n" {
				t.Errorf("the existing file was changed: %q", b)
			}

			// Inside the protected folder, directly or through a symlink.
			link := filepath.Join(out, "into-workspace")
			if err := os.Symlink(s.root, link); err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{filepath.Join(s.root, "rewindspace.key"), filepath.Join(link, "rewindspace.key")} {
				r := s.run(t, true, "yes\n", "export", p)
				if r.code != 1 || !strings.Contains(r.stderr, "inside the protected folder "+s.root) {
					t.Errorf("export to %s: %+v", p, r)
				}
			}
			if !absent(t, filepath.Join(s.root, "rewindspace.key")) {
				t.Error("a key file was written inside the workspace")
			}

			// T1.6.6 review (5cee6e5) nit 3: inside the store, where
			// keys/master.key next to a marker would make the key
			// unreadable, directly or through a symlink.
			storeLink := filepath.Join(out, "into-store")
			if err := os.Symlink(s.e.dataDir(), storeLink); err != nil {
				t.Fatal(err)
			}
			inStore := []string{filepath.Join(s.keysDir(), "export.key"), filepath.Join(storeLink, "export.key")}
			if kind.inKeychain {
				inStore = append(inStore, s.keyFile())
			}
			for _, p := range inStore {
				r := s.run(t, true, "yes\n", "export", p)
				if r.code != 1 || !strings.Contains(r.stderr, "inside the Rewindspace store") {
					t.Errorf("export to %s: %+v", p, r)
				}
			}
			if !absent(t, filepath.Join(s.keysDir(), "export.key")) || !absent(t, filepath.Join(s.e.dataDir(), "export.key")) {
				t.Error("a key file was written inside the store")
			}
			if kind.inKeychain && !absent(t, s.keyFile()) {
				t.Error("a key file was written next to the keychain marker")
			}

			r := s.run(t, true, "yes\n", "export", dest)
			if r.code != 0 || !strings.Contains(r.stdout, "Wrote the master key to "+dest) {
				t.Fatalf("export: %+v", r)
			}
			fi, err := os.Lstat(dest)
			if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
				t.Fatalf("exported file: %v, mode %v, want a regular 0600 file", err, fi.Mode())
			}

			s.lose(t)
			r = s.run(t, false, "", "import", dest)
			if r.code != 0 || !strings.Contains(r.stdout, "Installed the key") {
				t.Fatalf("import: %+v", r)
			}
			key, src, err := store.OpenMasterKey(s.e.dataDir(), s.sid, s.kc)
			if err != nil || key != s.key || src != store.KeyInFile {
				t.Errorf("OpenMasterKey after the import: %v, same key %v, source %v", err, key == s.key, src)
			}
		})
	}
}

// encodedKey is key in the key file encoding, with its newline.
func encodedKey(key [store.MasterKeySize]byte) []byte {
	sum := blake3.Sum256(key[:])
	return []byte("rewindspace-key-v1 " + hex.EncodeToString(key[:]) + " " + hex.EncodeToString(sum[:8]) + "\n")
}

// T1.6.6: rws key import refuses a damaged file, a key that does not open
// the store and a store whose key works, and changes nothing.
func TestKeyImportRefuses(t *testing.T) {
	for _, kind := range storeKinds() {
		t.Run(kind.name, func(t *testing.T) {
			s := newKeyStore(t, kind.inKeychain)
			dir := t.TempDir()
			good := filepath.Join(dir, "good")
			if err := os.WriteFile(good, encodedKey(s.key), 0o600); err != nil {
				t.Fatal(err)
			}

			before := s.files(t)
			r := s.run(t, false, "", "import", good)
			if r.code != 1 || !strings.Contains(r.stderr, "works") {
				t.Errorf("import on a store whose key works: %+v", r)
			}
			if after := s.files(t); !maps.Equal(before, after) {
				t.Errorf("keys/ changed: %v, was %v", after, before)
			}

			s.lose(t)
			before = s.files(t)
			damaged := encodedKey(s.key)
			damaged[len("rewindspace-key-v1 ")+3] ^= 1
			var other [store.MasterKeySize]byte
			other[0] = 1
			for _, c := range []struct {
				name, content, want string
			}{
				{"damaged", string(damaged), "corrupt"},
				{"not a key", "hello\n", "corrupt"},
				{"key of another store", string(encodedKey(other)), "does not open"},
			} {
				p := filepath.Join(dir, strings.ReplaceAll(c.name, " ", "-"))
				if err := os.WriteFile(p, []byte(c.content), 0o600); err != nil {
					t.Fatal(err)
				}
				r := s.run(t, false, "", "import", p)
				if r.code != 1 || !strings.Contains(r.stderr, c.want) {
					t.Errorf("import of a %s file: %+v, want exit 1 and %q", c.name, r, c.want)
				}
				if after := s.files(t); !maps.Equal(before, after) {
					t.Errorf("%s: keys/ changed: %v, was %v", c.name, after, before)
				}
			}
			if _, _, err := store.OpenMasterKey(s.e.dataDir(), s.sid, s.kc); !errors.Is(err, store.ErrKeyUnavailable) {
				t.Errorf("OpenMasterKey after the refused imports: %v, want ErrKeyUnavailable", err)
			}

			// The import writes the store, so it waits for the daemon to stop.
			startDaemon(t, s.e)
			if r := s.run(t, false, "", "import", good); r.code != 1 || !strings.Contains(r.stderr, "in use") {
				t.Errorf("import while the daemon runs: %+v", r)
			}
		})
	}
}

func TestKeyUsage(t *testing.T) {
	s := keyStore{e: newEnv(t), kc: &memKeychain{items: map[string]string{}}}
	for _, args := range [][]string{{}, {"export"}, {"import"}, {"export", "a", "b"}, {"rotate", "a"}} {
		if r := s.run(t, true, "yes\n", args...); r.code != 2 || !strings.Contains(r.stderr, "rws key export") {
			t.Errorf("rws key %v: %+v, want exit 2 and the usage", args, r)
		}
	}
}
