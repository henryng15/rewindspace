package e2e

// Scenarios of phase 1 section 8.2 about the store, registration and
// restore speed: S-12, S-15 and S-18 (T1.8.1).

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
)

// S-12: the store's filesystem fills up during churn: the history stored
// before stays intact, the status is Unprotected with store_disk_full,
// and once space is freed the status recovers and every file is stored.
// A filler file takes most of a small filesystem, and the test removes it
// to free space; no root is needed. On Linux the filesystem is a tmpfs
// that the daemon mounts in a user and mount namespace of its own, and the
// filler is removed through /proc/<pid>/root. macOS has no such
// namespaces: the store is on a small APFS disk image.
func TestS12StoreDiskFull(t *testing.T) {
	var e *env
	var filler func() string
	if runtime.GOOS == "darwin" {
		e = newEnv(t, opts{prepare: smallDisk})
		filler = func() string { return filepath.Join(e.getenv("XDG_DATA_HOME"), "filler") }
	} else {
		userNS(t, []string{"--mount"}, `d=$(mktemp -d) && mount -t tmpfs -o size=1m rws "$d"`)
		mount := `mount -t tmpfs -o size=64m,mode=0700 rws "$XDG_DATA_HOME" && head -c 40M /dev/zero > "$XDG_DATA_HOME/filler" && exec "$0"`
		e = newEnv(t, opts{dataOutside: true, wrap: []string{"unshare", "--user", "--map-root-user", "--mount", "--", "sh", "-c", mount}})
		filler = func() string {
			return fmt.Sprintf("/proc/%d/root%s/filler", e.proc.Process.Pid, e.getenv("XDG_DATA_HOME"))
		}
	}
	// The default quota, 10% of the free space at registration, would
	// refuse content long before the disk is full.
	e.setting("quotaGiB", 1)
	keep := names(5, "keep/k%d.bin")
	for i, n := range keep {
		e.write(n, random(uint64(100+i), 256<<10))
	}
	e.barrier()
	kept := map[string]int64{}
	for _, n := range keep {
		h := e.history(n).Versions
		if len(h) == 0 {
			t.Fatalf("%s has no version after a barrier", n)
		}
		kept[n] = h[0].VersionID
	}

	churn := names(24, "churn/c%02d.bin")
	for i, n := range churn {
		e.write(n, random(uint64(200+i), 1<<20))
	}
	st := e.waitStatus("Unprotected with store_disk_full", func(st proto.WorkspaceStatusResult) bool {
		return st.State == proto.StateUnprotected && hasCause(st, "store_disk_full")
	})
	t.Logf("disk full: %+v", st)
	for i, n := range keep {
		if got := e.readVersion(kept[n]); !bytes.Equal(got, random(uint64(100+i), 256<<10)) {
			t.Fatalf("%s: the version stored before the disk filled reads back %d other bytes", n, len(got))
		}
	}

	e.must(os.Remove(filler()))
	e.waitStatus("recovered", func(st proto.WorkspaceStatusResult) bool {
		return st.State != proto.StateUnprotected && !hasCause(st, "store_disk_full")
	})
	until(t, "a barrier ok after the space was freed", func() bool {
		var res proto.CheckpointBarrierResult
		e.call(proto.MethodCheckpointBarrier, proto.CheckpointBarrierParams{WorkspaceID: e.id, TimeoutMS: waitLong.Milliseconds()}, &res)
		return res.BarrierOK
	}, func() string { return fmt.Sprintf("status %+v", e.status()) })
	for i, n := range churn {
		h := e.history(n).Versions
		if len(h) == 0 || h[0].Kind != proto.VersionKindContent {
			t.Fatalf("%s: newest version %+v after recovery", n, h)
		}
		if got := e.readVersion(h[0].VersionID); !bytes.Equal(got, random(uint64(200+i), 1<<20)) {
			t.Fatalf("%s: the version stored after recovery reads back %d other bytes", n, len(got))
		}
	}
}

// smallDisk mounts a new 128 MiB APFS disk image on the data folder of e,
// before its daemon starts, and fills it until 24 MiB are free, as the
// tmpfs of Linux has.
func smallDisk(e *env) {
	t := e.t
	t.Helper()
	image, dir := filepath.Join(e.base, "disk.dmg"), e.getenv("XDG_DATA_HOME")
	hdiutil := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("hdiutil", args...).CombinedOutput(); err != nil {
			t.Fatalf("hdiutil %q: %v\n%s", args, err, out)
		}
	}
	hdiutil("create", "-size", "128m", "-fs", "APFS", "-volname", "rws", image)
	hdiutil("attach", "-nobrowse", "-mountpoint", dir, image)
	t.Cleanup(func() { hdiutil("detach", "-force", dir) })
	var st syscall.Statfs_t
	e.must(syscall.Statfs(dir, &st))
	fill := int64(st.Bavail)*int64(st.Bsize) - 24<<20
	if fill <= 0 {
		t.Fatalf("only %d blocks of %d bytes free on the disk image", st.Bavail, st.Bsize)
	}
	f, err := os.Create(filepath.Join(dir, "filler"))
	e.must(err)
	block := make([]byte, 1<<20)
	for ; fill > 0; fill -= int64(len(block)) {
		_, err := f.Write(block[:min(fill, int64(len(block)))])
		e.must(err)
	}
	e.must(f.Close())
}

