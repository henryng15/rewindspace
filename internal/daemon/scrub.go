package daemon

// This file schedules the scrubber (T1.5.10, P1-FR-37, spec section 3):
// every pack of a workspace store is read again and checked within 7
// days, and the corrupt objects found are marked, which the status
// reports (scrub_corrupt) and restore offers leave out (T1.5.5). Each
// running capture, paused or not, runs it in the background: the first run
// a minute after the start, then one every hour, each checking the packs
// last checked 6 days ago or more, never checked, or checked after the
// current time (the clock was set back). The check time of each pack is
// in the store (packs.scrubbed_at_ms), so a run that a stop ended goes on
// at the next start from where it stopped. The reads are paced to the read
// rate limit that the ingest and compaction share (T1.5.4), at the normal
// priority, as compaction: the scrubber takes the store lock to confirm a
// failure and to write what it found. It yields to a restore:
// no run starts while restore.apply holds its claim, and a run stops at
// its next read (a pack file or a piece of content) when one is taken.
// No run starts while the initial ingest of the workspace runs.

import (
	"context"
	"errors"
	"time"
)

var (
	// scrubFirst is how long after the capture starts the scrubber first
	// looks for due packs, and scrubEvery how long it waits between runs.
	// Vars so tests can shorten them.
	scrubFirst = time.Minute
	scrubEvery = time.Hour
	// scrubAge is how long after its last check a pack is due again. With
	// scrubEvery, it leaves most of a day of the 7 for a run, which reads
	// 50 MiB/s at most.
	scrubAge = 6 * 24 * time.Hour
	// scrubClock is the time a run checks against and stamps. A var so
	// tests can move it.
	scrubClock = time.Now
)

// errScrubYield stops a run of the scrubber when a restore claims the
// workspace.
var errScrubYield = errors.New("a restore started")

// scrubLoop runs the scrubber until the capture stops. It has its own
// context, which stop cancels first, so a run does not take the time of
// the drain.
func (c *wsCapture) scrubLoop() {
	defer c.wg.Done()
	t := time.NewTimer(scrubFirst)
	defer t.Stop()
	for {
		select {
		case <-c.scrubCtx.Done():
			return
		case <-t.C:
		}
		c.scrub(c.scrubCtx)
		t.Reset(scrubEvery)
	}
}

// scrub runs the scrubber once on the packs that are due.
func (c *wsCapture) scrub(ctx context.Context) {
	if hold := c.reg.holdScrub; hold != nil {
		hold(ctx)
	}
	// Not while the initial ingest runs: it is the time the files are not
	// protected yet, and its packs were written moments ago (review of
	// T1.5.10, should-fix 2).
	if ctx.Err() != nil || c.restoreRun.Load() || c.ingesting.Load() {
		return // the next run checks what is due then
	}
	pace := c.reg.res.pace
	if c.reg.scrubPace != nil {
		pace = c.reg.scrubPace
	}
	rep, err := c.objs.ScrubPaced(ctx, scrubClock(), scrubAge, func(ctx context.Context, n int64) error {
		if err := pace(ctx, n); err != nil {
			return err
		}
		if c.restoreRun.Load() {
			return errScrubYield
		}
		return nil
	})
	if len(rep.Corrupt) > 0 || len(rep.PackProblems) > 0 {
		c.log.Warn("the scrubber found stored copies that fail verification",
			"corrupt_objects", len(rep.Corrupt), "damaged_packs", len(rep.PackProblems))
	}
	if rep.Packs > 0 {
		c.stale.Store(true) // the status counts the corrupt objects again
	}
	if err != nil && ctx.Err() == nil && !errors.Is(err, errScrubYield) {
		c.log.Warn("scrubbing the store", "err", err)
	}
}
