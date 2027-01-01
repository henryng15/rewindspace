package mounts

import (
	"os"
	"path/filepath"
	"testing"
)

// The home folder is on the Data volume through the firmlink /Users, so
// its path has no prefix in common with that mount point: the longest
// prefix would give the read-only system volume at "/" (S8 section 6).
func TestForDataVolume(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if home, err = filepath.EvalSymlinks(home); err != nil {
		t.Fatal(err)
	}
	list, err := Table()
	if err != nil {
		t.Fatalf("Table: %v", err)
	}
	m, ok := For(list, home)
	if !ok || m.Dir != "/System/Volumes/Data" || m.Type != "apfs" || m.Class() != Supported {
		t.Errorf("For(%q) = %+v, %v (class %v), want the apfs Data volume, supported", home, m, ok, m.Class())
	}
	if root, ok := For(list, "/"); !ok || root.Dir != "/" {
		t.Errorf(`For("/") = %+v, %v, want the mount at "/"`, root, ok)
	}
	if m, ok := For(list, "/dev"); !ok || m.Type != "devfs" || !m.Class().Refused() {
		t.Errorf(`For("/dev") = %+v, %v, want devfs, refused`, m, ok)
	}
	// APFS without MNT_LOCAL is refused (G1).
	if c := (Mount{Type: "apfs", Options: "rw"}).Class(); !c.Refused() {
		t.Errorf("apfs that is not local: class %v, want refused", c)
	}
}
