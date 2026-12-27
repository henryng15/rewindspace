package daemon

// The restore's own writes (T1.4.5, spec section 4.3, phase 1 section
// 5.7.10): the capture ignores the temporary files of the restore being
// applied, and records a version that holds what the restore wrote at its
// path as the restore's (store.Version.RestoreID), so it joins the
// restore's action instead of another source's. A version that differs
// from it is captured as usual: it is someone else's change. These claims
// last only as long as the restore: an item it skipped or never reached
// loses its claim at once, and the rest once the capture has caught up
// after the restore's end.

import (
	"bytes"
	"context"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/restore"
	"github.com/henryng15/rewindspace/internal/store"
)

// restoreCatchUp bounds the catch-up after a restore ended: past it, the
// restore's claims and temporary-file filter end anyway. restorePoll is
// how often the catch-up looks again.
// Tests shorten restoreCatchUp.
var restoreCatchUp = time.Minute

const restorePoll = 20 * time.Millisecond

// restoreWrites is what the capture knows of the restores' writes. The
// restores of a workspace run one at a time (section 5.7.8).
type restoreWrites struct {
	mu sync.Mutex
	// paths holds, by path, the state a restore writes there.
	paths map[string]*restoreWrite
	// gen numbers the registrations: each Begin or Restart in this run,
	// and each restore daemon start resumed or rolled back.
	gen int64
	// id is the restore being applied, registered as applyGen, items its
	// paths in plan order and marked how many of them are written; dirs
	// are the folders of its items, where its temporary files are.
	id       int64
	applyGen int64
	items    []string
	marked   int
	dirs     map[string]bool
	// ended are the registrations of restores that ended: their claims
	// and temporary-file filter go once the capture has caught up.
	ended []int64
	// wake tells restoreEnder that a restore ended.
	wake chan struct{}
}

// restoreWrite is the state restore id, registered as gen, writes at a
// path.
type restoreWrite struct {
	id, gen int64
	target  restore.State
	// written is the workspace seq once the restore had written the path,
	// math.MaxInt64 before: a version with a higher seq was read after
	// that, so one that differs from target is another writer's change
	// and ends the claim. One with a lower seq may have read what was
	// there before.
	written int64
}

// restoreApplies tells the capture that restore id, with the items of its
// plan, is applied: from the item done on, nothing is written yet. It
// replaces what the capture knew of earlier restores.
func (c *wsCapture) restoreApplies(id int64, items []restore.Item, done int) {
	rw := &c.ownWrites
	now := c.seq.Load()
	rw.mu.Lock()
	defer rw.mu.Unlock()
	rw.gen++
	rw.paths = map[string]*restoreWrite{}
	rw.id, rw.applyGen, rw.items, rw.marked, rw.dirs = id, rw.gen, make([]string, len(items)), done, map[string]bool{}
	for i, it := range items {
		w := &restoreWrite{id: id, gen: rw.gen, target: targetOf(it), written: math.MaxInt64}
		if i < done {
			w.written = now
		}
		rw.paths[it.Path] = w
		rw.items[i] = it.Path
		rw.dirs[path.Dir(it.Path)] = true
	}
}

// restoreWrote tells the capture that restore id wrote its items before
// item end: the batches up to there are over.
func (c *wsCapture) restoreWrote(id int64, end int) {
	rw := &c.ownWrites
	now := c.seq.Load()
	rw.mu.Lock()
	defer rw.mu.Unlock()
	rw.wrote(id, end, now)
}

func (rw *restoreWrites) wrote(id int64, end int, now int64) {
	if id != rw.id {
		return
	}
	for ; rw.marked < min(end, len(rw.items)); rw.marked++ {
		if w := rw.paths[rw.items[rw.marked]]; w != nil && w.gen == rw.applyGen {
			w.written = now
		}
	}
}

// restoreFailed tells the capture that restore id stopped in the batch
// that ends at item end: the items from end on were never written, so
// their claims end now (a resume registers them again), and the others
// once the capture has caught up.
func (c *wsCapture) restoreFailed(id int64, end int) {
	rw := &c.ownWrites
	now := c.seq.Load()
	rw.mu.Lock()
	defer rw.mu.Unlock()
	if id != rw.id {
		return
	}
	rw.wrote(id, end, now)
	for _, p := range rw.items[min(end, len(rw.items)):] {
		if w := rw.paths[p]; w != nil && w.gen == rw.applyGen {
			delete(rw.paths, p)
		}
	}
	rw.end(rw.applyGen)
}

