package daemon

// This file is the risky action detector (T1.3.4, P1-FR-46, P1-FR-93;
// docs/phases/phase-1-workspace-protection.md section 5.6, "Risky
// action"). The timeline writer checks each action it groups: a closed one
// once it is written, an open one from 3 s after its first change. A risky
// action is sent once as action.risky. While paused, no content is read or
// stored, so a writer of the watcher's deletes, creates and moves
// (newPausedWriter) groups them by the same rules, checks them and stores
// each action as a paused actions row with its paths (T1.3.8).

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/restore"
	"github.com/henryng15/rewindspace/internal/store"
)

const (
	// riskyOpenAfter is how long after its first change an open action
	// is checked first. A check that finds it not risky yet is repeated
	// after twice the wait of the last one (3 s, 6 s, 12 s and so on, at
	// most riskyMaxWait), so a long command is not read again and again.
	riskyOpenAfter = 3 * time.Second
	// riskyMaxWait bounds the wait between two checks of an open action.
	riskyMaxWait = time.Minute
	// riskyDirFiles is how many deleted files a folder must have held for
	// its delete to make the action risky.
	riskyDirFiles = 10
)

// riskLimits are the thresholds of the workspace settings
// riskyAction.minDeletedFiles and riskyAction.minChangedMiB.
type riskLimits struct {
	minDeleted, minChangedMiB int64
}

// riskCheck is what the detector keeps of an action it checks while
// open, from one round of the writer to the next. Grouping again can
// change the action's start and its first version (a Git operation found
// later takes versions of a command), so the action is known by its
// versions: a group that holds most of them is the same action. Kept:
// its started seq when first checked, when the next check is due and the
// wait before it, whether it was sent (with what), and whether its update
// was.
type riskCheck struct {
	versions   map[int64]bool
	startedSeq int64
	next, wait int64 // Unix ms, ms
	sent       *proto.ActionRiskyParams
	seen       bool // in this round
}

// assessRisk reports whether an action whose files are files is risky,
// fills Change, Files, Bytes, Restorable and Paused, and returns the paths
// that Files counts. It is risky when
// it deleted at least lim.minDeleted files, or a folder that held at least
// riskyDirFiles of them and is gone from root now, or when the files it
// changed total at least lim.minChangedMiB MiB. The first two count the
// deleted files, their size before, and those with a copy; the last every
// file the action changed or deleted (one created and deleted within it
// is not), their size after (before, for a deleted one), and those that
// can be brought back as they were: a created one, which the undo deletes,
// or one with a copy. That Restorable is the rule of an action taken while
// paused; for any other, assess counts it again by the rule of the plan
// builders (restorable). A file moved to another path of the action is not
// counted: its new path is. Nor is a file of the root .git/ while that
// folder is still there: Git's own churn (git gc, the end of a rebase) is
// not the user's. The root .git/ gone (rm -rf .git) counts like any
// folder.
func assessRisk(root string, files []store.FileChange, lim riskLimits, paused bool) (proto.ActionRiskyParams, []string, bool) {
	var deleted, deletedBytes, copies, changed, changedBytes, restorable int64
	var deletedPaths, changedPaths []string
	inDir := map[string]int64{}
	gitGone := false
	if slices.ContainsFunc(files, func(f store.FileChange) bool { return gitInternal(f.Path) }) {
		_, err := os.Lstat(filepath.Join(root, ".git"))
		gitGone = errors.Is(err, fs.ErrNotExist)
	}
	for _, f := range files {
		if !f.Before && !f.After || f.Moved || gitInternal(f.Path) && !gitGone {
			continue
		}
		changed++
		changedPaths = append(changedPaths, f.Path)
		if f.After {
			changedBytes += f.AfterSize
		} else {
			changedBytes += f.BeforeSize
		}
		if !f.Before || f.Copy {
			restorable++
		}
		if f.Before && !f.After {
			deleted++
			deletedPaths = append(deletedPaths, f.Path)
			deletedBytes += f.BeforeSize
			if f.Copy {
				copies++
			}
			for d := path.Dir(f.Path); d != "." && d != "/"; d = path.Dir(d) {
				inDir[d]++
			}
		}
	}
	p := proto.ActionRiskyParams{Paused: paused}
	switch {
	case deleted >= lim.minDeleted || folderGone(root, inDir):
		p.Change, p.Files, p.Bytes, p.Restorable = proto.RiskyDeleted, deleted, deletedBytes, copies
		return p, deletedPaths, true
	case changedBytes >= lim.minChangedMiB<<20:
		p.Change, p.Files, p.Bytes, p.Restorable = proto.RiskyChanged, changed, changedBytes, restorable
		return p, changedPaths, true
	}
	return proto.ActionRiskyParams{}, nil, false
}

