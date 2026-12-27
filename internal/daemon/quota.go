package daemon

// This file is the quota pressure policy (T1.5.3, spec section 5, phase 1
// section 5.8 step 5, owner decision of 2026-12-26). When the store
// reaches its quota, GC runs at the set retention and compaction frees the
// space; while the store stays over, GC runs again at 7, 3 and 1 days
// (each shorter than the set retention), and the status says retention
// was shortened. If the store is still over its quota, new content of 1
// MiB or more is not stored, and from 110% of the quota no new content is;
// the status is Unprotected and counts those files (quota_reached, with no
// count from 110%). Tombstones, renames and missed markers are still
// stored. A refused change leaves the scheduler's queue; when the refusal
// eases or ends, one reconcile scan of the workspace captures what it
// refused (owner decision Q2). GC does not run while the wall clock looks
// wrong, never compares with a time later than the trusted one, and backs
// off a step of retention that removed nothing.

import (
	"context"
	"math"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/store"
)

const (
	// quotaOff is refuseAt while the quota refuses nothing.
	quotaOff = math.MaxInt64
	// quotaLargeFile is the size from which content is refused while the
	// store is over its quota.
	quotaLargeFile = 1 << 20
	// clockSlack is how far the wall clock may be from what the store and
	// the boot clock say before GC does not trust it.
	clockSlack = time.Minute
)

// gcBackoff is the back-off of a step of retention whose GC removed
// nothing: GC at that step does not run before next.
type gcBackoff struct {
	wait time.Duration
	next time.Time
}

var (
	// measureStore is the size of the workspace store in dir. A var so
	// tests can set it.
	measureStore = dirBytes
	// wallClock is the wall clock that retention compares with. A var so
	// tests can move it.
	wallClock = time.Now
	// bootClock is the time since boot, suspend included
	// (CLOCK_BOOTTIME), or a negative value when it cannot be read. A var
	// so tests can move it.
	bootClock = func() time.Duration {
		var ts unix.Timespec
		if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
			return -1
		}
		return time.Duration(ts.Nano())
	}
	// runGC is the GC that the policy runs. A var so tests can fail it.
	runGC = (*store.ObjectStore).GC
	// runCompact is the compaction that the policy runs. A var so tests
	// can report a loss.
	runCompact = (*resources).compact
	// gcWait is the first back-off of a step of retention whose GC removed
	// nothing; it doubles at each such run up to gcWaitMax, and ends at a
	// run that removes something (review of T1.5.3 round 2, finding 1).
	gcWait, gcWaitMax = time.Minute, 16 * time.Minute
)

// retentionSteps returns the retentions, in days, that GC tries one after
// the other while the store stays over its quota: the set one, then each
// of 7, 3 and 1 that is shorter.
func retentionSteps(days int64) []int64 {
	out := []int64{days}
	for _, d := range []int64{7, 3, 1} {
		if d < days {
			out = append(out, d)
		}
	}
	return out
}

// refuseFrom returns the content size from which captures are refused for
// a store of size bytes under quota: none under the quota, 1 MiB from it,
// and every size from 110% of it.
func refuseFrom(size, quota int64) int64 {
	switch {
	case size >= quota+quota/10:
		return 0
	case size >= quota:
		return quotaLargeFile
	}
	return quotaOff
}

// clockSuspect reports whether the wall clock now looks wrong: a version
// was captured more than clockSlack after now (newestMS, 0 for none). A
// clock set back keeps GC off until it passes the newest capture time
// again; a clock stepped forward is handled by trustedNow.
func clockSuspect(now time.Time, newestMS int64) bool {
	return newestMS > now.Add(clockSlack).UnixMilli()
}

// quotaRefuses reports whether the quota policy refuses to store content
// of size bytes now. Capture asks it before each read; the pre-restore
// checkpoint (T1.4.4) asks it for each covered target, which it skips
// with reason quota_reached when it does.
func (c *wsCapture) quotaRefuses(size int64) bool {
	return size >= c.refuseAt.Load()
}

// quotaBytes is the quota of the store for the setting quotaGiB.
func (c *wsCapture) quotaBytes(quotaGiB *float64) int64 {
	if quotaGiB != nil {
		return int64(*quotaGiB * (1 << 30))
	}
	return c.defaultQuota
}

// pressed reports whether the policy is in force: it refuses content or
// retention is shortened.
func (c *wsCapture) pressed() bool {
	return c.refuseAt.Load() != quotaOff || c.shortened.Load() != 0
}

// pokeQuota asks quotaLoop for a run of the policy.
func (c *wsCapture) pokeQuota() {
	if c.pressure == nil {
		return // paused: nothing is stored
	}
	select {
	case c.pressure <- struct{}{}:
	default:
	}
}

