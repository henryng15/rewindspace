package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// fastScrub makes the scrubber run at once and then without a wait, with
// packs due an hour after their check on a clock the test sets, which
// starts at the returned time.
func fastScrub(t *testing.T) (t0 time.Time, set func(time.Time)) {
	t.Helper()
	t0 = time.Now().Truncate(time.Millisecond)
	var now atomic.Int64
	now.Store(t0.UnixMilli())
	first, every, age, clock := scrubFirst, scrubEvery, scrubAge, scrubClock
	scrubFirst, scrubEvery, scrubAge = time.Millisecond, time.Millisecond, time.Hour
	scrubClock = func() time.Time { return time.UnixMilli(now.Load()) }
	t.Cleanup(func() { scrubFirst, scrubEvery, scrubAge, scrubClock = first, every, age, clock })
	return t0, func(at time.Time) { now.Store(at.UnixMilli()) }
}

// scrubGate holds each run of the scrubber of a registry until the test
// lets it go.
type scrubGate struct {
	t          *testing.T
	ready, run chan struct{}
}

// gateScrub gates the runs of the scrubber of r. Call it before r starts
// a capture.
func gateScrub(t *testing.T, r *registry) *scrubGate {
	g := &scrubGate{t: t, ready: make(chan struct{}), run: make(chan struct{})}
	r.holdScrub = func(ctx context.Context) {
		select {
		case g.ready <- struct{}{}:
		case <-ctx.Done():
			return
		}
		select {
		case <-g.run:
		case <-ctx.Done():
		}
	}
	return g
}

// idle waits until the scrubber waits for the test to let a run go.
func (g *scrubGate) idle() {
	g.t.Helper()
	select {
	case <-g.ready:
	case <-time.After(captureTimeout):
		g.t.Fatal("the scrubber did not come to a run")
	}
}

// start lets one run go.
func (g *scrubGate) start() {
	g.t.Helper()
	select {
	case g.run <- struct{}{}:
	case <-time.After(captureTimeout):
		g.t.Fatal("the scrubber did not take the run")
	}
}

// once lets one run go and waits until it ended. The scrubber must be
// idle.
func (g *scrubGate) once() {
	g.t.Helper()
	g.start()
	g.idle()
}

// packStamps returns the check time of each pack of workspace id, in ms,
// 0 for none, by pack sequence.
func packStamps(t *testing.T, r *registry, id string) map[int64]int64 {
	t.Helper()
	q, err := openDB(t, r, id).Query(`SELECT id, coalesce(scrubbed_at_ms, 0) FROM packs WHERE id >= 0`)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	out := map[int64]int64{}
	for q.Next() {
		var seq, ms int64
		if err := q.Scan(&seq, &ms); err != nil {
			t.Fatal(err)
		}
		out[seq] = ms
	}
	if err := q.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// wantStamps checks that every pack of workspace id has the check time
// at, but the packs of keep, which have theirs.
func wantStamps(t *testing.T, r *registry, id, when string, at time.Time, keep map[int64]int64) {
	t.Helper()
	st := packStamps(t, r, id)
	if len(st) < 3 {
		t.Fatalf("%s: %d packs, want at least 3", when, len(st))
	}
	for seq, ms := range st {
		want, kept := keep[seq]
		if !kept {
			want = at.UnixMilli()
		}
		if ms != want {
			t.Errorf("%s: pack %d checked at %d, want %d", when, seq, ms, want)
		}
	}
}

// scrubWorkspace registers a workspace of three files in r, one pack each,
// and waits until they are stored and the initial ingest is done, since no
// scrub runs before.
func scrubWorkspace(t *testing.T, r *registry) (id, root string) {
	t.Helper()
	root = realTemp(t)
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		writeFile(t, filepath.Join(root, name), "content of "+name)
	}
	id = register(t, r, root, false)
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		waitLatest(t, r, id, name, content("content of "+name))
	}
	wantOK(t, barrier(t, r, id, 10*time.Second))
	c := captureOf(r, id)
	waitFor(t, "the end of the initial ingest", func() bool { return !c.ingesting.Load() })
	return id, root
}

