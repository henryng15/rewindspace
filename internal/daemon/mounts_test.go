package daemon

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/restore"
	"github.com/henryng15/rewindspace/internal/store"
)

// mountFound bounds the time from a change of the mount table to the
// daemon acting on it (T1.2.16 Done when: within 1 s).
const mountFound = time.Second

// watchedNow reports whether the capture of id watches the folder rel.
func watchedNow(r *registry, id, rel string) bool {
	c := captureOf(r, id)
	return c != nil && c.watcher.Watched(rel)
}

// unsupportedItems returns the items of the unsupported_subtree reason of
// res, and whether it has one.
func unsupportedItems(res proto.WorkspaceStatusResult) ([]proto.StatusItem, bool) {
	r, ok := reasonOf(res, causeUnsupportedSubtree)
	return r.Items, ok
}

// listsOnly reports whether res lists exactly want under
// unsupported_subtree.
func listsOnly(want ...proto.StatusItem) func(proto.WorkspaceStatusResult) bool {
	return func(res proto.WorkspaceStatusResult) bool {
		items, ok := unsupportedItems(res)
		return ok && slices.Equal(items, want)
	}
}

// listsNone reports whether res has no unsupported_subtree reason.
func listsNone(res proto.WorkspaceStatusResult) bool {
	_, ok := unsupportedItems(res)
	return !ok
}

var tmpfsItem = proto.StatusItem{Path: "t", Detail: "tmpfs"}

// within waits up to d for ok and fails the test if it does not hold by
// then, naming what.
func within(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %v", what, d)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// T1.2.16, without a mount namespace: the daemon polls the mount table.
// A tmpfs that appears on a folder is found within 1 s: the folder stops
// being watched, is listed as an unsupported subtree, and a change there
// is not captured. When it goes away, the folder is watched again and the
// reconcile scan captures what changed meanwhile.
func TestMountTableChangeFound(t *testing.T) {
	fastStatus(t)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "t/seed"), "seed")
	var on atomic.Bool
	r := testRegistry(t, rootExt4)
	r.readMounts = func() ([]mounts.Mount, error) {
		if !on.Load() {
			return rootExt4, nil
		}
		return append(slices.Clone(rootExt4), mounts.Mount{ID: 7, Device: "none", Dir: filepath.Join(root, "t"), Type: "tmpfs", Options: "rw"}), nil
	}
	id := register(t, r, root, false)
	waitLatest(t, r, id, "t/seed", content("seed"))
	waitStatus(t, r, id, inState(proto.StateProtected))
	if !watchedNow(r, id, "t") {
		t.Fatal("t is not watched before the mount")
	}

	on.Store(true)
	within(t, mountFound, "t no longer watched after the mount", func() bool { return !watchedNow(r, id, "t") })
	within(t, mountFound, "t listed as unsupported", func() bool { return listsOnly(tmpfsItem)(statusOf(t, r, id)) })
	writeFile(t, filepath.Join(root, "t/seed"), "changed")
	settle(t, r, id, root)
	if vs := versionsOf(t, r, id, "t/seed"); !slices.Equal(vs, []version{content("seed")}) {
		t.Errorf("versions of t/seed under the tmpfs = %v, want only the one from before", vs)
	}

	on.Store(false)
	within(t, mountFound, "t watched again after the unmount", func() bool { return watchedNow(r, id, "t") })
	waitLatest(t, r, id, "t/seed", content("changed"))
	waitStatus(t, r, id, listsNone)
}

// T1.2.16: the restore planner of a capture lists a target in an
// unsupported subtree as not restorable (spec 4.3 and 6.3).
func TestPlannerRefusesUnsupportedSubtree(t *testing.T) {
	r, id, mount := mounted(t)
	waitLatest(t, r, id, "t/seed", content("seed"))
	mount()
	within(t, captureTimeout, "t listed as unsupported", func() bool { return listsOnly(tmpfsItem)(statusOf(t, r, id)) })
	wantNotRestorable(t, r, id, "t/seed")
}

// wantNotRestorable checks that a restore plan of the latest version of
// rel lists it as not restorable, for unsupported_filesystem.
func wantNotRestorable(t *testing.T, r *registry, id, rel string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var vid int64
	if err := db.QueryRow(`SELECT v.id FROM versions v JOIN paths p ON p.id = v.path_id
		WHERE p.rel_path = ? ORDER BY v.seq DESC LIMIT 1`, rel).Scan(&vid); err != nil {
		t.Fatal(err)
	}
	plan, err := captureOf(r, id).planner().File(context.Background(), vid)
	if err != nil {
		t.Fatal(err)
	}
	want := []restore.Entry{{Path: rel, Reason: restore.UnsupportedFilesystem}}
	if len(plan.Items) != 0 || !slices.Equal(plan.NotRestorable, want) {
		t.Errorf("plan of %s: items %v, not restorable %v; want no item and %v", rel, plan.Items, plan.NotRestorable, want)
	}
}

