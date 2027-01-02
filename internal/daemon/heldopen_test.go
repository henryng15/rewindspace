package daemon

// Tests of the rules for files that stay open (T1.10.2, spec sections 2.1
// and 2.2, macOS). They set the rule of macOS, so they run on Linux too.

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// silent is a registry under the rule of macOS and a workspace in it. set
// changes the registry before the workspace is registered.
func silent(t *testing.T, set ...func(*registry)) (r *registry, id, root string) {
	t.Helper()
	fastStatus(t)
	r = testRegistry(t, heldMounts)
	r.silentWrites = true
	// The 256 MiB test leaves the process over the memory ceiling.
	r.res.ceiling.Store(1 << 40)
	for _, f := range set {
		f(r)
	}
	root = realTemp(t)
	writeFile(t, filepath.Join(root, "seed"), "seed")
	id = register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	return r, id, root
}

// waitClean waits until the version of rel is stored and the scheduler has
// its read, so a second read of it is pending.
func waitClean(t *testing.T, r *registry, id, rel string) {
	t.Helper()
	c := captureOf(r, id)
	for deadline := time.Now().Add(captureTimeout); ; time.Sleep(5 * time.Millisecond) {
		if e, ok := c.table.Lookup(rel); ok && e.State == capture.PathClean && e.Version > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is not captured", rel)
		}
	}
}

// A barrier stores what was written to a file that stays open.
func TestBarrierFindsHeldOpenWrite(t *testing.T) {
	r, id, root := silent(t)
	time.Sleep(capture.RecheckDelay + 200*time.Millisecond)
	heldWrite(t, filepath.Join(root, "seed"), "held")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "seed", content("held"))
}

// A barrier waits for the pending second read of a young file that stays
// open.
func TestBarrierWaitsSecondReadHeldOpen(t *testing.T) {
	r, id, root := silent(t)
	x := &rechecks{}
	captureOf(r, id).reg.holdWork = x.hold
	p := filepath.Join(root, "young")
	writeFile(t, p, "young")
	waitClean(t, r, id, "young")
	heldWrite(t, p, "again")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "young", content("again"))
	// The version the barrier stored is young too, and was waited for.
	if !x.done("young") {
		t.Error("the barrier did not wait for the second read of young")
	}
}

// A young file written again while open and deleted before its second read
// gets a missed marker.
func TestHeldOpenDeleteMarker(t *testing.T) {
	r, id, root := silent(t)
	p := filepath.Join(root, "young")
	writeFile(t, p, "young")
	waitClean(t, r, id, "young")
	heldWrite(t, p, "again")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	wantOK(t, barrier(t, r, id, 10*time.Second))
	want := []version{content("young"), {kind: store.VersionMissed}, {kind: store.VersionTombstone}}
	if got := versionsOf(t, r, id, "young"); !slices.Equal(got, want) {
		t.Errorf("versions of young: %v, want %v", got, want)
	}
}

// After one pwrite of 256 MiB in place to a file that stays open returns,
// the next barrier stores the final content as the latest version, whatever
// reads ran during the write (G2).
func TestBarrierAfterLongWrite(t *testing.T) {
	const size = 256 << 20
	r, id, root := silent(t)
	mustSet(t, r, id, "maxFileSizeMiB", "512")
	p := filepath.Join(root, "big")
	buf := bytes.Repeat([]byte{'a'}, size)
	if err := os.WriteFile(p, buf, 0o600); err != nil {
		t.Fatal(err)
	}
	wantOK(t, barrier(t, r, id, time.Minute))
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i := range buf {
		buf[i] = 'b'
	}
	written := make(chan error, 1)
	go func() {
		_, err := f.WriteAt(buf, 0)
		written <- err
	}()
	// Barriers whose scans and reads run during the write.
	barrier(t, r, id, time.Minute)
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	wantOK(t, barrier(t, r, id, time.Minute))
	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var obj []byte
	if err := db.QueryRow(`SELECT v.object_id FROM versions v JOIN paths p ON p.id = v.path_id
		WHERE p.rel_path = 'big' ORDER BY v.seq DESC LIMIT 1`).Scan(&obj); err != nil {
		t.Fatal(err)
	}
	got, err := captureOf(r, id).objs.Get(context.Background(), [32]byte(obj))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, buf) {
		t.Errorf("the latest version has %d bytes, %d of them old; want the final content", len(got), bytes.Count(got, []byte{'a'}))
	}
}