// quotaLoop runs the policy when refresh asks, until the capture stops. It
// has its own context, which stop cancels first, so a run does not take
// the time of the drain (review of T1.5.3, finding 2).
func (c *wsCapture) quotaLoop() {
	defer c.wg.Done()
	for {
		select {
		case <-c.quotaCtx.Done():
			return
		case <-c.pressure:
			c.relieve(c.quotaCtx)
		}
	}
}

// relieve runs the policy once (relieveStore), then the rescan when the
// quota refuses less. The rescan reads the workspace, not the store, so a
// storage.gc run may go on meanwhile: gcMu is not held through it.
func (c *wsCapture) relieve(ctx context.Context) {
	if c.relieveStore(ctx) {
		c.quotaRescan(ctx)
	}
}

// relieveStore runs the policy on the store: while the store is over its
// quota, or the policy is in force, GC and compaction run at each step of
// retention until the store is under its quota, and what is refused is set
// from the size of the store then. A step whose last GC removed nothing is
// skipped until its back-off ends (gcDue). It reports whether the quota
// refuses less, so the workspace is scanned again.
func (c *wsCapture) relieveStore(ctx context.Context) bool {
	c.gcMu.Lock()
	defer c.gcMu.Unlock()
	c.mu.Lock()
	quota, days := c.quotaBytes(c.quotaGiB), c.retentionDays
	c.mu.Unlock()
	wall := wallClock()
	now := c.trustedNow(wall, bootClock())
	size := measureStore(c.dir)
	if size < quota && !c.pressed() {
		c.gcIdle = nil
		return false
	}
	if hold := c.reg.holdRelieve; hold != nil {
		hold(ctx)
	}
	if days != c.gcDays {
		c.gcIdle, c.gcDays = nil, days
	}
	var shortened int64
	if c.clockSuspect(ctx, wall) {
		c.log.Warn("the clock looks wrong: no history is removed for the quota")
	} else {
		for i, d := range retentionSteps(days) {
			if c.gcDue(d) {
				rep, err := runGC(c.objs, ctx, now, time.Duration(d)*24*time.Hour)
				if rep.Versions > 0 {
					// Also after an error: the batches before it removed
					// versions (the protection summaries, T1.4.6).
					c.reg.summaries.drop(c.id)
				}
				if err != nil {
					if ctx.Err() == nil {
						c.log.Error("quota: GC failed", "err", err)
					}
					break
				}
				// The links of Git objects gone from .git/ expire with
				// the same retention (T1.5.7), but not while a restore
				// is unfinished, as no version is removed then, nor
				// while the root is gone, as every link would look gone.
				released := 0
				if !rep.Busy && c.canRelease() {
					released, err = c.links.release(ctx, now, time.Duration(d)*24*time.Hour, c.restoring(ctx))
					if err != nil && ctx.Err() == nil {
						c.log.Warn("quota: cannot release Git object links", "err", err)
					}
				}
				c.gcDone(d, rep.Versions+rep.Objects+released > 0)
				// A pack that could not be compacted is kept; the others are.
				crep, err := runCompact(c.reg.res, ctx, c.objs)
				if crep.Lost > 0 {
					c.reg.summaries.drop(c.id) // stored copies marked corrupt (T1.4.6)
				}
				if err != nil && ctx.Err() == nil {
					c.log.Warn("quota: compaction failed", "err", err)
				}
				if ctx.Err() != nil {
					return false
				}
				size = measureStore(c.dir)
			}
			if i > 0 {
				shortened = d
			}
			if size < quota {
				break
			}
		}
	}
	if ctx.Err() != nil {
		return false
	}
	from := refuseFrom(size, quota)
	if from != quotaOff {
		c.largeFiles.Store(largeFiles(c.table, from))
	}
	was := c.refuseAt.Swap(from)
	if was != from {
		c.log.Warn("quota: content refused from a new size", "from_bytes", from, "store_bytes", size, "quota_bytes", quota)
	}
	if c.shortened.Swap(shortened) != shortened && shortened > 0 {
		c.log.Warn("quota: retention shortened", "days", shortened)
	}
	return from > was
}

// canRelease reports whether the links of Git objects may be released
// now: not while the workspace root is gone or cannot be reached, as
// every link would look gone (T1.5.7).
func (c *wsCapture) canRelease() bool {
	return !c.rootGone.Load() && c.rootReachable()
}

// restoring returns the check that release makes before each removal:
// whether a restore is unfinished, since a restore can start while it
// walks (T1.4.6). A store that cannot say counts as restoring.
func (c *wsCapture) restoring(ctx context.Context) func() bool {
	return func() bool {
		if c.restoreRun.Load() { // claimed by restore.apply, maybe not recorded yet (T1.4.6)
			return true
		}
		busy, err := c.meta.Restoring(ctx)
		return busy || err != nil
	}
}

// gcDue reports whether GC at the step of days runs: its last run removed
// something, or its back-off ended.
func (c *wsCapture) gcDue(days int64) bool {
	b := c.gcIdle[days]
	return b == nil || !time.Now().Before(b.next)
}

