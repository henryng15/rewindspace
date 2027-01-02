package osfs

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestStoredName: getattrlistat gives the stored name. Without it the list
// of the folder still answers, at the cost of reading every name.
func TestStoredName(t *testing.T) {
	root := tempDir(t)
	if err := os.Mkdir(filepath.Join(root, "Dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Dir", "File"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := openDir(t, root)
	sub := openDir(t, filepath.Join(root, "Dir"))
	for _, c := range []struct {
		dir          int
		asked, names string
	}{{dir, "dir", "Dir"}, {sub, "file", "File"}} {
		if got, err := storedName(c.dir, c.asked); err != nil || got != c.names {
			t.Errorf("storedName(%q) = %q, %v, want %q", c.asked, got, err, c.names)
		}
	}
	// A folder that can be searched and not read cannot be listed, so a
	// lookup there succeeds only by the stored name.
	if err := os.Chmod(filepath.Join(root, "Dir"), 0o100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "Dir"), 0o700) })
	if _, err := os.ReadDir(filepath.Join(root, "Dir")); err == nil {
		t.Fatal("the folder can still be listed")
	}
	if err := ExactName(dir, "Dir/File"); err != nil {
		t.Errorf("ExactName in a search-only folder = %v", err)
	}
}

// TestExactNameNormalization: a rename between the NFC and NFD forms of a
// name leaves the old form not there, as a rename of case does.
func TestExactNameNormalization(t *testing.T) {
	const nfc, nfd = "\u00e9", "e\u0301"
	root := tempDir(t)
	dir := openDir(t, root)
	for _, c := range [][2]string{{nfc, nfd}, {nfd, nfc}} {
		from, to := c[0], c[1]
		if err := os.WriteFile(filepath.Join(root, from), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(root, from), filepath.Join(root, to)); err != nil {
			t.Fatal(err)
		}
		if _, err := StatBeneath(dir, to); err != nil {
			t.Errorf("StatBeneath(%+q) = %v", to, err)
		}
		if _, err := StatBeneath(dir, from); !errors.Is(err, unix.ENOENT) {
			t.Errorf("StatBeneath(%+q) = %v, want ENOENT", from, err)
		}
		if err := os.Remove(filepath.Join(root, to)); err != nil {
			t.Fatal(err)
		}
	}
}

// TestExactNameCost logs what the exact-name check adds to StatBeneath, and
// what a lookup of a file with several links costs in a large folder.
func TestExactNameCost(t *testing.T) {
	root := tempDir(t)
	deep := filepath.Join(root, "a", "b", "c")
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	const entries = 10000
	large := filepath.Join(root, "large")
	if err := os.Mkdir(large, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range entries - 1 {
		if err := os.WriteFile(filepath.Join(large, strconv.Itoa(i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(filepath.Join(large, "0"), filepath.Join(large, "link")); err != nil {
		t.Fatal(err)
	}
	dir := openDir(t, root)
	measure := func(what string, n int, names []string, stat func(rel string) error) {
		start := time.Now()
		for i := range n {
			if err := stat(names[i%len(names)]); err != nil {
				t.Fatal(err)
			}
		}
		t.Logf("%s: %v per call", what, time.Since(start)/time.Duration(n))
	}
	// StatBeneath as it was before the check.
	before := func(rel string) error {
		parent, err := OpenBeneath(dir, path.Dir(rel), DirFlags)
		if err != nil {
			return err
		}
		defer unix.Close(parent)
		var st unix.Stat_t
		return unix.Fstatat(parent, path.Base(rel), &st, unix.AT_SYMLINK_NOFOLLOW)
	}
	after := func(rel string) error {
		_, err := StatBeneath(dir, rel)
		return err
	}
	one := []string{"a/b/c/f"}
	measure("StatBeneath without the check, depth 4", 2000, one, before)
	measure("StatBeneath, depth 4", 2000, one, after)
	// Names spread over the folder's list, each made a second link.
	var linked []string
	for i := 0; i < entries-1; i += 1000 {
		name := "large/" + strconv.Itoa(i)
		if i > 0 {
			if err := os.Link(filepath.Join(root, name), filepath.Join(root, "a", strconv.Itoa(i))); err != nil {
				t.Fatal(err)
			}
		}
		linked = append(linked, name)
	}
	measure("StatBeneath without the check, linked file among 10,000", 100, linked, before)
	measure("StatBeneath, linked file among 10,000", 100, linked, after)
}