// restoreEnded tells the capture that restore id ended: its claims go
// once the capture has caught up.
func (c *wsCapture) restoreEnded(id int64) {
	rw := &c.ownWrites
	rw.mu.Lock()
	defer rw.mu.Unlock()
	if id == rw.id {
		rw.end(rw.applyGen)
	}
}

// restoreSkipped tells the capture that restore id skipped the item at
// rel: it wrote nothing there, so its claim ends now.
func (c *wsCapture) restoreSkipped(id int64, rel string) {
	rw := &c.ownWrites
	rw.mu.Lock()
	defer rw.mu.Unlock()
	if w := rw.paths[rel]; w != nil && w.id == id {
		delete(rw.paths, rel)
	}
}

// restoreRecovered tells the capture, before it starts, that daemon start
// left the paths of restore id in the states of targets, by path: the
// reconcile scan of the start finds them. Their claims go once the
// capture has caught up.
func (c *wsCapture) restoreRecovered(id int64, targets map[string]restore.State) {
	rw := &c.ownWrites
	now := c.seq.Load()
	rw.mu.Lock()
	defer rw.mu.Unlock()
	if rw.paths == nil {
		rw.paths = map[string]*restoreWrite{}
	}
	rw.gen++
	for p, st := range targets {
		rw.paths[p] = &restoreWrite{id: id, gen: rw.gen, target: st, written: now}
	}
	rw.end(rw.gen)
}

// end queues the end of registration gen for restoreEnder.
func (rw *restoreWrites) end(gen int64) {
	rw.ended = append(rw.ended, gen)
	select {
	case rw.wake <- struct{}{}:
	default:
	}
}

// restoreEnder drops the claims and the temporary-file filter of the
// restores that ended, once the capture has caught up with every change
// before their end (catchUp), or after restoreCatchUp. It runs until the
// capture stops.
func (c *wsCapture) restoreEnder() {
	defer c.wg.Done()
	rw := &c.ownWrites
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-rw.wake:
		}
		rw.mu.Lock()
		gens := rw.ended
		rw.ended = nil
		var dirs []string // the folders of the paths they still claim
		for p, w := range rw.paths {
			if slices.Contains(gens, w.gen) {
				dirs = append(dirs, path.Dir(p))
			}
		}
		rw.mu.Unlock()
		if !c.catchUp(dirs) {
			if c.ctx.Err() != nil {
				return
			}
			c.log.Warn("restore: the capture did not catch up after a restore ended; its claims end anyway", "waited", restoreCatchUp)
		}
		rw.mu.Lock()
		for p, w := range rw.paths {
			if slices.Contains(gens, w.gen) {
				delete(rw.paths, p)
			}
		}
		if slices.Contains(gens, rw.applyGen) {
			rw.id, rw.items, rw.marked, rw.dirs = 0, nil, 0, nil
		}
		rw.mu.Unlock()
	}
}

