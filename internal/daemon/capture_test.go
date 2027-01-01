package daemon

// In-process tests of the capture wiring (T1.2.12 part 1): each registered
// workspace runs the watcher, the scheduler, the unwatched loop and the
// reader, and writes versions to its store.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// captureTimeout bounds every wait for a version; the race detector is
// slow.
const captureTimeout = 15 * time.Second

// version is one versions row of a path: its kind and, for content and
// symlink versions, the content.
type version struct {
	kind    int64
	content string
}

func (v version) String() string {
	switch v.kind {
	case store.VersionContent:
		return fmt.Sprintf("content %q", v.content)
	case store.VersionTombstone:
		return "tombstone"
	case store.VersionSymlink:
		return fmt.Sprintf("symlink %q", v.content)
	case store.VersionMissed:
		return "missed"
	}
	return fmt.Sprintf("kind %d", v.kind)
}

func captureOf(r *registry, id string) *wsCapture {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.captures[id]
}

// versionsOf returns the versions of rel in workspace id, in seq order,
// read from its database and its running capture's object store.
func versionsOf(t *testing.T, r *registry, id, rel string) []version {
	t.Helper()
	c := captureOf(r, id)
	if c == nil {
		return nil
	}
	path := filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT v.kind, v.object_id FROM versions v JOIN paths p ON p.id = v.path_id
		WHERE p.rel_path = ? ORDER BY v.seq`, rel)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []version
	for rows.Next() {
		var v version
		var obj []byte
		if err := rows.Scan(&v.kind, &obj); err != nil {
			t.Fatal(err)
		}
		if obj != nil {
			b, err := c.objs.Get(context.Background(), [32]byte(obj))
			if err != nil {
				t.Fatalf("object of a version of %s: %v", rel, err)
			}
			v.content = string(b)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// row is the sequence number and object id of one versions row.
type row struct {
	seq    int64
	object string
}

// rowsOf returns the rows of the versions of rel in workspace id, in seq
// order.
func rowsOf(t *testing.T, r *registry, id, rel string) []row {
	t.Helper()
	path := filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT v.seq, hex(v.object_id) FROM versions v JOIN paths p ON p.id = v.path_id
		WHERE p.rel_path = ? ORDER BY v.seq`, rel)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []row
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.seq, &x.object); err != nil {
			t.Fatal(err)
		}
		out = append(out, x)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// waitLatest waits until the latest version of rel is want.
