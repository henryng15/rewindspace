package daemon

// Tests of pause and resume (T1.2.11, P1-FR-93, spec section 7).

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

func pause(t *testing.T, r *registry, id string) string {
	t.Helper()
	res, rerr := r.pause(context.Background(), proto.WorkspacePauseParams{WorkspaceID: id})
	if rerr != nil {
		t.Fatalf("workspace.pause: %+v", rerr)
	}
	return res.State
}

func resume(t *testing.T, r *registry, id string) string {
	t.Helper()
	res, rerr := r.resume(context.Background(), proto.WorkspaceResumeParams{WorkspaceID: id})
	if rerr != nil {
		t.Fatalf("workspace.resume: %+v", rerr)
	}
	return res.State
}

// pauseGaps returns the gaps of the pauses of workspace id.
func pauseGaps(t *testing.T, r *registry, id string) []store.Gap {
	t.Helper()
	var out []store.Gap
	for _, g := range gapsOf(t, r, id) {
		if g.Reason == "paused" {
			out = append(out, g)
		}
	}
	return out
}

func wantPaused(t *testing.T, r *registry, id string) int64 {
	t.Helper()
	res := statusOf(t, r, id)
	if res.State != proto.StatePaused || res.PausedAt <= 0 {
		t.Fatalf("status = %+v, want paused with paused_at", res)
	}
	return res.PausedAt
}

func wantPausedError(t *testing.T, r *registry, id string, at int64, rerr *rpcError) {
	t.Helper()
	want := proto.WorkspacePausedData{WorkspaceID: id, PausedAt: at}
	if rerr == nil || rerr.Code != proto.CodeWorkspacePaused || rerr.Message != "workspace_paused" || !reflect.DeepEqual(rerr.Data, want) {
		t.Fatalf("error = %+v, want workspace_paused with %+v", rerr, want)
	}
}

func barrierError(r *registry, id string) *rpcError {
	_, rerr := r.barrier(context.Background(), proto.CheckpointBarrierParams{WorkspaceID: id})
	return rerr
}

func TestPauseStopsCaptureAndResumeReconciles(t *testing.T) {
	r, id, root := idle(t, "d")
	edit := filepath.Join(root, "d", "seed")
	gone := filepath.Join(root, "d", "gone")
	writeFile(t, gone, "gone")
	waitLatest(t, r, id, "d/gone", content("gone"))

	before := time.Now().UnixMilli()
	if state := pause(t, r, id); state != proto.StatePaused {
		t.Fatalf("pause: state %q", state)
	}
	at := wantPaused(t, r, id)
	if at < before || at > time.Now().UnixMilli() {
		t.Errorf("paused_at = %d, want the time of the pause", at)
	}

	writeFile(t, edit, "edited while paused")
	writeFile(t, filepath.Join(root, "d", "new"), "new while paused")
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	time.Sleep(capture.RecheckDelay + 500*time.Millisecond)
	latestIs(t, r, id, "d/seed", content("seed"))
	latestIs(t, r, id, "d/gone", content("gone"))
	if vs := versionsOf(t, r, id, "d/new"); len(vs) != 0 {
		t.Errorf("versions of a file made while paused: %v", vs)
	}
	wantPaused(t, r, id)
	if g := pauseGaps(t, r, id); len(g) != 1 || g[0].ToMS != 0 || g[0].FromMS != at || g[0].Scope != "" {
		t.Errorf("pause gaps = %+v, want one open from %d for the workspace", g, at)
	}
	wantPausedError(t, r, id, at, barrierError(r, id))

	if state := resume(t, r, id); state == proto.StatePaused || state == proto.StateUnprotected {
		t.Fatalf("resume: state %q", state)
	}
	waitLatest(t, r, id, "d/seed", content("edited while paused"))
	waitLatest(t, r, id, "d/new", content("new while paused"))
	waitLatest(t, r, id, "d/gone", version{kind: store.VersionTombstone})
	if res := waitStatus(t, r, id, inState(proto.StateProtected)); res.PausedAt != 0 {
		t.Errorf("paused_at = %d after the resume", res.PausedAt)
	}
	g := pauseGaps(t, r, id)
	if len(g) != 1 || g[0].ToMS < at {
		t.Errorf("pause gaps = %+v, want one, closed", g)
	}
	if !hasGap(gapsOf(t, r, id), gapReconcile, "", false) {
		t.Error("no reconcile gap")
	}
	wantOK(t, barrier(t, r, id, 0))
}

