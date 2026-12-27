package daemon

// The protection summary of timeline.list (P1-FR-41, T1.4.6) reads the
// history of every path of an action, so a page with a wide action (a git
// checkout of 20k files) takes about 400 ms even in one pass. So
// timeline.list gives only the kept summaries of closed actions, leaves
// the others out (not known yet) and computes them in the background for
// the next call (BenchmarkTimelineList100k, P1-NFR-11).

import (
	"context"
	"sync"
	"time"

	"github.com/henryng15/rewindspace/internal/restore"
	"github.com/henryng15/rewindspace/internal/store"
)

// summaryCacheMax is how many summaries a workspace keeps: past it, the
// cache of the workspace starts again.
const summaryCacheMax = 100_000

// summaryCache keeps the protection summary of closed actions, per
// workspace. A GC that removed versions and a purge drop the entries of
// the workspace (drop); the entries also hold only for one stamp of what
// else the rule reads: the capture's CompleteSince, the retention and the
// gaps. The store is read again for an action whose versions cross the
// retention cutoff between the time an entry was made and now.
type summaryCache struct {
	mu      sync.Mutex
	ws      map[string]*wsSummaries
	filling map[string]bool // a fill of the workspace runs (fillSummaries)
}

type wsSummaries struct {
	gen     uint64 // counts the drops of the workspace
	stamp   summaryStamp
	entries map[int64]summaryEntry
}

// summaryStamp is what the restorable rule reads besides the action's
// own history.
type summaryStamp struct {
	since, retentionDays            int64
	gaps, lastGap, gapEnds, gapFrom int64
}

type summaryEntry struct {
	n        int64
	cutoffMS int64 // the retention cutoff when it was made
	// resumed is the resumed_seq of an action taken while paused when it
	// was made: setting it adds the missed_version check.
	resumed int64
	// minMS and maxMS bound the capture times of the action's versions.
	minMS, maxMS int64
}

// stamp reads the stamp of meta, since being the capture's CompleteSince.
func stampOf(ctx context.Context, meta *store.Meta, since int64) (summaryStamp, error) {
	s, err := meta.Settings(ctx)
	if err != nil {
		return summaryStamp{}, err
	}
	gaps, err := meta.Gaps(ctx)
	if err != nil {
		return summaryStamp{}, err
	}
	st := summaryStamp{since: since, retentionDays: s.RetentionDays, gaps: int64(len(gaps))}
	for _, g := range gaps {
		st.lastGap = max(st.lastGap, g.ID)
		st.gapEnds += g.ToMS
		st.gapFrom += g.FromMS
	}
	return st, nil
}

// cutoffMS is the retention cutoff of the stamp now: a version older
// than it may be removed (section 5.8).
func (st summaryStamp) cutoffMS() int64 {
	return time.Now().Add(-time.Duration(st.retentionDays) * 24 * time.Hour).UnixMilli()
}

// get returns the summary of the closed action a of workspace ws kept
// under st, and the generation of ws to give put.
func (c *summaryCache) get(ws string, st summaryStamp, a store.TimelineAction) (n int64, gen uint64, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.ws[ws]
	if w == nil {
		return 0, 0, false
	}
	if w.stamp != st {
		return 0, w.gen, false
	}
	e, ok := w.entries[a.ID]
	if !ok || e.resumed != a.ResumedSeq {
		return 0, w.gen, false
	}
	// The rule compares the capture time of the first version of each path
	// in the action with the cutoff: it gives the same answer while the
	// cutoff stays on one side of the capture times of all its versions.
	if cut := st.cutoffMS(); cut > e.minMS && e.cutoffMS <= e.maxMS {
		return 0, w.gen, false
	}
	return e.n, w.gen, true
}

// put keeps n, computed under st with the retention cutoff cutoffMS, as the
// summary of the closed action a of ws, whose versions were captured from
// minMS to maxMS, unless ws was dropped since gen.
func (c *summaryCache) put(ws string, gen uint64, st summaryStamp, a store.TimelineAction, n, cutoffMS, minMS, maxMS int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ws == nil {
		c.ws = map[string]*wsSummaries{}
	}
	w := c.ws[ws]
	if w == nil {
		w = &wsSummaries{}
		c.ws[ws] = w
	}
	if w.gen != gen {
		return
	}
	if w.entries == nil || w.stamp != st || len(w.entries) >= summaryCacheMax {
		w.stamp, w.entries = st, map[int64]summaryEntry{}
	}
	w.entries[a.ID] = summaryEntry{n: n, cutoffMS: cutoffMS, resumed: a.ResumedSeq, minMS: minMS, maxMS: maxMS}
}

// drop forgets the summaries of ws: its history changed.
func (c *summaryCache) drop(ws string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ws == nil {
		c.ws = map[string]*wsSummaries{}
	}
	w := c.ws[ws]
	if w == nil {
		w = &wsSummaries{}
		c.ws[ws] = w
	}
	w.gen++
	w.entries = nil
}