func waitLatest(t *testing.T, r *registry, id, rel string, want version) []version {
	t.Helper()
	deadline := time.Now().Add(captureTimeout)
	for {
		vs := versionsOf(t, r, id, rel)
		if len(vs) > 0 && vs[len(vs)-1] == want {
			return vs
		}
		if time.Now().After(deadline) {
			t.Fatalf("versions of %s after %v: %v; want the latest to be %v", rel, captureTimeout, vs, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func content(s string) version { return version{kind: store.VersionContent, content: s} }

// settle writes a new content to the sentinel file and waits until it is
// captured, then a little more: a change made before it has had its turn.
func settle(t *testing.T, r *registry, id, root string) {
	t.Helper()
	s := fmt.Sprintf("sentinel %d", time.Now().UnixNano())
	writeFile(t, filepath.Join(root, "sentinel.txt"), s)
	waitLatest(t, r, id, "sentinel.txt", content(s))
	time.Sleep(500 * time.Millisecond)
}

func register(t *testing.T, r *registry, root string, protectSecrets bool) string {
	t.Helper()
	res, rerr := r.register(context.Background(), proto.WorkspaceRegisterParams{Root: root, ProtectSecrets: protectSecrets})
	if rerr != nil {
		t.Fatalf("register %s: %+v", root, rerr)
	}
	return res.WorkspaceID
}

func mustSet(t *testing.T, r *registry, id, key, value string) {
	t.Helper()
	if rerr := setSetting(r, id, key, value); rerr != nil {
		t.Fatalf("settings.set %s %s: %+v", key, value, rerr)
	}
}

// T1.2.12: a registered workspace is captured: what is there at
// registration (the start scan, against an empty table), and what
// changes after it, with deletes as tombstones, renames as a version of
// the target with the source's object, losses as missed markers and links
// as symlink versions. A restart goes on capturing into the same store.
func TestCaptureWritesVersions(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "old.txt"), "old")
	if err := os.Symlink("old.txt", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	id := register(t, r, root, false)
	waitLatest(t, r, id, "old.txt", content("old"))
	waitLatest(t, r, id, "link", version{kind: store.VersionSymlink, content: "old.txt"})

	writeFile(t, filepath.Join(root, "dir/new.txt"), "new")
	waitLatest(t, r, id, "dir/new.txt", content("new"))
	writeFile(t, filepath.Join(root, "dir/new.txt"), "newer")
	waitLatest(t, r, id, "dir/new.txt", content("newer"))
	if err := os.Remove(filepath.Join(root, "old.txt")); err != nil {
		t.Fatal(err)
	}
	waitLatest(t, r, id, "old.txt", version{kind: store.VersionTombstone})

	// A rename (PR #99 review, finding 6): the target gets a version that
	// reuses the source's object, nothing is read, and the source gets a
	// tombstone after it (phase 1 section 5.4, "Rename away").
	writeFile(t, filepath.Join(root, "ren/a.txt"), "renamed")
	waitLatest(t, r, id, "ren/a.txt", content("renamed"))
	if err := os.Rename(filepath.Join(root, "ren/a.txt"), filepath.Join(root, "ren/b.txt")); err != nil {
		t.Fatal(err)
	}
	waitLatest(t, r, id, "ren/b.txt", content("renamed"))
	waitLatest(t, r, id, "ren/a.txt", version{kind: store.VersionTombstone})
	src, dst := rowsOf(t, r, id, "ren/a.txt"), rowsOf(t, r, id, "ren/b.txt")
	if len(src) != 2 || len(dst) != 1 || dst[0].object != src[0].object || dst[0].seq >= src[1].seq {
		t.Errorf("rows of ren/a.txt %+v and ren/b.txt %+v: want b's one row with a's object, before a's tombstone", src, dst)
	}

	// A missed marker (P1-FR-15): a file created and deleted before it is
	// read.
	writeFile(t, filepath.Join(root, "gone.txt"), "never read")
	if err := os.Remove(filepath.Join(root, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	if vs := waitLatest(t, r, id, "gone.txt", version{kind: store.VersionMissed}); len(vs) != 1 {
		t.Errorf("versions of gone.txt: %v, want one missed marker", vs)
	}

	n := restart(t, r)
	writeFile(t, filepath.Join(root, "after.txt"), "after a restart")
	waitLatest(t, n, id, "after.txt", content("after a restart"))
	vs := waitLatest(t, n, id, "dir/new.txt", content("newer"))
	if vs[0] != content("new") {
		t.Errorf("versions of dir/new.txt after a restart: %v, want the earlier ones kept", vs)
	}
}

// Scenario S-07 (phase 1 section 8.2): vim with backupcopy=no saves by
// renaming the file away to a backup, writing a new file at its path and
// deleting the backup. The path keeps a continuous history, a version
// per save and no tombstone, since a file is there again before the
// rename is stored; the backup gets the renamed version and its
// tombstone, and no action counts a delete. The rename is held until the
// scheduler knows the new file, so the test does not depend on timing.
func TestCaptureRenameAwaySave(t *testing.T) {
	r := testRegistry(t, rootExt4)
	held, release := make(chan struct{}, 1), make(chan struct{})
	t.Cleanup(func() { close(release) })
	var armed atomic.Bool
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if w.Kind == capture.WorkRename && w.From == "notes.txt" && armed.Load() {
			held <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "notes.txt"), "save 0")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "notes.txt", content("save 0"))
	settle(t, r, id, root)
	c := captureOf(r, id)
	armed.Store(true)

	file, backup := filepath.Join(root, "notes.txt"), filepath.Join(root, "notes.txt~")
	for i := 1; i <= 2; i++ {
		if err := os.Rename(file, backup); err != nil {
			t.Fatal(err)
		}
		writeFile(t, file, fmt.Sprintf("save %d", i))
		<-held // the scheduler has handled the rename
		if err := os.Remove(backup); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the scheduler knows the new notes.txt", func() bool {
			_, ok := c.table.Lookup("notes.txt")
			return ok
		})
		release <- struct{}{}
		wantOK(t, barrier(t, r, id, 10*time.Second))
	}

	want := []version{content("save 0"), content("save 1"), content("save 2")}
	if vs := versionsOf(t, r, id, "notes.txt"); !slices.Equal(vs, want) {
		t.Errorf("versions of notes.txt: %v, want %v", vs, want)
	}
	tomb := version{kind: store.VersionTombstone}
	want = []version{content("save 0"), tomb, content("save 1"), tomb}
	if vs := versionsOf(t, r, id, "notes.txt~"); !slices.Equal(vs, want) {
		t.Errorf("versions of notes.txt~: %v, want %v", vs, want)
	}
	waitAction(t, openDB(t, r, id), 0, "notes.txt~")
	res, rerr := r.timeline(context.Background(), proto.TimelineListParams{WorkspaceID: id, Limit: proto.TimelineMaxLimit})
	if rerr != nil {
		t.Fatalf("timeline.list: %+v", rerr)
	}
	for _, a := range res.Actions {
		if a.Deleted != 0 {
			t.Errorf("action %+v counts a delete", a)
		}
	}
}

// Issue #206 (S-07 on a loaded machine): an event handled while a read is
// out, such as vim's chmod and close of the file it just wrote, makes the
// scheduler read the file again, and that read finds the file the last
// version stored: the same content, inode, mode, size and mtime, with the
// same ctime or a later one (a chmod to the same mode). It reports that
// version and stores no second one of the same content. The read runs
// here as a worker would run it.
func TestCaptureReadAgainSameFile(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	c := captureOf(r, id)
	for _, tc := range []struct {
		name, rel string
		chmod     bool
	}{
		{"unchanged", "a.txt", false},
		{"chmod to the same mode", "b.txt", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(root, tc.rel)
			writeFile(t, p, "save 1")
			waitLatest(t, r, id, tc.rel, content("save 1"))
			var e capture.Entry
			waitFor(t, "the read of "+tc.rel+" is in the table", func() bool {
				var ok bool
				e, ok = c.table.Lookup(tc.rel)
				return ok && e.Version != 0 && e.State == capture.PathClean
			})
			if tc.chmod {
				time.Sleep(10 * time.Millisecond) // past the coarse tick of the write
				if err := os.Chmod(p, 0o644); err != nil {
					t.Fatal(err)
				}
				var st syscall.Stat_t
				if err := syscall.Lstat(p, &st); err != nil {
					t.Fatal(err)
				}
				if st.Ctim.Nano() == e.Stat.CtimeNs {
					t.Fatalf("the chmod left the ctime %d", st.Ctim.Nano())
				}
			}
			waitNotRacy(t, root, tc.rel)
			res := c.read(job{w: capture.Work{Kind: capture.WorkRead, Path: tc.rel}, seq: c.seq.Add(1)})
			if res.Outcome != capture.OutcomeDurable || res.Version != e.Version {
				t.Errorf("read of %s again: %+v, want durable at its version %d", tc.rel, res, e.Version)
			}
			if vs := versionsOf(t, r, id, tc.rel); !slices.Equal(vs, []version{content("save 1")}) {
				t.Errorf("versions of %s: %v, want the one save", tc.rel, vs)
			}
		})
	}
}