// gcDone records the GC at the step of days, which removed something or
// not: one that removed nothing (no version, object or Git object link)
// starts or doubles the back-off of the step.
func (c *wsCapture) gcDone(days int64, removed bool) {
	if removed {
		delete(c.gcIdle, days)
		return
	}
	if c.gcIdle == nil {
		c.gcIdle = map[int64]*gcBackoff{}
	}
	b := c.gcIdle[days]
	if b == nil {
		b = &gcBackoff{wait: gcWait}
	} else {
		b.wait = min(2*b.wait, gcWaitMax)
	}
	b.next = time.Now().Add(b.wait)
	c.gcIdle[days] = b
}

// quotaRescan runs, once the refusal eased or ended, one reconcile scan of
// the whole workspace: the refused files keep the table entry of their last
// stored version, so it finds them changed and they are read again (owner
// decision Q2). It uses the capture's own scan path, not the registry.
func (c *wsCapture) quotaRescan(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	c.mu.Lock()
	c.quotaScanning = true
	c.startCatchUp(gapReconcile)
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.quotaScanning = false
		c.mu.Unlock()
	}()
	w := c.sched.TrackScanAt(".", c.sched.Generation())
	// A stop cancels ctx: the walk ends at the next directory, as a failed
	// scan, and the stop does not wait for it (review of T1.5.3 round 2,
	// nit 4).
	res, err := capture.ScanContext(ctx, c.root, c.currentScope(), ".", c.table)
	c.sched.Scanned(w, res, err)
	c.nudge()
	if err != nil {
		return
	}
	c.log.Info("rescanned: the quota refuses less")
}

// clockSuspect reports whether the wall clock wall looks wrong for the
// store (clockSuspect). The newest capture time is read from the rows added
// since the last run only. A store it cannot ask counts as wrong: GC is
// skipped.
func (c *wsCapture) clockSuspect(ctx context.Context, wall time.Time) bool {
	last, newest, err := c.meta.NewestCaptureSince(ctx, c.newestID)
	if err != nil {
		c.log.Warn("quota: cannot read the newest capture time", "err", err)
		return true
	}
	c.newestID, c.newestMS = last, max(c.newestMS, newest)
	return clockSuspect(wall, c.newestMS)
}

// trustedClock is the trusted point of the clocks: the wall and boot
// clocks at the last check where they agreed. There is one per daemon,
// on the registry, shared by every capture under mu: it describes the
// machine clock, so a capture started after a clock step (a resume, a
// register, the capture a purge starts) does not trust the step (review
// of T1.5.3 round 3).
type trustedClock struct {
	mu   sync.Mutex
	wall time.Time
	boot time.Duration
}

// now returns the time GC compares with, for the wall clock wall and the
// boot clock boot (CLOCK_BOOTTIME, which counts suspend): never later
// than the trusted point plus the boot time since it, so a clock stepped
// forward makes GC keep more, never remove more (review of T1.5.3 round
// 2, finding 3). The trusted point moves to wall and boot when they agree
// with it within clockSlack: as time passes, and after a suspend, which
// moves both clocks. The first call, at daemon start, sets it, so a step
// made while the daemon did not run is not seen. A host that stops the
// boot clock while it sleeps (WSL2) makes GC keep more by the time slept
// until the daemon restarts. Without a boot clock it is wall. The status
// of each capture samples it at each slow refresh, so the trusted point
// keeps up while the policy does not run.
func (k *trustedClock) now(wall time.Time, boot time.Duration) time.Time {
	wall = wall.Round(0)
	if boot < 0 {
		return wall
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.wall.IsZero() {
		at := k.wall.Add(boot - k.boot)
		if d := wall.Sub(at); d <= -clockSlack || d >= clockSlack {
			if wall.Before(at) {
				return wall
			}
			return at
		}
	}
	k.wall, k.boot = wall, boot
	return wall
}

// trustedNow is the daemon's trusted time (trustedClock.now).
func (c *wsCapture) trustedNow(wall time.Time, boot time.Duration) time.Time {
	return c.clock.now(wall, boot)
}

// largeFiles counts the files in t of from bytes or more.
func largeFiles(t *capture.Table, from int64) int64 {
	var n int64
	for _, st := range t.SubtreeStats(".") {
		if st.Size >= from {
			n++
		}
	}
	return n
}

// quotaFiles is the count of quota_reached: the files whose new content is
// refused, those of the table at or over the size refused and those whose
// content was refused, or 0 while nothing is refused.
func (c *wsCapture) quotaFiles() int64 {
	from := c.refuseAt.Load()
	if from == quotaOff || from == 0 {
		return 0 // from 0 the reason names no count
	}
	n := c.largeFiles.Load()
	for _, p := range c.sched.QuotaRefused() {
		if st, ok := c.table.LookupStat(p); !ok || st.Size < from {
			n++
		}
	}
	return n
}
