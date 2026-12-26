package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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

const gib = 1 << 30

// measureWith makes f the size of every workspace store. Call it before
// testRegistry, so the registry stops before f is put back.
func measureWith(t *testing.T, f func(string) int64) {
	t.Helper()
	old := measureStore
	measureStore = f
	t.Cleanup(func() { measureStore = old })
}

// reasonOf returns the reason cause of res, if it has one.
func reasonOf(res proto.WorkspaceStatusResult, cause string) (proto.StatusReason, bool) {
	for _, x := range res.Reasons {
		if x.Cause == cause {
			return x, true
		}
	}
	return proto.StatusReason{}, false
}

func quotaReached(n int64) func(proto.WorkspaceStatusResult) bool {
	return func(res proto.WorkspaceStatusResult) bool {
		x, ok := reasonOf(res, causeQuotaReached)
		return res.State == proto.StateUnprotected && ok && x.Count == n
	}
}

// oldVersion stores a content version of rel captured at atMS, as the
// capture would have, and returns its id.
func oldVersion(t *testing.T, c *wsCapture, rel, data string, atMS int64) int64 {
	t.Helper()
	seq := c.seq.Add(1)
	p, err := c.submit(rel, store.Write{Content: []byte(data), Version: &store.Version{
		Seq: seq, Kind: store.VersionContent, CapturedAtMS: atMS}})
	if err != nil {
		t.Fatal(err)
	}
	done, err := p.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return done.VersionID
}

func hasVersion(c *wsCapture, id int64) bool {
	_, ok, err := c.meta.Version(context.Background(), id)
	return err != nil || ok
}

// The Done-when of T1.5.3: with a small quota the status is Degraded at
// 90%; at 100% new changes of the largest files (1 MiB or more) are not
// captured and the status is Unprotected and counts them, while smaller
// files are still captured; at 110% no new content is captured and the
// reason names no count. Owner decision Q2: when the refusal eases (110% to
// 100%) and when it ends, one reconcile scan captures what was refused.
// A barrier does not wait for a refused file, and does not cover it.
func TestQuotaPressure(t *testing.T) {
	fastStatus(t)
	var size atomic.Int64
	measureWith(t, func(string) int64 { return size.Load() })
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	big1, big2 := strings.Repeat("a", 2<<20), strings.Repeat("b", 2<<20)
	writeFile(t, filepath.Join(root, "big.bin"), big1)
	writeFile(t, filepath.Join(root, "small.txt"), "s0")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "big.bin", content(big1))
	waitLatest(t, r, id, "small.txt", content("s0"))
	mustSet(t, r, id, "quotaGiB", "1")

	size.Store(gib - gib/10) // 90%
	res := waitStatus(t, r, id, inState(proto.StateDegraded))
	if got := causes(res); !slices.Equal(got, []string{causeQuotaNear}) {
		t.Errorf("causes at 90%% = %q, want quota_near", got)
	}

	size.Store(gib)
	res = waitStatus(t, r, id, quotaReached(1))
	if !slices.Contains(causes(res), causeQuotaNear) {
		t.Errorf("causes at 100%% = %q, want quota_near too", causes(res))
	}
	writeFile(t, filepath.Join(root, "big.bin"), big2)
	writeFile(t, filepath.Join(root, "small.txt"), "s1")
	waitLatest(t, r, id, "small.txt", content("s1"))
	b := barrier(t, r, id, 10*time.Second)
	wantGaps(t, b, proto.BarrierGap{Reason: proto.BarrierTimeout})
	if b.DurationMS >= 5000 {
		t.Errorf("barrier took %d ms, want no wait for a refused file", b.DurationMS)
	}
	latestIs(t, r, id, "big.bin", content(big1))
	waitStatus(t, r, id, quotaReached(1))

	size.Store(gib * 11 / 10)
	waitStatus(t, r, id, quotaReached(0))
	writeFile(t, filepath.Join(root, "small.txt"), "s2")
	wantGaps(t, barrier(t, r, id, 10*time.Second), proto.BarrierGap{Reason: proto.BarrierTimeout})
	latestIs(t, r, id, "small.txt", content("s1"))
	latestIs(t, r, id, "big.bin", content(big1))

	eased := time.Now().UnixMilli()
	size.Store(gib)
	waitLatest(t, r, id, "small.txt", content("s2"))
	waitFor(t, "a reconcile scan after the refusal eased", func() bool { return reconciledSince(t, r, id, eased) })
	latestIs(t, r, id, "big.bin", content(big1))
	waitStatus(t, r, id, quotaReached(1))

	lifted := time.Now().UnixMilli()
	size.Store(gib / 2)
	waitLatest(t, r, id, "big.bin", content(big2))
	waitStatus(t, r, id, inState(proto.StateProtected))
	waitFor(t, "a reconcile scan after the refusal ended", func() bool { return reconciledSince(t, r, id, lifted) })
	if gaps := gapsOf(t, r, id); !hasGap(gaps, causeQuotaReached, "", false) {
		t.Errorf("gaps = %+v, want a closed quota_reached gap", gaps)
	}
}

