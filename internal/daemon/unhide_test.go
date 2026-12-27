package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/mounts"
)

// waitRecords waits until the mount points kept in mountsFile satisfy ok.
func waitRecords(t *testing.T, r *registry, id, what string, ok func(map[string]mountRecord) bool) map[string]mountRecord {
	t.Helper()
	var recs map[string]mountRecord
	waitFor(t, what, func() bool {
		recs = readRecords(t, r, id)
		return ok(recs)
	})
	return recs
}

// T1.2.21: after Since of a mount point moves although its filesystem did
// not change (mounts.json lost, or an xfs device renamed while the daemon
// was stopped), the start scan finds every stored path below it present,
// so the mount hides nothing: Since goes back to 0, in mounts.json and in
// the scope in force, and a file deleted there later, while the daemon is
// stopped, gets its tombstone from the next start scan.
func TestMovedSinceEndsAfterFullScan(t *testing.T) {
	for _, move := range []string{"lost mounts.json", "xfs device renamed"} {
		t.Run(move, func(t *testing.T) {
			root := realTemp(t)
			writeFile(t, filepath.Join(root, "b/x.txt"), "x")
			var fsid atomic.Uint64
			fsid.Store(1)
			old := fsIDOf
			fsIDOf = func(dir string) uint64 {
				if strings.HasSuffix(dir, "/b") {
					return fsid.Load()
				}
				return 7
			}
			t.Cleanup(func() { fsIDOf = old })
			var dev atomic.Value
			dev.Store("/dev/sdc")
			r := devTable(t, root, &dev, true)
			id := register(t, r, root, false)
			waitLatest(t, r, id, "b/x.txt", content("x"))
			settle(t, r, id, root)
			r.stop()
			switch move {
			case "lost mounts.json":
				if err := os.Remove(filepath.Join(r.dataDir, workspacesDir, id, mountsFile)); err != nil {
					t.Fatal(err)
				}
			default:
				// xfs derives f_fsid from the device number.
				fsid.Store(2)
				dev.Store("/dev/sdd")
			}
			n := restart(t, r)
			waitCaughtUp(t, n, id)
			waitRecords(t, n, id, "Since of b back to 0", func(recs map[string]mountRecord) bool {
				return recs["b"].Since == 0
			})
			if s := captureOf(n, id).currentScope().Mounts().Since["b"]; s != 0 {
				t.Errorf("Since of b in the scope in force = %d, want 0", s)
			}
			n.stop()
			if err := os.Remove(filepath.Join(root, "b/x.txt")); err != nil {
				t.Fatal(err)
			}
			n2 := restart(t, n)
			waitLatest(t, n2, id, "b/x.txt", tombstone)
		})
	}
}

