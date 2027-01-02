package mounts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

// A mount of Table whose type only Linux accepts, for example ext4 over
// FUSE, is untested on macOS.
func TestTableLinuxTypeUntested(t *testing.T) {
	m := Mount{Type: "ext4", Options: "rw,local", fsid: [2]int32{1, 0}}
	if c := m.Class(); c != Untested {
		t.Errorf("class %v, want untested", c)
	}
}

// Case-sensitive APFS is deferred (phase 1 macOS, section 1), so it is
// refused, with a reason that names it.
func TestCaseSensitiveAPFSRefused(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	img, mnt := filepath.Join(dir, "cs.dmg"), filepath.Join(dir, "mnt")
	if err := os.Mkdir(mnt, 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("hdiutil", args...).CombinedOutput(); err != nil {
			t.Fatalf("hdiutil %v: %v: %s", args, err, out)
		}
	}
	run("create", "-size", "40m", "-fs", "Case-sensitive APFS", "-volname", "rwscs", img)
	run("attach", "-nobrowse", "-mountpoint", mnt, img)
	t.Cleanup(func() { run("detach", "-force", mnt) })
	list, err := Table()
	if err != nil {
		t.Fatalf("Table: %v", err)
	}
	m, ok := For(list, mnt)
	if !ok || m.Type != "apfs" || m.Class() != Untested || !strings.Contains(m.Reason(), "case-sensitive") {
		t.Errorf("For(%q) = %+v, %v (class %v, reason %q), want case-sensitive APFS refused",
			mnt, m, ok, m.Class(), m.Reason())
	}
}
