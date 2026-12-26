package daemon

// This file is checkpoint.barrier (T1.2.9, spec section 2.2). It does not
// hold the registry's lock while it waits, so the requests of other
// connections go on. The server handles one request of a connection at a
// time, so a barrier holds the later requests of its own: a client uses
// a connection of its own for barriers.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

const (
	// defaultBarrierTimeout is the timeout of a request that gives none,
	// and maxBarrierTimeout the longest one taken.
	defaultBarrierTimeout = 5 * time.Second
	maxBarrierTimeout     = 10 * time.Minute
	// barrierPoll is how often a waiting barrier looks again.
	barrierPoll = 5 * time.Millisecond
	// barrierReason is the reason of the checkpoint a barrier stores.
	barrierReason = "barrier"
)

var errCaptureStopped = errors.New("the capture of the workspace stopped")

// barrier is checkpoint.barrier: it stores a checkpoint that says whether
// everything changed before the call is durable.
func (r *registry) barrier(ctx context.Context, p proto.CheckpointBarrierParams) (proto.CheckpointBarrierResult, *rpcError) {
	var none proto.CheckpointBarrierResult
	if !ValidHexID(p.WorkspaceID) {
		return none, invalidParams(fmt.Errorf("workspace_id %q is not a workspace id", p.WorkspaceID))
	}
	if p.TimeoutMS < 0 {
		return none, invalidParams(errors.New("timeout_ms must not be negative"))
	}
	timeout := defaultBarrierTimeout
	if p.TimeoutMS > 0 {
		timeout = time.Duration(min(p.TimeoutMS, maxBarrierTimeout.Milliseconds())) * time.Millisecond
	}
	start := time.Now()

	r.mu.Lock()
	c := r.captures[p.WorkspaceID]
	var pausedAt int64
	if c != nil {
		c.barriers.Add(1) // stop waits for it before it closes the store
		pausedAt = c.pausedAt.Load()
	} else {
		pausedAt = r.storedPause(ctx, p.WorkspaceID)
	}
	registered := slices.Contains(r.unreadable, p.WorkspaceID)
	for _, id := range r.roots {
		registered = registered || id == p.WorkspaceID
	}
	r.mu.Unlock()
	switch {
	case pausedAt > 0:
		if c != nil {
			c.barriers.Done()
		}
		return none, pausedError(p.WorkspaceID, pausedAt)
	case c == nil && registered:
		return none, internalError(errors.New("no capture runs for the workspace"))
	case c == nil:
		return none, invalidParams(fmt.Errorf("workspace_id %s is not registered", p.WorkspaceID))
	}
	defer c.barriers.Done()

	gaps, marksFailed := c.barrier(ctx, timeout)
	// Paused while it waited: its checkpoint would promise what the pause
	// ended.
	if at := c.pausedAt.Load(); at > 0 {
		return none, pausedError(p.WorkspaceID, at)
	}
	if c.ctx.Err() != nil {
		return none, internalError(errCaptureStopped)
	}
	rows := make([]store.Gap, 0, len(gaps))
	at := time.Now().UnixMilli()
	for _, g := range gaps {
		reason := "barrier_" + g.Reason
		if g.FSType != "" {
			reason += ":" + g.FSType
		}
		rows = append(rows, store.Gap{FromMS: at, ToMS: at, Scope: gapScope(g.Path), Reason: reason})
	}
	id, err := c.meta.AddCheckpoint(c.ctx, c.seq.Add(1), at, barrierReason, len(gaps) == 0, rows)
	if err != nil {
		c.noteStore(err)
		c.log.Error("barrier: cannot store the checkpoint", "err", err)
		return none, internalError(err)
	}
	// This barrier reported what had failed until now.
	c.markReported.Store(marksFailed)
	c.noteStore(nil)
	return proto.CheckpointBarrierResult{
		CheckpointID: id, BarrierOK: len(gaps) == 0, DurationMS: time.Since(start).Milliseconds(), Gaps: gaps,
	}, nil
}

// syncEvents returns a channel that is closed once every event the kernel
// has queued by now is handled.
func (c *wsCapture) syncEvents() <-chan struct{} {
	done := make(chan struct{})
	c.mu.Lock()
	if c.watcherFailed.Load() {
		c.mu.Unlock()
		close(done)
		return done
	}
	c.syncID++
	id := c.syncID
	c.syncs[id] = done
	c.mu.Unlock()
	c.watcher.Sync(id)
	return done
}

func (c *wsCapture) synced(id uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if done := c.syncs[id]; done != nil {
		delete(c.syncs, id)
		close(done)
	}
}

// endSyncs releases the barriers that wait for a drain that will not come.
func (c *wsCapture) endSyncs() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, done := range c.syncs {
		close(done)
	}
	clear(c.syncs)
}

