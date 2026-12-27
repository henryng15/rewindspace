package daemon

import (
	"bufio"
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/store"
)

// devTable is a registry whose mount table has the root on an ext4 disk
// whose source is *dev, and, with sub, another ext4 mount on root/b from
// the same kind of disk.
func devTable(t *testing.T, root string, dev *atomic.Value, sub bool) *registry {
	t.Helper()
	r := testRegistry(t, rootExt4)
	r.readMounts = func() ([]mounts.Mount, error) {
		list := []mounts.Mount{{ID: 85, MajorMinor: "8:48", Root: "/", Device: dev.Load().(string), Dir: "/", Type: "ext4", Options: "rw,relatime"}}
		if sub {
			list = append(list, mounts.Mount{ID: 90, MajorMinor: "8:64", Root: "/", Device: dev.Load().(string) + "1",
				Dir: filepath.Join(root, "b"), Type: "ext4", Options: "rw,relatime"})
		}
		return list, nil
	}
	return r
}

func readRecords(t *testing.T, r *registry, id string) map[string]mountRecord {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.dataDir, workspacesDir, id, mountsFile))
	if err != nil {
		t.Fatal(err)
	}
	var recs map[string]mountRecord
	if err := json.Unmarshal(b, &recs); err != nil {
		t.Fatalf("mounts.json %q: %v", b, err)
	}
	return recs
}

var tombstone = version{kind: store.VersionTombstone}

// T1.2.16 second review (blocking 1): the source of the mount that holds
// the root changes across a restart, as WSL2 attaches its disks as
// /dev/sdX in varying order. It is the same filesystem, so a file deleted
// while the daemon was stopped gets its tombstone from the start scan,
// at that start and at the next one.
func TestMountDeviceRenamedRoot(t *testing.T) {
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	writeFile(t, filepath.Join(root, "b.txt"), "b")
	var dev atomic.Value
	dev.Store("/dev/sdc")
	r := devTable(t, root, &dev, false)
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	waitLatest(t, r, id, "b.txt", content("b"))
	settle(t, r, id, root)
	r.stop()
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	dev.Store("/dev/sdd")
	n := restart(t, r)
	waitLatest(t, n, id, "a.txt", tombstone)
	if s := readRecords(t, n, id)["."].Since; s != 0 {
		t.Errorf("Since of the root after a device rename = %d, want 0", s)
	}
	n.stop()
	if err := os.Remove(filepath.Join(root, "b.txt")); err != nil {
		t.Fatal(err)
	}
	n2 := restart(t, n)
	waitLatest(t, n2, id, "b.txt", tombstone)
}

// T1.2.16 second review (blocking 1): the same for a mount inside the
// workspace whose source is renamed while the daemon is stopped.
func TestMountDeviceRenamedInside(t *testing.T) {
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "b/x.txt"), "x")
	var dev atomic.Value
	dev.Store("/dev/sdc")
	r := devTable(t, root, &dev, true)
	id := register(t, r, root, false)
	waitLatest(t, r, id, "b/x.txt", content("x"))
	settle(t, r, id, root)
	r.stop()
	if err := os.Remove(filepath.Join(root, "b/x.txt")); err != nil {
		t.Fatal(err)
	}
	dev.Store("/dev/sdd")
	n := restart(t, r)
	waitLatest(t, n, id, "b/x.txt", tombstone)
	if s := readRecords(t, n, id)["b"].Since; s != 0 {
		t.Errorf("Since of b after a device rename = %d, want 0", s)
	}
}

// T1.2.16 second review (blocking 1): another filesystem mounted on b
// under the old device name is a new mount: it hides the files captured
// before, which keep their versions with no tombstone.
func TestOtherFilesystemSameDevice(t *testing.T) {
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
	// The new filesystem does not hold x.txt.
	if err := os.Remove(filepath.Join(root, "b/x.txt")); err != nil {
		t.Fatal(err)
	}
	fsid.Store(2)
	n := restart(t, r)
	waitCaughtUp(t, n, id)
	settle(t, n, id, root)
	if vs := versionsOf(t, n, id, "b/x.txt"); !slices.Equal(vs, []version{content("x")}) {
		t.Errorf("versions of b/x.txt hidden by another filesystem = %v, want only %q", vs, "x")
	}
	if s := readRecords(t, n, id)["b"].Since; s == 0 {
		t.Error("Since of b mounted with another filesystem = 0, want the newest version id at the start")
	}
}

// T1.2.16 second review (should-fix 2): a corrupt mounts.json does not
// reset every Since to 0. A mount point under which the store has paths
// counts as new, so a file it hides keeps its versions with no tombstone,
// and the daemon logs the corrupt file.
func TestCorruptMountsFile(t *testing.T) {
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "b/a.txt"), "a")
	var dev atomic.Value
	dev.Store("/dev/sdc")
	var sub atomic.Bool
	r := testRegistry(t, rootExt4)
	r.readMounts = func() ([]mounts.Mount, error) {
		list := []mounts.Mount{{ID: 85, MajorMinor: "8:48", Root: "/", Device: "/dev/sdc", Dir: "/", Type: "ext4", Options: "rw"}}
		if sub.Load() {
			list = append(list, mounts.Mount{ID: 90, MajorMinor: "8:64", Root: "/", Device: "/dev/sde", Dir: filepath.Join(root, "b"), Type: "ext4", Options: "rw"})
		}
		return list, nil
	}
	id := register(t, r, root, false)
	waitLatest(t, r, id, "b/a.txt", content("a"))
	settle(t, r, id, root)
	r.stop()
	p := filepath.Join(r.dataDir, workspacesDir, id, mountsFile)
	if err := os.WriteFile(p, []byte(`{".":{"fs":`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A mount on b hides a.txt (simulated: the scan does not find it).
	sub.Store(true)
	if err := os.Remove(filepath.Join(root, "b/a.txt")); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	r.log = slog.New(slog.NewJSONHandler(&logs, nil))
	n := restart(t, r)
	waitCaughtUp(t, n, id)
	settle(t, n, id, root)
	if vs := versionsOf(t, n, id, "b/a.txt"); !slices.Equal(vs, []version{content("a")}) {
		t.Errorf("versions of b/a.txt hidden after a corrupt mounts.json = %v, want only %q", vs, "a")
	}
	if s := readRecords(t, n, id)["b"].Since; s == 0 {
		t.Error("Since of b after a corrupt mounts.json = 0, want the newest version id")
	}
	found := false
	for sc := bufio.NewScanner(bytes.NewReader(logs.Bytes())); sc.Scan(); {
		found = found || strings.Contains(sc.Text(), "mount points seen before")
	}
	if !found {
		t.Errorf("no log of the corrupt mounts.json; log:\n%s", logs.String())
	}
}
