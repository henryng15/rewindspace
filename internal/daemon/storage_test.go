package daemon

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// randomText is n bytes that do not compress.
func randomText(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// packFiles returns the size of each pack file of workspace id, by name.
func packFiles(t *testing.T, r *registry, id string) map[string]int64 {
	t.Helper()
	dir := store.PackDir(filepath.Join(r.dataDir, workspacesDir, id))
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int64{}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = info.Size()
	}
	return out
}

func sumSizes(m map[string]int64) int64 {
	var n int64
	for _, s := range m {
		n += s
	}
	return n
}

// T1.5.9: storage.usage gives the parts of the store, which add up, and
// the paths with the largest history first, also while paused and on kept
// history (T1.2.17 group A).
func TestStorageUsage(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "small.txt"), "s")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "small.txt", content("s"))
	mid := randomText(t, 100<<10)
	writeFile(t, filepath.Join(root, "mid.bin"), mid)
	waitLatest(t, r, id, "mid.bin", content(mid))
	for range 3 {
		big := randomText(t, 80<<10)
		writeFile(t, filepath.Join(root, "big.bin"), big)
		waitLatest(t, r, id, "big.bin", content(big))
	}
	wantOK(t, barrier(t, r, id, 10*time.Second))
	cl := newIPCClient(t, r)

	check := func(when string) {
		t.Helper()
		var res proto.StorageUsageResult
		cl.must(proto.MethodStorageUsage, proto.StorageUsageParams{WorkspaceID: id}, &res)
		if len(res.TopPaths) != 3 || res.TopPaths[0].Path != "big.bin" || res.TopPaths[1].Path != "mid.bin" ||
			res.TopPaths[2].Path != "small.txt" {
			t.Fatalf("%s: top paths %+v, want big.bin, mid.bin, small.txt", when, res.TopPaths)
		}
		for _, p := range res.TopPaths {
			n := queryInt(t, r, id, `SELECT count(*) FROM versions v JOIN paths p ON p.id = v.path_id WHERE p.rel_path = ?`, p.Path)
			if p.Versions != n {
				t.Errorf("%s: %s has %d versions, want %d", when, p.Path, p.Versions, n)
			}
		}
		if big := res.TopPaths[0]; big.Bytes < 3*80<<10 || res.TopPaths[1].Bytes < 100<<10 || res.TopPaths[1].Bytes >= big.Bytes ||
			res.TopPaths[2].Bytes <= 0 {
			t.Errorf("%s: top paths %+v, want big.bin over 240 KiB, then mid.bin over 100 KiB", when, res.TopPaths)
		}
		if packs := sumSizes(packFiles(t, r, id)); res.PackBytes != packs {
			t.Errorf("%s: pack_bytes %d, want %d", when, res.PackBytes, packs)
		}
		if res.ContentBytes < 340<<10 || res.ContentBytes+res.ChunkBytes+res.ManifestBytes+res.UnreferencedBytes != res.PackBytes ||
			res.PackBytes+res.MetadataBytes+res.GitLinkBytes+res.OtherBytes != res.TotalBytes || res.MetadataBytes <= 0 ||
			res.UnreferencedBytes < 0 || res.OtherBytes < 0 {
			t.Errorf("%s: usage %+v, want parts that add up", when, res)
		}
	}
	check("running")
	cl.must(proto.MethodWorkspacePause, proto.WorkspacePauseParams{WorkspaceID: id}, nil)
	check("paused")
	cl.must(proto.MethodWorkspaceResume, proto.WorkspaceResumeParams{WorkspaceID: id}, nil)
	mustUnregister(t, r, id, true)
	check("kept history")
}

// onePackPerRecord makes each record go to a pack of its own, so a version
// that GC expires leaves a pack with nothing live. Call it before
// testRegistry, so it is put back after the registry stops.
func onePackPerRecord(t *testing.T) {
	t.Helper()
	old := store.MaxPackSize
	store.MaxPackSize = 1
	t.Cleanup(func() { store.MaxPackSize = old })
}

// packOf returns the name of the pack file of version v's object.
func packOf(t *testing.T, r *registry, id string, v int64) string {
	t.Helper()
	db := openDB(t, r, id)
	var name string
	if err := db.QueryRow(`SELECT k.path FROM versions v JOIN objects o ON o.id = v.object_id JOIN packs k ON k.id = o.pack_id
		WHERE v.id = ?`, v).Scan(&name); err != nil {
		t.Fatal(err)
	}
	return name
}

func versionCount(t *testing.T, r *registry, id string, v int64) int64 {
	t.Helper()
	return queryInt(t, r, id, `SELECT count(*) FROM versions WHERE id = ?`, v)
}

