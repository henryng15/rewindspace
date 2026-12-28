package daemon

// This file is the timeline writer (T1.3.7, docs/phases/
// phase-1-workspace-protection.md section 5.6, "Timeline writer"): per
// workspace it finds the Git operations in the watcher's events
// (capture.GitDetector), reads the terminal commands and editor saves of
// the events rows (T1.3.1), groups the durable versions into actions with
// store.Group, and writes each action once its window has closed, with its
// label encrypted (store.LabelCipher).

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

const (
	// timelineTick is how often the writer looks for closed actions.
	timelineTick = 250 * time.Millisecond
	// timelineSettle is how long after a change it may still reach the
	// writer although it is not waiting to be read: a tombstone or a
	// version between its commit and its handover.
	timelineSettle = time.Second
	// timelineMaxHold bounds how long a change waiting to be read holds
	// back the actions it could join: the lagStuck of the lag warning
	// (capture_slow). A file that changes all the time (a log written
	// every 100 ms) is never quiet enough to be read and must not hold
	// the timeline for good.
	timelineMaxHold = 10 * time.Second
	// timelineCommandMaxOpen bounds how long a terminal command whose end
	// never comes holds the changes from its start, and so how far before
	// the oldest version in no action a start reads the events rows again.
	timelineCommandMaxOpen = 10 * time.Minute
	// timelineSaveWindow is how far a save row may lie from the change
	// time of a version, before or after, to make it an editor save.
	// VS Code reports a save once it has written the file, and the change
	// time is when the watcher's event was received, later when its queue
	// is behind.
	timelineSaveWindow = time.Second
	// timelineCommandMemory is how long the id of an ended command is
	// kept, so that its rows stored again (a call the extension sent
	// twice) do not start it again.
	timelineCommandMemory = time.Hour
	// timelineEventsPage is how many events rows one read takes.
	timelineEventsPage = 500
)

// timelineWriter groups the versions of one workspace into actions and
// writes them. Its methods are safe for concurrent use.
type timelineWriter struct {
	meta    *store.Meta
	labels  *store.LabelCipher
	payload *store.PayloadCipher
	log     *slog.Logger

	// Only write uses these, and its calls do not overlap.
	//
	// afterID is the last events row read. commands are the terminal
	// commands of the rows, by command id, and saves the times of the
	// saves of each path.
	afterID  int64
	commands map[string]*store.Command
	saves    map[string][]int64

	mu  sync.Mutex
	git *capture.GitDetector
	// ops are the Git operations reported and still able to hold a
	// change of pending.
	ops []store.GitOp
	// pending are the durable versions that no written action holds.
	pending []store.Change

	// The risky action detector (risky.go): notify is nil when it is off.
	// Only write uses riskRoot, wsID, notify, limits, since and checks.
	// since gives the capture's CompleteSince to the plan builders'
	// count of restorable files (restorable); nil is 0.
	// scanDeletes are the versions of pending that a reconcile scan
	// deleted, which count although NoEvent (scanDelete); it is guarded
	// by mu.
	riskRoot, wsID string
	notify         func(proto.ActionRiskyParams)
	limits         func() riskLimits
	since          func() int64
	checks         []*riskCheck
	scanDeletes    map[int64]bool
	// paused says the writer is a paused workspace's (newPausedWriter):
	// pending holds the changes the watcher reported, under ids of their
	// own (lastID, pausedPaths), and each closed action is written as a
	// paused row at pausedSeq, the seq after the last one stored before
	// the pause (T1.3.8).
	// cookies maps the cookie of a move away to the id of its change;
	// pausedScope says which paths count (inScope). lastID, pausedPaths,
	// cookies and pausedScope are guarded by mu; only write uses
	// pausedIDs, the row of each change written in its round.
	paused      bool
	pausedSeq   int64
	pausedIDs   map[int64]int64
	lastID      int64
	pausedPaths map[int64]pausedChange
	cookies     map[uint32]int64
	pausedScope func(rel string) bool
}

// newTimelineWriter returns the writer of the workspace at root, whose
// database is meta, starting at now: with the versions pending that are in
// no action yet, those a daemon that stopped did not group. It reads the
// events rows from the first one at most timelineCommandMaxOpen before the
// oldest of them (or before now), so that a command still running when
// they changed is read again from its start.
func newTimelineWriter(ctx context.Context, root string, meta *store.Meta, labels *store.LabelCipher, payload *store.PayloadCipher, log *slog.Logger, now time.Time) (*timelineWriter, error) {
	pending, err := meta.Ungrouped(ctx)
	if err != nil {
		return nil, err
	}
	from := now.UnixMilli()
	for _, c := range pending {
		from = min(from, c.AtMS)
	}
	afterID, err := meta.EventIDBefore(ctx, 0, from-timelineCommandMaxOpen.Milliseconds())
	if err != nil {
		return nil, err
	}
	return &timelineWriter{meta: meta, labels: labels, payload: payload, log: log, afterID: afterID,
		commands: map[string]*store.Command{}, saves: map[string][]int64{},
		git: capture.NewGitDetector(root), pending: pending}, nil
}