// stopped reports whether changes are no longer seen: the watcher stopped
// or the root is gone.
func (c *wsCapture) stopped() bool { return c.rootGone.Load() || c.watcherFailed.Load() }

// barrier runs steps 1 to 4 of spec 2.2 within timeout and returns what is
// not covered, sorted by path, empty when everything is durable, and the
// marks that failed so far.
func (c *wsCapture) barrier(ctx context.Context, timeout time.Duration) ([]proto.BarrierGap, int64) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	defer context.AfterFunc(c.ctx, cancel)() // the capture stops
	gaps := map[proto.BarrierGap]bool{}
	wait := func() bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(barrierPoll):
			return true
		}
	}

	if c.stopped() {
		return []proto.BarrierGap{{Path: ".", Reason: proto.BarrierScanFailed}}, c.markReported.Load()
	}

	// Step 1: the events the OS delivered, and the scans of a start or a
	// scope change, which find what changed with no event.
	since := capture.CoarseNow()
	drained := false
	select {
	case <-c.syncEvents():
		drained = true
	case <-ctx.Done():
	}
	// Before the mark: the scan of a folder that gets its watch after this
	// was tracked, and is waited for.
	unwatched := c.watcher.UnwatchedDirs()
	if hook := c.reg.holdMark; hook != nil {
		hook()
	}
	// The mark is here, before the waits below, which can be long: losses
	// are tracked from it.
	mark, modes := c.sched.Begin(since)
	defer c.sched.End(mark)
	if hook := c.reg.holdMarked; hook != nil {
		hook()
	}
	caughtUp := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return !c.rescanPending && !c.rescanBusy
	}
	for drained && !c.stopped() && !caughtUp() && wait() {
	}
	rescanned := caughtUp()
	// And again: a new scope may have brought in folders without a watch.
	unwatched = append(unwatched, c.watcher.UnwatchedDirs()...)
	c.nudge()
	// The .git/ folders without a watch are walked now, not at the next
	// retry of the linker.
	for _, d := range c.links.darkNow() {
		c.links.add(d)
	}
	linked := c.links.target()
	c.unsupportedMounts(gaps)

	scanned := map[string]bool{}
	// covered says that d or a folder above it was scanned: the scan of
	// a folder covers what is below it, and names what it could not.
	covered := func(d string) bool {
		for ; !scanned[d]; d = path.Dir(d) {
			if d == "." {
				return false
			}
		}
		return true
	}
	marksUpTo := int64(-1) // not taken yet
	var owed capture.Owed
	var complete, broken, lost, pendingModes bool
	unscanned := false // a scan did not end in time
	for {
		// Step 2: the folders without a watch and in scan mode. A folder
		// may enter scan mode later for a change from before the mark.
		dirs := slices.Concat(unwatched, modes)
		unwatched = nil
		slices.Sort(dirs)
		dirs = slices.DeleteFunc(topmost(slices.Compact(dirs)), covered)
		for _, d := range dirs {
			scanned[d] = true
			unscanned = !c.barrierScan(ctx, d, gaps) || unscanned
		}

		// Steps 3 and 4: the reads, renames and markers.
		if err := c.commit.Flush(); err != nil {
			c.log.Warn("barrier: commit failed", "err", err)
		}
		owed = c.sched.Owed(mark)
		modes = owed.Modes
		pendingModes = slices.ContainsFunc(modes, func(d string) bool { return !covered(d) })
		if !owed.Work && marksUpTo < 0 {
			marksUpTo = c.seq.Load() // every note from before the mark is offered
		}
		stored := marksUpTo >= 0 && !c.marksOwed(marksUpTo)
		// A path the quota refused is not waited for: only the end of
		// the refusal stores it. It still makes the answer not OK.
		st := c.sched.Stats()
		unstored := st.StoreFailed > 0
		broken = c.writeFailed.Load() || c.diskFull.Load() || unstored || st.StoreFailedQuota > 0
		// Nothing left to wait for, unless an unstored path is retried.
		settled := drained && rescanned && !owed.Work && len(owed.Young) == 0 && len(dirs) == 0 && !pendingModes &&
			c.links.reached(linked) && stored
		if settled && c.sched.Late(mark) {
			// A file that replaced what was to be read may have its event
			// queued still.
			select {
			case <-c.syncEvents():
				continue
			case <-ctx.Done():
				settled = false
			}
		}
		lost = c.sched.Lost(mark)
		complete = settled && !broken && !lost
		if settled && !unstored || c.stopped() || !wait() {
			break
		}
	}

	if c.stopped() {
		return []proto.BarrierGap{{Path: ".", Reason: proto.BarrierScanFailed}}, c.markReported.Load()
	}
	if !complete {
		onlyYoung := drained && rescanned && !owed.Work && !lost && !pendingModes && !unscanned &&
			c.links.reached(linked) && marksUpTo >= 0 && !c.marksOwed(marksUpTo) && !broken
		for _, p := range owed.Young {
			gaps[proto.BarrierGap{Path: p, Reason: proto.BarrierYoung}] = true
		}
		if !onlyYoung || len(owed.Young) == 0 {
			gaps[proto.BarrierGap{Reason: proto.BarrierTimeout}] = true
		}
	}
	// A tombstone or missed marker that could not be stored, during this
	// barrier or before it and not reported yet.
	failed := c.markFailed.Load()
	if failed != c.markReported.Load() {
		gaps[proto.BarrierGap{Reason: proto.BarrierTimeout}] = true
	}
	for _, p := range c.sched.Denied() {
		gaps[proto.BarrierGap{Path: p, Reason: proto.BarrierPermissionDenied}] = true
	}

	out := make([]proto.BarrierGap, 0, len(gaps))
	for g := range gaps {
		out = append(out, g)
	}
	slices.SortFunc(out, func(a, b proto.BarrierGap) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), strings.Compare(a.Reason, b.Reason))
	})
	return out, failed
}

