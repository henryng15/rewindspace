package daemon

// In-process tests of registration and the probe, with the mount table
// and /proc injected (T1.2.13). The daemon integration tests over the
// socket are in cmd/rewindspaced and tests/fault.

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/doctor"
	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// memKeychain is an in-memory keychain, so no test touches the real one.
type memKeychain struct {
	mu    sync.Mutex
	items map[string]string
}

func (k *memKeychain) Get(service, account string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	s, ok := k.items[service+"/"+account]
	if !ok {
		return "", store.ErrNotInKeychain
	}
	return s, nil
}

func (k *memKeychain) Set(service, account, secret string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.items[service+"/"+account] = secret
	return nil
}

var idPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// rootExt4 is a mount table with one ext4 filesystem on /.
var rootExt4 = []mounts.Mount{{Device: "/dev/sda1", Dir: "/", Type: "ext4", Options: "rw,relatime"}}

// testRegistry is a started registry on a new data directory, with the
// mount table list and an empty /proc.
func testRegistry(t *testing.T, list []mounts.Mount) *registry {
	t.Helper()
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	r := newRegistry(filepath.Join(t.TempDir(), "data"), &memKeychain{items: map[string]string{}}, log)
	r.readMounts = func() ([]mounts.Mount, error) { return list, nil }
	r.procFS = fstest.MapFS{}
	r.fakeMountIDs = true
	r.start(context.Background())
	t.Cleanup(r.stop)
	return r
}