// readEvents reads the events rows stored since the last read. A row whose
// payload does not open is skipped and logged.
func (w *timelineWriter) readEvents(ctx context.Context) error {
	limit := timelineEventsPage
	for {
		rows, err := w.meta.Events(ctx, w.payload, w.afterID, limit)
		if errors.Is(err, store.ErrPayloadMalformed) || errors.Is(err, store.ErrPayloadAuth) {
			if limit > 1 {
				limit = 1 // read the rows before the bad one
				continue
			}
			before, ferr := w.meta.EventIDBefore(ctx, w.afterID, math.MinInt64)
			if ferr != nil {
				return ferr
			}
			w.afterID = before + 1
			w.log.Warn("skipping an events row whose payload does not open", "id", w.afterID, "err", err)
			limit = timelineEventsPage
			continue
		}
		if err != nil {
			return err
		}
		for _, e := range rows {
			w.take(e)
			w.afterID = e.ID
		}
		if len(rows) < limit {
			return nil
		}
		limit = timelineEventsPage
	}
}

// take takes one events row. A terminal command is sent at its start and
// at its end, both rows with its id, and a call sent again stores its rows
// again: the first row of an id starts the command, and the first row with
// an end ends it, with that row's line and folder (VS Code may correct the
// line by the end); any other row of the id changes nothing. A command can
// arrive as its end row only: a dropped start, a command that began before
// the extension, or one whose line was empty at its start (T1.3.10). Git
// rows from VS Code are not used: the Git op detector sees the workspace's
// own .git.
func (w *timelineWriter) take(e store.Event) {
	d := e.Data
	switch e.Source {
	case store.SourceTerminal:
		row := store.Command{StartMS: d.StartMS, EndMS: d.EndMS, Line: d.Line, Cwd: d.Cwd}
		if c, ok := w.commands[d.CommandID]; !ok {
			w.commands[d.CommandID] = &row
		} else if c.EndMS == 0 && d.EndMS != 0 {
			*c = row
		}
	case store.SourceEditor:
		w.saves[d.Path] = append(w.saves[d.Path], e.AtMS)
	}
}

// signals returns the terminal commands to group by at now, by start, a
// command still running timelineCommandMaxOpen after its start cut there,
// and marks the editor saves among changes.
func (w *timelineWriter) signals(now time.Time, changes []store.Change) []store.Command {
	maxOpen := timelineCommandMaxOpen.Milliseconds()
	var cmds []store.Command
	for _, id := range slices.Sorted(maps.Keys(w.commands)) {
		c := w.commands[id]
		if c.EndMS == 0 && now.UnixMilli()-c.StartMS > maxOpen {
			c.EndMS = c.StartMS + maxOpen
		}
		cmds = append(cmds, *c)
	}
	slices.SortStableFunc(cmds, func(a, b store.Command) int { return cmp.Compare(a.StartMS, b.StartMS) })
	window := timelineSaveWindow.Milliseconds()
	for i, c := range changes {
		changes[i].EditorSave = slices.ContainsFunc(w.saves[c.Path], func(at int64) bool {
			return c.AtMS-window <= at && at <= c.AtMS+window
		})
	}
	return cmds
}

// prune forgets the saves and the commands that no change at or after
// floor can match.
func (w *timelineWriter) prune(floor int64) {
	window := timelineSaveWindow.Milliseconds()
	for p, times := range w.saves {
		if times = slices.DeleteFunc(times, func(at int64) bool { return at+window < floor }); len(times) == 0 {
			delete(w.saves, p)
		} else {
			w.saves[p] = times
		}
	}
	maps.DeleteFunc(w.commands, func(_ string, c *store.Command) bool {
		return c.EndMS != 0 && c.EndMS < floor-timelineCommandMemory.Milliseconds()
	})
}

// event takes a watcher event received at at, in the order received.
func (w *timelineWriter) event(ev capture.Event, at time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.git.Event(ev, at)
}

// add takes a durable version. c.AtMS is when the file changed: the time
// of the last event the read covers.
func (w *timelineWriter) add(c store.Change) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pending = append(w.pending, c)
}