// reconciledSince reports whether a reconcile scan that started at ms or
// later has ended.
func reconciledSince(t *testing.T, r *registry, id string, ms int64) bool {
	t.Helper()
	return slices.ContainsFunc(gapsOf(t, r, id), func(g store.Gap) bool {
		return g.Reason == gapReconcile && g.FromMS >= ms && g.ToMS != 0
	})
}

// Over the quota after GC at the set retention, GC runs again at 3 days,
// which brings the store under it: the status says retention was
// shortened to 3 days, and nothing is refused.
func TestQuotaRetentionShortened(t *testing.T) {
	fastStatus(t)
	// The policy runs at each slow refresh, and the next run ends the
	// shortening: a status at every tick between the two sees it.
	statusSlow = 300 * time.Millisecond
	var c *wsCapture
	var v1 atomic.Int64
	measureWith(t, func(string) int64 {
		if id := v1.Load(); id != 0 && hasVersion(c, id) {
			return gib
		}
		return 0
	})
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	var mu sync.Mutex
	var seen []proto.StatusChangedParams
	notify := func(p proto.StatusChangedParams) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, p)
	}
	r.notify.Store(&notify)
	c = captureOf(r, id)
	old := time.Now().Add(-5 * 24 * time.Hour).UnixMilli()
	first := oldVersion(t, c, "old.txt", "one", old)
	oldVersion(t, c, "old.txt", "two", old+1000)
	mustSet(t, r, id, "quotaGiB", "1")
	v1.Store(first)

	waitFor(t, "the old version swept", func() bool { return !hasVersion(c, first) })
	waitFor(t, "retention_shortened sent", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.ContainsFunc(seen, func(p proto.StatusChangedParams) bool {
			x, ok := reasonOf(proto.WorkspaceStatusResult{Reasons: p.Reasons}, causeRetentionShortened)
			return ok && x.Count == 3 && p.State != proto.StateUnprotected
		})
	})
	mu.Lock()
	defer mu.Unlock()
	for _, p := range seen {
		if _, ok := reasonOf(proto.WorkspaceStatusResult{Reasons: p.Reasons}, causeQuotaReached); ok {
			t.Errorf("status.changed %+v: want nothing refused", p)
		}
	}
}

// With the wall clock set back an hour, newer versions were captured after
// it: GC does not run for the quota, on every run, so a version that a
// 3-day retention would expire is kept, and the refusal of new content
// holds the store instead.
func TestQuotaClockGuard(t *testing.T) {
	fastStatus(t)
	var back atomic.Bool
	old := wallClock
	wallClock = func() time.Time {
		if back.Load() {
			return time.Now().Add(-time.Hour)
		}
		return time.Now()
	}
	t.Cleanup(func() { wallClock = old })
	var c *wsCapture
	var v1 atomic.Int64
	measureWith(t, func(string) int64 {
		if id := v1.Load(); id != 0 && hasVersion(c, id) {
			return gib * 11 / 10
		}
		return 0
	})
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	c = captureOf(r, id)
	at := time.Now().Add(-5 * 24 * time.Hour).UnixMilli()
	first := oldVersion(t, c, "old.txt", "one", at)
	oldVersion(t, c, "old.txt", "two", at+1000)
	back.Store(true)
	mustSet(t, r, id, "quotaGiB", "1")
	v1.Store(first)

	waitStatus(t, r, id, quotaReached(0))
	time.Sleep(300 * time.Millisecond) // more runs of the policy
	if !hasVersion(c, first) {
		t.Error("the old version was swept with the clock set back an hour")
	}
	if _, ok := reasonOf(statusOf(t, r, id), causeRetentionShortened); ok {
		t.Error("retention_shortened with the clock set back an hour")
	}
}