// T1.2.21: a mount on a/b that a later mount on a covers keeps the
// filesystem stored for it, instead of the one statfs resolves through
// the mount on a, so its record does not change when a is mounted or
// unmounted. A file captured under a/b while a covers it, and gone once a
// is unmounted, gets its tombstone.
func TestCoveredMountKeepsRecord(t *testing.T) {
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a/b/x.txt"), "x")
	var covered atomic.Bool
	old := fsIDOf
	fsIDOf = func(dir string) uint64 {
		switch {
		case strings.HasSuffix(dir, "/a/b"):
			if covered.Load() {
				return 2 // statfs resolves through the mount on a
			}
			return 1
		case strings.HasSuffix(dir, "/a"):
			return 2
		}
		return 7
	}
	t.Cleanup(func() { fsIDOf = old })
	r := testRegistry(t, rootExt4)
	r.readMounts = func() ([]mounts.Mount, error) {
		list := []mounts.Mount{
			{ID: 85, MajorMinor: "8:48", Root: "/", Device: "/dev/sdc", Dir: "/", Type: "ext4", Options: "rw"},
			{ID: 90, MajorMinor: "8:64", Root: "/", Device: "/dev/sde", Dir: filepath.Join(root, "a/b"), Type: "ext4", Options: "rw"},
		}
		if covered.Load() {
			list = append(list, mounts.Mount{ID: 95, MajorMinor: "8:80", Root: "/", Device: "/dev/sdf", Dir: filepath.Join(root, "a"), Type: "ext4", Options: "rw"})
		}
		return list, nil
	}
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a/b/x.txt", content("x"))
	rec := readRecords(t, r, id)["a/b"]
	if rec.FS == "" {
		t.Fatalf("no record of a/b: %v", readRecords(t, r, id))
	}
	covered.Store(true)
	recs := waitRecords(t, r, id, "the mount on a", func(recs map[string]mountRecord) bool {
		_, ok := recs["a"]
		return ok
	})
	if recs["a/b"] != rec {
		t.Errorf("record of a/b once a covers it = %+v, want %+v", recs["a/b"], rec)
	}
	// y.txt is a file of the filesystem mounted on a.
	writeFile(t, filepath.Join(root, "a/b/y.txt"), "y")
	waitLatest(t, r, id, "a/b/y.txt", content("y"))
	covered.Store(false)
	recs = waitRecords(t, r, id, "the unmount of a", func(recs map[string]mountRecord) bool {
		_, ok := recs["a"]
		return !ok
	})
	if recs["a/b"] != rec {
		t.Errorf("record of a/b once a is unmounted = %+v, want %+v", recs["a/b"], rec)
	}
	settle(t, r, id, root)
	r.stop()
	// With a unmounted, y.txt is gone: it was on the filesystem of a.
	if err := os.Remove(filepath.Join(root, "a/b/y.txt")); err != nil {
		t.Fatal(err)
	}
	n := restart(t, r)
	waitLatest(t, n, id, "a/b/y.txt", tombstone)
	if got := readRecords(t, n, id)["a/b"]; got != rec {
		t.Errorf("record of a/b after a start = %+v, want %+v", got, rec)
	}
}

// coverTable is a registry whose mount table has the root on ext4, an
// ext4 mount on root/a/b and, while *covered, a later ext4 mount on
// root/a that covers it. statfs of a/b names the filesystem of a while it
// is covered.
func coverTable(t *testing.T, root string, covered *atomic.Bool) *registry {
	t.Helper()
	old := fsIDOf
	fsIDOf = func(dir string) uint64 {
		switch {
		case strings.HasSuffix(dir, "/a/b"):
			if covered.Load() {
				return 2 // statfs resolves through the mount on a
			}
			return 1
		case strings.HasSuffix(dir, "/a"):
			return 2
		}
		return 7
	}
	t.Cleanup(func() { fsIDOf = old })
	r := testRegistry(t, rootExt4)
	r.readMounts = func() ([]mounts.Mount, error) {
		list := []mounts.Mount{
			{ID: 85, MajorMinor: "8:48", Root: "/", Device: "/dev/sdc", Dir: "/", Type: "ext4", Options: "rw"},
			{ID: 90, MajorMinor: "8:64", Root: "/", Device: "/dev/sde", Dir: filepath.Join(root, "a/b"), Type: "ext4", Options: "rw"},
		}
		if covered.Load() {
			list = append(list, mounts.Mount{ID: 95, MajorMinor: "8:80", Root: "/", Device: "/dev/sdf", Dir: filepath.Join(root, "a"), Type: "ext4", Options: "rw"})
		}
		return list, nil
	}
	return r
}

