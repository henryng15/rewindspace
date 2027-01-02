package capture

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// T1.9.4 (phase 1 macOS section 2.3): on APFS setting an mtime older than
// the birth time, as a restore does, moves the birth time back (S8). The
// identity check of a second read still takes the file for the one read,
// and another file has another inode.
func TestBirthTimeAfterMtime(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "a", "read")
	name := filepath.Join(h.root, "a")
	read, born, err := LstatBorn(h.root, "a")
	if err != nil {
		t.Fatal(err)
	}
	if born == 0 || born > read.CtimeNs {
		t.Fatalf("birth time %d, ctime %d: want a birth time not after the ctime", born, read.CtimeNs)
	}

	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	setTimes := func(name string) {
		t.Helper()
		if err := os.Chtimes(name, old, old); err != nil {
			t.Fatal(err)
		}
	}
	setTimes(name)
	st, moved, err := LstatBorn(h.root, "a")
	if err != nil {
		t.Fatal(err)
	}
	if moved != old.UnixNano() {
		t.Errorf("birth time after an older mtime = %d (was %d), want the mtime %d", moved, born, old.UnixNano())
	}
	if st.Inode != read.Inode || st.MtimeNs != old.UnixNano() {
		t.Errorf("stat after setting the mtime = %+v, want inode %d and mtime %d", st, read.Inode, old.UnixNano())
	}
	if !h.s.readHere("a", read) {
		t.Error("the file with an older mtime is taken for another file")
	}
	put(t, h.root, "a", "written in place")
	if !h.s.readHere("a", read) {
		t.Error("the file written in place is taken for another file")
	}

	// A newer file whose times are set before it moves in, so that its
	// birth time says it is older than the read.
	other := filepath.Join(t.TempDir(), "x")
	if err := os.WriteFile(other, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	setTimes(other)
	if err := os.Rename(other, name); err != nil {
		t.Fatal(err)
	}
	if h.s.readHere("a", read) {
		t.Error("another file with an older birth time is taken for the file read")
	}
}