// Review of T1.5.3, finding 1: a suspend moves the wall clock and the boot
// clock together, so after it GC still runs for the quota, with the wall
// clock as the trusted time.
func TestQuotaAfterSuspend(t *testing.T) {
	fastStatus(t)
	var slept atomic.Int64
	start := time.Now()
	oldWall, oldBoot := wallClock, bootClock
	wallClock = func() time.Time { return time.Now().Add(time.Duration(slept.Load())) }
	bootClock = func() time.Duration { return time.Hour + time.Since(start) + time.Duration(slept.Load()) }
	t.Cleanup(func() { wallClock, bootClock = oldWall, oldBoot })
	var c *wsCapture
	var v1 atomic.Int64
	measureWith(t, func(string) int64 {
		if id := v1.Load(); id != 0 && hasVersion(c, id) {
			return gib
		}
		return 0
	})
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	c = captureOf(r, id)
	at := time.Now().Add(-5 * 24 * time.Hour).UnixMilli()
	first := oldVersion(t, c, "old.txt", "one", at)
	oldVersion(t, c, "old.txt", "two", at+1000)
	slept.Store(int64(10 * time.Minute))
	mustSet(t, r, id, "quotaGiB", "1")
	v1.Store(first)
	waitFor(t, "the old version swept after a suspend", func() bool { return !hasVersion(c, first) })
}

// Review of T1.5.3, finding 2: a stop cancels a run of the policy before it
// drains the work the scheduler owes, so the run does not take the drain's
// time: here a tombstone that waits for the run's end is stored in time.
func TestQuotaStopCancelsPolicy(t *testing.T) {
	shortDrain(t)
	fastStatus(t)
	measureWith(t, func(string) int64 { return gib })
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "gone.txt"), "g")
	running, held := make(chan struct{}, 1), make(chan struct{}, 1)
	ended := make(chan struct{})
	var once sync.Once
	r.holdRelieve = func(ctx context.Context) {
		select {
		case running <- struct{}{}:
		default:
		}
		<-ctx.Done()
		once.Do(func() { close(ended) })
	}
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if w.Kind != capture.WorkTombstone {
			return
		}
		held <- struct{}{}
		select {
		case <-ended:
		case <-ctx.Done():
		}
	}
	id := register(t, r, root, false)
	waitLatest(t, r, id, "gone.txt", content("g"))
	mustSet(t, r, id, "quotaGiB", "1")
	select {
	case <-running:
	case <-time.After(captureTimeout):
		t.Fatal("the policy did not run")
	}
	if err := os.Remove(filepath.Join(root, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-held:
	case <-time.After(captureTimeout):
		t.Fatal("the tombstone was not offered")
	}
	r.mu.Lock()
	r.stopCapture(id)
	r.mu.Unlock()
	if n := count(t, r, id, unrecordedGaps); n != 0 {
		t.Errorf("%d unrecorded gaps, want the tombstone stored in the drain", n)
	}
	if n := count(t, r, id, `SELECT count(*) FROM versions WHERE kind = 1`); n != 1 {
		t.Errorf("%d tombstones, want 1", n)
	}
}