// write groups the pending versions and writes the actions whose windows
// closed by now: the actions no change still to come can join. Every
// change before the horizon is known: now less timelineSettle, held back
// to the first change of a Git run still open, which may become an
// operation and claim the changes from its start, and to unread, the
// oldest change still waiting to be read (ok says there is one), for at
// most timelineMaxHold. It first reads the events rows stored since its
// last call. final writes every action, open ones included: the capture
// stops, so their windows end here. A write that fails keeps its versions
// pending, to be written by a later call. Then it checks the actions for
// risk (checkRisk). A paused writer writes its closed actions as paused
// rows with their paths and no version (writePaused). Calls of write must
// not overlap.
func (w *timelineWriter) write(ctx context.Context, now time.Time, unread time.Time, ok bool, final bool) error {
	if err := w.readEvents(ctx); err != nil {
		return err
	}
	w.mu.Lock()
	horizon := int64(math.MaxInt64)
	if final {
		w.ops = append(w.ops, w.git.Ops(now.Add(100*365*24*time.Hour))...)
	} else {
		w.ops = append(w.ops, w.git.Ops(now)...)
		h := now.Add(-timelineSettle)
		if first, open := w.git.Pending(); open && first.Before(h) {
			h = first
		}
		if hold := later(unread, now.Add(-timelineMaxHold)); ok && hold.Before(h) {
			h = hold
		}
		horizon = h.UnixMilli()
	}
	// Grouped without the lock, so the watcher's events do not wait.
	pending, ops := slices.Clone(w.pending), slices.Clone(w.ops)
	paths := maps.Clone(w.pausedPaths)
	if !w.paused {
		paths = make(map[int64]pausedChange, len(pending))
	}
	found := map[int64]bool{}
	for _, c := range pending {
		if c.NoEvent && !w.scanDeletes[c.VersionID] {
			found[c.VersionID] = true
		}
		if !w.paused {
			paths[c.VersionID] = pausedChange{path: c.Path}
		}
	}
	w.mu.Unlock()
	commands := w.signals(now, pending)

	var closed []store.Action
	groups := store.Group(pending, ops, commands)
	for _, a := range groups {
		if a.ClosesAtMS <= horizon {
			closed = append(closed, a)
		}
	}

	if len(closed) > 0 {
		var err error
		if w.paused {
			err = w.writePaused(ctx, closed, paths)
		} else {
			err = w.meta.AddActions(ctx, w.labels, closed)
		}
		if err != nil {
			return err
		}
	}
	w.checkRisk(ctx, now, groups, horizon, paths, found)
	w.pausedIDs = nil

	w.mu.Lock()
	defer w.mu.Unlock()
	done := map[int64]bool{}
	for _, a := range closed {
		for _, id := range a.VersionIDs {
			done[id] = true
		}
	}
	w.pending = slices.DeleteFunc(w.pending, func(c store.Change) bool { return done[c.VersionID] })
	maps.DeleteFunc(w.scanDeletes, func(id int64, _ bool) bool { return done[id] })
	if w.paused {
		w.forgetPaused(done)
	}
	// An operation whose window closed before the horizon holds no change
	// to come, and none pending once its action is written.
	w.ops = slices.DeleteFunc(w.ops, func(op store.GitOp) bool {
		end := op.LastMS + int64(time.Second/time.Millisecond)
		return end < horizon && !slices.ContainsFunc(w.pending, func(c store.Change) bool {
			return op.FirstMS <= c.AtMS && c.AtMS <= end
		})
	})
	// The changes to come are at or after the horizon.
	floor := horizon
	for _, c := range w.pending {
		floor = min(floor, c.AtMS)
	}
	w.prune(floor)
	return nil
}

// later returns the later of a and b.
func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// changedAt is when the file of w changed: the time of the last event its
// read covers, or at when the work item carries none.
func changedAt(w capture.Work, at time.Time) int64 {
	if !w.LastEvent.IsZero() {
		return w.LastEvent.UnixMilli()
	}
	return at.UnixMilli()
}

// timelineLoop writes the actions that closed, every timelineTick, until
// the capture stops. The stop writes the rest (stop).
func (c *wsCapture) timelineLoop() {
	defer c.wg.Done()
	t := time.NewTicker(timelineTick)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
			c.writeTimeline(false)
		}
	}
}

// writeTimeline writes the actions closed now, or with final all of them.
func (c *wsCapture) writeTimeline(final bool) {
	// In this order: Offer adds to owed before the scheduler forgets the
	// note, and a mark leaves owed only once the timeline has its version.
	unread, ok := c.sched.OldestUnread()
	if at, owed := c.oldestOwed(); owed && (!ok || at.Before(unread)) {
		unread, ok = at, true
	}
	if err := c.timeline.write(context.Background(), time.Now(), unread, ok, final); err != nil {
		c.log.Error("writing the timeline failed", "err", err)
	}
}

// noEvent reports that no event of its own reported the change w stores:
// a scan other than one a folder event asked for (the reconcile scan of
// the whole root at start, on resume or after an overflow, a scope change,
// a folder with no watch, a barrier), the initial ingest or a second read
// found it, or found the file gone. Its time is then only when it was
// stored, and no terminal command claims it (store.Change.NoEvent). A
// change that the scan a folder event asked for found, as a build writing
// into a folder it created, or a file of a deleted folder found gone, has
// the time of that scan (capture.Work.LastEvent) and counts as an event's.
func noEvent(w capture.Work) bool {
	switch w.Kind {
	case capture.WorkRead:
		return w.Ingest || w.Recheck || w.LastEvent.IsZero()
	case capture.WorkTombstone:
		return w.Reconcile && w.LastEvent.IsZero()
	}
	return false
}