// folderGone reports whether a folder of inDir with at least riskyDirFiles
// deleted files in it is gone from root: the action deleted it whole.
func folderGone(root string, inDir map[string]int64) bool {
	for _, d := range slices.Sorted(maps.Keys(inDir)) {
		if inDir[d] < riskyDirFiles {
			continue
		}
		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(d))); errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	return false
}

// risky makes w check the actions it groups and send the risky ones to
// notify, for the workspace wsID at root, with the thresholds limits
// returns at each check.
func (w *timelineWriter) risky(root, wsID string, notify func(proto.ActionRiskyParams), limits func() riskLimits) {
	w.riskRoot, w.wsID, w.notify, w.limits = root, wsID, notify, limits
}

// gitInternal reports whether rel is the root .git or under it.
func gitInternal(rel string) bool {
	return rel == ".git" || strings.HasPrefix(rel, ".git/")
}

// checkRisk checks the actions of groups at now: those that close by
// horizon, written already unless paused, and those open since
// riskyOpenAfter or more, when their check is due. Each action is sent at
// most once. One sent while open is sent again once it closes and is
// written, as an update that names its actions row and is not shown again
// (proto.ActionRiskyParams.Update). paths are the paths of the changes,
// by id, with what the watcher reported for a paused writer; found are the
// versions not counted (store.Change.NoEvent, except the deletes of a
// reconcile scan).
func (w *timelineWriter) checkRisk(ctx context.Context, now time.Time, groups []store.Action, horizon int64, paths map[int64]pausedChange, found map[int64]bool) {
	if w.notify == nil {
		return
	}
	for _, c := range w.checks {
		c.seen = false
	}
	for _, a := range groups {
		if a.Kind == store.ActionRestore {
			continue // the daemon's own restore, which Undo restore reverts
		}
		c := w.checkOf(a)
		closed := a.ClosesAtMS <= horizon
		switch {
		case closed && (c == nil || c.sent == nil):
			if p, ok := w.assess(ctx, a, true, paths, found); ok {
				w.send(ctx, p)
			}
		case closed:
			w.update(ctx, a, c, paths, found)
		default:
			if c == nil {
				wait := riskyOpenAfter.Milliseconds()
				c = &riskCheck{versions: map[int64]bool{}, startedSeq: a.StartedSeq, next: a.StartedAtMS + wait, wait: wait}
				w.checks = append(w.checks, c)
			}
			c.seen = true
			for _, id := range a.VersionIDs {
				c.versions[id] = true
			}
			if c.sent != nil || now.UnixMilli() < c.next {
				continue
			}
			if p, ok := w.assess(ctx, a, false, paths, found); ok {
				if !w.paused {
					p.StartedSeq = c.startedSeq
				}
				c.sent = &p
				w.send(ctx, p)
			} else {
				c.wait = min(c.wait*2, riskyMaxWait.Milliseconds())
				c.next = now.UnixMilli() + c.wait
			}
		}
	}
	w.checks = slices.DeleteFunc(w.checks, func(c *riskCheck) bool { return !c.seen })
}

// checkOf returns the check of an open action that a is, or nil: the one
// most of whose versions a holds, not taken by another group this round.
func (w *timelineWriter) checkOf(a store.Action) *riskCheck {
	for _, c := range w.checks {
		if c.seen {
			continue
		}
		n := 0
		for _, id := range a.VersionIDs {
			if c.versions[id] {
				n++
			}
		}
		if 2*n > len(c.versions) {
			c.seen = true
			return c
		}
	}
	return nil
}

// update sends the update of the action a, closed and written, whose
// check c sent it while open: with its actions row and the counts of now
// if it is still risky, else those sent. A paused action's update keeps
// started_seq 0, and the kind and start first sent, which name it in the
// extension although grouping again may change them (a command row read
// late turns a burst into a command).
func (w *timelineWriter) update(ctx context.Context, a store.Action, c *riskCheck, paths map[int64]pausedChange, found map[int64]bool) {
	p, ok := w.assess(ctx, a, true, paths, found)
	if !ok {
		p = *c.sent
		p.ActionID = w.actionID(ctx, a)
	}
	if p.ActionID <= 0 {
		return
	}
	p.Update = true
	if w.paused {
		p.Kind, p.StartedAtMS = c.sent.Kind, c.sent.StartedAtMS
	} else {
		p.StartedSeq = c.startedSeq
	}
	w.send(ctx, p)
}