// barrierScan scans dir for a barrier and adds the gaps of what
// it could not scan. A scan that does not end in time goes on, and reports
// to the scheduler when it does. It reports whether the scan ended.
func (c *wsCapture) barrierScan(ctx context.Context, dir string, gaps map[proto.BarrierGap]bool) bool {
	if ctx.Err() != nil {
		gaps[proto.BarrierGap{Path: dir, Reason: proto.BarrierScanFailed}] = true
		return false
	}
	w := c.sched.BarrierScan(dir)
	scope := c.currentScope()
	type result struct {
		res capture.ScanResult
		err error
	}
	done := make(chan result, 1)
	c.barriers.Add(1)
	go func() {
		defer c.barriers.Done()
		var out result
		if fail := c.reg.failScan; fail != nil {
			out.err = fail(dir)
		}
		if out.err == nil {
			out.res, out.err = capture.Scan(c.root, scope, dir, c.table)
		}
		c.sched.Scanned(w, out.res, out.err)
		c.nudge()
		done <- out
	}()
	select {
	case <-ctx.Done():
		gaps[proto.BarrierGap{Path: dir, Reason: proto.BarrierScanFailed}] = true
		return false
	case out := <-done:
		switch {
		case errors.Is(out.err, fs.ErrPermission):
			gaps[proto.BarrierGap{Path: dir, Reason: proto.BarrierPermissionDenied}] = true
		case out.err != nil:
			c.log.Warn("barrier: scan failed", "path", dir, "err", out.err)
			gaps[proto.BarrierGap{Path: dir, Reason: proto.BarrierScanFailed}] = true
		}
		for _, u := range out.res.Unreadable {
			gaps[proto.BarrierGap{Path: u, Reason: proto.BarrierPermissionDenied}] = true
		}
	}
	return true
}

// marksOwed reports whether a tombstone or missed marker numbered up to
// seq is not stored yet.
func (c *wsCapture) marksOwed(seq int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for s := range c.owed {
		if s <= seq {
			return true
		}
	}
	return false
}

// unsupportedMounts reads the mount table again and adds a gap for each
// folder in scope that is the root of a mount of a refused type (spec 2.2
// and 6.3). Of nested ones only the topmost is named.
func (c *wsCapture) unsupportedMounts(gaps map[proto.BarrierGap]bool) {
	list, err := c.reg.readMounts()
	if err != nil {
		c.log.Warn("barrier: cannot read the mount table", "err", err)
		gaps[proto.BarrierGap{Path: ".", Reason: proto.BarrierScanFailed}] = true
		return
	}
	if m, ok := mounts.For(list, c.root); !ok || m.Class() != mounts.Supported {
		gaps[proto.BarrierGap{Path: ".", Reason: proto.BarrierUnsupportedFilesystem, FSType: m.Type}] = true
		return
	}
	c.mu.Lock()
	scope, protectGitDir := c.scope, c.protectGitDir
	c.mu.Unlock()
	refused := map[string]string{} // folder to filesystem type
	for _, m := range list {
		dir := filepath.Clean(m.Dir)
		rel, ok := strings.CutPrefix(dir, strings.TrimSuffix(c.root, "/")+"/")
		if !ok || scope.Decide(rel, true).Class != capture.InScope || !protectGitDir && inGitDir(rel) {
			continue
		}
		if top, ok := mounts.For(list, dir); ok && top.Class() != mounts.Supported {
			refused[rel] = top.Type
		}
	}
next:
	for rel, typ := range refused {
		for p := path.Dir(rel); p != "."; p = path.Dir(p) {
			if _, ok := refused[p]; ok {
				continue next
			}
		}
		gaps[proto.BarrierGap{Path: rel, Reason: proto.BarrierUnsupportedFilesystem, FSType: typ}] = true
	}
}