// realTemp is a new temp directory with symlinks resolved.
func realTemp(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// mountsText writes list in the format of /proc/self/mounts.
func mountsText(list []mounts.Mount) string {
	esc := strings.NewReplacer(`\`, `\134`, " ", `\040`, "\t", `\011`, "\n", `\012`).Replace
	var b strings.Builder
	for _, m := range list {
		fmt.Fprintf(&b, "%s %s %s %s 0 0\n", esc(m.Device), esc(m.Dir), esc(m.Type), esc(m.Options))
	}
	return b.String()
}

// T1.2.13 Done when: registration, workspace.probe and rws doctor classify
// every T1.2.2 fixture the same way. For each fixture mount, a mount of
// its device, type and options is placed on a temp directory, on top of
// the fixture's own table.
func TestRegisterProbeAndDoctorAgreeOnFixtures(t *testing.T) {
	files, err := filepath.Glob("../mounts/testdata/mounts-*.txt")
	if err != nil || len(files) < 4 {
		t.Fatalf("fixtures %v, %v; want at least 4", files, err)
	}
	ctx := context.Background()
	classes := map[mounts.Class]bool{}
	for _, file := range files {
		f, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		list, err := mounts.Parse(f)
		f.Close()
		if err != nil || len(list) == 0 {
			t.Fatalf("%s: %d mounts, %v", file, len(list), err)
		}
		root := realTemp(t)
		r := testRegistry(t, nil)
		// Swapped while a capture and the poll of the mount table run.
		var current atomic.Pointer[[]mounts.Mount]
		r.readMounts = func() ([]mounts.Mount, error) { return *current.Load(), nil }
		var firstID string
		for _, m := range list {
			table := append(slices.Clone(list), mounts.Mount{Device: m.Device, Dir: root, Type: m.Type, Options: m.Options})
			current.Store(&table)
			c := m.Class()
			classes[c] = true
			name := fmt.Sprintf("%s %s (%s)", filepath.Base(file), m.Dir, m.Type)

			pr, rerr := r.probe(ctx, proto.WorkspaceProbeParams{Root: root})
			switch {
			case rerr != nil:
				t.Errorf("%s: probe error %+v", name, rerr)
			case pr.FSType != m.Type || pr.Supported == c.Refused():
				t.Errorf("%s: probe fs_type %q supported %v, classifier %v", name, pr.FSType, pr.Supported, c)
			case c.Refused() && (pr.Reason != m.Reason() || pr.Estimate != nil || pr.Watches != nil):
				t.Errorf("%s: refused probe = %+v, want reason %q and no estimate or watches", name, pr, m.Reason())
			case !c.Refused() && (pr.Reason != "" || pr.Estimate == nil):
				t.Errorf("%s: supported probe = %+v, want an estimate and no reason", name, pr)
			}

			res, rerr := r.register(ctx, proto.WorkspaceRegisterParams{Root: root})
			if c.Refused() {
				want := proto.UnsupportedFilesystemData{Root: root, FSType: m.Type, Reason: m.Reason()}
				if rerr == nil || rerr.Code != proto.CodeUnsupportedFilesystem || rerr.Data != want {
					t.Errorf("%s: register = %+v, %+v; want error %d with data %+v", name, res, rerr, proto.CodeUnsupportedFilesystem, want)
				}
			} else {
				if rerr != nil || !idPattern.MatchString(res.WorkspaceID) {
					t.Errorf("%s: register = %+v, %+v; want a workspace id", name, res, rerr)
				}
				if firstID == "" {
					firstID = res.WorkspaceID
				} else if res.WorkspaceID != firstID {
					t.Errorf("%s: register gave id %s, earlier %s", name, res.WorkspaceID, firstID)
				}
			}

			fsys := fstest.MapFS{"proc/self/mounts": &fstest.MapFile{Data: []byte(mountsText(table))}}
			items := map[string]doctor.Item{}
			for _, it := range doctor.Collect(fsys, root) {
				items[it.Name] = it
			}
			fsItem, drvfs := items["filesystem"], items["drvfs"]
			if got := fsItem.Problem || drvfs.Problem; got != c.Refused() {
				t.Errorf("%s: doctor problem %v, classifier %v (%+v, %+v)", name, got, c, fsItem, drvfs)
			}
			if c.Refused() && !strings.Contains(fsItem.Value+drvfs.Value, "Not supported: "+m.Reason()) {
				t.Errorf("%s: doctor does not print the %v copy: %+v, %+v", name, c, fsItem, drvfs)
			}
		}
	}
	for c := mounts.Untested; c <= mounts.FUSE; c++ {
		if !classes[c] {
			t.Errorf("no fixture mount has class %v", c)
		}
	}
}

// writeTree creates files (path -> content) and symlinks (path -> target)
// under root.
func writeTree(t *testing.T, root string, files, links map[string]string) {
	t.Helper()
	for p, data := range files {
		full := filepath.Join(root, p)
		if strings.HasSuffix(p, "/") { // a directory
			if err := os.MkdirAll(full, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for p, target := range links {
		if err := os.Symlink(target, filepath.Join(root, p)); err != nil {
			t.Fatal(err)
		}
	}
}

// knownTree is a workspace whose in-scope files are a.txt (5 bytes),
// sub/b.txt (7 bytes) and mnt/c.txt (10 bytes), in the directories ., sub,
// sub/deep and mnt. The secret file, node_modules (a default exclude) and
// the two symlinks are not counted.
func knownTree(t *testing.T) string {
	t.Helper()
	root := realTemp(t)
	writeTree(t, root, map[string]string{
		"a.txt":               "hello",
		"sub/b.txt":           "goodbye",
		"sub/deep/":           "",
		"mnt/c.txt":           "0123456789",
		".env":                "TOKEN=secret",
		"node_modules/x/y.js": "module.exports = 1",
	}, map[string]string{
		"link":     "sub",
		"sub/l2":   "b.txt",
		"dangling": "nowhere",
	})
	return root
}

// T1.2.13 Done when: probe counts match a known tree; a secret file, a
// symlink to a directory and a mount inside the tree are not counted,
// and a skipped mount makes the counts partial (issue #80 item 2). The
// mount is a line of the injected mount table, so no mount namespace is
// needed (a real nested mount is T1.2.16).
func TestProbeCountsKnownTree(t *testing.T) {
	ctx := context.Background()
	root := knownTree(t)
	cases := []struct {
		name  string
		table []mounts.Mount
		want  proto.ProbeEstimate
	}{
		{"no nested mount", rootExt4, proto.ProbeEstimate{Files: 3, Bytes: 22, Dirs: 4}},
		{"mnt is a mount", append(slices.Clone(rootExt4), mounts.Mount{Device: "/dev/sdb1", Dir: filepath.Join(root, "mnt"), Type: "ext4", Options: "rw"}),
			proto.ProbeEstimate{Files: 2, Bytes: 12, Dirs: 3, Partial: true}},
		{"mnt is a tmpfs", append(slices.Clone(rootExt4), mounts.Mount{Device: "tmpfs", Dir: filepath.Join(root, "mnt"), Type: "tmpfs", Options: "rw"}),
			proto.ProbeEstimate{Files: 2, Bytes: 12, Dirs: 3, Partial: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := testRegistry(t, tc.table)
			res, rerr := r.probe(ctx, proto.WorkspaceProbeParams{Root: root})
			if rerr != nil {
				t.Fatalf("probe: %+v", rerr)
			}
			if !res.Supported || res.FSType != "ext4" || res.Reason != "" || res.Estimate == nil {
				t.Fatalf("probe = %+v, want a supported ext4 result with an estimate", res)
			}
			if *res.Estimate != tc.want {
				t.Errorf("estimate = %+v, want %+v", *res.Estimate, tc.want)
			}
		})
	}

	t.Run("root given through a symlink", func(t *testing.T) {
		link := filepath.Join(realTemp(t), "ws")
		if err := os.Symlink(root, link); err != nil {
			t.Fatal(err)
		}
		res, rerr := testRegistry(t, rootExt4).probe(ctx, proto.WorkspaceProbeParams{Root: link})
		if rerr != nil || res.Estimate == nil || *res.Estimate != cases[0].want {
			t.Errorf("probe through a symlink = %+v, %+v; want estimate %+v", res, rerr, cases[0].want)
		}
	})
}

// T1.2.13 Done when: a cut walk returns partial: true. The test hook
// shortens the 2 s budget.
func TestProbeCutWalk(t *testing.T) {
	old := probeBudget
	probeBudget = -time.Second // already over when the walk starts
	t.Cleanup(func() { probeBudget = old })
	res, rerr := testRegistry(t, rootExt4).probe(context.Background(), proto.WorkspaceProbeParams{Root: knownTree(t)})
	if rerr != nil || res.Estimate == nil {
		t.Fatalf("probe = %+v, %+v", res, rerr)
	}
	if e := *res.Estimate; !e.Partial || e.Files > 3 || e.Dirs > 4 {
		t.Errorf("estimate of a cut walk = %+v, want partial with at most the full counts", e)
	}
}

// T1.2.13 Done when: probe writes nothing under $DATA_DIR, and a path that
// is not an existing directory gets -32602.
func TestProbeWritesNothingAndRefusesBadRoots(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := knownTree(t)
	if _, rerr := r.probe(context.Background(), proto.WorkspaceProbeParams{Root: root}); rerr != nil {
		t.Fatalf("probe: %+v", rerr)
	}
	if _, err := os.Lstat(r.dataDir); !os.IsNotExist(err) {
		t.Errorf("probe created %s (%v)", r.dataDir, err)
	}
	for _, bad := range []string{"", "relative/path", filepath.Join(root, "missing"), filepath.Join(root, "a.txt"), filepath.Join(root, "dangling")} {
		if res, rerr := r.probe(context.Background(), proto.WorkspaceProbeParams{Root: bad}); rerr == nil || rerr.Code != proto.CodeInvalidParams {
			t.Errorf("probe %q = %+v, %+v; want error %d", bad, res, rerr, proto.CodeInvalidParams)
		}
	}
}

// fdinfoWatch is an fdinfo line for a watch on the inode of path, with the
// device encoded as the kernel does (major << 20 | minor).
func fdinfoWatch(t *testing.T, wd int, path string) string {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	sdev := unix.Major(uint64(st.Dev))<<20 | unix.Minor(uint64(st.Dev))
	return fmt.Sprintf("inotify wd:%x ino:%x sdev:%x mask:4000fc6 ignored_mask:0\n", wd, st.Ino, sdev)
}

func writeFile(t *testing.T, p, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// T1.2.13 Done when: watches matches rws doctor on the same fixture /proc
// and warn flips at 80%. The daemon already watches two of the
// workspace's three directories: they are part of in_use and are not
// counted again (section 5.4, issue #80).
func TestProbeWatchesMatchDoctor(t *testing.T) {
	const uid, daemonPID = 1000, 200
	root := realTemp(t)
	ws := filepath.Join(root, "ws")
	if err := os.MkdirAll(filepath.Join(ws, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	status := fmt.Sprintf("Name:\tfixture\nUid:\t%d\t%d\t%d\t%d\n", uid, uid, uid, uid)
	writeFile(t, filepath.Join(root, "proc/100/status"), status)
	writeFile(t, filepath.Join(root, "proc/200/status"), status)
	var editor strings.Builder
	for i := range 5 {
		fmt.Fprintf(&editor, "inotify wd:%x ino:%x sdev:800030 mask:4000fc6 ignored_mask:0\n", i+1, 0x1000+i)
	}
	writeFile(t, filepath.Join(root, "proc/100/fdinfo/7"), editor.String())
	writeFile(t, filepath.Join(root, "proc/200/fdinfo/5"), fdinfoWatch(t, 1, ws)+fdinfoWatch(t, 2, filepath.Join(ws, "a")))
	writeFile(t, filepath.Join(root, "proc/self/mounts"), mountsText(rootExt4))
	procFS := os.DirFS(root)

	// In use: 5 + 2 = 7; the workspace adds ws/a/b only: 8 in all.
	for _, tc := range []struct {
		limit int
		warn  bool
	}{{100, false}, {10, false}, {9, true}} {
		t.Run(fmt.Sprint(tc.limit), func(t *testing.T) {
			writeFile(t, filepath.Join(root, "proc/sys/fs/inotify/max_user_watches"), fmt.Sprintln(tc.limit))
			r := testRegistry(t, rootExt4)
			r.procFS, r.uid, r.pid = procFS, uid, daemonPID
			res, rerr := r.probe(context.Background(), proto.WorkspaceProbeParams{Root: ws})
			if rerr != nil || res.Watches == nil || res.Estimate == nil {
				t.Fatalf("probe = %+v, %+v; want watches and an estimate", res, rerr)
			}
			want := proto.ProbeWatches{InUse: 7, Max: int64(tc.limit), Warn: tc.warn}
			if *res.Watches != want || res.Estimate.Dirs != 3 {
				t.Errorf("watches %+v, dirs %d; want %+v and 3 dirs", *res.Watches, res.Estimate.Dirs, want)
			}

			it := doctor.Watches(procFS, "/ws", uid, daemonPID)
			var inUse, add, total, limit int64
			if _, err := fmt.Sscanf(it.Value, "%d in use + %d for this workspace = %d of %d", &inUse, &add, &total, &limit); err != nil {
				t.Fatalf("doctor value %q: %v", it.Value, err)
			}
			if inUse != res.Watches.InUse || limit != res.Watches.Max || total != inUse+1 || it.Problem != res.Watches.Warn {
				t.Errorf("doctor %+v, probe %+v: they disagree", it, *res.Watches)
			}
		})
	}
}

// A registered root whose workspace directory was deleted while the
// daemon runs is registered anew, as the next daemon start would do,
// instead of recreating an empty database under the old id.
func TestRegisterAfterWorkspaceDirDeleted(t *testing.T) {
	ctx := context.Background()
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	first, rerr := r.register(ctx, proto.WorkspaceRegisterParams{Root: root})
	if rerr != nil {
		t.Fatal(rerr)
	}
	if err := os.RemoveAll(filepath.Join(r.dataDir, workspacesDir, first.WorkspaceID)); err != nil {
		t.Fatal(err)
	}
	second, rerr := r.register(ctx, proto.WorkspaceRegisterParams{Root: root})
	if rerr != nil || second.WorkspaceID == first.WorkspaceID || !idPattern.MatchString(second.WorkspaceID) {
		t.Fatalf("register after the delete = %+v, %+v; want a new id", second, rerr)
	}
	if _, err := os.Lstat(filepath.Join(r.dataDir, workspacesDir, first.WorkspaceID)); !os.IsNotExist(err) {
		t.Errorf("the deleted workspace directory was recreated: %v", err)
	}
}

// Each registration opens an unreadable workspace database again, so a
// database that opens later joins the map without a daemon restart.
func TestRegisterRetriesUnreadableWorkspaceDB(t *testing.T) {
	ctx := context.Background()
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	first, rerr := r.register(ctx, proto.WorkspaceRegisterParams{Root: root})
	if rerr != nil {
		t.Fatal(rerr)
	}
	db := filepath.Join(r.dataDir, workspacesDir, first.WorkspaceID, store.MetaFileName)
	good, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, db, strings.Repeat("not a database ", 512))

	restarted := restart(t, r)
	_, rerr = restarted.register(ctx, proto.WorkspaceRegisterParams{Root: realTemp(t)})
	if rerr == nil || rerr.Code != proto.CodeStoreDamaged || rerr.Data != (proto.StoreDamagedData{Reason: proto.WorkspaceUnreadable}) {
		t.Fatalf("register while a database does not open = %+v, want store_damaged workspace_unreadable", rerr)
	}
	if err := os.WriteFile(db, good, 0o600); err != nil {
		t.Fatal(err)
	}
	got, rerr := restarted.register(ctx, proto.WorkspaceRegisterParams{Root: root})
	if rerr != nil || got.WorkspaceID != first.WorkspaceID {
		t.Fatalf("register after the database opens again = %+v, %+v; want id %s", got, rerr, first.WorkspaceID)
	}
	if _, rerr := restarted.register(ctx, proto.WorkspaceRegisterParams{Root: realTemp(t)}); rerr != nil {
		t.Errorf("a new root after the database opens again: %+v", rerr)
	}
}

// PR #81 review: a folder the walk cannot read is not counted and makes
// the counts partial.
func TestProbeUnreadableFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any folder")
	}
	root := knownTree(t)
	locked := filepath.Join(root, "locked")
	writeFile(t, filepath.Join(locked, "hidden.txt"), "not counted")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	res, rerr := testRegistry(t, rootExt4).probe(context.Background(), proto.WorkspaceProbeParams{Root: root})
	if rerr != nil || res.Estimate == nil {
		t.Fatalf("probe = %+v, %+v", res, rerr)
	}
	// The locked folder itself is a directory to watch; its content is unknown.
	if want := (proto.ProbeEstimate{Files: 3, Bytes: 22, Dirs: 5, Partial: true}); *res.Estimate != want {
		t.Errorf("estimate = %+v, want %+v", *res.Estimate, want)
	}
}

// PR #81 review: the walk reads a directory probeBatch entries at a time
// and checks its budget between batches, so it stops inside one huge
// directory instead of reading it whole first. The clock passes the
// budget after the first batch.
func TestProbeChecksBudgetBetweenBatches(t *testing.T) {
	root := realTemp(t)
	for i := range 50 {
		writeFile(t, filepath.Join(root, fmt.Sprintf("f%02d.txt", i)), "x")
	}
	oldBatch, oldNow := probeBatch, probeNow
	t.Cleanup(func() { probeBatch, probeNow = oldBatch, oldNow })
	probeBatch = 10
	base := time.Now()
	calls := 0
	probeNow = func() time.Time {
		calls++
		if calls <= 2 { // the deadline, then the check before batch 1
			return base
		}
		return base.Add(time.Hour)
	}
	res, rerr := testRegistry(t, rootExt4).probe(context.Background(), proto.WorkspaceProbeParams{Root: root})
	if rerr != nil || res.Estimate == nil {
		t.Fatalf("probe = %+v, %+v", res, rerr)
	}
	if want := (proto.ProbeEstimate{Files: 10, Bytes: 10, Dirs: 1, Partial: true}); *res.Estimate != want {
		t.Errorf("estimate = %+v, want one batch of 10 files and partial: %+v", *res.Estimate, want)
	}
}