// send logs and sends p, and marks its actions row risky (timeline.list).
func (w *timelineWriter) send(ctx context.Context, p proto.ActionRiskyParams) {
	w.log.Info("risky action", "action_id", p.ActionID, "kind", p.Kind, "change", p.Change, "files", p.Files,
		"paused", p.Paused, "update", p.Update)
	if p.ActionID > 0 {
		if err := w.meta.MarkRisky(ctx, p.ActionID); err != nil {
			w.log.Warn("cannot mark an action risky", "err", err)
		}
	}
	w.notify(p)
}

// actionID is the actions row of a, written, or 0 if it cannot be read.
func (w *timelineWriter) actionID(ctx context.Context, a store.Action) int64 {
	if w.paused {
		if len(a.VersionIDs) == 0 {
			return 0
		}
		return w.pausedIDs[a.VersionIDs[0]]
	}
	for _, v := range a.VersionIDs {
		id, err := w.meta.VersionAction(ctx, v)
		if err != nil {
			w.log.Warn("cannot read the action of a version", "err", err)
			return 0
		}
		if id > 0 {
			return id
		}
	}
	return 0
}

// assess checks the action a and returns its notification when it is
// risky; closed says it is written (unless paused), so its actions row is
// named. The versions of found are left out: the initial ingest, the
// reconcile scan of the whole root and second reads found them, with no
// time of their own, so they are not what the action did (a first ingest
// would otherwise be a risky change of its whole size). The deletes a
// reconcile scan found are not in found: an overflow of the watcher's
// queue must not hide a large delete. A check that fails is logged and
// counts as not risky; only the count of restorable files failing does
// not (restorable 0).
func (w *timelineWriter) assess(ctx context.Context, a store.Action, closed bool, paths map[int64]pausedChange, found map[int64]bool) (proto.ActionRiskyParams, bool) {
	var files []store.FileChange
	var err error
	if w.paused {
		rels := pausedDeletes(a.VersionIDs, paths)
		if len(rels) == 0 {
			return proto.ActionRiskyParams{}, false
		}
		// Each file existed before the action, with its newest version as
		// its state before: nothing is stored while paused. Its restorable
		// count is the plan's (pausedRestorable, below).
		files, err = w.meta.FilesBefore(ctx, rels, math.MaxInt64)
		for i := range files {
			files[i].Before, files[i].After = true, false
		}
	} else {
		// Every version goes to FileChanges, so that a rename the
		// reconcile scan found (a counted tombstone and a found read of
		// the same content) is moved; only the paths with a counted
		// version are counted.
		counted := map[string]bool{}
		for _, id := range a.VersionIDs {
			if !found[id] {
				counted[paths[id].path] = true
			}
		}
		if len(counted) == 0 {
			return proto.ActionRiskyParams{}, false
		}
		files, err = w.meta.FileChanges(ctx, a.StartedSeq, a.VersionIDs)
		files = slices.DeleteFunc(files, func(f store.FileChange) bool { return !counted[f.Path] })
	}
	if err != nil {
		w.log.Warn("cannot check an action for risk", "err", err)
		return proto.ActionRiskyParams{}, false
	}
	p, counted, ok := assessRisk(w.riskRoot, files, w.limits(), w.paused)
	if !ok {
		return p, false
	}
	// A count that fails does not hide a risky action: it is sent with
	// restorable 0, which claims nothing.
	var entries []restore.Entry
	if w.paused {
		entries, err = w.pausedEntries(ctx, counted)
	} else {
		entries, err = w.entries(ctx, a.VersionIDs, counted)
	}
	if err != nil {
		w.log.Warn("cannot count the restorable files of a risky action", "err", err)
		p.Restorable = 0
	} else {
		p.Restorable, p.NotRestorable = countEntries(entries)
	}
	p.WorkspaceID, p.Root, p.Kind, p.Label, p.StartedAtMS = w.wsID, w.riskRoot, a.Kind.String(), store.MaskCommand(a.Label), a.StartedAtMS
	if !w.paused {
		p.StartedSeq = a.StartedSeq
	}
	if closed {
		p.ActionID = w.actionID(ctx, a)
	}
	return p, true
}