// gcFinished waits for the storage.gc.finished notification of workspace
// id.
func (cl *ipcClient) gcFinished(id string) proto.StorageGCFinishedParams {
	cl.t.Helper()
	deadline := time.After(captureTimeout)
	for {
		select {
		case p := <-cl.gcDone:
			if p.WorkspaceID == id {
				return p
			}
		case <-deadline:
			cl.t.Fatalf("no storage.gc.finished for %s", id)
		}
	}
}

// gcStart is storage.gc of workspace id, which has to reply {}.
func (cl *ipcClient) gcStart(id string, aggressive bool) {
	cl.t.Helper()
	raw, rerr := cl.call(proto.MethodStorageGC, proto.StorageGCParams{WorkspaceID: id, Aggressive: aggressive})
	if rerr != nil || string(raw) != "{}" {
		cl.t.Fatalf("storage.gc of %s: result %s, error %+v; want {}", id, raw, rerr)
	}
}

// gc starts storage.gc of workspace id and returns how the run ended.
func (cl *ipcClient) gc(id string, aggressive bool) proto.StorageGCFinishedParams {
	cl.t.Helper()
	cl.gcStart(id, aggressive)
	return cl.gcFinished(id)
}

// holdGC makes each GC run wait, once it starts, until release is closed
// or its context ends, which ends the run with the context's error;
// entered gets a value as a run starts. Call it before testRegistry, so it
// is put back after the registry stops.
func holdGC(t *testing.T) (entered, release chan struct{}) {
	t.Helper()
	entered, release = make(chan struct{}, 16), make(chan struct{})
	old := runGC
	runGC = func(s *store.ObjectStore, ctx context.Context, now time.Time, retention time.Duration) (store.GCReport, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-ctx.Done():
			return store.GCReport{}, ctx.Err()
		case <-time.After(2 * captureTimeout): // a test that failed does not hang
			return store.GCReport{}, errors.New("GC held too long")
		}
		return old(s, ctx, now, retention)
	}
	t.Cleanup(func() { runGC = old })
	return entered, release
}

// started waits until a held GC run starts.
func started(t *testing.T, entered chan struct{}) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(captureTimeout):
		t.Fatal("the GC run did not start")
	}
}

// expiredVersion stores two versions of rel 10 days old, so GC at the
// default retention removes the first, which it returns.
func expiredVersion(t *testing.T, c *wsCapture, rel string) int64 {
	t.Helper()
	at := time.Now().Add(-10 * 24 * time.Hour).UnixMilli()
	v := oldVersion(t, c, rel, randomText(t, 4096), at)
	oldVersion(t, c, rel, randomText(t, 4096), at+1000)
	return v
}

// T1.5.9: storage.gc removes a version past retention and frees its pack;
// storage.gc.finished reports exactly the bytes of the pack files it
// removed; versions within retention stay, aggressive too.
func TestStorageGC(t *testing.T) {
	onePackPerRecord(t)
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	c := captureOf(r, id)
	at := time.Now().Add(-10 * 24 * time.Hour).UnixMilli()
	expired := oldVersion(t, c, "old.txt", randomText(t, 4096), at)
	kept := oldVersion(t, c, "old.txt", randomText(t, 4096), at+1000)
	at = time.Now().Add(-3 * 24 * time.Hour).UnixMilli()
	young := oldVersion(t, c, "new.txt", randomText(t, 4096), at)
	youngNext := oldVersion(t, c, "new.txt", randomText(t, 4096), at+1000)
	wantOK(t, barrier(t, r, id, 10*time.Second))

	pack := packOf(t, r, id, expired)
	before := packFiles(t, r, id)
	cl := newIPCClient(t, r)
	fin := cl.gc(id, false)
	if want := before[pack]; fin.FreedBytes != want || want == 0 || fin.Busy || fin.Error != "" {
		t.Errorf("finished %+v, want freed_bytes %d, the size of the expired version's pack", fin, want)
	}
	after := packFiles(t, r, id)
	if _, ok := after[pack]; ok || len(after) != len(before)-1 {
		t.Errorf("pack files %v after GC, want %v without %s", after, before, pack)
	}
	if versionCount(t, r, id, expired) != 0 {
		t.Error("the version past retention is still there")
	}
	for _, v := range []int64{kept, young, youngNext} {
		if versionCount(t, r, id, v) != 1 {
			t.Errorf("version %d within retention was removed", v)
		}
	}

	fin = cl.gc(id, true)
	for _, v := range []int64{kept, young, youngNext} {
		if versionCount(t, r, id, v) != 1 {
			t.Errorf("version %d within retention was removed by an aggressive run", v)
		}
	}
	if fin.FreedBytes != 0 || fin.Error != "" {
		t.Errorf("aggressive run of a store with nothing dead: %+v", fin)
	}
}