// Review of PR #217: a second read that finds the content of its version
// gives the table the stat it read, a chmod to another mode included, with
// no new version. A read after it, for the event of that chmod, compares
// the file with the version row, not with the table, and stores the new
// mode: the latest version keeps the mode of the file on disk.
func TestCaptureReadAgainModeChanged(t *testing.T) {
	r := testRegistry(t, rootExt4)
	release := make(chan struct{})
	var armed atomic.Bool
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if w.Path == "a.txt" && armed.Load() {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}
	t.Cleanup(func() { close(release) })
	root := realTemp(t)
	id := register(t, r, root, false)
	c := captureOf(r, id)
	p := filepath.Join(root, "a.txt")
	writeFile(t, p, "save 1")
	waitLatest(t, r, id, "a.txt", content("save 1"))
	var e capture.Entry
	waitFor(t, "the read of a.txt is in the table", func() bool {
		var ok bool
		e, ok = c.table.Lookup("a.txt")
		return ok && e.Version != 0 && e.State == capture.PathClean
	})
	armed.Store(true) // the workers' own reads of the chmod wait
	time.Sleep(10 * time.Millisecond)
	if err := os.Chmod(p, 0o755); err != nil {
		t.Fatal(err)
	}
	waitNotRacy(t, root, "a.txt")
	res := c.read(job{w: capture.Work{Kind: capture.WorkRead, Path: "a.txt", Recheck: true, Version: e.Version}, seq: c.seq.Add(1)})
	if res.Outcome != capture.OutcomeDurable || res.Version != e.Version {
		t.Fatalf("second read of a.txt: %+v, want durable at its version %d", res, e.Version)
	}
	// As Complete gives the table the stat the second read found.
	if err := c.table.Upsert("a.txt", func(en *capture.Entry) { en.Stat = res.Stat }); err != nil {
		t.Fatal(err)
	}
	res = c.read(job{w: capture.Work{Kind: capture.WorkRead, Path: "a.txt"}, seq: c.seq.Add(1)})
	if res.Outcome != capture.OutcomeDurable || res.Version == e.Version {
		t.Fatalf("read of a.txt after the chmod: %+v, want a new version after %d", res, e.Version)
	}
	v, ok, err := c.meta.Version(context.Background(), res.Version)
	if err != nil || !ok || v.Mode.Int64&0o777 != 0o755 {
		t.Errorf("latest version of a.txt: %+v %v %v, want mode 0755", v, ok, err)
	}
}