// entries says, for each path of rels, whether the undo of the action
// holding versionIDs can restore it and if not why, by the rule of the plan
// builders (restore.Planner.Restorable), which action.get and the
// protection summary of timeline.list count too (T1.3.9): so the
// notification, the Timeline row and the restore preview give one number.
// It reads the history of every path of the action once (RestorableMany),
// and only for a risky action.
func (w *timelineWriter) entries(ctx context.Context, versionIDs []int64, rels []string) ([]restore.Entry, error) {
	var since int64
	if w.since != nil {
		since = w.since()
	}
	all, err := (&restore.Planner{Meta: w.meta, CompleteSince: since}).RestorableMany(ctx, [][]int64{versionIDs})
	if err != nil {
		return nil, err
	}
	keep := make(map[string]bool, len(rels))
	for _, rel := range rels {
		keep[rel] = true
	}
	return slices.DeleteFunc(all[0], func(e restore.Entry) bool { return !keep[e.Path] }), nil
}

// pausedEntries is entries for the paths rels deleted by an action taken
// while paused, by the rule of its plan (restore.Planner.PausedRestorable),
// which action.get and the protection summary of timeline.list count too
// (T1.3.8). While paused the resume has not been reconciled, so the rule
// has no missed_version check yet; action.get applies it after the resume.
func (w *timelineWriter) pausedEntries(ctx context.Context, rels []string) ([]restore.Entry, error) {
	entries, _, _, err := (&restore.Planner{Meta: w.meta}).PausedRestorable(ctx,
		restore.PausedAction{Paths: rels, PausedSeq: w.pausedSeq - 1})
	return entries, err
}

// countEntries counts the restorable entries, and the others by reason
// (nil when there are none).
func countEntries(entries []restore.Entry) (restorable int64, not map[string]int64) {
	for _, e := range entries {
		if e.Reason == "" {
			restorable++
			continue
		}
		if not == nil {
			not = map[string]int64{}
		}
		not[string(e.Reason)]++
	}
	return restorable, not
}

// pausedDeletes returns the paths that the paused changes ids (in id
// order) deleted and that existed before them: those whose last change is
// a delete and whose first is not a create. A file created and deleted
// within the action is not counted.
func pausedDeletes(ids []int64, paths map[int64]pausedChange) []string {
	ids = slices.Sorted(slices.Values(ids))
	first, last := map[string]pausedChange{}, map[string]pausedChange{}
	for _, id := range ids {
		c, ok := paths[id]
		if !ok || c.op == pausedRenamed {
			continue
		}
		if _, ok := first[c.path]; !ok {
			first[c.path] = c
		}
		last[c.path] = c
	}
	var rels []string
	for rel, c := range last {
		if c.op == pausedDelete && first[rel].op != pausedCreate {
			rels = append(rels, rel)
		}
	}
	slices.Sort(rels)
	return rels
}

// pausedChange is a change that the watcher reported while paused: op is
// what it means to the risk check, how what the watcher saw, as stored.
type pausedChange struct {
	path string
	op   pausedOp
	how  store.PausedChange
}

type pausedOp int

const (
	pausedDelete  pausedOp = iota // deleted or moved away
	pausedCreate                  // created, or moved in from outside
	pausedMoved                   // moved in from a path of the workspace: it existed
	pausedRenamed                 // moved to a path of the workspace: not a delete
)

// pausedFiles returns the paths that the paused changes ids (in id order)
// touched, by path, with how each changed last and whether its first
// change, a delete or a move away, shows that it existed before them.
func pausedFiles(ids []int64, paths map[int64]pausedChange) []store.PausedPath {
	ids = slices.Sorted(slices.Values(ids))
	files := map[string]*store.PausedPath{}
	for _, id := range ids {
		c, ok := paths[id]
		if !ok {
			continue
		}
		f := files[c.path]
		if f == nil {
			f = &store.PausedPath{Path: c.path, Existed: !c.how.Exists()}
			files[c.path] = f
		}
		f.Change = c.how
	}
	out := make([]store.PausedPath, 0, len(files))
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		out = append(out, *files[rel])
	}
	return out
}

// writePaused stores the closed actions of a paused writer, whose changes
// are paths, as paused actions rows, and keeps the row of each change for
// the risk check of this round.
func (w *timelineWriter) writePaused(ctx context.Context, closed []store.Action, paths map[int64]pausedChange) error {
	rows := make([]store.PausedAction, len(closed))
	for i, a := range closed {
		rows[i] = store.PausedAction{Kind: a.Kind, Label: a.Label, Seq: w.pausedSeq, StartedAtMS: a.StartedAtMS,
			EndedAtMS: a.EndedAtMS, Paths: pausedFiles(a.VersionIDs, paths)}
	}
	ids, err := w.meta.AddPausedActions(ctx, w.labels, rows)
	if err != nil {
		return err
	}
	w.pausedIDs = map[int64]int64{}
	for i, a := range closed {
		for _, v := range a.VersionIDs {
			w.pausedIDs[v] = ids[i]
		}
	}
	return nil
}