// Review of T1.5.9, finding S1: storage.gc replies at once while the run
// goes on, so the connection is not held; a second call for the workspace
// is refused with gc_in_progress until the run ends; other requests on the
// same connection are answered meanwhile; the run ends with
// storage.gc.finished, and only then a new run can start.
func TestStorageGCAsync(t *testing.T) {
	entered, release := holdGC(t)
	onePackPerRecord(t)
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	expired := expiredVersion(t, captureOf(r, id), "old.txt")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	pack := packOf(t, r, id, expired)
	before := packFiles(t, r, id)
	cl := newIPCClient(t, r)

	start := time.Now()
	cl.gcStart(id, false)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("storage.gc replied after %v, want at once", d)
	}
	started(t, entered)
	rerr := cl.fails(proto.CodeGCInProgress, proto.MethodStorageGC, proto.StorageGCParams{WorkspaceID: id, Aggressive: true})
	if data, _ := rerr.Data.(map[string]any); rerr.Message != "gc_in_progress" || data["workspace_id"] != id {
		t.Errorf("second storage.gc: %+v, want gc_in_progress with the workspace id", rerr)
	}
	var st proto.WorkspaceStatusResult
	cl.must(proto.MethodWorkspaceStatus, proto.WorkspaceStatusParams{WorkspaceID: id}, &st)
	var usage proto.StorageUsageResult
	cl.must(proto.MethodStorageUsage, proto.StorageUsageParams{WorkspaceID: id}, &usage)
	if usage.PackBytes != sumSizes(before) {
		t.Errorf("pack_bytes %d during the held run, want %d", usage.PackBytes, sumSizes(before))
	}
	select {
	case fin := <-cl.gcDone:
		t.Fatalf("storage.gc.finished %+v while the run is held", fin)
	default:
	}

	close(release)
	fin := cl.gcFinished(id)
	if want := before[pack]; fin.FreedBytes != want || want == 0 || fin.Busy || fin.Error != "" {
		t.Errorf("finished %+v, want freed_bytes %d, the size of the expired version's pack", fin, want)
	}
	if versionCount(t, r, id, expired) != 0 {
		t.Error("the version past retention is still there")
	}
	if fin := cl.gc(id, false); fin.Error != "" || fin.FreedBytes != 0 {
		t.Errorf("a run right after the notification: %+v, want one that frees nothing", fin)
	}
}

// T1.5.9: storage.gc works while paused, and on kept history (T1.2.17
// group C).
func TestStorageGCPausedAndKept(t *testing.T) {
	onePackPerRecord(t)
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	cl := newIPCClient(t, r)

	gc := func(when string, v int64) {
		t.Helper()
		fin := cl.gc(id, false)
		if fin.FreedBytes <= 0 || fin.Error != "" || versionCount(t, r, id, v) != 0 {
			t.Errorf("%s: finished %+v, version left %d; want the expired version removed and its pack freed",
				when, fin, versionCount(t, r, id, v))
		}
	}

	v := expiredVersion(t, captureOf(r, id), "one.txt")
	cl.must(proto.MethodWorkspacePause, proto.WorkspacePauseParams{WorkspaceID: id}, nil)
	gc("paused", v)
	cl.must(proto.MethodWorkspaceResume, proto.WorkspaceResumeParams{WorkspaceID: id}, nil)
	waitStatus(t, r, id, inState(proto.StateProtected))

	v = expiredVersion(t, captureOf(r, id), "two.txt")
	mustUnregister(t, r, id, true)
	gc("kept history", v)
}

// Review of T1.5.9, finding S2 and the nit on the wait: a second storage.gc
// on kept history while a run goes on is refused with gc_in_progress; a
// purge during the run stops it and waits until it closed the store, so
// the purge deletes the directory, and the run ends with an error.
func TestStorageGCKeptPurge(t *testing.T) {
	entered, _ := holdGC(t)
	onePackPerRecord(t)
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	expiredVersion(t, captureOf(r, id), "old.txt")
	mustUnregister(t, r, id, true)
	cl := newIPCClient(t, r)

	cl.gcStart(id, false)
	started(t, entered)
	cl.fails(proto.CodeGCInProgress, proto.MethodStorageGC, proto.StorageGCParams{WorkspaceID: id})
	res := prepare(t, r, proto.HistoryPurgePrepareParams{WorkspaceID: id})
	cl.must(proto.MethodHistoryPurge, proto.HistoryPurgeParams{WorkspaceID: id, ConfirmToken: res.ConfirmToken}, nil)
	if _, err := os.Stat(filepath.Join(r.dataDir, workspacesDir, id)); !os.IsNotExist(err) {
		t.Errorf("the workspace directory after the purge: %v, want it gone", err)
	}
	if fin := cl.gcFinished(id); fin.Error == "" {
		t.Errorf("finished %+v after the purge stopped the run, want an error", fin)
	}
}