// Issue #206: a read that finds the file as its last version stored still
// stores a version when a missed marker of the path was handed over after
// that version, stored or not yet: the latest row of a file that is there
// is its content, not the marker.
func TestCaptureReadAgainAfterMarker(t *testing.T) {
	r := testRegistry(t, rootExt4)
	held, release := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if w.Kind == capture.WorkMissed && w.Path == "b.txt" && armed.Load() {
			held <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}
	root := realTemp(t)
	id := register(t, r, root, false)
	c := captureOf(r, id)
	missed := version{kind: store.VersionMissed}
	for _, tc := range []struct {
		name, rel string
		hold      bool
	}{
		{"marker stored", "a.txt", false},
		{"marker handed over", "b.txt", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFile(t, filepath.Join(root, tc.rel), "save 1")
			waitLatest(t, r, id, tc.rel, content("save 1"))
			waitFor(t, "the read of "+tc.rel+" is in the table", func() bool {
				e, ok := c.table.Lookup(tc.rel)
				return ok && e.Version != 0 && e.State == capture.PathClean
			})
			armed.Store(tc.hold)
			if !c.Offer(capture.Work{Kind: capture.WorkMissed, Path: tc.rel, LastEvent: time.Now()}) {
				t.Fatal("the marker was refused")
			}
			if tc.hold {
				<-held
			} else {
				waitLatest(t, r, id, tc.rel, missed)
			}
			waitNotRacy(t, root, tc.rel)
			res := c.read(job{w: capture.Work{Kind: capture.WorkRead, Path: tc.rel}, seq: c.seq.Add(1)})
			if tc.hold {
				release <- struct{}{}
			}
			if res.Outcome != capture.OutcomeDurable {
				t.Errorf("read of %s: %+v, want durable", tc.rel, res)
			}
			want := []version{content("save 1"), missed, content("save 1")}
			waitFor(t, "the marker of "+tc.rel+" is stored", func() bool {
				return slices.Contains(versionsOf(t, r, id, tc.rel), missed)
			})
			if vs := versionsOf(t, r, id, tc.rel); !slices.Equal(vs, want) {
				t.Errorf("versions of %s: %v, want %v", tc.rel, vs, want)
			}
		})
	}
}