// The status is never Protected between the resume and the end of its
// reconcile scan.
func TestResumeIsCatchingUpUntilReconciled(t *testing.T) {
	r, id, root := idle(t, "d")
	pause(t, r, id)
	writeFile(t, filepath.Join(root, "d", "seed"), "edited while paused")
	release := make(chan struct{})
	open := sync.OnceFunc(func() { close(release) })
	r.holdWork = func(ctx context.Context, w capture.Work) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	if state := resume(t, r, id); state != proto.StateCatchingUp {
		t.Errorf("resume: state %q, want catching_up", state)
	}
	time.Sleep(200 * time.Millisecond)
	if res := statusOf(t, r, id); res.State != proto.StateCatchingUp {
		t.Errorf("status = %+v before the reconcile ended", res)
	}
	open()
	waitStatus(t, r, id, inState(proto.StateProtected))
	latestIs(t, r, id, "d/seed", content("edited while paused"))
}

func TestPauseSurvivesRestart(t *testing.T) {
	r, id, root := idle(t, "d")
	pause(t, r, id)
	at := wantPaused(t, r, id)
	r.stop()
	writeFile(t, filepath.Join(root, "d", "seed"), "edited while down")

	r2 := newRegistry(r.dataDir, r.kc, r.log)
	r2.readMounts = r.readMounts
	r2.start(context.Background())
	t.Cleanup(r2.stop)
	if got := wantPaused(t, r2, id); got != at {
		t.Errorf("paused_at = %d after a restart, want %d", got, at)
	}
	writeFile(t, filepath.Join(root, "d", "seed"), "edited after the restart")
	time.Sleep(time.Second)
	latestIs(t, r2, id, "d/seed", content("seed"))
	if g := pauseGaps(t, r2, id); len(g) != 1 || g[0].ToMS != 0 || g[0].FromMS != at {
		t.Errorf("pause gaps = %+v, want one still open from %d", g, at)
	}
	resume(t, r2, id)
	waitLatest(t, r2, id, "d/seed", content("edited after the restart"))
	if g := pauseGaps(t, r2, id); len(g) != 1 || g[0].ToMS == 0 {
		t.Errorf("pause gaps = %+v, want one, closed", g)
	}
}

func TestPauseTwiceAndResumeNotPaused(t *testing.T) {
	r, id, _ := idle(t, "d")
	if state := resume(t, r, id); state != proto.StateProtected {
		t.Errorf("resume without a pause: state %q", state)
	}
	pause(t, r, id)
	at := wantPaused(t, r, id)
	time.Sleep(5 * time.Millisecond)
	if state := pause(t, r, id); state != proto.StatePaused {
		t.Errorf("second pause: state %q", state)
	}
	if got := wantPaused(t, r, id); got != at {
		t.Errorf("second pause moved paused_at from %d to %d", at, got)
	}
	if g := pauseGaps(t, r, id); len(g) != 1 {
		t.Errorf("pause gaps = %+v, want one", g)
	}
}

func TestPauseInvalidWorkspace(t *testing.T) {
	r, _, _ := idle(t, "d")
	for _, id := range []string{"x", newID()} {
		_, rerr := r.pause(context.Background(), proto.WorkspacePauseParams{WorkspaceID: id})
		if rerr == nil || rerr.Code != proto.CodeInvalidParams {
			t.Errorf("pause %q: %+v, want invalid params", id, rerr)
		}
		_, rerr = r.resume(context.Background(), proto.WorkspaceResumeParams{WorkspaceID: id})
		if rerr == nil || rerr.Code != proto.CodeInvalidParams {
			t.Errorf("resume %q: %+v, want invalid params", id, rerr)
		}
	}
}