// A refused change still pending at a stop gets a missed marker.
func TestQuotaRefusedMissedAtStop(t *testing.T) {
	fastStatus(t)
	measureWith(t, func(string) int64 { return gib * 11 / 10 })
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "small.txt"), "s0")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "small.txt", content("s0"))
	mustSet(t, r, id, "quotaGiB", "1")
	waitStatus(t, r, id, quotaReached(0))
	before := count(t, r, id, missedRows)
	writeFile(t, filepath.Join(root, "small.txt"), "s1")
	c := captureOf(r, id)
	waitFor(t, "the change refused", func() bool { return slices.Contains(c.sched.QuotaRefused(), "small.txt") })
	r.mu.Lock()
	r.stopCapture(id)
	r.mu.Unlock()
	if n := count(t, r, id, missedRows); n != before+1 {
		t.Errorf("%d missed markers, want %d", n, before+1)
	}
}

// statusLog records the status.changed of r.
type statusLog struct {
	mu   sync.Mutex
	seen []proto.StatusChangedParams
}

func logStatus(r *registry) *statusLog {
	l := &statusLog{}
	notify := func(p proto.StatusChangedParams) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.seen = append(l.seen, p)
	}
	r.notify.Store(&notify)
	return l
}

// with reports whether a status.changed sent so far had the reason cause.
func (l *statusLog) with(cause string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.ContainsFunc(l.seen, func(p proto.StatusChangedParams) bool {
		_, ok := reasonOf(proto.WorkspaceStatusResult{Reasons: p.Reasons}, cause)
		return ok
	})
}

// GC at the set retention brings the store under its quota: nothing is
// refused and retention is not shortened.
func TestQuotaGCAtSetRetention(t *testing.T) {
	fastStatus(t)
	var c *wsCapture
	var v1 atomic.Int64
	measureWith(t, func(string) int64 {
		if id := v1.Load(); id != 0 && hasVersion(c, id) {
			return gib
		}
		return 0
	})
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	log := logStatus(r)
	c = captureOf(r, id)
	at := time.Now().Add(-10 * 24 * time.Hour).UnixMilli()
	first := oldVersion(t, c, "old.txt", "one", at)
	oldVersion(t, c, "old.txt", "two", at+1000)
	mustSet(t, r, id, "quotaGiB", "1")
	v1.Store(first)
	waitFor(t, "the old version swept", func() bool { return !hasVersion(c, first) })
	time.Sleep(200 * time.Millisecond) // more runs of the policy
	for _, cause := range []string{causeRetentionShortened, causeQuotaReached} {
		if log.with(cause) {
			t.Errorf("status.changed had %s, want GC at the set retention to be enough", cause)
		}
	}
}

// A GC that fails ends the run: nothing is shortened, and the refusal
// holds the store.
func TestQuotaGCError(t *testing.T) {
	fastStatus(t)
	measureWith(t, func(string) int64 { return gib * 11 / 10 })
	var calls atomic.Int64
	old := runGC
	runGC = func(*store.ObjectStore, context.Context, time.Time, time.Duration) (store.GCReport, error) {
		calls.Add(1)
		return store.GCReport{}, errors.New("injected GC failure")
	}
	t.Cleanup(func() { runGC = old })
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	log := logStatus(r)
	mustSet(t, r, id, "quotaGiB", "1")
	waitStatus(t, r, id, quotaReached(0))
	if calls.Load() == 0 {
		t.Error("GC was not tried")
	}
	if log.with(causeRetentionShortened) {
		t.Error("retention_shortened after a failed GC")
	}
}

// Review of T1.5.3, finding 5: from 110% no new content is captured, and
// the reason names no count of files.
func TestEvaluateQuotaAll(t *testing.T) {
	state, reasons, _ := evaluate(statusInput{quotaAll: true, quotaReached: 7, storeBytes: 110, quotaBytes: 100})
	if state != proto.StateUnprotected || len(reasons) == 0 ||
		reasons[0].Cause != causeQuotaReached || reasons[0].Count != 0 {
		t.Errorf("evaluate = %s, %+v; want Unprotected with quota_reached first and no count", state, reasons)
	}
}

func TestRetentionSteps(t *testing.T) {
	for _, tc := range []struct {
		days int64
		want []int64
	}{
		{7, []int64{7, 3, 1}},
		{30, []int64{30, 7, 3, 1}},
		{5, []int64{5, 3, 1}},
		{3, []int64{3, 1}},
		{1, []int64{1}},
	} {
		if got := retentionSteps(tc.days); !slices.Equal(got, tc.want) {
			t.Errorf("retentionSteps(%d) = %v, want %v", tc.days, got, tc.want)
		}
	}
}

