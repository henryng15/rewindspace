package mounts

import (
	"os"
	"path/filepath"
	"testing"
)

// On the default case-insensitive APFS a folder opens under other cases
// and under the other Unicode form. RealPath gives the name as stored, in
// the bytes its creator used (S8 section 7).
func TestResolveRootCase(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, stored, typed string }{
		{"case", "Proj/Sub Dir", "pROJ/sub dir"},
		{"stored NFC, typed NFD", "nfc-caf\u00e9", "NFC-Cafe\u0301"},
		{"stored NFD, typed NFC", "nfd-cafe\u0301", "NFD-Caf\u00e9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := filepath.Join(base, tc.stored)
			if err := os.MkdirAll(want, 0o700); err != nil {
				t.Fatal(err)
			}
			typed := filepath.Join(base, tc.typed)
			if _, err := os.Stat(typed); err != nil {
				t.Skipf("the volume is case-sensitive: %v", err)
			}
			got, err := RealPath(typed)
			if err != nil || got != want {
				t.Errorf("RealPath(%q) = %q, %v, want %q", typed, got, err, want)
			}
		})
	}
}