func TestPauseRefusedWhileRestoreApplying(t *testing.T) {
	r, id, _ := idle(t, "d")
	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// restores.state: 1 is applying, 4 is failed.
	if _, err := db.Exec(`INSERT INTO restores(id, state, plan, created_at_ms) VALUES (7, 1, x'00', 1)`); err != nil {
		t.Fatal(err)
	}
	_, rerr := r.pause(context.Background(), proto.WorkspacePauseParams{WorkspaceID: id})
	want := proto.RestoreApplyingData{WorkspaceID: id, RestoreID: 7}
	if rerr == nil || rerr.Code != proto.CodeRestoreApplying || rerr.Message != "restore_applying" || !reflect.DeepEqual(rerr.Data, want) {
		t.Fatalf("pause = %+v, want restore_applying with %+v", rerr, want)
	}
	if res := statusOf(t, r, id); res.State != proto.StateProtected || len(pauseGaps(t, r, id)) != 0 {
		t.Errorf("status = %+v after a refused pause", res)
	}
	if _, err := db.Exec(`UPDATE restores SET state = 4 WHERE id = 7`); err != nil {
		t.Fatal(err)
	}
	if state := pause(t, r, id); state != proto.StatePaused {
		t.Errorf("pause with a failed restore: state %q", state)
	}
}

// pauseInBackground pauses workspace id while something of its capture c
// is held, and returns once the pause is in force; done closes when the
// call returns.
func pauseInBackground(t *testing.T, r *registry, c *wsCapture, id string) (done chan struct{}) {
	t.Helper()
	done = make(chan struct{})
	var rerr *rpcError
	go func() {
		defer close(done)
		_, rerr = r.pause(context.Background(), proto.WorkspacePauseParams{WorkspaceID: id})
	}()
	t.Cleanup(func() {
		<-done
		if rerr != nil {
			t.Errorf("workspace.pause: %+v", rerr)
		}
	})
	deadline := time.Now().Add(captureTimeout)
	for c.pausedAt.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the pause did not take effect")
		}
		time.Sleep(time.Millisecond)
	}
	return done
}

// A barrier that waits when the pause arrives must not report a
// checkpoint.
func TestPauseFailsBarrierInFlight(t *testing.T) {
	r, id, _ := idle(t, "d")
	entered, release := make(chan struct{}), make(chan struct{})
	open := sync.OnceFunc(func() { close(release) })
	r.holdMarked = func() {
		close(entered)
		<-release
	}
	t.Cleanup(open)
	got := make(chan *rpcError, 1)
	c := captureOf(r, id)
	go func() { got <- barrierError(r, id) }()
	<-entered
	done := pauseInBackground(t, r, c, id)
	open()
	rerr := <-got
	<-done
	wantPausedError(t, r, id, wantPaused(t, r, id), rerr)
}

// A read that did not start within the drain bound reads nothing once the
// workspace is paused; its change gets a missed marker (spec 2.1).
func TestPauseSkipsQueuedRead(t *testing.T) {
	shortDrain(t)
	r, id, root := idle(t, "d")
	entered, release := make(chan struct{}, 16), make(chan struct{})
	// The hook is set while no worker runs, and holds only once armed.
	var armed atomic.Bool
	pause(t, r, id)
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if w.Kind == capture.WorkRead && armed.Load() {
			entered <- struct{}{}
			<-release
		}
	}
	resume(t, r, id)
	waitStatus(t, r, id, inState(proto.StateProtected))
	c := captureOf(r, id)
	armed.Store(true)
	open := sync.OnceFunc(func() { close(release) })
	t.Cleanup(open)
	writeFile(t, filepath.Join(root, "d", "seed"), "not read")
	<-entered
	done := pauseInBackground(t, r, c, id)
	open()
	<-done
	latestIs(t, r, id, "d/seed", version{kind: store.VersionMissed})
}