// catchUp waits, for at most restoreCatchUp, until the capture has caught
// up with every change before the call in the folders dirs, where the
// restores that ended wrote: the events queued by then are handled, the
// folders without a watch above dirs are scanned, and no read, rename,
// scan or marker of a change from before is owed. Unlike a barrier (spec
// 2.2) it waits only for what tells whose a version is: a path the quota
// refused, a write to the store that failed, a marker not stored or not
// reported, a second read (the first read stored the version) and a
// folder in scan mode that holds none of dirs do not hold it, and the
// ingest reads stay paced. It reports whether it caught up, or no change
// is seen any more.
func (c *wsCapture) catchUp(dirs []string) bool {
	c.barrierMu.Lock()
	if c.ctx.Err() != nil {
		c.barrierMu.Unlock()
		return false
	}
	c.barriers.Add(1) // stop waits for it before it closes the watcher
	c.barrierMu.Unlock()
	defer c.barriers.Done()
	ctx, cancel := context.WithTimeout(c.ctx, restoreCatchUp)
	defer cancel()
	if c.stopped() {
		return true
	}
	since := capture.CoarseNow()
	select {
	case <-c.syncEvents():
	case <-ctx.Done():
		return false
	}
	c.scanUnwatched(dirs)
	if hook := c.reg.holdMark; hook != nil {
		hook()
	}
	mark, _ := c.sched.Begin(since)
	defer c.sched.End(mark)
	c.nudge()
	marksUpTo := int64(-1) // not taken yet
	for {
		if c.stopped() {
			return true
		}
		c.mu.Lock()
		rescanning := c.rescanPending || c.rescanBusy
		c.mu.Unlock()
		owed := c.sched.Owed(mark)
		if !owed.Work && marksUpTo < 0 {
			marksUpTo = c.seq.Load() // every note from before the mark is offered
		}
		modes := slices.ContainsFunc(owed.Modes, func(m string) bool {
			return slices.ContainsFunc(dirs, func(d string) bool { return inDir(d, m) })
		})
		if !rescanning && !owed.Work && !modes && marksUpTo >= 0 && !c.marksOwed(marksUpTo) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(restorePoll):
		}
	}
}

// scanUnwatched scans the topmost folders without a watch that hold one of
// dirs, as UnwatchedLoop.Tick does every 30 s: a write there reports no
// event, and what the scan finds is owed to the catch-up.
func (c *wsCapture) scanUnwatched(dirs []string) {
	unwatched := c.watcher.UnwatchedDirs()
	slices.Sort(unwatched)
	scope := c.currentScope()
	for _, u := range topmost(slices.Compact(unwatched)) {
		if !slices.ContainsFunc(dirs, func(d string) bool { return inDir(d, u) }) {
			continue
		}
		c.sched.Expose(u)
		w := c.sched.TrackScanAt(u, 1)
		res, err := capture.Scan(c.root, scope, u, c.table)
		c.sched.Scanned(w, res, err)
	}
	c.nudge()
}

// inDir reports whether folder d is dir or below it.
func inDir(d, dir string) bool {
	return dir == "." || d == dir || strings.HasPrefix(d, dir+"/")
}

// restoreTemp reports whether rel is a temporary file of the restore being
// applied: a name that starts with a dot and ends in .rws-tmp-<id> in a
// folder of its items, as the apply engine names them.
func (c *wsCapture) restoreTemp(rel string) bool {
	rw := &c.ownWrites
	rw.mu.Lock()
	defer rw.mu.Unlock()
	if rw.id == 0 || !rw.dirs[path.Dir(rel)] {
		return false
	}
	base := path.Base(rel)
	return strings.HasPrefix(base, ".") && strings.HasSuffix(base, ".rws-tmp-"+strconv.FormatInt(rw.id, 10))
}

// restoreOf returns the restore whose write w, the version of rel with
// seq, stores, and sets it as the version's restore id; 0 when it is no
// restore's. A version that differs from the restore's write and was read
// after it ends the restore's claim on rel.
func (c *wsCapture) restoreOf(rel string, seq int64, w *store.Write) int64 {
	rw := &c.ownWrites
	rw.mu.Lock()
	defer rw.mu.Unlock()
	e := rw.paths[rel]
	if e == nil {
		return 0
	}
	var st restore.State
	known := true
	switch w.Version.Kind {
	case store.VersionTombstone:
		st.Absent = true
	case store.VersionContent, store.VersionSymlink:
		st.Symlink = w.Version.Kind == store.VersionSymlink
		switch {
		case w.Object != nil:
			st.Object = *w.Object
		case e.target.Symlink == st.Symlink:
			id, err := c.objs.ObjectID(bytes.NewReader(w.Content))
			st.Object, known = id, err == nil
		}
	default: // a missed marker holds no state
		known = false
	}
	if known && st == e.target {
		w.Version.RestoreID.Int64, w.Version.RestoreID.Valid = e.id, true
		return e.id
	}
	if seq > e.written {
		delete(rw.paths, rel)
	}
	return 0
}

// targetOf is the state item it restores.
func targetOf(it restore.Item) restore.State {
	if it.Target == nil {
		return restore.State{Absent: true}
	}
	return restore.State{Symlink: it.Target.Symlink, Object: it.Target.Object}
}