// Review of the rename-away fix, should-fix 2: the source's tombstone is
// stored after the rename's version, here more than a command's 500 ms
// tail later, but it has the rename's time, so both rows are in the
// command's action and its undo brings the source back.
func TestCaptureRenameOneAction(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	var armed atomic.Bool
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if w.Kind == capture.WorkTombstone && w.Path == "a.txt" && armed.Load() {
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
			}
		}
	}
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "moved")
	id := register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	db := openDB(t, r, id)
	waitAction(t, db, 0, "a.txt")
	time.Sleep(capture.RecheckDelay + 200*time.Millisecond) // outside that action
	base := lastActionID(t, db)
	armed.Store(true)
	runCommand(t, r, root, "w1.1", "mv a.txt b.txt", func() {
		if err := os.Rename(filepath.Join(root, "a.txt"), filepath.Join(root, "b.txt")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	})
	aid := waitActionWith(t, db, base, "a.txt", "b.txt")
	if actions, _ := actionsAfter(t, db, base); len(actions) != 1 || actions[0].kind != store.ActionTerminalCommand {
		t.Errorf("actions %+v, want one terminal command", actions)
	}
	cl := newIPCClient(t, r)
	cl.applied(cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindActionUndo, ActionID: aid}).PlanID)
	wantFile(t, filepath.Join(root, "a.txt"), "moved")
	if _, err := os.Lstat(filepath.Join(root, "b.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("b.txt after the undo: %v, want it gone", err)
	}
}

// PR #99 review, finding 1: a FIFO or a socket in the workspace is not a
// file in scope (spec 1.1), so it gets no version at all: no missed
// marker, since no version of an in-scope file was lost (spec 2.1).
func TestCaptureNotFile(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	settle(t, r, id, root)
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(root, "sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	settle(t, r, id, root)
	for _, rel := range []string{"pipe", "sock"} {
		if vs := versionsOf(t, r, id, rel); len(vs) != 0 {
			t.Errorf("versions of %s: %v, want none", rel, vs)
		}
	}
}

// T1.2.12 Done when (P1-FR-04): a secret file is captured only while
// protect_secrets is true; a re-register that turns it on captures an
// existing secret file without a restart, and one that turns it off stops
// capturing changes to it, its earlier versions kept.
func TestCaptureProtectSecretsReRegister(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, ".env"), "TOKEN=1")
	id := register(t, r, root, false)
	settle(t, r, id, root)
	if vs := versionsOf(t, r, id, ".env"); len(vs) != 0 {
		t.Fatalf("versions of .env while protect_secrets is false: %v, want none", vs)
	}

	if got := register(t, r, root, true); got != id {
		t.Fatalf("re-register gave id %s, want %s", got, id)
	}
	waitLatest(t, r, id, ".env", content("TOKEN=1"))
	writeFile(t, filepath.Join(root, ".env"), "TOKEN=2")
	waitLatest(t, r, id, ".env", content("TOKEN=2"))

	register(t, r, root, false)
	writeFile(t, filepath.Join(root, ".env"), "TOKEN=3")
	settle(t, r, id, root)
	vs := versionsOf(t, r, id, ".env")
	if !slices.Equal(vs, []version{content("TOKEN=1"), content("TOKEN=2")}) {
		t.Errorf("versions of .env after protect_secrets turned off and a change: %v, want the two earlier ones only", vs)
	}
}