// A re-register or a settings change while paused starts no scan.
func TestPauseKeptAcrossSettingsAndRegister(t *testing.T) {
	r, id, root := idle(t, "d")
	pause(t, r, id)
	at := wantPaused(t, r, id)
	gaps := len(gapsOf(t, r, id))
	mustSet(t, r, id, "exclude", `["d/x"]`)
	if got := register(t, r, root, true); got != id {
		t.Fatalf("register = %s, want %s", got, id)
	}
	writeFile(t, filepath.Join(root, "d", "seed"), "edited while paused")
	time.Sleep(time.Second)
	latestIs(t, r, id, "d/seed", content("seed"))
	if got := wantPaused(t, r, id); got != at {
		t.Errorf("paused_at = %d, want %d", got, at)
	}
	if got := gapsOf(t, r, id); len(got) != gaps {
		t.Errorf("gaps = %+v, want no new ones", got)
	}
}

func TestPauseOverRPC(t *testing.T) {
	r, id, _ := idle(t, "d")
	s := newServer("test", r.log, r)
	for _, tc := range []struct{ method, want string }{
		{"workspace.pause", `"state":"paused"`},
		{"workspace.resume", `"state":`},
	} {
		reply := string(s.handle([]byte(`{"jsonrpc":"2.0","id":1,"method":"` + tc.method + `","params":{"workspace_id":"` + id + `"}}`)))
		if !strings.Contains(reply, tc.want) {
			t.Errorf("%s: %s", tc.method, reply)
		}
	}
}

// A paused workspace whose watching capture did not start is still paused
// to a barrier, and never Protected.
func TestPauseWithoutCapture(t *testing.T) {
	r, id, _ := idle(t, "d")
	pause(t, r, id)
	at := wantPaused(t, r, id)
	r.mu.Lock()
	r.stopCapture(id)
	r.mu.Unlock()
	wantPausedError(t, r, id, at, barrierError(r, id))
	if res := statusOf(t, r, id); res.State != proto.StateUnprotected {
		t.Errorf("status = %+v without a capture", res)
	}
}

func shortDrain(t *testing.T) {
	t.Helper()
	bound := drainBound
	drainBound = 500 * time.Millisecond
	t.Cleanup(func() { drainBound = bound })
}

// The swaps of the capture at a pause and a resume are not stops of the
// daemon: they record no gap of their own.
func TestPauseRecordsOnlyItsGaps(t *testing.T) {
	r, id, _ := idle(t, "d")
	before := len(gapsOf(t, r, id))
	pause(t, r, id)
	resume(t, r, id)
	waitStatus(t, r, id, inState(proto.StateProtected))
	var reasons []string
	for _, g := range gapsOf(t, r, id)[before:] {
		reasons = append(reasons, g.Reason)
	}
	slices.Sort(reasons)
	if want := []string{"paused", "reconcile"}; !slices.Equal(reasons, want) {
		t.Errorf("gaps of a pause and a resume = %q, want %q", reasons, want)
	}
}

// A change made just before the pause is stored before the pause takes
// effect (spec 2.1), also when the file is deleted while paused.
func TestPauseStoresPendingChange(t *testing.T) {
	r, id, root := idle(t, "d")
	fresh := filepath.Join(root, "d", "fresh")
	writeFile(t, fresh, "fresh")
	time.Sleep(5 * time.Millisecond)
	pause(t, r, id)
	latestIs(t, r, id, "d/fresh", content("fresh"))
	if err := os.Remove(fresh); err != nil {
		t.Fatal(err)
	}
	resume(t, r, id)
	waitLatest(t, r, id, "d/fresh", version{kind: store.VersionTombstone})
}