// The state stays Protected while a periodic scan runs, which finds what
// was written to a file that stays open.
func TestPeriodicScanStaysProtected(t *testing.T) {
	r, id, root := silent(t)
	time.Sleep(capture.RecheckDelay + 200*time.Millisecond)
	heldWrite(t, filepath.Join(root, "seed"), "held")
	walked, release := make(chan struct{}), make(chan struct{})
	r.holdFullScan = func() {
		close(walked)
		<-release
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		captureOf(r, id).fullScan()
	}()
	select {
	case <-walked:
	case <-done:
		t.Fatal("fullScan returned with no walk")
	}
	time.Sleep(10 * statusTick)
	if res := statusOf(t, r, id); res.State != proto.StateProtected {
		t.Errorf("status during the periodic scan: %+v, want Protected", res)
	}
	close(release)
	<-done
	waitLatest(t, r, id, "seed", content("held"))
	if res := statusOf(t, r, id); res.State != proto.StateProtected {
		t.Errorf("status after the periodic scan: %+v, want Protected", res)
	}
}

// The capture runs the periodic scan: a write to a file that stays open is
// stored with no barrier.
func TestPeriodicScanRuns(t *testing.T) {
	r, id, root := silent(t, func(r *registry) {
		r.fullScanAfter = func(time.Duration) <-chan time.Time { return time.After(50 * time.Millisecond) }
	})
	time.Sleep(capture.RecheckDelay + 200*time.Millisecond)
	heldWrite(t, filepath.Join(root, "seed"), "held")
	waitLatest(t, r, id, "seed", content("held"))
}

// The sync folders that a crash left in the state folder, or in the
// temporary folder the watcher falls back to, are removed at the start of
// the daemon, which holds the lock.
func TestRunRemovesStaleSyncFolders(t *testing.T) {
	// A short path: a socket's is at most 104 bytes on macOS.
	dir, err := os.MkdirTemp("", "r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	p := Paths{StateDir: filepath.Join(dir, "run"), LogDir: filepath.Join(dir, "logs"), DataDir: filepath.Join(dir, "data")}
	tmp := filepath.Join(dir, "tmp")
	t.Setenv("TMPDIR", tmp)
	stale := []string{filepath.Join(p.StateDir, "rewindspace-sync-123"), filepath.Join(tmp, "rewindspace-sync-45")}
	// Another folder, also one of another program in the temporary folder.
	other := []string{filepath.Join(p.StateDir, "other"), filepath.Join(tmp, "sync-6")}
	for _, d := range slices.Concat(stale, other) {
		writeFile(t, filepath.Join(d, "1"), "x")
	}
	if err := os.Chmod(p.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, p, "test") }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	for deadline := time.Now().Add(captureTimeout); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Lstat(filepath.Join(p.StateDir, SocketName)); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the daemon did not start")
		}
	}
	for _, d := range stale {
		if _, err := os.Lstat(d); !os.IsNotExist(err) {
			t.Errorf("the stale sync folder %s is still there: %v", d, err)
		}
	}
	for _, d := range other {
		if _, err := os.Lstat(d); err != nil {
			t.Errorf("another folder is gone: %v", err)
		}
	}
}

// Issue #243: on a volume that ignores case, the name a file had before a
// case-only rename is not the file.
func TestCaseRenameOverSize(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("needs a volume that ignores case")
	}
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	c := &wsCapture{root: realTemp(t), log: log, table: capture.NewTable()}
	c.maxBytes.Store(1)
	scope, err := capture.NewScope(os.DirFS(c.root), nil, false, true)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(c.root, "Video.MOV"), "over")
	c.noteOverSize("Video.MOV", true)
	if err := os.Rename(filepath.Join(c.root, "Video.MOV"), filepath.Join(c.root, "video.mov")); err != nil {
		t.Fatal(err)
	}
	c.checkOverSize(scope)
	if n := c.overSizeCount(); n != 0 {
		t.Errorf("over-size files after the case rename: %d, want 0", n)
	}
}