// T1.2.21 review (blocking 1), from the reviewer's probe: x.txt is on the
// filesystem mounted on a/b and is captured. While the daemon is stopped,
// a filesystem without b/x.txt is mounted on a, which covers a/b and
// hides x.txt. The start scan gives it no tombstone (spec 6.3), and the
// mount on a keeps its Since.
func TestCoveredMountHidesAtStart(t *testing.T) {
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a/b/x.txt"), "x")
	var covered atomic.Bool
	r := coverTable(t, root, &covered)
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a/b/x.txt", content("x"))
	settle(t, r, id, root)
	r.stop()
	covered.Store(true)
	if err := os.Remove(filepath.Join(root, "a/b/x.txt")); err != nil {
		t.Fatal(err)
	}
	n := restart(t, r)
	waitCaughtUp(t, n, id)
	settle(t, n, id, root)
	if vs := versionsOf(t, n, id, "a/b/x.txt"); !slices.Equal(vs, []version{content("x")}) {
		t.Errorf("versions of a/b/x.txt hidden by the mount on a = %v, want only %q", vs, "x")
	}
	if s := readRecords(t, n, id)["a"].Since; s == 0 {
		t.Error("Since of the mount on a, which hides a/b/x.txt, = 0, want the newest version id at the start")
	}
}

// T1.2.21 review (blocking 1): the same at run time, with real bind
// mounts in a mount namespace: a/b is a mount whose file x.txt is
// captured, then an empty folder is bind mounted on a, which covers a/b
// with no event for x.txt. The rescan of a gives x.txt no tombstone.
func TestCoveredMountHidesRuntime(t *testing.T) {
	if !inMountNS(t) {
		return
	}
	r, root := nsRegistry(t)
	outB, outA := realTemp(t), realTemp(t)
	writeFile(t, filepath.Join(outB, "x.txt"), "x")
	writeFile(t, filepath.Join(outA, "z.txt"), "z")
	if err := os.MkdirAll(filepath.Join(outA, "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "a/b"), 0o700); err != nil {
		t.Fatal(err)
	}
	id := register(t, r, root, false)
	bindMount(t, outB, filepath.Join(root, "a/b"))
	waitLatest(t, r, id, "a/b/x.txt", content("x"))
	settle(t, r, id, root)
	bindMount(t, outA, filepath.Join(root, "a"))
	waitLatest(t, r, id, "a/z.txt", content("z"))
	wantOK(t, barrier(t, r, id, 10*time.Second))
	settle(t, r, id, root)
	if vs := versionsOf(t, r, id, "a/b/x.txt"); !slices.Equal(vs, []version{content("x")}) {
		t.Errorf("versions of a/b/x.txt hidden by the mount on a = %v, want only %q", vs, "x")
	}
	if s := readRecords(t, r, id)["a"].Since; s == 0 {
		t.Error("Since of the mount on a, which hides a/b/x.txt, = 0, want the newest version id when it was mounted")
	}
}

// T1.2.21 review (should-fix 2): a scan's finding that a mount point hides
// nothing counts only while the scope it ran with is in force. Here Since
// of b moved (mounts.json lost) and a.txt below it is hidden, so it stays;
// a finding from a scope no longer in force (a settings change came
// between) leaves it above 0, and one from the scope in force sets it to 0.
func TestShownStaleScopeKeepsSince(t *testing.T) {
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "b/a.txt"), "a")
	var dev atomic.Value
	dev.Store("/dev/sdc")
	r := devTable(t, root, &dev, true)
	id := register(t, r, root, false)
	waitLatest(t, r, id, "b/a.txt", content("a"))
	settle(t, r, id, root)
	r.stop()
	if err := os.Remove(filepath.Join(r.dataDir, workspacesDir, id, mountsFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "b/a.txt")); err != nil { // as if hidden
		t.Fatal(err)
	}
	n := restart(t, r)
	waitCaughtUp(t, n, id)
	settle(t, n, id, root)
	if s := readRecords(t, n, id)["b"].Since; s == 0 {
		t.Fatal("Since of b after mounts.json was lost = 0, want the newest version id")
	}
	c := captureOf(n, id)
	stale := c.currentScope()
	mustSet(t, n, id, "exclude", `["zzz/"]`)
	if c.currentScope() == stale {
		t.Fatal("the settings change put no new scope in force")
	}
	show := func(scope *capture.Scope) {
		c.noteShown(scope, capture.ScanResult{Unhidden: []string{"b"}})
		n.mu.Lock()
		c.show()
		n.mu.Unlock()
	}
	show(stale)
	if s := readRecords(t, n, id)["b"].Since; s == 0 {
		t.Error("Since of b after a finding from a scope no longer in force = 0, want it kept")
	}
	if s := c.currentScope().Mounts().Since["b"]; s == 0 {
		t.Error("Since of b in the scope in force after a stale finding = 0, want it kept")
	}
	show(c.currentScope())
	if s := readRecords(t, n, id)["b"].Since; s != 0 {
		t.Errorf("Since of b after a finding from the scope in force = %d, want 0", s)
	}
}