// A clean stop records the change it did not read as missed.
func TestStopMarksPendingChange(t *testing.T) {
	r, id, root := idle(t, "d")
	fresh := filepath.Join(root, "d", "fresh")
	writeFile(t, fresh, "fresh")
	time.Sleep(30 * time.Millisecond)
	r.stop()
	if err := os.Remove(fresh); err != nil {
		t.Fatal(err)
	}
	r2 := newRegistry(r.dataDir, r.kc, r.log)
	r2.readMounts = r.readMounts
	r2.start(context.Background())
	t.Cleanup(r2.stop)
	waitStatus(t, r2, id, inState(proto.StateProtected))
	if vs := versionsOf(t, r2, id, "d/fresh"); !slices.Contains(vs, version{kind: store.VersionMissed}) {
		t.Errorf("versions of a file written just before the stop: %v, want a missed marker", vs)
	}
}

// The end of the pause gap is tried again when it cannot be stored.
func TestResumeRetriesPauseGapEnd(t *testing.T) {
	r, id, _ := idle(t, "d")
	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pause(t, r, id)
	if _, err := db.Exec(`CREATE TRIGGER keep_pause_gap BEFORE UPDATE ON gaps
		WHEN old.reason = 'paused' BEGIN SELECT RAISE(ABORT, 'test'); END`); err != nil {
		t.Fatal(err)
	}
	resume(t, r, id)
	if g := pauseGaps(t, r, id); len(g) != 1 || g[0].ToMS != 0 {
		t.Fatalf("pause gaps = %+v, want the end to have failed", g)
	}
	if _, err := db.Exec(`DROP TRIGGER keep_pause_gap`); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(captureTimeout)
	for g := pauseGaps(t, r, id); g[0].ToMS == 0; g = pauseGaps(t, r, id) {
		if time.Now().After(deadline) {
			t.Fatalf("pause gaps = %+v, want it ended", g)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A workspace whose database is gone is not registered any more, as for
// settings.set, and its capture stops.
func TestPauseDatabaseGone(t *testing.T) {
	r, id, _ := idle(t, "d")
	if err := os.Remove(filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)); err != nil {
		t.Fatal(err)
	}
	_, rerr := r.pause(context.Background(), proto.WorkspacePauseParams{WorkspaceID: id})
	if rerr == nil || rerr.Code != proto.CodeInvalidParams {
		t.Errorf("pause = %+v, want invalid params", rerr)
	}
	if captureOf(r, id) != nil {
		t.Error("the capture goes on")
	}
}

func count(t *testing.T, r *registry, id, query string) (n int) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

const (
	missedRows     = `SELECT count(*) FROM versions WHERE kind = 3`
	unrecordedGaps = `SELECT count(*) FROM gaps WHERE reason = 'unrecorded'`
)

// pauseWithHeldReads returns a registry whose capture holds its reads
// once armed. The hook is set while no worker runs.
func pauseWithHeldReads(t *testing.T) (r *registry, id, root string, armed *atomic.Bool) {
	t.Helper()
	r, id, root = idle(t, "d")
	pause(t, r, id)
	var c atomic.Pointer[wsCapture]
	armed = new(atomic.Bool)
	r.holdWork = func(ctx context.Context, w capture.Work) {
		for w.Kind == capture.WorkRead && armed.Load() && c.Load().pausedAt.Load() == 0 && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
	}
	resume(t, r, id)
	waitStatus(t, r, id, inState(proto.StateProtected))
	c.Store(captureOf(r, id))
	return r, id, root, armed
}

func timedPause(t *testing.T, r *registry, id string) {
	t.Helper()
	start := time.Now()
	pause(t, r, id)
	// Twice the drain bound, and room for the swap of the capture.
	if took, most := time.Since(start), 2*drainBound+5*time.Second; took > most {
		t.Errorf("pause took %v, want at most %v", took, most)
	}
}

// A pause with many unread changes of events marks each one, in bounded
// time; what does not fit is covered by one gap (spec 2.1).
func TestPauseManyUnreadEvents(t *testing.T) {
	bound := drainBound
	drainBound = 3 * time.Second
	t.Cleanup(func() { drainBound = bound })
	r, id, root, armed := pauseWithHeldReads(t)
	armed.Store(true)
	const n = 6000
	for i := range n {
		writeFile(t, filepath.Join(root, "d", fmt.Sprintf("f%05d", i)), "x")
	}
	timedPause(t, r, id)
	marked, gaps := count(t, r, id, missedRows), count(t, r, id, unrecordedGaps)
	t.Logf("%d markers, %d unrecorded gaps", marked, gaps)
	if gaps > 1 || marked != n && gaps != 1 || marked == 0 {
		t.Errorf("%d markers and %d unrecorded gaps for %d unread files, want a marker each, or one gap for the rest", marked, gaps, n)
	}
}

// Changes found only by a scan get no marker each: one gap covers them.
func TestPauseManyUnreadScanned(t *testing.T) {
	shortDrain(t)
	r, id, root, armed := pauseWithHeldReads(t)
	pause(t, r, id)
	const n = 6000
	for i := range n {
		writeFile(t, filepath.Join(root, "d", fmt.Sprintf("f%05d", i)), "x")
	}
	// Held from here: the resume scan finds the files.
	armed.Store(true)
	resume(t, r, id)
	// Until the scan has queued them.
	for deadline := time.Now().Add(captureTimeout); statusOf(t, r, id).QueueDepth < n-100; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the resume scan did not queue the files")
		}
	}
	timedPause(t, r, id)
	if marked, gaps := count(t, r, id, missedRows), count(t, r, id, unrecordedGaps); marked != 0 || gaps != 1 {
		t.Errorf("%d markers and %d unrecorded gaps, want none and one gap for the scanned files", marked, gaps)
	}
}

