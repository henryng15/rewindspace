package capture

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/henryng15/rewindspace/internal/mounts"
)

// mountID is the id that the daemon gives the mount that holds p.
func mountID(t *testing.T, p string) int {
	t.Helper()
	list, err := mounts.Table()
	if err != nil {
		t.Fatalf("Table: %v", err)
	}
	m, ok := mounts.For(list, p)
	if !ok || m.ID == 0 {
		t.Fatalf("For(%q) = %+v, %v", p, m, ok)
	}
	return m.ID
}

// mountRead is the status of Scope.ReadFile with the mount ids ids.
func mountRead(t *testing.T, root, rel string, ids map[string]int) ReadStatus {
	t.Helper()
	var stored bool
	res, err := scopeFor(t, root).WithMounts(Mounts{IDs: ids}).ReadFile(root, rel, func(r io.Reader) ([32]byte, error) {
		stored = true
		_, err := io.Copy(io.Discard, r)
		return [32]byte{}, err
	})
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", rel, err)
	}
	if res.Status == ReadHidden && stored {
		t.Errorf("ReadFile(%s) handed a hidden file to put", rel)
	}
	return res.Status
}

// T1.9.4 (phase 1 macOS section 2.3, issue #71): the reader refuses a path
// whose filesystem is not one of the mounts that the scope knows on the way
// to it. The ids are those of mounts.Table, as the daemon's are.
func TestReadRefusesUnknownFilesystem(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	put(t, root, "sub/a.txt", "a")
	if err := os.Symlink("a.txt", filepath.Join(root, "sub/l")); err != nil {
		t.Fatal(err)
	}
	id := mountID(t, root)
	known := map[string]int{".": id}
	other := map[string]int{".": id + 100000}
	for _, tc := range []struct {
		name string
		ids  map[string]int
		rel  string
		want ReadStatus
	}{
		{"root's filesystem", known, "sub/a.txt", ReadDone},
		{"unknown", other, "sub/a.txt", ReadHidden},
		{"unknown, no file", other, "sub/gone.txt", ReadHidden},
		{"unknown, a folder", other, "sub", ReadHidden},
		{"known mount point above", map[string]int{".": id + 100000, "sub": id}, "sub/a.txt", ReadDone},
		{"known mount point elsewhere", map[string]int{".": id + 100000, "su": id}, "sub/a.txt", ReadHidden},
		{"gone", known, "sub/gone.txt", ReadVanished},
		{"no ids", nil, "sub/a.txt", ReadDone},
	} {
		if got := mountRead(t, root, tc.rel, tc.ids); got != tc.want {
			t.Errorf("%s: ReadFile = %d, want %d", tc.name, got, tc.want)
		}
	}
	for _, tc := range []struct {
		ids  map[string]int
		want ReadStatus
	}{{known, ReadDone}, {other, ReadHidden}} {
		target, res, err := scopeFor(t, root).WithMounts(Mounts{IDs: tc.ids}).ReadLink(root, "sub/l")
		if err != nil || res.Status != tc.want || (target != "") != (tc.want == ReadDone) {
			t.Errorf("ReadLink with ids %v = %q, %d, %v, want status %d", tc.ids, target, res.Status, err, tc.want)
		}
	}
}

// T1.9.4 (spec 6.3): a volume mounted after the mount table was read is
// neither read nor entered by a scan, until the table lists it. It mounts a
// disk image, which needs no root.
func TestMountMadeAfterTable(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	img, sub := filepath.Join(t.TempDir(), "v.dmg"), filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	rootID := mountID(t, root)
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("hdiutil", args...).CombinedOutput(); err != nil {
			t.Fatalf("hdiutil %v: %v: %s", args, err, out)
		}
	}
	run("create", "-size", "20m", "-fs", "APFS", "-volname", "rwsmount", img)
	run("attach", "-nobrowse", "-mountpoint", sub, img)
	t.Cleanup(func() { run("detach", "-force", sub) })
	put(t, root, "sub/a.txt", "a")

	stale := Mounts{IDs: map[string]int{".": rootID}}
	scope := scopeFor(t, root).WithMounts(stale)
	if got := mountRead(t, root, "sub/a.txt", stale.IDs); got != ReadHidden {
		t.Errorf("ReadFile on a new mount = %d, want hidden", got)
	}
	if !scope.OnUnknownMount(root, "sub/gone") {
		t.Error("OnUnknownMount on a new mount = false")
	}
	res, err := Scan(root, scope, ".", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := res.State["sub/a.txt"]; ok || !slices.Equal(res.Hidden, []string{"sub"}) {
		t.Errorf("Scan entered the new mount: state %v, hidden %v", res.State, res.Hidden)
	}

	listed := Mounts{Supported: map[string]bool{"sub": true}, IDs: map[string]int{".": rootID, "sub": mountID(t, sub)}}
	if got := mountRead(t, root, "sub/a.txt", listed.IDs); got != ReadDone {
		t.Errorf("ReadFile on a listed mount = %d, want done", got)
	}
	res, err = Scan(root, scopeFor(t, root).WithMounts(listed), ".", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := res.State["sub/a.txt"]; !ok || len(res.Hidden) != 0 {
		t.Errorf("Scan of a listed mount: state %v, hidden %v", res.State, res.Hidden)
	}
}