// The tests below mount for real, in a user and mount namespace.

// inMountNS reports whether the test runs in the child that runInMountNS
// started. If not, it runs the test there and returns false: the caller
// returns at once.
func inMountNS(t *testing.T) bool {
	t.Helper()
	if os.Getenv("RWS_MOUNTNS_DAEMON") == t.Name() {
		return true
	}
	runInMountNS(t, t.Name(), "RWS_MOUNTNS_DAEMON", t.Name())
	return false
}

// runInMountNS runs the test named test again in a child process in a new
// user and mount namespace (unshare -rm), where the child is root and may
// mount a tmpfs or bind mount a folder. The child finds value in the
// environment variable env. Where such namespaces are refused it skips,
// except under CI (CI=true), where it fails, so CI always runs the test.
func runInMountNS(t *testing.T, test, env, value string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+test+"$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), env+"="+value)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	skip := t.Skipf
	if os.Getenv("CI") == "true" {
		skip = t.Fatalf
	}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err != nil && !errors.As(err, &exit):
		skip("cannot start a process in a new user and mount namespace: %v", err)
	case err != nil:
		t.Fatalf("child: %v\n%s", err, out)
	case strings.Contains(string(out), "--- SKIP"):
		skip("child skipped:\n%s", out)
	case !strings.Contains(string(out), "--- PASS: "+test):
		t.Fatalf("child did not run the test:\n%s", out)
	}
}

// nsRegistry is a registry on the real mount table, in the child, with a
// workspace root on a supported filesystem.
func nsRegistry(t *testing.T) (r *registry, root string) {
	t.Helper()
	fastStatus(t)
	r = testRegistry(t, nil)
	r.readMounts, r.fakeMountIDs = readMountTable, false
	root = realTemp(t)
	list, err := readMountTable()
	if err != nil {
		t.Fatalf("read the mount table: %v", err)
	}
	if m, ok := mounts.For(list, root); !ok || m.Class().Refused() {
		t.Skipf("TMPDIR %s is on %q, not ext4, btrfs or xfs", root, m.Type)
	}
	return r, root
}