// A stop whose bound is used up still writes the first batch of missed
// markers (issue #155); the changes after it are covered by one gap.
func TestStopMarksFirstBatchPastBound(t *testing.T) {
	for _, n := range []int{3, missedBatch + 100} {
		t.Run(fmt.Sprintf("changes=%d", n), func(t *testing.T) {
			r, id, root, armed := pauseWithHeldReads(t)
			armed.Store(true)
			for i := range n {
				writeFile(t, filepath.Join(root, "d", fmt.Sprintf("f%05d", i)), "x")
			}
			// Until the scheduler has seen every change. Missed is meant for
			// after Close; here it is only a progress probe.
			sched := captureOf(r, id).sched
			for deadline := time.Now().Add(captureTimeout); ; time.Sleep(20 * time.Millisecond) {
				events, _ := sched.Missed()
				if len(events)+len(sched.Unfinished()) >= n {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the changes did not reach the scheduler")
				}
			}
			bound := drainBound
			drainBound = 0
			t.Cleanup(func() { drainBound = bound })
			r.stop()
			want, wantGaps := n, 0
			if n > missedBatch {
				want, wantGaps = missedBatch, 1
			}
			marked := count(t, r, id, missedRows)
			gaps := 0
			for _, g := range gapsOf(t, r, id) {
				if g.Reason == "unrecorded" && g.Scope == "" {
					gaps++
				}
			}
			if marked != want || gaps != wantGaps {
				t.Errorf("%d markers and %d workspace gaps for %d unread files, want %d and %d", marked, gaps, n, want, wantGaps)
			}
		})
	}
}

// An unreadable file gets no missed marker at a stop: nothing of it
// changed, and its gap says it cannot be read.
func TestStopMarksNoUnreadableFile(t *testing.T) {
	skipRoot(t)
	r, id, root := idle(t, "d")
	deniedFile(t, root)
	waitDenied(t, r, id, "locked")
	for range 3 {
		r.stop()
		r2 := newRegistry(r.dataDir, r.kc, r.log)
		r2.readMounts = r.readMounts
		r2.start(context.Background())
		t.Cleanup(r2.stop)
		r = r2
		waitDenied(t, r, id, "locked")
	}
	pause(t, r, id)
	if marked := count(t, r, id, missedRows); marked != 0 {
		t.Errorf("%d missed markers for an unreadable file, want none", marked)
	}
}