// T1.2.12 Done when (issue #90, PR #89): after a settings.set that removes
// an exclude rule, a file in the folder it excluded is captured without a
// restart; after one that adds the rule again, changes under that folder
// are no longer captured.
func TestCaptureSettingsExclude(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	mustSet(t, r, id, "exclude", `["gen/"]`)
	writeFile(t, filepath.Join(root, "gen/deep/x.txt"), "x1")
	settle(t, r, id, root)
	if vs := versionsOf(t, r, id, "gen/deep/x.txt"); len(vs) != 0 {
		t.Fatalf("versions of gen/deep/x.txt while gen/ is excluded: %v, want none", vs)
	}

	mustSet(t, r, id, "exclude", `[]`)
	waitLatest(t, r, id, "gen/deep/x.txt", content("x1"))
	// Its folders are watched now: a change comes as an event.
	writeFile(t, filepath.Join(root, "gen/deep/x.txt"), "x2")
	waitLatest(t, r, id, "gen/deep/x.txt", content("x2"))

	mustSet(t, r, id, "exclude", `["gen/"]`)
	writeFile(t, filepath.Join(root, "gen/deep/x.txt"), "x3")
	writeFile(t, filepath.Join(root, "gen/deep/y.txt"), "y")
	settle(t, r, id, root)
	if vs := versionsOf(t, r, id, "gen/deep/x.txt"); !slices.Equal(vs, []version{content("x1"), content("x2")}) {
		t.Errorf("versions of gen/deep/x.txt after gen/ is excluded again: %v, want the two earlier ones only", vs)
	}
	if vs := versionsOf(t, r, id, "gen/deep/y.txt"); len(vs) != 0 {
		t.Errorf("versions of a new file in the excluded folder: %v, want none", vs)
	}
}

// T1.2.12 Done when (issue #90): after settings.set protectSecrets true, an
// existing secret file is captured without a restart.
func TestCaptureSettingsProtectSecrets(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "conf/server.key"), "secret")
	id := register(t, r, root, false)
	settle(t, r, id, root)
	if vs := versionsOf(t, r, id, "conf/server.key"); len(vs) != 0 {
		t.Fatalf("versions of conf/server.key before protectSecrets: %v, want none", vs)
	}
	mustSet(t, r, id, "protectSecrets", "true")
	waitLatest(t, r, id, "conf/server.key", content("secret"))
}

// T1.2.12 Done when (T1.2.14): after settings.set protectGitDir true, an
// existing file of .git/ is captured without a restart.
func TestCaptureSettingsProtectGitDir(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	mustSet(t, r, id, "protectGitDir", "false")
	writeFile(t, filepath.Join(root, ".git/config"), "[core]")
	settle(t, r, id, root)
	if vs := versionsOf(t, r, id, ".git/config"); len(vs) != 0 {
		t.Fatalf("versions of .git/config while protectGitDir is false: %v, want none", vs)
	}
	mustSet(t, r, id, "protectGitDir", "true")
	waitLatest(t, r, id, ".git/config", content("[core]"))
}

// T1.2.12 Done when (issue #74 option (b)): in an unwatched subtree, a
// same-size write in place that is open across the first read, past the
// settle delay, and ends before N is captured in its final form by the
// second read N after the first. No event reports the end of the write,
// and the unwatched loop scans only every 30 s. The child runs in a user
// namespace with an inotify limit of one watch, the root's.
func TestCaptureYoungFileSecondRead(t *testing.T) {
	if root := os.Getenv("RWS_YOUNG_CHILD"); root != "" {
		youngFileChild(t, root)
		return
	}
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "u/f.txt"), "aaaaaaaaaaaa")
	runInUserNS(t, "TestCaptureYoungFileSecondRead", "RWS_YOUNG_CHILD", root)
}