// Review of T1.5.9, finding S2: a pause during a run on the running
// capture stops the run, does not wait for it to finish, and the run ends
// with an error; once paused, a new run works.
func TestStorageGCCaptureStops(t *testing.T) {
	entered, _ := holdGC(t)
	onePackPerRecord(t)
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	expired := expiredVersion(t, captureOf(r, id), "old.txt")
	cl := newIPCClient(t, r)

	cl.gcStart(id, false)
	started(t, entered)
	cl.must(proto.MethodWorkspacePause, proto.WorkspacePauseParams{WorkspaceID: id}, nil)
	if fin := cl.gcFinished(id); fin.Error == "" || fin.FreedBytes != 0 {
		t.Errorf("finished %+v after the pause stopped the run, want an error", fin)
	}
	if versionCount(t, r, id, expired) != 1 {
		t.Error("the stopped run removed the version")
	}
	cl.gcStart(id, false)
	started(t, entered)
	cl.must(proto.MethodWorkspaceResume, proto.WorkspaceResumeParams{WorkspaceID: id}, nil)
	if fin := cl.gcFinished(id); fin.Error == "" {
		t.Errorf("finished %+v after the resume stopped the run, want an error", fin)
	}
}

// Review of T1.5.9, finding S2: storage.gc is refused with
// restore_in_progress while restore.apply holds its claim; a claim taken
// during a run holds GC back, which storage.gc.finished says with busy.
func TestStorageGCRestoreClaim(t *testing.T) {
	entered, release := holdGC(t)
	onePackPerRecord(t)
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	c := captureOf(r, id)
	expired := expiredVersion(t, c, "old.txt")
	cl := newIPCClient(t, r)

	c.restoreRun.Store(true)
	t.Cleanup(func() { c.restoreRun.Store(false) })
	cl.fails(proto.CodeRestoreInProgress, proto.MethodStorageGC, proto.StorageGCParams{WorkspaceID: id})
	c.restoreRun.Store(false)

	cl.gcStart(id, false)
	started(t, entered)
	c.restoreRun.Store(true)
	close(release)
	if fin := cl.gcFinished(id); !fin.Busy || fin.Error != "" {
		t.Errorf("finished %+v with a restore claim taken during the run, want busy", fin)
	}
	if versionCount(t, r, id, expired) != 1 {
		t.Error("GC removed a version while a restore held its claim")
	}
}

// Review of T1.5.9, finding S2: with a version captured later than the
// clock (the clock was set back), storage.gc removes nothing, on the
// running capture and on kept history, and still ends without an error.
func TestStorageGCClockSuspect(t *testing.T) {
	onePackPerRecord(t)
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	c := captureOf(r, id)
	expired := expiredVersion(t, c, "old.txt")
	oldVersion(t, c, "future.txt", "later", time.Now().Add(2*time.Hour).UnixMilli())
	cl := newIPCClient(t, r)

	for _, when := range []string{"running", "kept history"} {
		if when == "kept history" {
			mustUnregister(t, r, id, true)
		}
		if fin := cl.gc(id, false); fin.Error != "" || fin.FreedBytes != 0 {
			t.Errorf("%s: finished %+v, want a run with nothing freed", when, fin)
		}
		if versionCount(t, r, id, expired) != 1 {
			t.Fatalf("%s: GC removed a version while the clock looks wrong", when)
		}
	}
}

// T1.5.9: storage.gc is refused with restore_applying while a restore of
// the workspace applies, and removes nothing.
func TestStorageGCRestoreApplying(t *testing.T) {
	r, id, _, _, v1 := failingStore(t)
	release := make(chan struct{})
	r.holdRestore = func(ctx context.Context) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	cl := newIPCClient(t, r)
	plan := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1}).PlanID
	running := cl.apply(plan, "skip")
	versions := queryInt(t, r, id, `SELECT count(*) FROM versions`)
	cl.fails(proto.CodeRestoreApplying, proto.MethodStorageGC, proto.StorageGCParams{WorkspaceID: id, Aggressive: true})
	if n := queryInt(t, r, id, `SELECT count(*) FROM versions`); n < versions {
		t.Errorf("%d versions after the refused GC, want at least %d", n, versions)
	}
	close(release)
	if end := cl.ended(running); end.State != proto.RestoreCommitted {
		t.Fatalf("restore ended %+v", end)
	}
	if fin := cl.gc(id, false); fin.Error != "" {
		t.Errorf("storage.gc after the restore: %+v", fin)
	}
}