// S-15: registering a folder under /mnt/c is refused with the drvfs
// explanation, and creates no store.
func TestS15RegisterDrvfs(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("skipped: S-15 is a Windows drive (drvfs) under WSL")
	}
	f, err := os.Open("/proc/self/mounts")
	if err != nil {
		t.Fatal(err)
	}
	list, err := mounts.Parse(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := mounts.For(list, "/mnt/c"); !ok || !m.Drvfs() {
		t.Skipf("skipped: /mnt/c is not a Windows drive (drvfs) here: %+v", m)
	}
	// A folder that exists on every Windows drive C:.
	root := "/mnt/c/Windows"
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		root = "/mnt/c"
	}
	e := newEnv(t, opts{noRegister: true})
	err = e.c.call(proto.MethodWorkspaceRegister, proto.WorkspaceRegisterParams{Root: root}, &proto.WorkspaceRegisterResult{})
	var re *rpcError
	if !errors.As(err, &re) || re.Code != proto.CodeUnsupportedFilesystem {
		t.Fatalf("register %s: %v, want error %d", root, err, proto.CodeUnsupportedFilesystem)
	}
	var d proto.UnsupportedFilesystemData
	e.must(json.Unmarshal(re.Data, &d))
	want := "WSL does not report file changes on Windows drives. Move the project into the Linux filesystem, for example ~/projects."
	if d.Root != root || d.Reason != want {
		t.Errorf("unsupported_filesystem data %+v, want root %s and reason %q", d, root, want)
	}
	if _, err := os.Lstat(e.paths.DataDir); !os.IsNotExist(err) {
		t.Errorf("a refused registration made the store %s: %v", e.paths.DataDir, err)
	}
}

// S-18: rm -rf of a tree of 10,000 files, then restore all: the restore,
// timed from the plan request, meets P1-NFR-09 (30 s for the 7,089 files of C-MEDIUM) scaled to the
// file count, and puts back every file byte for byte. With -short, and
// with the race detector, whose daemon cannot capture 10,000 files within
// waitLong on a CI runner, it uses 2,000 files; with the race detector the
// time is only logged, as P1-NFR-09 does not hold for a race build.
func TestS18RestoreTenThousand(t *testing.T) {
	n := 10_000
	if testing.Short() || raceEnabled {
		n = 2_000
	}
	budget := time.Duration(float64(30*time.Second) * float64(n) / 7089)
	e := newEnv(t, opts{})
	// The capture of the files before the delete, not the restore: its
	// wait grows with n, waitLong per 2,000 files.
	e.settleWait = waitLong * time.Duration(max(1, n/2_000))
	files := make([]string, n)
	for i := range files {
		files[i] = fmt.Sprintf("tree/d%02d/f%05d.txt", i%50, i)
		// About 6.6 KiB, the mean file size of C-MEDIUM.
		e.write(files[i], bytes.Repeat(content("tree", i), 1+6600/len(content("tree", i))))
	}
	e.settle()
	e.run("rm", "-rf", "tree")
	a := e.waitAction("the delete", func(a proto.TimelineAction) bool { return a.Deleted > 0 })
	if a.Deleted != int64(n) {
		t.Fatalf("the delete is %+v, want %d deleted files", a, n)
	}
	plan, end, took := e.undo(a.ActionID)
	if plan.Summary.Files != int64(n) || len(end.Skipped) != 0 {
		t.Fatalf("plan %+v, skipped %+v", plan.Summary, end.Skipped)
	}
	t.Logf("restored %d files (%d bytes) in %v, budget %v", n, plan.Summary.Bytes, took.Round(time.Millisecond), budget.Round(time.Millisecond))
	if took > budget && !raceEnabled {
		t.Errorf("the restore of %d files took %v, over P1-NFR-09 scaled: %v", n, took, budget)
	}
	for i, f := range files {
		want := bytes.Repeat(content("tree", i), 1+6600/len(content("tree", i)))
		if got := e.read(f); !bytes.Equal(got, want) {
			t.Fatalf("%s holds %d bytes after the restore, want %d", f, len(got), len(want))
		}
	}
	if left, _ := filepath.Glob(e.path("tree/*/.*.rws-tmp-*")); len(left) != 0 {
		t.Errorf("temp files left: %s", strings.Join(left, " "))
	}
}