// T1.5.10: the scrubber checks every pack on its schedule, with its reads
// paced: a pack checked less than scrubAge ago is not checked again, and
// one checked scrubAge ago is, by the next run. It also runs while the
// workspace is paused. With the defaults every pack is checked within the
// 7 days of spec section 3.
func TestScrubSchedule(t *testing.T) {
	if scrubFirst+scrubAge+scrubEvery > 7*24*time.Hour-12*time.Hour {
		t.Errorf("scrubFirst %v, scrubAge %v and scrubEvery %v leave less than 12 h of the 7 days for a run",
			scrubFirst, scrubAge, scrubEvery)
	}
	onePackPerRecord(t)
	fastStatus(t)
	t0, set := fastScrub(t)
	r := testRegistry(t, rootExt4)
	g := gateScrub(t, r)
	id, _ := scrubWorkspace(t, r)

	paced := r.res.limit.paced.Load()
	g.idle()
	g.once()
	wantStamps(t, r, id, "first run", t0, nil)
	if r.res.limit.paced.Load() <= paced {
		t.Error("the scrubber's reads did not go through the read rate limit")
	}

	set(t0.Add(scrubAge - time.Millisecond))
	g.once()
	wantStamps(t, r, id, "before the packs are due", t0, nil)

	t1 := t0.Add(scrubAge)
	set(t1)
	g.once()
	wantStamps(t, r, id, "once the packs are due", t1, nil)

	cl := newIPCClient(t, r)
	cl.must(proto.MethodWorkspacePause, proto.WorkspacePauseParams{WorkspaceID: id}, nil)
	t2 := t1.Add(scrubAge)
	set(t2)
	g.idle()
	g.once()
	wantStamps(t, r, id, "paused", t2, nil)
}

// T1.5.10: a corrupt record that the scrubber finds is marked, and the
// status says so (scrub_corrupt).
func TestScrubMarksCorruption(t *testing.T) {
	onePackPerRecord(t)
	fastStatus(t)
	t0, set := fastScrub(t)
	r := testRegistry(t, rootExt4)
	g := gateScrub(t, r)
	id, _ := scrubWorkspace(t, r)
	g.idle()
	g.once()
	wantStamps(t, r, id, "first run", t0, nil)

	var name string
	var offset int64
	if err := openDB(t, r, id).QueryRow(`SELECT k.path, o.offset FROM versions v JOIN paths p ON p.id = v.path_id
		JOIN objects o ON o.id = v.object_id JOIN packs k ON k.id = o.pack_id WHERE p.rel_path = 'a.txt'`).Scan(&name, &offset); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(store.PackDir(filepath.Join(r.dataDir, workspacesDir, id)), name)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	b := []byte{0}
	at := offset + store.RecordHeaderSize + 5
	if _, err := f.ReadAt(b, at); err != nil {
		t.Fatal(err)
	}
	b[0] ^= 1
	if _, err := f.WriteAt(b, at); err != nil {
		t.Fatal(err)
	}
	f.Close()

	set(t0.Add(scrubAge))
	g.once()
	if n := queryInt(t, r, id, `SELECT count(*) FROM objects WHERE corrupt <> 0`); n != 1 {
		t.Errorf("%d objects marked corrupt, want 1", n)
	}
	res := waitStatus(t, r, id, inState(proto.StateDegraded))
	if !slices.Equal(causes(res), []string{"scrub_corrupt"}) || res.Reasons[0].Count != 1 {
		t.Errorf("status = %+v, want scrub_corrupt of 1 copy", res)
	}
}