// T1.2.21 review (should-fix 2): at run time, the filesystem on b changes
// its f_fsid (an xfs device renamed and remounted), so Since of b moves;
// the rescan of b that the mount change asks for finds every stored path
// there, and Since goes back to 0.
func TestMovedSinceEndsAfterRescan(t *testing.T) {
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "b/x.txt"), "x")
	var fsid atomic.Uint64
	fsid.Store(1)
	old := fsIDOf
	fsIDOf = func(dir string) uint64 {
		if strings.HasSuffix(dir, "/b") {
			return fsid.Load()
		}
		return 7
	}
	t.Cleanup(func() { fsIDOf = old })
	r := testRegistry(t, rootExt4)
	r.readMounts = func() ([]mounts.Mount, error) {
		// A remount gives b a new mount id; the root's line stays, so the
		// capture is not started again.
		return []mounts.Mount{
			{ID: 85, MajorMinor: "8:48", Root: "/", Device: "/dev/sdc", Dir: "/", Type: "xfs", Options: "rw"},
			{ID: 89 + int(fsid.Load()), MajorMinor: "8:64", Root: "/", Device: "/dev/sdd", Dir: filepath.Join(root, "b"), Type: "xfs", Options: "rw"},
		}, nil
	}
	id := register(t, r, root, false)
	waitLatest(t, r, id, "b/x.txt", content("x"))
	settle(t, r, id, root)
	fsid.Store(2)
	recs := waitRecords(t, r, id, "the new filesystem of b with Since 0", func(recs map[string]mountRecord) bool {
		return recs["b"].FS == "fsid:0000000000000002" && recs["b"].Since == 0
	})
	if s := captureOf(r, id).currentScope().Mounts().Since["b"]; s != 0 {
		t.Errorf("Since of b in the scope in force = %d, want 0 (records %+v)", s, recs)
	}
	if err := os.Remove(filepath.Join(root, "b/x.txt")); err != nil {
		t.Fatal(err)
	}
	waitLatest(t, r, id, "b/x.txt", tombstone)
}

// T1.2.21 review (nit 4): a mount first seen while a later mount covers
// it is stored by device number and source, since statfs of its folder
// names the covering mount; once it is no longer covered its record takes
// its own f_fsid and keeps its Since.
func TestCoveredFirstSeenStoredByDevice(t *testing.T) {
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a/b/x.txt"), "x")
	var covered atomic.Bool
	covered.Store(true)
	r := coverTable(t, root, &covered)
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a/b/x.txt", content("x"))
	rec := readRecords(t, r, id)["a/b"]
	if want := "dev:8:64:/dev/sde"; rec.FS != want {
		t.Errorf("filesystem of a/b first seen covered = %q, want %q", rec.FS, want)
	}
	covered.Store(false)
	got := waitRecords(t, r, id, "the unmount of a", func(recs map[string]mountRecord) bool {
		_, ok := recs["a"]
		return !ok
	})["a/b"]
	if want := (mountRecord{FS: "fsid:0000000000000001", Type: rec.Type, Root: rec.Root, Since: rec.Since}); got != want {
		t.Errorf("record of a/b once no longer covered = %+v, want %+v", got, want)
	}
}