func TestRefuseFrom(t *testing.T) {
	for _, tc := range []struct {
		size, want int64
	}{
		{0, quotaOff},
		{999, quotaOff},
		{1000, quotaLargeFile},
		{1099, quotaLargeFile},
		{1100, 0},
		{5000, 0},
	} {
		if got := refuseFrom(tc.size, 1000); got != tc.want {
			t.Errorf("refuseFrom(%d, 1000) = %d, want %d", tc.size, got, tc.want)
		}
	}
}

func TestClockSuspect(t *testing.T) {
	now := time.Now()
	ms := now.UnixMilli()
	for _, tc := range []struct {
		name     string
		newestMS int64
		want     bool
	}{
		{"consistent", ms - 1000, false},
		{"empty store", 0, false},
		{"version within the slack", ms + 30_000, false},
		{"version in the future", ms + 61_000, true},
	} {
		if got := clockSuspect(now, tc.newestMS); got != tc.want {
			t.Errorf("%s: clockSuspect = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The check the pre-restore checkpoint (T1.4.4) calls follows the policy.
func TestQuotaRefuses(t *testing.T) {
	c := &wsCapture{}
	for _, tc := range []struct {
		from, size int64
		want       bool
	}{
		{quotaOff, 1 << 40, false},
		{quotaLargeFile, quotaLargeFile - 1, false},
		{quotaLargeFile, quotaLargeFile, true},
		{0, 0, true},
	} {
		c.refuseAt.Store(tc.from)
		if got := c.quotaRefuses(tc.size); got != tc.want {
			t.Errorf("refuseFrom %d: quotaRefuses(%d) = %v, want %v", tc.from, tc.size, got, tc.want)
		}
	}
}

// Review of T1.5.3 round 2, finding 3: after the wall clock steps 30 days
// forward, GC compares with the trusted time (the wall time of the last
// run that agreed with the boot clock, plus the boot time since): a
// version 12 hours old by it is kept on every later run, while GC still
// runs and sweeps one 5 days old.
func TestQuotaForwardClockStep(t *testing.T) {
	forwardClockStep(t, false)
}

// Review of T1.5.3 round 3: the trusted time belongs to the daemon, not
// to a capture. A pause and resume after the step, which start a new
// capture, keep the version 12 hours old by the trusted time.
func TestQuotaForwardClockStepPause(t *testing.T) {
	forwardClockStep(t, true)
}

func forwardClockStep(t *testing.T, pauseResume bool) {
	t.Helper()
	fastStatus(t)
	var ahead atomic.Bool
	old := wallClock
	wallClock = func() time.Time {
		if ahead.Load() {
			return time.Now().Add(30 * 24 * time.Hour)
		}
		return time.Now()
	}
	t.Cleanup(func() { wallClock = old })
	measureWith(t, func(string) int64 { return gib * 11 / 10 })
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	c := captureOf(r, id)
	now := time.Now()
	old5 := oldVersion(t, c, "old.txt", "one", now.Add(-5*24*time.Hour).UnixMilli())
	oldVersion(t, c, "old.txt", "two", now.Add(-5*24*time.Hour).UnixMilli()+1000)
	young := oldVersion(t, c, "young.txt", "one", now.Add(-12*time.Hour).UnixMilli())
	oldVersion(t, c, "young.txt", "two", now.Add(-12*time.Hour).UnixMilli()+1000)
	time.Sleep(100 * time.Millisecond) // runs of the status that see the right clock
	ahead.Store(true)
	mustSet(t, r, id, "quotaGiB", "1")
	waitFor(t, "the version 5 days old swept", func() bool { return !hasVersion(c, old5) })
	time.Sleep(500 * time.Millisecond) // more runs of the policy
	if !hasVersion(c, young) {
		t.Fatal("a version 12 hours old was swept after the clock stepped 30 days forward")
	}
	if !pauseResume {
		return
	}
	pause(t, r, id)
	resume(t, r, id)
	c = captureOf(r, id)
	time.Sleep(2 * time.Second) // runs of the policy by the new capture
	if !hasVersion(c, young) {
		t.Error("after pause and resume, a version 12 hours old by the trusted time was swept with the clock still 30 days ahead")
	}
}

// Review of T1.5.3 round 2, finding 2: a workspace registered over its
// quota stores none of its content at the initial ingest, from the first
// read; once the quota is raised, the reconcile scan captures every file.
func TestQuotaIngestRefused(t *testing.T) {
	fastStatus(t)
	var size atomic.Int64
	size.Store(1 << 50)
	measureWith(t, func(string) int64 { return size.Load() })
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	big := strings.Repeat("b", 2<<20)
	files := map[string]string{"big.bin": big, "small.txt": "s", "d/c.txt": "c"}
	for rel, data := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, rel)), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(root, rel), data)
	}
	id := register(t, r, root, false)
	waitStatus(t, r, id, quotaReached(0))
	c := captureOf(r, id)
	waitFor(t, "every file refused", func() bool { return c.sched.Stats().StoreFailedQuota == len(files) })
	for rel := range files {
		if vs := versionsOf(t, r, id, rel); len(vs) != 0 {
			t.Fatalf("%s has %d versions over the quota, want none", rel, len(vs))
		}
	}
	size.Store(0)
	for rel, data := range files {
		waitLatest(t, r, id, rel, content(data))
	}
	waitStatus(t, r, id, inState(proto.StateProtected))
}

