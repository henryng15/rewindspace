package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// On macOS the master key stays in the 0600 key file and the Keychain is
// never called (phase-1-macos.md section 2): its calls hang while it is
// locked (S8). A D-Bus address in the environment, as the test harnesses
// set to turn the Linux keychain off, changes nothing.
func TestOSKeychainNotUsedOnMacOS(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(t.TempDir(), "no-bus"))
	var kc OSKeychain
	atOnce := func(name string, call func() error) {
		t.Helper()
		start := time.Now()
		err := call()
		if d := time.Since(start); d >= time.Second {
			t.Errorf("%s took %v, want an answer at once", name, d)
		}
		if err == nil || !strings.Contains(err.Error(), "not used on macOS") {
			t.Errorf("%s: %v, want an error that says the keychain is not used on macOS", name, err)
		}
	}
	atOnce("Get", func() error { _, err := kc.Get(KeychainService, testKeyStoreID); return err })
	atOnce("Set", func() error { return kc.Set(KeychainService, testKeyStoreID, "secret") })
	atOnce("Probe", kc.Probe)

	dir := newDataDir(t)
	start := time.Now()
	key := createKey(t, dir, kc, KeyInFile)
	if d := time.Since(start); d >= time.Second {
		t.Errorf("CreateMasterKey took %v, want under 1s", d)
	}
	if again := openKey(t, dir, kc, KeyInFile); again != key {
		t.Error("second open returned a different key")
	}
}
