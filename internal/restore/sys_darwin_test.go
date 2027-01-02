package restore

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

// A folder whose filesystem is not the one the mount table gave is not
// written into; one that it did give is.
func TestApplyMountCheck(t *testing.T) {
	e := newEnv(t)
	a, _ := e.applier()
	e.must(os.MkdirAll(filepath.Join(e.root, "m"), 0o755))
	var st unix.Stat_t
	e.must(unix.Stat(e.root, &st))
	a.Mounts = map[string]uint64{"m": uint64(st.Dev) + 1000}
	wantOutcomes(t, e.apply(a, PolicySkip, e.write("m/a", "old", "new"), e.write("m/sub/b", "", "made"), e.write("c", "old", "new")),
		map[string]string{"c": "applied", "m/a": "skipped unsupported_filesystem", "m/sub/b": "skipped unsupported_filesystem"})
	if e.read("m/a") != "old" || e.read("m/sub") != "-" {
		t.Errorf("changed on an unknown mount: %q %q", e.read("m/a"), e.read("m/sub"))
	}
	a.Mounts["m"] = uint64(st.Dev)
	wantOutcomes(t, e.apply(a, PolicySkip, e.write("m/a", "old", "new")), map[string]string{"m/a": "applied"})
}

// Spec 4.3 step 3: a symlink that is a temporary file, or whose mtime is
// set again, is synced itself, and APFS takes the full sync of it.
func TestApplySyncsSymlinks(t *testing.T) {
	e := newEnv(t)
	a, _ := e.applier()
	link := func(rel string) Item {
		it := Item{Path: rel, Target: e.target("a"), Expected: State{Absent: true}}
		it.Target.Symlink = true
		return it
	}
	e.must(os.Symlink("a", filepath.Join(e.root, "done")))
	var synced []string
	old := fsync
	t.Cleanup(func() { fsync = old })
	fsync = func(fd int) error {
		var st unix.Stat_t
		e.must(unix.Fstat(fd, &st))
		err := old(fd)
		if st.Mode&unix.S_IFMT == unix.S_IFLNK {
			synced = append(synced, fmt.Sprintf("%s %v", e.nameOf(fd), err))
		}
		return err
	}
	wantOutcomes(t, e.apply(a, PolicySkip, link("done"), link("l")), map[string]string{"done": "done", "l": "applied"})
	// Both get a temporary file; done is also set again.
	if want := []string{".done.rws-tmp-7 <nil>", ".l.rws-tmp-7 <nil>", "done <nil>"}; !slices.Equal(synced, want) {
		t.Errorf("synced links %q, want %q", synced, want)
	}
	// A restore of one item syncs its link too.
	synced = nil
	wantOutcomes(t, e.apply(a, PolicySkip, link("one")), map[string]string{"one": "applied"})
	if want := []string{".one.rws-tmp-7 <nil>"}; !slices.Equal(synced, want) {
		t.Errorf("synced links %q, want %q", synced, want)
	}
}