// Review of T1.5.3 round 2, finding 1: while GC cannot bring the store
// under its quota, a step of retention whose GC removed nothing is not run
// again at every run of the policy, but after a back-off.
func TestQuotaGCBackoff(t *testing.T) {
	fastStatus(t)
	measureWith(t, func(string) int64 { return gib * 11 / 10 })
	var calls atomic.Int64
	old := runGC
	runGC = func(s *store.ObjectStore, ctx context.Context, now time.Time, retention time.Duration) (store.GCReport, error) {
		calls.Add(1)
		return old(s, ctx, now, retention)
	}
	t.Cleanup(func() { runGC = old })
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	mustSet(t, r, id, "quotaGiB", "1")
	waitStatus(t, r, id, quotaReached(0))
	time.Sleep(time.Second) // runs of the policy every 20 ms
	if n := calls.Load(); n > 3 {
		t.Errorf("GC ran %d times in a second, want each of the 3 steps once", n)
	}
}

// Review of T1.5.3 round 2, finding 3: the time GC compares with is never
// later than the trusted one. The trusted point moves only when the wall
// clock moved within a minute of the boot clock since it; a suspend moves
// both, so it is no step.
func TestTrustedNow(t *testing.T) {
	var k trustedClock
	t0, b0 := time.Now(), time.Hour
	const month = 30 * 24 * time.Hour
	for _, tc := range []struct {
		name       string
		wall, boot time.Duration
		want       time.Duration
	}{
		{"first run", 0, 0, 0},
		{"suspend of 10 min", 10 * time.Minute, 10 * time.Minute, 10 * time.Minute},
		{"30 days forward", 11*time.Minute + month, 11 * time.Minute, 11 * time.Minute},
		{"a minute later", 12*time.Minute + month, 12 * time.Minute, 12 * time.Minute},
		{"set back below the trusted time", 13*time.Minute - time.Hour, 13 * time.Minute, 13*time.Minute - time.Hour},
		{"right again", 14 * time.Minute, 14 * time.Minute, 14 * time.Minute},
		{"slewed 30 s", 15*time.Minute + 30*time.Second, 15 * time.Minute, 15*time.Minute + 30*time.Second},
	} {
		if got := k.now(t0.Add(tc.wall), b0+tc.boot); !got.Equal(t0.Add(tc.want)) {
			t.Errorf("%s: trustedNow = t0%+v, want t0%+v", tc.name, got.Sub(t0), tc.want)
		}
	}
	if got := k.now(t0.Add(month), -1); !got.Equal(t0.Add(month)) {
		t.Errorf("without a boot clock: trustedNow = t0%+v, want the wall clock", got.Sub(t0))
	}
}