func mountTmpfs(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount("none", dir, "tmpfs", 0, ""); err != nil {
		mountRefused(t, err)
		t.Fatalf("mount a tmpfs on %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = unix.Unmount(dir, unix.MNT_DETACH) }) // before TempDir removes it
}

func bindMount(t *testing.T, from, to string) {
	t.Helper()
	if err := os.MkdirAll(to, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount(from, to, "", unix.MS_BIND, ""); err != nil {
		mountRefused(t, err)
		t.Fatalf("bind mount %s on %s: %v", from, to, err)
	}
	t.Cleanup(func() { _ = unix.Unmount(to, unix.MNT_DETACH) })
}

// mountRefused skips the test, in the child of runInMountNS, when the
// namespace may not mount (EPERM or EACCES), as on Ubuntu 23.10 and later,
// where AppArmor gives an unprivileged user namespace no capabilities.
// Under CI (CI=true) it does not skip: the caller fails.
func mountRefused(t *testing.T, err error) {
	t.Helper()
	if (errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES)) && os.Getenv("CI") != "true" {
		t.Skipf("the user and mount namespace may not mount (AppArmor restricts unprivileged user namespaces?): %v", err)
	}
}

func umount(t *testing.T, dir string) {
	t.Helper()
	if err := unix.Unmount(dir, 0); err != nil {
		t.Fatalf("unmount %s: %v", dir, err)
	}
}

// T1.2.16 Done when: a tmpfs mounted on a folder of an ext4 workspace is
// never watched or scanned and is listed with its type; an ext4 bind
// mount inside the tmpfs folder is not entered either; the same folder
// excluded by a rule is not listed as unsupported.
func TestUnsupportedSubtreeMounted(t *testing.T) {
	if !inMountNS(t) {
		return
	}
	r, root := nsRegistry(t)
	outside := realTemp(t)
	writeFile(t, filepath.Join(outside, "out.txt"), "out")
	writeFile(t, filepath.Join(root, "src/a.txt"), "a")
	mountTmpfs(t, filepath.Join(root, "t"))
	writeFile(t, filepath.Join(root, "t/in.txt"), "in")
	bindMount(t, outside, filepath.Join(root, "t/inner"))
	id := register(t, r, root, false)
	waitLatest(t, r, id, "src/a.txt", content("a"))
	waitStatus(t, r, id, func(res proto.WorkspaceStatusResult) bool {
		return res.State == proto.StateDegraded && listsOnly(tmpfsItem)(res)
	})
	writeFile(t, filepath.Join(root, "t/in2.txt"), "in2")
	writeFile(t, filepath.Join(root, "t/inner/x.txt"), "x")
	settle(t, r, id, root)
	for _, rel := range []string{"t/in.txt", "t/in2.txt", "t/inner/out.txt", "t/inner/x.txt"} {
		if vs := versionsOf(t, r, id, rel); len(vs) != 0 {
			t.Errorf("versions of %s in the tmpfs = %v, want none", rel, vs)
		}
	}
	for _, rel := range []string{"t", "t/inner"} {
		if watchedNow(r, id, rel) {
			t.Errorf("%s is watched", rel)
		}
	}
	wantGaps(t, barrier(t, r, id, 10*time.Second), tmpfsGap)

	mustSet(t, r, id, "exclude", `["t/"]`)
	res := waitStatus(t, r, id, listsNone)
	if res.Unprotected.Excluded != 1 {
		t.Errorf("excluded folders = %d, want 1 (t)", res.Unprotected.Excluded)
	}
	wantOK(t, barrier(t, r, id, 10*time.Second))
}

// T1.2.16 Done when: a tmpfs mounted after start is found within 1 s of
// the mount table change and stops being watched; files captured before
// it keep their versions and get no tombstone; restore lists them as not
// restorable; after the unmount the folder is watched and reconciled
// again, and the reconcile records what changed.
func TestUnsupportedSubtreeAfterStart(t *testing.T) {
	if !inMountNS(t) {
		return
	}
	r, root := nsRegistry(t)
	writeFile(t, filepath.Join(root, "t/a.txt"), "a")
	writeFile(t, filepath.Join(root, "t/b.txt"), "b")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "t/a.txt", content("a"))
	waitLatest(t, r, id, "t/b.txt", content("b"))
	waitStatus(t, r, id, inState(proto.StateProtected))
	// The hidden folder stays reachable through this descriptor.
	dfd, err := unix.Open(filepath.Join(root, "t"), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(dfd)

	mountTmpfs(t, filepath.Join(root, "t"))
	within(t, mountFound, "t no longer watched after the mount", func() bool { return !watchedNow(r, id, "t") })
	waitStatus(t, r, id, listsOnly(tmpfsItem))
	writeFile(t, filepath.Join(root, "t/new.txt"), "new")
	wantGaps(t, barrier(t, r, id, 10*time.Second), tmpfsGap)
	settle(t, r, id, root)
	if vs := versionsOf(t, r, id, "t/new.txt"); len(vs) != 0 {
		t.Errorf("versions of t/new.txt in the tmpfs = %v, want none", vs)
	}
	for rel, want := range map[string]string{"t/a.txt": "a", "t/b.txt": "b"} {
		if vs := versionsOf(t, r, id, rel); !slices.Equal(vs, []version{content(want)}) {
			t.Errorf("versions of the hidden %s = %v, want only %q", rel, vs, want)
		}
	}
	wantNotRestorable(t, r, id, "t/a.txt")

	// Changes to the hidden files, which the reconcile after the unmount
	// records.
	f, err := unix.Openat(dfd, "a.txt", unix.O_WRONLY|unix.O_TRUNC|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unix.Write(f, []byte("a2")); err != nil {
		t.Fatal(err)
	}
	unix.Close(f)
	if err := unix.Unlinkat(dfd, "b.txt", 0); err != nil {
		t.Fatal(err)
	}
	settle(t, r, id, root)
	if vs := versionsOf(t, r, id, "t/a.txt"); !slices.Equal(vs, []version{content("a")}) {
		t.Errorf("versions of t/a.txt changed while hidden = %v, want no new one before the unmount", vs)
	}

	umount(t, filepath.Join(root, "t"))
	within(t, mountFound, "t watched again after the unmount", func() bool { return watchedNow(r, id, "t") })
	waitLatest(t, r, id, "t/a.txt", content("a2"))
	waitLatest(t, r, id, "t/b.txt", version{kind: store.VersionTombstone})
	waitStatus(t, r, id, func(res proto.WorkspaceStatusResult) bool {
		return res.State == proto.StateProtected && listsNone(res)
	})
}

// T1.2.16 Done when: a tmpfs mounted while the daemon is stopped hides
// files that were captured: the start gives them no tombstone (the known
// gap of section 5.4 that T1.2.8 left).
func TestUnsupportedSubtreeWhileStopped(t *testing.T) {
	if !inMountNS(t) {
		return
	}
	r, root := nsRegistry(t)
	writeFile(t, filepath.Join(root, "t/a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "t/a.txt", content("a"))
	waitStatus(t, r, id, inState(proto.StateProtected))
	r.stop()
	mountTmpfs(t, filepath.Join(root, "t"))
	n := restart(t, r)
	waitStatus(t, n, id, func(res proto.WorkspaceStatusResult) bool {
		return res.State == proto.StateDegraded && listsOnly(tmpfsItem)(res)
	})
	settle(t, n, id, root)
	if vs := versionsOf(t, n, id, "t/a.txt"); !slices.Equal(vs, []version{content("a")}) {
		t.Errorf("versions of the hidden t/a.txt after the start = %v, want only %q", vs, "a")
	}
	umount(t, filepath.Join(root, "t"))
	waitStatus(t, n, id, func(res proto.WorkspaceStatusResult) bool {
		return res.State == proto.StateProtected && listsNone(res)
	})
	settle(t, n, id, root)
	if vs := versionsOf(t, n, id, "t/a.txt"); !slices.Equal(vs, []version{content("a")}) {
		t.Errorf("versions of the unchanged t/a.txt after the unmount = %v, want only %q", vs, "a")
	}
}

// T1.2.16 Done when: a bind mount of an ext4 folder inside the workspace
// is watched and captured.
func TestSupportedBindMount(t *testing.T) {
	if !inMountNS(t) {
		return
	}
	r, root := nsRegistry(t)
	outside := realTemp(t)
	writeFile(t, filepath.Join(outside, "pre.txt"), "pre")
	bindMount(t, outside, filepath.Join(root, "b"))
	id := register(t, r, root, false)
	waitLatest(t, r, id, "b/pre.txt", content("pre"))
	waitStatus(t, r, id, func(res proto.WorkspaceStatusResult) bool {
		return res.State == proto.StateProtected && listsNone(res)
	})
	if !watchedNow(r, id, "b") {
		t.Error("the bind mount b is not watched")
	}
	writeFile(t, filepath.Join(root, "b/live.txt"), "live")
	waitLatest(t, r, id, "b/live.txt", content("live"))
	// One made after the start is found and captured too.
	other := realTemp(t)
	writeFile(t, filepath.Join(other, "late.txt"), "late")
	bindMount(t, other, filepath.Join(root, "c"))
	waitLatest(t, r, id, "c/late.txt", content("late"))
	within(t, mountFound, "c watched", func() bool { return watchedNow(r, id, "c") })
	writeFile(t, filepath.Join(root, "c/live.txt"), "live")
	waitLatest(t, r, id, "c/live.txt", content("live"))
	wantOK(t, barrier(t, r, id, 10*time.Second))
}

// T1.2.16 Done when: a tmpfs mounted on the workspace root makes the
// status Unprotected with unsupported_fs, until it goes away. The files
// it hides get no tombstone, also from the reconcile scan of a daemon
// start.
func TestRootBecomesUnsupported(t *testing.T) {
	if !inMountNS(t) {
		return
	}
	r, root := nsRegistry(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	waitStatus(t, r, id, inState(proto.StateProtected))
	mountTmpfs(t, root)
	waitStatus(t, r, id, func(res proto.WorkspaceStatusResult) bool {
		_, ok := reasonOf(res, causeUnsupportedFS)
		return res.State == proto.StateUnprotected && ok
	})
	wantGaps(t, barrier(t, r, id, 10*time.Second), proto.BarrierGap{Path: ".", Reason: proto.BarrierUnsupportedFilesystem, FSType: "tmpfs"})
	n := restart(t, r)
	waitCaughtUp(t, n, id)
	waitStatus(t, n, id, func(res proto.WorkspaceStatusResult) bool {
		_, ok := reasonOf(res, causeUnsupportedFS)
		return ok && res.State == proto.StateUnprotected
	})
	time.Sleep(500 * time.Millisecond)
	if vs := versionsOf(t, n, id, "a.txt"); !slices.Equal(vs, []version{content("a")}) {
		t.Errorf("versions of the hidden a.txt = %v, want only %q", vs, "a")
	}
	umount(t, root)
	waitStatus(t, n, id, inState(proto.StateProtected))
	if vs := versionsOf(t, n, id, "a.txt"); !slices.Equal(vs, []version{content("a")}) {
		t.Errorf("versions of the unchanged a.txt after the unmount = %v, want only %q", vs, "a")
	}
}

// T1.2.16 review (blocking 1): a supported mount made over a folder with
// captured files hides them: they keep their versions with no tombstone,
// while the files of the mount are captured as usual (spec 6.3). After
// the unmount the folder is reconciled, and an unchanged file gets no new
// version.
func TestSupportedMountHidesRuntime(t *testing.T) {
	if !inMountNS(t) {
		return
	}
	r, root := nsRegistry(t)
	outside := realTemp(t)
	writeFile(t, filepath.Join(outside, "o.txt"), "o")
	writeFile(t, filepath.Join(outside, "del.txt"), "del")
	writeFile(t, filepath.Join(root, "b/a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "b/a.txt", content("a"))
	bindMount(t, outside, filepath.Join(root, "b"))
	waitLatest(t, r, id, "b/o.txt", content("o"))
	waitLatest(t, r, id, "b/del.txt", content("del"))
	if err := os.Remove(filepath.Join(root, "b/del.txt")); err != nil {
		t.Fatal(err)
	}
	waitLatest(t, r, id, "b/del.txt", version{kind: store.VersionTombstone})
	wantOK(t, barrier(t, r, id, 10*time.Second))
	settle(t, r, id, root)
	if vs := versionsOf(t, r, id, "b/a.txt"); !slices.Equal(vs, []version{content("a")}) {
		t.Errorf("versions of b/a.txt hidden by the bind mount = %v, want only %q", vs, "a")
	}
	umount(t, filepath.Join(root, "b"))
	waitLatest(t, r, id, "b/o.txt", version{kind: store.VersionTombstone})
	settle(t, r, id, root)
	if vs := versionsOf(t, r, id, "b/a.txt"); !slices.Equal(vs, []version{content("a")}) {
		t.Errorf("versions of the unchanged b/a.txt after the unmount = %v, want only %q", vs, "a")
	}
}

// T1.2.16 review (blocking 1): the same mount made while the daemon is
// stopped: the start scan gives the hidden file no tombstone, also on a
// second start with the mount still there.
func TestSupportedMountHidesAtStart(t *testing.T) {
	if !inMountNS(t) {
		return
	}
	r, root := nsRegistry(t)
	outside := realTemp(t)
	writeFile(t, filepath.Join(outside, "o.txt"), "o")
	writeFile(t, filepath.Join(root, "b/a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "b/a.txt", content("a"))
	r.stop()
	bindMount(t, outside, filepath.Join(root, "b"))
	n := restart(t, r)
	waitLatest(t, n, id, "b/o.txt", content("o"))
	waitCaughtUp(t, n, id)
	settle(t, n, id, root)
	if vs := versionsOf(t, n, id, "b/a.txt"); !slices.Equal(vs, []version{content("a")}) {
		t.Errorf("versions of b/a.txt hidden at the start = %v, want only %q", vs, "a")
	}
	// A file of the mount deleted while the daemon is stopped is deleted.
	n.stop()
	if err := os.Remove(filepath.Join(root, "b/o.txt")); err != nil {
		t.Fatal(err)
	}
	n2 := restart(t, n)
	waitLatest(t, n2, id, "b/o.txt", version{kind: store.VersionTombstone})
	waitCaughtUp(t, n2, id)
	settle(t, n2, id, root)
	if vs := versionsOf(t, n2, id, "b/a.txt"); !slices.Equal(vs, []version{content("a")}) {
		t.Errorf("versions of b/a.txt hidden after a second start = %v, want only %q", vs, "a")
	}
}

// wantCoveredOrGap checks that a barrier either stored the latest version
// want of rel before it returned, or did not return barrier_ok.
func wantCoveredOrGap(t *testing.T, r *registry, id, rel string, res proto.CheckpointBarrierResult, want version) {
	t.Helper()
	vs := versionsOf(t, r, id, rel)
	if res.BarrierOK && (len(vs) == 0 || vs[len(vs)-1] != want) {
		t.Errorf("barrier_ok with versions of %s %v, want the latest %v or a gap", rel, vs, want)
	}
}

// T1.2.16 review (2): a barrier right after an unmount sees it by its own
// read of the mount table, and covers the change made to the hidden file
// meanwhile, or reports a gap.
func TestBarrierRightAfterUnmount(t *testing.T) {
	if !inMountNS(t) {
		return
	}
	r, root := nsRegistry(t)
	writeFile(t, filepath.Join(root, "t/a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "t/a.txt", content("a"))
	settle(t, r, id, root)
	dfd, err := unix.Open(filepath.Join(root, "t"), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(dfd)
	mountTmpfs(t, filepath.Join(root, "t"))
	within(t, mountFound, "t no longer watched", func() bool { return !watchedNow(r, id, "t") })
	time.Sleep(300 * time.Millisecond)
	f, err := unix.Openat(dfd, "a.txt", unix.O_WRONLY|unix.O_TRUNC|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unix.Write(f, []byte("a2")); err != nil {
		t.Fatal(err)
	}
	unix.Close(f)
	umount(t, filepath.Join(root, "t"))
	res := barrier(t, r, id, 10*time.Second)
	wantCoveredOrGap(t, r, id, "t/a.txt", res, content("a2"))
	wantOK(t, res)
}

// T1.2.16 review (2): a barrier right after a supported mount covers the
// files the mount brings, or reports a gap.
func TestBarrierRightAfterSupportedMount(t *testing.T) {
	if !inMountNS(t) {
		return
	}
	r, root := nsRegistry(t)
	writeFile(t, filepath.Join(root, "x.txt"), "x")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "x.txt", content("x"))
	settle(t, r, id, root)
	other := realTemp(t)
	writeFile(t, filepath.Join(other, "late.txt"), "late")
	bindMount(t, other, filepath.Join(root, "c"))
	res := barrier(t, r, id, 10*time.Second)
	wantCoveredOrGap(t, r, id, "c/late.txt", res, content("late"))
	wantOK(t, res)
}

// T1.2.16 review (4): a mount with an empty source does not break the
// mount table.
func TestEmptySourceMountTable(t *testing.T) {
	if !inMountNS(t) {
		return
	}
	_, root := nsRegistry(t)
	d := filepath.Join(root, "e")
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount("", d, "tmpfs", 0, ""); err != nil {
		mountRefused(t, err)
		t.Fatalf("mount: %v", err)
	}
	t.Cleanup(func() { _ = unix.Unmount(d, unix.MNT_DETACH) })
	list, err := readMountTable()
	if err != nil {
		t.Fatalf("readMountTable: %v", err)
	}
	if m, ok := mounts.For(list, d); !ok || m.Dir != d || m.Type != "tmpfs" || m.Device != "" {
		t.Errorf("mount on %s = %+v, want a tmpfs with an empty source", d, m)
	}
}

// T1.2.16 review (3): the root's mount goes away with an ancestor: the
// capture stays, with the root gone; when the mount is back, the capture
// starts again and captures.
func TestRootAncestorUnmountRemount(t *testing.T) {
	if !inMountNS(t) {
		return
	}
	r, base := nsRegistry(t)
	src := realTemp(t)
	writeFile(t, filepath.Join(src, "proj/a.txt"), "a")
	bindMount(t, src, filepath.Join(base, "m"))
	root := filepath.Join(base, "m/proj")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	umount(t, filepath.Join(base, "m"))
	waitStatus(t, r, id, func(res proto.WorkspaceStatusResult) bool {
		c := captureOf(r, id)
		return res.State == proto.StateUnprotected && c != nil && c.rootGone.Load()
	})
	time.Sleep(2 * mountPoll)
	if c := captureOf(r, id); c == nil || !c.rootGone.Load() {
		t.Errorf("after the unmount: capture %v; want it to run with the root gone", c != nil)
	}
	bindMount(t, src, filepath.Join(base, "m"))
	waitStatus(t, r, id, inState(proto.StateProtected))
	writeFile(t, filepath.Join(root, "b.txt"), "b")
	waitLatest(t, r, id, "b.txt", content("b"))
}

// T1.2.16 review (nit 8): the restore recovery at daemon start gets the
// unsupported subtrees: an item there is skipped, not written.
func TestRecoveryGetsUnsupportedSubtrees(t *testing.T) {
	r, id, mount := mounted(t)
	mount()
	within(t, captureTimeout, "t listed as unsupported", func() bool { return listsOnly(tmpfsItem)(statusOf(t, r, id)) })
	ctx := context.Background()
	meta, err := store.OpenExistingMeta(ctx, filepath.Join(r.dataDir, workspacesDir, id))
	if err != nil {
		t.Fatal(err)
	}
	// A delete of t/seed that passes the conflict check: only the
	// unsupported subtree keeps it.
	var obj []byte
	if err := metaDB(t, r, id).QueryRow(`SELECT v.object_id FROM versions v JOIN paths p ON p.id = v.path_id
		WHERE p.rel_path = 't/seed' ORDER BY v.seq DESC LIMIT 1`).Scan(&obj); err != nil {
		t.Fatal(err)
	}
	cur := restore.State{Object: [32]byte(obj)}
	j := &restore.MetaJournal{Meta: meta}
	plan := restore.Plan{Items: []restore.Item{{Path: "t/seed", Expected: cur}}}
	rid, err := j.Begin(ctx, plan, restore.PolicySkip, []restore.Snapshot{{State: cur}})
	meta.Close()
	if err != nil {
		t.Fatal(err)
	}
	r.stop()
	var buf lockedBuffer
	n := newRegistry(r.dataDir, r.kc, slog.New(slog.NewJSONHandler(&buf, nil)))
	n.readMounts, n.procFS = r.readMounts, r.procFS
	n.start(ctx)
	t.Cleanup(n.stop)
	if _, err := os.Stat(filepath.Join(captureRoot(n, id), "t/seed")); err != nil {
		t.Errorf("t/seed in the unsupported subtree was changed by the recovery: %v", err)
	}
	found := false
	sc := bufio.NewScanner(strings.NewReader(buf.String()))
	for sc.Scan() {
		var l map[string]any
		if json.Unmarshal(sc.Bytes(), &l) != nil {
			continue
		}
		got, _ := l["restore_id"].(float64)
		if int64(got) == rid && l["path"] == "t/seed" && l["reason"] == string(restore.UnsupportedFilesystem) {
			found = true
		}
	}
	if !found {
		t.Errorf("no log of t/seed skipped as unsupported_filesystem; log:\n%s", buf.String())
	}
}

// captureRoot is the root of the running capture of id.
func captureRoot(r *registry, id string) string {
	if c := captureOf(r, id); c != nil {
		return c.root
	}
	return ""
}

// T1.2.16 with T1.4.4: an Undo restore never writes into an unsupported
// subtree. A restore into t is undone after a tmpfs was mounted on t: the
// undo plan lists the path as not restorable, the pre-restore checkpoint
// gives it the reason unsupported_filesystem, and the apply engine skips
// it even in a plan built without the subtree.
func TestUndoRestoreSkipsUnsupportedSubtree(t *testing.T) {
	r, id, mount := mounted(t)
	ctx := context.Background()
	c := captureOf(r, id)
	f := filepath.Join(c.root, "t/seed")
	v1 := queryInt(t, r, id, `SELECT v.id FROM versions v JOIN paths p ON p.id = v.path_id
		WHERE p.rel_path = 't/seed' ORDER BY v.seq LIMIT 1`)
	writeFile(t, f, "v2")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "t/seed", content("v2"))
	plan, err := c.planner().File(ctx, v1)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := c.applier().Apply(ctx, plan, restore.PolicySkip); err != nil || len(res) != 1 || res[0].Outcome != restore.Applied {
		t.Fatalf("restore of t/seed: %+v, %v", res, err)
	}
	undone := lastRestore(t, r, id)
	mount()
	within(t, captureTimeout, "t listed as unsupported", func() bool { return listsOnly(tmpfsItem)(statusOf(t, r, id)) })

	undo, err := c.planner().UndoRestore(ctx, undone)
	if err != nil {
		t.Fatal(err)
	}
	if want := []restore.Entry{{Path: "t/seed", Reason: restore.UnsupportedFilesystem}}; len(undo.Items) != 0 || !slices.Equal(undo.NotRestorable, want) {
		t.Errorf("undo plan items %+v, not restorable %+v; want none and %+v", undo.Items, undo.NotRestorable, want)
	}
	bare, err := (&restore.Planner{Meta: c.meta, Objects: c.objs}).UndoRestore(ctx, undone)
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.applier().Apply(ctx, bare, restore.PolicySkip)
	if err != nil || len(res) != 1 || res[0].Outcome != restore.Skipped || res[0].Reason != restore.UnsupportedFilesystem {
		t.Fatalf("apply of the undo: %+v, %v; want t/seed skipped as %s", res, err, restore.UnsupportedFilesystem)
	}
	if got := readFileOr(t, f); got != "seed" {
		t.Errorf("t/seed = %q after the undo, want %q left as it is", got, "seed")
	}
	rec, err := (&restore.MetaJournal{Meta: c.meta}).Load(ctx, lastRestore(t, r, id))
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Pre) != 1 || rec.Pre[0].Reason != restore.UnsupportedFilesystem {
		t.Errorf("pre-restore checkpoint of the undo %+v, want reason %s", rec.Pre, restore.UnsupportedFilesystem)
	}
}

// Issue #71 item 3: a tmpfs mounted over a target's folder after the apply
// took its view of the mounts, before the poll finds it, is not written
// into; the file it hides stays and the rest of the restore goes on.
func TestApplyMountAfterPlan(t *testing.T) {
	if !inMountNS(t) {
		return
	}
	r, root := nsRegistry(t)
	ctx := context.Background()
	rels := []string{"t/seed", "t/d/deep", "out"}
	for _, rel := range rels {
		writeFile(t, filepath.Join(root, rel), "v1")
	}
	id := register(t, r, root, false)
	for _, rel := range rels {
		waitLatest(t, r, id, rel, content("v1"))
	}
	for _, rel := range rels {
		writeFile(t, filepath.Join(root, rel), "v2")
	}
	wantOK(t, barrier(t, r, id, 10*time.Second))
	c := captureOf(r, id)
	var plan restore.Plan
	for _, rel := range rels {
		p, err := c.planner().File(ctx, queryInt(t, r, id, `SELECT v.id FROM versions v JOIN paths p ON p.id = v.path_id
			WHERE p.rel_path = '`+rel+`' ORDER BY v.seq LIMIT 1`))
		if err != nil {
			t.Fatal(err)
		}
		plan.Items = append(plan.Items, p.Items...)
	}
	a := c.applier() // before the mount: the old view
	mountTmpfs(t, filepath.Join(root, "t"))
	res, err := a.Apply(ctx, plan, restore.PolicyOverwrite)
	if err != nil {
		t.Fatal(err)
	}
	want := []restore.Result{
		{Path: "out", Outcome: restore.Applied},
		{Path: "t/d/deep", Outcome: restore.Skipped, Reason: restore.UnsupportedFilesystem},
		{Path: "t/seed", Outcome: restore.Skipped, Reason: restore.UnsupportedFilesystem},
	}
	if !slices.Equal(res, want) {
		t.Errorf("results %+v, want %+v", res, want)
	}
	if es, err := os.ReadDir(filepath.Join(root, "t")); err != nil || len(es) != 0 {
		t.Errorf("in the tmpfs: %v, %v; want nothing", es, err)
	}
	umount(t, filepath.Join(root, "t"))
	for rel, want := range map[string]string{"t/seed": "v2", "t/d/deep": "v2", "out": "v1"} {
		if got := readFileOr(t, filepath.Join(root, rel)); got != want {
			t.Errorf("%s = %q, want %q", rel, got, want)
		}
	}
}

// Issue #71 (review of PR #193): the capture gives the apply engine the
// mount ids of the view in force, so a restore into a supported bind mount
// that the poll has seen is applied.
func TestApplyIntoKnownBindMount(t *testing.T) {
	if !inMountNS(t) {
		return
	}
	r, root := nsRegistry(t)
	ctx := context.Background()
	outside := realTemp(t)
	writeFile(t, filepath.Join(outside, "f"), "v1")
	bindMount(t, outside, filepath.Join(root, "b"))
	id := register(t, r, root, false)
	waitLatest(t, r, id, "b/f", content("v1"))
	writeFile(t, filepath.Join(root, "b/f"), "v2")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	c := captureOf(r, id)
	plan, err := c.planner().File(ctx, queryInt(t, r, id, `SELECT v.id FROM versions v JOIN paths p ON p.id = v.path_id
		WHERE p.rel_path = 'b/f' ORDER BY v.seq LIMIT 1`))
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.applier().Apply(ctx, plan, restore.PolicyOverwrite)
	if err != nil {
		t.Fatal(err)
	}
	if want := []restore.Result{{Path: "b/f", Outcome: restore.Applied}}; !slices.Equal(res, want) {
		t.Errorf("results %+v, want %+v", res, want)
	}
	if got := readFileOr(t, filepath.Join(root, "b/f")); got != "v1" {
		t.Errorf("b/f = %q, want %q", got, "v1")
	}
}