// newPausedWriter returns the writer of a paused workspace at root: it
// groups the changes the watcher reports (pausedEvent) by the rules of
// the timeline, with the terminal commands of the events rows from at most
// timelineCommandMaxOpen before now, checks each action for risk, and
// stores each closed action as a paused actions row with its paths and no
// version, at the seq after the last one of the store: nothing is stored
// while paused, so the versions below it are those from before the pause.
func newPausedWriter(ctx context.Context, root string, meta *store.Meta, labels *store.LabelCipher, payload *store.PayloadCipher, log *slog.Logger, now time.Time) (*timelineWriter, error) {
	afterID, err := meta.EventIDBefore(ctx, 0, now.UnixMilli()-timelineCommandMaxOpen.Milliseconds())
	if err != nil {
		return nil, err
	}
	last, err := meta.LastSeq(ctx)
	if err != nil {
		return nil, err
	}
	return &timelineWriter{meta: meta, labels: labels, payload: payload, log: log, afterID: afterID,
		commands: map[string]*store.Command{}, saves: map[string][]int64{},
		git: capture.NewGitDetector(root), paused: true, pausedSeq: last + 1,
		pausedPaths: map[int64]pausedChange{}, cookies: map[uint32]int64{}}, nil
}

// pausedEvent takes a watcher event of a paused workspace, received at at,
// in the order received. A file deleted, moved away, created or moved in
// is a change to group, with an id of its own, so that the action knows
// which files existed before it. A move whose two halves are in the
// workspace (the same cookie) is a rename: the change of its old path is
// stored as moved away but is not a delete to the risk check, and its new
// path held a file from before. A folder's own event is not counted, as no
// event names its files, nor a path out of scope (inScope). The files of
// the root .git/ are kept: assessRisk counts them only if that folder is
// gone.
func (w *timelineWriter) pausedEvent(ev capture.Event, at time.Time) {
	w.event(ev, at)
	if ev.Dir || ev.Path == "" {
		return
	}
	w.mu.Lock()
	keep := w.pausedScope
	w.mu.Unlock()
	if keep != nil && !keep(ev.Path) {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	var op pausedOp
	var how store.PausedChange
	switch ev.Op {
	case capture.OpMovedTo:
		op, how = pausedCreate, store.PausedMovedIn
		if id, ok := w.cookies[ev.Cookie]; ok && ev.Cookie != 0 {
			delete(w.cookies, ev.Cookie)
			if c, ok := w.pausedPaths[id]; ok {
				c.op = pausedRenamed
				w.pausedPaths[id] = c
			}
			op = pausedMoved
		}
	case capture.OpCreate:
		op, how = pausedCreate, store.PausedCreated
	case capture.OpDelete:
		op, how = pausedDelete, store.PausedDeleted
	case capture.OpMovedFrom:
		op, how = pausedDelete, store.PausedMovedAway
	default:
		return
	}
	w.lastID++
	w.pausedPaths[w.lastID] = pausedChange{path: ev.Path, op: op, how: how}
	w.pending = append(w.pending, store.Change{VersionID: w.lastID, Seq: w.lastID, Path: ev.Path, AtMS: at.UnixMilli()})
	if ev.Op == capture.OpMovedFrom && ev.Cookie != 0 {
		w.cookies[ev.Cookie] = w.lastID
	}
}

// forgetPaused drops what pausedEvent keeps for the changes done, whose
// actions were checked. w.mu must be held.
func (w *timelineWriter) forgetPaused(done map[int64]bool) {
	maps.DeleteFunc(w.cookies, func(_ uint32, id int64) bool { return done[id] })
	maps.DeleteFunc(w.pausedPaths, func(id int64, _ pausedChange) bool { return done[id] })
}

// inScope makes a paused writer count only the paths keep accepts: those
// the capture would store.
func (w *timelineWriter) inScope(keep func(rel string) bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pausedScope = keep
}

// scanDelete says that the change id, a tombstone that a reconcile scan
// wrote, counts toward the risk of its action although no event of its
// own reported it.
func (w *timelineWriter) scanDelete(id int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.scanDeletes == nil {
		w.scanDeletes = map[int64]bool{}
	}
	w.scanDeletes[id] = true
}