// page returns the protection summary of each action of page, in order
// (P1-FR-41): how many of its paths an undo can restore, by the rule of
// action.get. A closed action gets its kept summary, or nil (not known
// yet) and is listed in missing, for fillSummaries. An open action is
// computed at once: the timeline writer stores an action once it closes,
// so the only open ones are checkpoints, with no versions. An action taken
// while paused is closed (its ended_seq is its started_seq) and counted by
// the rule of its undo (Planner.PausedRestorable). gen is the generation
// of ws to give fillSummaries.
func (c *summaryCache) page(ctx context.Context, meta *store.Meta, ws string, st summaryStamp, page []store.TimelineAction) (counts []*int64, missing []store.TimelineAction, gen uint64, err error) {
	counts = make([]*int64, len(page))
	var open []int // indexes in page
	for i, a := range page {
		if a.EndedSeq == 0 {
			open = append(open, i)
			continue
		}
		n, g, ok := c.get(ws, st, a)
		gen = g
		if ok {
			counts[i] = &n
		} else {
			missing = append(missing, a)
		}
	}
	if len(open) == 0 {
		return counts, missing, gen, nil
	}
	actions := make([]store.TimelineAction, len(open))
	for k, i := range open {
		actions[k] = page[i]
	}
	ns, err := computeSummaries(ctx, meta, st, actions)
	if err != nil {
		return nil, nil, 0, err
	}
	for k, i := range open {
		counts[i] = &ns[k].n
	}
	return counts, missing, gen, nil
}

// computed is the protection summary of an action and the bounds of the
// capture times its rule compares with the retention cutoff.
type computed struct {
	n, minMS, maxMS int64
}

// computeSummaries computes the protection summary of each action of
// actions in one pass over the store (Planner.RestorableMany), and of
// each action taken while paused by the rule of its undo
// (Planner.PausedRestorable).
func computeSummaries(ctx context.Context, meta *store.Meta, st summaryStamp, actions []store.TimelineAction) ([]computed, error) {
	pl := &restore.Planner{Meta: meta, CompleteSince: st.since}
	out := make([]computed, len(actions))
	var ids []int64
	var idx []int // indexes in actions of ids
	for k, a := range actions {
		if !a.PausedRow {
			ids, idx = append(ids, a.ID), append(idx, k)
			continue
		}
		files, err := meta.PausedFiles(ctx, a.ID, a.StartedSeq)
		if err != nil {
			return nil, err
		}
		paths := make([]string, len(files))
		for i, f := range files {
			paths[i] = f.Path
		}
		entries, minMS, maxMS, err := pl.PausedRestorable(ctx, pausedOf(a, paths))
		if err != nil {
			return nil, err
		}
		out[k].minMS, out[k].maxMS = minMS, maxMS
		for _, e := range entries {
			if e.Reason == "" {
				out[k].n++
			}
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	versions, err := meta.ActionsVersionIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	groups := make([][]int64, len(ids))
	for k, id := range ids {
		groups[k] = versions[id].IDs
	}
	entries, err := pl.RestorableMany(ctx, groups)
	if err != nil {
		return nil, err
	}
	for j, id := range ids {
		k := idx[j]
		out[k].minMS, out[k].maxMS = versions[id].MinMS, versions[id].MaxMS
		for _, e := range entries[j] {
			if e.Reason == "" {
				out[k].n++
			}
		}
	}
	return out, nil
}

// startFill reports whether a fill of ws may start: one runs at a time
// per workspace.
func (c *summaryCache) startFill(ws string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.filling[ws] {
		return false
	}
	if c.filling == nil {
		c.filling = map[string]bool{}
	}
	c.filling[ws] = true
	return true
}

func (c *summaryCache) endFill(ws string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.filling, ws)
}

// fillSummaries computes, in the background, the summaries of the closed
// actions of workspace ws that timeline.list left unknown, and keeps
// them for the next call, unless ws was dropped since gen. It opens its
// own handle on the store; the registry's stop waits for it (r.fills).
func (r *registry) fillSummaries(ws string, st summaryStamp, gen uint64, actions []store.TimelineAction) {
	if len(actions) == 0 || !r.summaries.startFill(ws) {
		return
	}
	r.fills.Add(1)
	go func() {
		defer r.fills.Done()
		defer r.summaries.endFill(ws)
		ctx := r.fillCtx
		if r.holdFill != nil {
			r.holdFill(ctx)
		}
		r.mu.Lock()
		meta, rerr := r.openReadable(ctx, ws)
		r.mu.Unlock()
		if rerr != nil {
			r.log.Warn("cannot compute the protection summaries", "workspace_id", ws, "err", rerr.Message)
			return
		}
		defer meta.Close()
		cut := st.cutoffMS()
		ns, err := computeSummaries(ctx, meta, st, actions)
		if err != nil {
			r.log.Warn("cannot compute the protection summaries", "workspace_id", ws, "err", err)
			return
		}
		for k, a := range actions {
			r.summaries.put(ws, gen, st, a, ns[k].n, cut, ns[k].minMS, ns[k].maxMS)
		}
	}()
}