func youngFileChild(t *testing.T, root string) {
	const limit = "/proc/sys/user/max_inotify_watches"
	if err := os.WriteFile(limit, []byte("1\n"), 0o644); err != nil {
		t.Skipf("cannot lower %s in the user namespace: %v", limit, err)
	}
	f, err := os.OpenFile(filepath.Join(root, "u/f.txt"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// The first half of the write, before the read: the file is young.
	if _, err := f.WriteAt([]byte("bbbbbb"), 0); err != nil {
		t.Fatal(err)
	}
	r := testRegistry(t, rootExt4)
	id := register(t, r, root, false)
	c := captureOf(r, id)
	if c == nil {
		t.Fatal("no capture runs for the registered workspace")
	}
	if got := c.watcher.UnwatchedDirs(); !slices.Equal(got, []string{"u"}) {
		t.Fatalf("unwatched folders = %v, want [u]", got)
	}
	waitLatest(t, r, id, "u/f.txt", content("bbbbbbaaaaaa"))
	read := time.Now()
	time.Sleep(300 * time.Millisecond) // past the settle delay
	if _, err := f.WriteAt([]byte("bbbbbb"), 6); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// The second read is due N (2 s) after the first read ended, a moment
	// before the version showed here.
	if d := time.Since(read); d >= 1500*time.Millisecond {
		t.Skipf("the write ended %v after the first read was seen: too close to N to test the second read", d)
	}
	vs := waitLatest(t, r, id, "u/f.txt", content("bbbbbbbbbbbb"))
	if since := time.Since(read); since >= 30*time.Second {
		t.Errorf("final content captured %v after the first read: by the unwatched loop, not the second read", since)
	}
	t.Logf("versions of u/f.txt: %v", vs)
}

// runInUserNS runs the test named test again in a child process in a new
// user namespace, where the child is root and may set the namespace's own
// inotify limits. The child finds root in the environment variable env.
// It skips where unprivileged user namespaces are refused, and fails if
// the child fails.
func runInUserNS(t *testing.T, test, env, root string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+test+"$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), env+"="+root)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err != nil && !errors.As(err, &exit):
		t.Skipf("cannot start a process in a new user namespace: %v", err)
	case err != nil:
		t.Fatalf("child: %v\n%s", err, out)
	case strings.Contains(string(out), "--- SKIP"):
		t.Skipf("child skipped:\n%s", out)
	case !strings.Contains(string(out), "--- PASS: "+test):
		t.Fatalf("child did not run the test:\n%s", out)
	}
	t.Logf("child:\n%s", out)
}

// gained lists the subtrees that hold what a new scope brings in, as
// deep as it can: a folder brought in, or the folder that holds a file
// brought in, and nothing below one listed.
func TestGainedSubtrees(t *testing.T) {
	root := realTemp(t)
	for _, f := range []string{"keep/a.txt", "keep/deep/.env", "gen/x/y.txt", "src/lib/build/out.js", "src/main.go", ".git/config"} {
		writeFile(t, filepath.Join(root, f), "x")
	}
	scope := func(exclude []string, secrets, gitDir bool) *capture.Scope {
		s, err := capture.NewScope(os.DirFS(root), exclude, secrets, gitDir)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	for _, tc := range []struct {
		name      string
		old, next *capture.Scope
		want      []string
	}{
		{"rules removed", scope([]string{"gen/", "build/"}, false, true), scope(nil, false, true), []string{"gen", "src/lib/build"}},
		{"rules added", scope(nil, false, true), scope([]string{"gen/"}, false, true), nil},
		{"protect secrets", scope(nil, false, true), scope(nil, true, true), []string{"keep/deep"}},
		{"protect the git dir", scope(nil, false, false), scope(nil, false, true), []string{".git"}},
		{"nothing changes", scope(nil, false, true), scope(nil, false, true), nil},
	} {
		if got := gained(root, tc.old, tc.next); !slices.Equal(got, tc.want) {
			t.Errorf("%s: gained = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Second PR #99 review, finding 1: a scope change is in force in the
// scheduler, and for the scans, when settings.set (or a register that
// changes protect_secrets) returns, not only once the goroutine that
// walks the tree gets to it: a change made after the reply is judged by
// the new scope. No rescanner runs here, so nothing else applies it.
func TestScopeChangedAppliesAtOnce(t *testing.T) {
	root := realTemp(t)
	scope := func(exclude ...string) *capture.Scope {
		s, err := capture.NewScope(os.DirFS(root), exclude, false, true)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	cur := &wsState{root: root, scope: scope()}
	next := &wsState{root: root, settings: store.Settings{Exclude: []string{"gen/"}}, scope: scope("gen/")}
	table := capture.NewTable()
	c := &wsCapture{id: "ws", root: root, table: table, scope: cur.scope, rescan: make(chan struct{}, 1)}
	c.sched = capture.NewScheduler(root, cur.scope, table, refuseAll{})
	c.sched.Event(capture.Event{Op: capture.OpModify, Path: "gen/x.txt"})
	if _, ok := table.Lookup("gen/x.txt"); !ok {
		t.Fatal("gen/x.txt is not pending before the scope change")
	}

	r := &registry{captures: map[string]*wsCapture{"ws": c}}
	r.scopeChanged("ws", cur, next)
	if e, ok := table.Lookup("gen/x.txt"); ok {
		t.Errorf("scheduler entry of gen/x.txt after the change that excludes gen/ returned: %+v, want none", e)
	}
	// The scope in force is next's with the mount points of the capture
	// (T1.2.16), so it is judged by what it decides.
	if d := c.currentScope().Decide("gen", true); d.Class != capture.ExcludedUser {
		t.Errorf("the scans do not use the new scope after scopeChanged returned: Decide(gen) = %+v", d)
	}
}

// refuseAll is a capture.Worker that takes nothing.
type refuseAll struct{}

func (refuseAll) Offer(capture.Work) bool { return false }

// Two scope changes that wait for the rescanner together ask for a scan
// of the whole workspace: the scheduler dropped the pending reads of what
// the first one took out, and the second may bring it back in.
func TestScopeRequestsMerged(t *testing.T) {
	root := realTemp(t)
	scope := func(exclude ...string) *capture.Scope {
		s, err := capture.NewScope(os.DirFS(root), exclude, false, true)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	old := scope()
	table := capture.NewTable()
	c := &wsCapture{id: "ws", root: root, table: table, scope: old, watched: old, rescan: make(chan struct{}, 1)}
	c.sched = capture.NewScheduler(root, old, table, refuseAll{})
	c.request(scope("gen/"), false)
	if c.full {
		t.Fatal("one scope change asks for a scan of the whole workspace")
	}
	c.request(scope(), false)
	if !c.full {
		t.Error("two merged scope changes do not ask for a scan of the whole workspace")
	}
}

// Issue #103: a read the scheduler offered before a scope change took its
// path out, and that a worker takes after the change returned, stores
// nothing: the reader judges the path by the scope in force. The read
// runs here as a worker would run it.
func TestCaptureReadAfterScopeChange(t *testing.T) {
	for _, tc := range []struct {
		name, rel string
		secrets   bool
		change    func(t *testing.T, r *registry, id, root string)
	}{
		{"exclude", "gen/x.txt", false, func(t *testing.T, r *registry, id, _ string) {
			mustSet(t, r, id, "exclude", `["gen/"]`)
		}},
		// Spec 1.4: a re-register that turns protect_secrets off.
		{"protectSecrets false", ".env", true, func(t *testing.T, r *registry, _, root string) {
			register(t, r, root, false)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testRegistry(t, rootExt4)
			root := realTemp(t)
			writeFile(t, filepath.Join(root, tc.rel), "before")
			id := register(t, r, root, tc.secrets)
			waitLatest(t, r, id, tc.rel, content("before"))

			tc.change(t, r, id, root)
			writeFile(t, filepath.Join(root, tc.rel), "after")
			waitNotRacy(t, root, tc.rel)
			c := captureOf(r, id)
			res := c.read(job{w: capture.Work{Kind: capture.WorkRead, Path: tc.rel}, seq: c.seq.Add(1)})
			if res.Outcome == capture.OutcomeDurable {
				t.Errorf("read of %s after the change that takes it out returned: %+v, want not durable", tc.rel, res)
			}
			if vs := versionsOf(t, r, id, tc.rel); !slices.Equal(vs, []version{content("before")}) {
				t.Errorf("versions of %s after the change that takes it out: %v, want the earlier one only", tc.rel, vs)
			}
		})
	}
}

// waitNotRacy waits until a read of rel is no longer racy (the file's
// mtime is past the coarse clock tick), so that a read of it after this
// is durable unless something stops it. Nothing is stored.
func waitNotRacy(t *testing.T, root, rel string) {
	t.Helper()
	discard := func(r io.Reader) ([32]byte, error) {
		_, err := io.Copy(io.Discard, r)
		return [32]byte{}, err
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		res, err := capture.ReadFile(root, rel, discard)
		if err != nil {
			t.Fatal(err)
		}
		if res.Status == capture.ReadDone {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("read of %s still %v after 5 s", rel, res.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