// T1.5.10: a run that a stop ends goes on after the restart from where it
// stopped: the packs it checked are not checked again until they are due.
func TestScrubResumesAfterRestart(t *testing.T) {
	onePackPerRecord(t)
	fastStatus(t)
	t0, set := fastScrub(t)
	r := testRegistry(t, rootExt4)
	g := gateScrub(t, r)
	blocked := make(chan struct{})
	var paces atomic.Int32
	// One pack per record: a sealed pack is paced twice (its file, then
	// its blob), so the fifth read is the first of the third pack.
	r.scrubPace = func(ctx context.Context, n int64) error {
		if paces.Add(1) < 5 {
			return nil
		}
		close(blocked)
		<-ctx.Done()
		return ctx.Err()
	}
	id, _ := scrubWorkspace(t, r)
	g.idle()
	g.start()
	select {
	case <-blocked: // after the first two packs
	case <-time.After(captureTimeout):
		t.Fatal("the scrubber did not check two packs")
	}
	r.stop()
	st := packStamps(t, r, id)
	seqs := slices.Sorted(func(yield func(int64) bool) {
		for seq := range st {
			if !yield(seq) {
				return
			}
		}
	})
	keep := map[int64]int64{}
	for i, seq := range seqs {
		want := int64(0)
		if i < 2 {
			want = t0.UnixMilli()
			keep[seq] = want
		}
		if st[seq] != want {
			t.Fatalf("pack %d checked at %d before the restart, want %d", seq, st[seq], want)
		}
	}

	t1 := t0.Add(time.Minute)
	set(t1)
	n := newRegistry(r.dataDir, r.kc, r.log)
	n.readMounts, n.procFS = r.readMounts, r.procFS
	g = gateScrub(t, n)
	n.start(context.Background())
	t.Cleanup(n.stop)
	g.idle()
	g.once()
	wantStamps(t, n, id, "after the restart", t1, keep)
}

// T1.5.10: the scrubber yields to a restore claim: a run does not start
// while restore.apply holds its claim, and stops at its next read when the
// claim is taken during the run.
func TestScrubYieldsToRestoreClaim(t *testing.T) {
	onePackPerRecord(t)
	fastStatus(t)
	t0, _ := fastScrub(t)
	r := testRegistry(t, rootExt4)
	g := gateScrub(t, r)
	id, _ := scrubWorkspace(t, r)
	c := captureOf(r, id)
	t.Cleanup(func() { c.restoreRun.Store(false) })

	g.idle()
	c.restoreRun.Store(true)
	g.once()
	for seq, ms := range packStamps(t, r, id) {
		if ms != 0 {
			t.Errorf("pack %d checked while a restore held its claim", seq)
		}
	}

	c.restoreRun.Store(false)
	pace := r.res.pace
	var paces atomic.Int32
	r.scrubPace = func(ctx context.Context, n int64) error {
		// One pack per record: the third read is the first of the
		// second pack, as the first pack is sealed.
		if paces.Add(1) == 3 {
			c.restoreRun.Store(true)
		}
		return pace(ctx, n)
	}
	g.once()
	checked := 0
	for _, ms := range packStamps(t, r, id) {
		if ms != 0 {
			checked++
		}
	}
	if checked != 1 {
		t.Errorf("%d packs checked after a claim taken during the run, want 1", checked)
	}

	r.scrubPace = nil
	c.restoreRun.Store(false)
	g.once()
	wantStamps(t, r, id, "after the claim", t0, nil)
}

// Review of T1.5.10, should-fix 2: no pack is checked while the initial
// ingest of the workspace runs, since its reads would slow the ingest down
// for packs written moments before.
func TestScrubWaitsForIngest(t *testing.T) {
	onePackPerRecord(t)
	fastStatus(t)
	t0, _ := fastScrub(t)
	r := testRegistry(t, rootExt4)
	g := gateScrub(t, r)
	// A status refresh ends the ingest of a workspace that has nothing
	// left to ingest, so none may run while the test sets the flag: the
	// next one is parked. It holds status.mu, so no other one is running.
	var park atomic.Bool
	parked, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	r.holdRefresh = func() {
		if park.CompareAndSwap(true, false) {
			close(parked)
			<-release
		}
	}
	id, _ := scrubWorkspace(t, r)
	c := captureOf(r, id)
	// Runs before the registry stops, which would wait for the refresh.
	t.Cleanup(resume)

	g.idle()
	park.Store(true)
	select {
	case <-parked:
	case <-time.After(captureTimeout):
		t.Fatal("no status refresh")
	}
	c.ingesting.Store(true) // as if the initial ingest still ran
	g.once()
	for seq, ms := range packStamps(t, r, id) {
		if ms != 0 {
			t.Errorf("pack %d checked while the initial ingest runs", seq)
		}
	}
	c.ingesting.Store(false)
	resume()
	g.once()
	wantStamps(t, r, id, "after the ingest", t0, nil)
}
