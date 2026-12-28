package daemon

// This file is the restore IPC methods (T1.4.6, docs/phases/
// phase-1-workspace-protection.md section 6): restore.plan, restore.apply,
// restore.undo and action.get (and restore.list of T1.7.12), on the plan builders, apply engine, journal
// and undo of T1.4.1 to T1.4.4.
//
// Plans live in the daemon's memory under their plan_id, at most
// restorePlanLimit per workspace and for restorePlanTTL, until they are
// applied or the daemon stops; a failed restore gets a plan again with the
// kind resume. restore.apply claims the workspace's restore under the
// registry's lock (c.restoring, which workspace.pause, unregister and the
// purge refuse with restore_in_progress, section 5.4 Refusals), releases
// the lock, takes the pre-restore checkpoint and returns the restore_id
// once the restore is recorded as applying. The restore goes on in the
// background, counted in the capture's barriers so a stop cancels it and
// waits for it, with restore.progress notifications after each batch and
// at its end. A workspace runs its restore operations one at a time
// (section 5.7.8): restore.apply and restore.undo refuse a second one with
// restore_in_progress, also while the journal holds one applying.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/restore"
	"github.com/henryng15/rewindspace/internal/store"
)

// restorePlanLimit is how many plans a workspace keeps, and
// restorePlanTTL how long a plan is kept (a variable for tests).
const restorePlanLimit = 16

var restorePlanTTL = 30 * time.Minute

// restorePlanBudget is how many plan items the daemon keeps across every
// workspace (a variable for tests).
var restorePlanBudget = 200_000

// restorePlans are the plans restore.plan and restore.undo made. Their
// own lock, not the registry's: a restore that ends removes its plan while
// a stop of its capture, under the registry's lock, waits for it.
type restorePlans struct {
	mu    sync.Mutex
	plans map[string]*ipcPlan
	seq   uint64 // of the newest plan
}

// ipcPlan is a plan kept under its plan_id.
type ipcPlan struct {
	ws   string
	plan restore.Plan
	// restoreID is the restore an apply of the plan recorded, or the
	// failed restore a resume plan names; restore.apply resumes it.
	restoreID int64
	at        time.Time // when the plan was made
	seq       uint64    // the order plans were made in
	size      int       // what the plan counts in restorePlanBudget
}

// planSize is what plan counts in restorePlanBudget: its items and the
// paths it lists as not restorable or uncovered.
func planSize(plan restore.Plan) int {
	return len(plan.Items) + len(plan.NotRestorable) + len(plan.Uncovered)
}

// add keeps plan of workspace ws and returns its plan_id. The oldest plans
// of ws go first beyond restorePlanLimit, then the oldest plans of every
// workspace beyond restorePlanBudget; a plan bigger than the budget is
// kept alone.
func (p *restorePlans) add(ws string, plan restore.Plan, restoreID int64) string {
	id := newID()
	now := time.Now()
	size := planSize(plan)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.plans == nil {
		p.plans = map[string]*ipcPlan{}
	}
	p.expire(now)
	for {
		n, total, oldest, oldestWS := 0, 0, "", ""
		for k, ip := range p.plans {
			total += ip.size
			if oldest == "" || ip.seq < p.plans[oldest].seq {
				oldest = k
			}
			if ip.ws == ws {
				n++
				if oldestWS == "" || ip.seq < p.plans[oldestWS].seq {
					oldestWS = k
				}
			}
		}
		switch {
		case n >= restorePlanLimit:
			delete(p.plans, oldestWS)
		case oldest != "" && total+size > restorePlanBudget:
			delete(p.plans, oldest)
		default:
			p.seq++
			p.plans[id] = &ipcPlan{ws: ws, plan: plan, restoreID: restoreID, at: now, seq: p.seq, size: size}
			return id
		}
	}
}

// expire drops the plans older than restorePlanTTL. p.mu must be held.
func (p *restorePlans) expire(now time.Time) {
	for k, ip := range p.plans {
		if now.Sub(ip.at) >= restorePlanTTL {
			delete(p.plans, k)
		}
	}
}

func (p *restorePlans) get(id string) (ipcPlan, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.expire(time.Now())
	ip, ok := p.plans[id]
	if !ok {
		return ipcPlan{}, false
	}
	return *ip, true
}

func (p *restorePlans) setRestore(id string, restoreID int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ip, ok := p.plans[id]; ok {
		ip.restoreID = restoreID
	}
}

func (p *restorePlans) remove(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.plans, id)
}

// restoreCapture returns the running capture of the registered workspace
// id for a restore method, refusing a paused one, counted in its barriers
// so that its store stays open until the caller calls c.barriers.Done.
// r.mu must be held.
func (r *registry) restoreCapture(ctx context.Context, id string) (*wsCapture, *rpcError) {
	if !ValidHexID(id) {
		return nil, invalidParams(fmt.Errorf("workspace_id %q is not a workspace id", id))
	}
	if _, rerr := r.stateLocked(ctx, id); rerr != nil {
		return nil, rerr
	}
	c := r.captures[id]
	var pausedAt int64
	if c != nil {
		pausedAt = c.refusedAt()
	} else {
		pausedAt = r.storedPause(ctx, id)
	}
	switch {
	case pausedAt > 0:
		return nil, pausedError(id, pausedAt)
	case c == nil:
		return nil, internalError(errors.New("no capture runs for the workspace"))
	}
	c.barriers.Add(1) // stop waits for it before it closes the store
	return c, nil
}

func restoreInProgress(id string) *rpcError {
	return &rpcError{Code: proto.CodeRestoreInProgress, Message: "restore_in_progress",
		Data: proto.RestoreInProgressData{WorkspaceID: id}}
}

// restoreRunning refuses, with restore_in_progress, a call that must not
// overlap a restore that restore.apply started on workspace id, from its
// claim to its end. r.mu must be held.
func (r *registry) restoreRunning(id string) *rpcError {
	if c := r.captures[id]; c != nil && c.restoreRun.Load() {
		return restoreInProgress(id)
	}
	return nil
}

// restoreBusy refuses a second restore operation of c: one that
// restore.apply started, or one the journal holds applying. r.mu must be
// held.
func (r *registry) restoreBusy(ctx context.Context, c *wsCapture) *rpcError {
	if c.restoreRun.Load() {
		return restoreInProgress(c.id)
	}
	_, applying, err := c.meta.ApplyingRestore(ctx)
	switch {
	case err != nil:
		r.log.Error("cannot read the restores", "workspace_id", c.id, "err", err)
		return internalError(err)
	case applying:
		return restoreInProgress(c.id)
	}
	return nil
}

// planError is the error of a plan builder.
func (r *registry) planError(id string, err error) *rpcError {
	if errors.Is(err, restore.ErrInvalid) || errors.Is(err, store.ErrNoRestore) || errors.Is(err, store.ErrRestoreNotUndoable) {
		return invalidParams(err)
	}
	r.log.Error("restore plan failed", "workspace_id", id, "err", err)
	return internalError(err)
}

// completeSince is the seq since which every file of the workspace has
// been stored, for the plan builders (section 5.7.5, Delete), 0 when it is
// not known: the seq when the last reconcile of the running capture ended
// with the initial ingest done and the quota refusing nothing, while no
// reconcile runs and the quota refuses nothing.
func (c *wsCapture) completeSince() int64 {
	if c.refuseAt.Load() != quotaOff {
		return 0
	}
	return c.complete.Load()
}

// restorePlan is restore.plan.
func (r *registry) restorePlan(ctx context.Context, p proto.RestorePlanParams) (proto.RestorePlanResult, *rpcError) {
	var none proto.RestorePlanResult
	r.mu.Lock()
	c, rerr := r.restoreCapture(ctx, p.WorkspaceID)
	r.mu.Unlock()
	if rerr != nil {
		return none, rerr
	}
	defer c.barriers.Done()
	ctx = c.ctx // a stop of the capture ends the plan
	pl := c.planner()
	pl.CompleteSince = c.completeSince()
	var plan restore.Plan
	var restoreID int64
	var err error
	switch p.Kind {
	case proto.RestoreKindResume:
		var rec restore.Record
		rec, err = (&restore.MetaJournal{Meta: c.meta}).Load(ctx, p.RestoreID)
		switch {
		case err != nil:
		case rec.State != store.RestoreFailed:
			return none, invalidParams(fmt.Errorf("restore %d is %s, not failed", p.RestoreID, stateName(rec.State)))
		default:
			plan, restoreID = rec.Plan, rec.ID
		}
	case proto.RestoreKindFile:
		plan, err = pl.File(ctx, p.VersionID)
	case proto.RestoreKindToCopy:
		plan, err = pl.ToCopy(ctx, p.VersionID, p.Dest)
	case proto.RestoreKindCheckpoint:
		plan, err = pl.Checkpoint(ctx, p.CheckpointID, restore.CheckpointOptions{Subtree: p.Subtree, Exact: p.Exact})
	case proto.RestoreKindActionUndo, proto.RestoreKindSelection:
		var a store.TimelineAction
		if a, rerr = actionOf(ctx, c.meta, c.labels, p.ActionID); rerr != nil {
			return none, rerr
		}
		var paths []string
		if p.Kind == proto.RestoreKindSelection {
			if len(p.Paths) == 0 {
				return none, invalidParams(errors.New("a selection needs paths"))
			}
			paths = p.Paths
		}
		if a.PausedRow {
			plan, err = undoPaused(ctx, c.meta, pl, a, paths)
			break
		}
		var ids []int64
		if ids, rerr = actionVersions(ctx, c.meta, a); rerr != nil {
			return none, rerr
		}
		plan, err = pl.UndoAction(ctx, ids, paths)
	default:
		return none, invalidParams(fmt.Errorf("unknown plan kind %q", p.Kind))
	}
	if err == nil {
		// A stop during the plan can leave paths it could not check.
		err = ctx.Err()
	}
	if err != nil {
		return none, r.planError(p.WorkspaceID, err)
	}
	return planResult(r.plans.add(p.WorkspaceID, plan, restoreID), plan), nil
}

// actionOf returns the action id.
func actionOf(ctx context.Context, meta *store.Meta, labels *store.LabelCipher, id int64) (store.TimelineAction, *rpcError) {
	a, ok, err := meta.Action(ctx, labels, id)
	if err != nil {
		return a, internalError(err)
	}
	if !ok {
		return a, invalidParams(fmt.Errorf("no action %d", id))
	}
	return a, nil
}

// actionVersions returns the versions of the action a.
func actionVersions(ctx context.Context, meta *store.Meta, a store.TimelineAction) ([]int64, *rpcError) {
	_, ids, err := meta.ActionFiles(ctx, a.ID, a.StartedSeq)
	if err != nil {
		return nil, internalError(err)
	}
	if len(ids) == 0 {
		return nil, invalidParams(fmt.Errorf("action %d has no files", a.ID))
	}
	return ids, nil
}

// undoPaused plans the undo of a, an action taken while paused (section
// 5.7.2, T1.3.8): each of its paths, or of paths when they are given,
// back to its copy from before the pause, expecting what the first
// reconcile scan after the pause recorded. Before that scan has ended
// there is nothing to expect, and the plan is refused.
func undoPaused(ctx context.Context, meta *store.Meta, pl *restore.Planner, a store.TimelineAction, paths []string) (restore.Plan, error) {
	if a.ResumedSeq == 0 {
		return restore.Plan{}, fmt.Errorf("%w: action %d was taken while paused, and the reconcile scan after the resume has not ended", restore.ErrInvalid, a.ID)
	}
	files, err := meta.PausedFiles(ctx, a.ID, a.StartedSeq)
	if err != nil {
		return restore.Plan{}, err
	}
	all := make([]string, len(files))
	for i, f := range files {
		all[i] = f.Path
	}
	if paths != nil {
		for _, rel := range paths {
			if _, ok := slices.BinarySearch(all, rel); !ok {
				return restore.Plan{}, fmt.Errorf("%w: %q is not a path of the action", restore.ErrInvalid, rel)
			}
		}
		all = paths
	}
	plan, err := pl.UndoPausedAction(ctx, pausedOf(a, all))
	if paths != nil {
		plan.Kind = restore.KindSelection
	}
	return plan, err
}

// pausedOf is the paused action a, with paths, as the restore planner
// reads it: the seq before StartedSeq is the last one stored before the
// pause.
func pausedOf(a store.TimelineAction, paths []string) restore.PausedAction {
	return restore.PausedAction{Paths: paths, PausedSeq: a.StartedSeq - 1, ResumedSeq: a.ResumedSeq}
}

func planResult(id string, plan restore.Plan) proto.RestorePlanResult {
	res := proto.RestorePlanResult{
		PlanID:        id,
		Summary:       proto.RestoreSummary{Files: int64(plan.Files), Bytes: plan.Bytes, Deletes: int64(plan.Deletes)},
		PausedAction:  plan.PausedAction,
		ItemsPreview:  make([]proto.RestoreItem, 0, len(plan.Items)),
		NotRestorable: restorePaths(plan.NotRestorable),
		Uncovered:     restorePaths(plan.Uncovered),
	}
	for _, it := range plan.Items {
		change := "write"
		if it.Target == nil {
			change = "delete"
		}
		res.ItemsPreview = append(res.ItemsPreview, proto.RestoreItem{Path: it.Path, Change: change})
	}
	return res
}

func restorePaths(entries []restore.Entry) []proto.RestorePath {
	out := make([]proto.RestorePath, 0, len(entries))
	for _, e := range entries {
		out = append(out, proto.RestorePath{Path: e.Path, Reason: string(e.Reason)})
	}
	return out
}

// restoreUndo is restore.undo.
func (r *registry) restoreUndo(ctx context.Context, p proto.RestoreUndoParams) (proto.RestoreUndoResult, *rpcError) {
	var none proto.RestoreUndoResult
	r.mu.Lock()
	c, rerr := r.restoreCapture(ctx, p.WorkspaceID)
	if rerr == nil {
		if rerr = r.restoreBusy(ctx, c); rerr != nil {
			c.barriers.Done()
		}
	}
	r.mu.Unlock()
	if rerr != nil {
		return none, rerr
	}
	defer c.barriers.Done()
	plan, err := c.planner().UndoRestore(c.ctx, p.RestoreID)
	if err != nil {
		return none, r.planError(p.WorkspaceID, err)
	}
	// The preview restore.plan gives, so the Undo restore preview shows the
	// plan's own counts (T1.7.4).
	return planResult(r.plans.add(p.WorkspaceID, plan, 0), plan), nil
}

// restoreApply is restore.apply.
func (r *registry) restoreApply(ctx context.Context, p proto.RestoreApplyParams) (proto.RestoreApplyResult, *rpcError) {
	var none proto.RestoreApplyResult
	policy := restore.ConflictPolicy(p.ConflictPolicy)
	if policy != restore.PolicySkip && policy != restore.PolicyOverwrite {
		return none, invalidParams(fmt.Errorf("unknown conflict_policy %q", p.ConflictPolicy))
	}
	// The claim is taken under the registry's lock, which workspace.pause,
	// unregister and the purge hold while they check it (section 5.4,
	// Refusals); the pre-restore checkpoint runs without the lock.
	r.mu.Lock()
	ip, ok := r.plans.get(p.PlanID)
	if !ok {
		r.mu.Unlock()
		return none, invalidParams(fmt.Errorf("unknown plan_id %q", p.PlanID))
	}
	c, rerr := r.restoreCapture(ctx, ip.ws)
	if rerr == nil {
		if rerr = r.restoreBusy(ctx, c); rerr != nil {
			c.barriers.Done()
		} else {
			c.restoreRun.Store(true)
		}
	}
	r.mu.Unlock()
	if rerr != nil {
		return none, rerr
	}
	// A GC transaction that began before the claim ends first; every later
	// one sees the claim and removes nothing until the restore ends.
	c.objs.WaitGC()
	refuse := func(rerr *rpcError) (proto.RestoreApplyResult, *rpcError) {
		c.restoreRun.Store(false)
		c.barriers.Done()
		return none, rerr
	}
	if ip.restoreID != 0 {
		rec, err := c.applier().Journal.Load(c.ctx, ip.restoreID)
		switch {
		case err != nil:
			return refuse(internalError(err))
		case rec.Policy != policy:
			return refuse(invalidParams(fmt.Errorf("%w: %q, started with %q", restore.ErrPolicyMismatch, policy, rec.Policy)))
		case rec.State != store.RestoreFailed:
			return refuse(invalidParams(fmt.Errorf("plan %s was applied: restore %d is %s", p.PlanID, ip.restoreID, stateName(rec.State))))
		}
	} else if len(ip.plan.Items) == 0 && ip.plan.Undoes == 0 {
		return refuse(invalidParams(errors.New("the plan has nothing to restore")))
	}

	op := &restoreOp{r: r, c: c, planID: p.PlanID, total: int64(len(ip.plan.Items)),
		started: make(chan int64, 1), failed: make(chan error, 1)}
	go op.run(ip, policy)
	select {
	case id := <-op.started:
		r.plans.setRestore(p.PlanID, id)
		return proto.RestoreApplyResult{RestoreID: id}, nil
	case err := <-op.failed:
		// The goroutine has released the capture.
		if errors.Is(err, errSnapshotPaused) {
			return none, pausedError(ip.ws, c.refusedAt())
		}
		r.log.Error("restore.apply failed", "workspace_id", ip.ws, "err", err)
		return none, internalError(err)
	}
}

// restoreOp is one restore.apply that runs in the background.
type restoreOp struct {
	r      *registry
	c      *wsCapture
	planID string
	total  int64
	// started gets the restore id once it is recorded as applying;
	// failed, the error of an apply that ended before.
	started chan int64
	failed  chan error
	id      int64
}

// run applies the plan, or resumes its failed restore, then releases the
// capture.
func (op *restoreOp) run(ip ipcPlan, policy restore.ConflictPolicy) {
	c := op.c
	release := func() {
		c.restoreRun.Store(false)
		c.barriers.Done()
	}
	a := c.applier()
	a.Journal = opJournal{Journal: a.Journal, op: op}
	var res []restore.Result
	var err error
	if ip.restoreID != 0 {
		res, err = a.Resume(c.ctx, ip.restoreID, policy)
	} else {
		res, err = a.Apply(c.ctx, ip.plan, policy)
	}
	if op.id == 0 {
		if err == nil {
			err = errors.New("the restore was not recorded")
		}
		release()
		op.failed <- err
		return
	}
	bg := context.WithoutCancel(c.ctx)
	rec, lerr := c.meta.Restore(bg, op.id)
	if lerr != nil {
		c.log.Error("cannot read the restore", "restore_id", op.id, "err", lerr)
		rec.State, rec.Progress = store.RestoreApplying, len(res)
		if err == nil { // the apply recorded the commit
			rec.State = store.RestoreCommitted
		}
	}
	if err != nil {
		c.log.Warn("restore failed", "restore_id", op.id, "err", err)
	}
	unrecorded := false
	if rec.State == store.RestoreApplying && c.ctx.Err() == nil {
		// A journal write failed after Begin (a batch failure is recorded
		// by the engine): record the restore failed, so it can be resumed
		// or undone and nothing stays applying with no restore running.
		if err == nil {
			err = errors.New("the restore ended without its end recorded")
		}
		// The batch error the engine could not record keeps its redo.
		var be *restore.BatchError
		if !errors.As(err, &be) {
			be = &restore.BatchError{Err: err}
		}
		rec.State = store.RestoreFailed
		if ferr := a.Journal.Failed(bg, op.id, be); errors.Is(ferr, store.ErrRestoreNotApplying) {
			if now, rerr := c.meta.Restore(bg, op.id); rerr == nil {
				rec = now
			}
		} else if ferr != nil {
			c.log.Error("cannot record the restore failed", "restore_id", op.id, "err", ferr)
			unrecorded = true
		}
	}
	release()
	if rec.State == store.RestoreApplying {
		// The capture stops: the restore stays applying, and the next
		// start of the capture resumes it (section 5.7.7).
		return
	}
	if rec.State == store.RestoreCommitted {
		op.r.plans.remove(op.planID)
	}
	note := proto.RestoreProgressParams{WorkspaceID: c.id, RestoreID: op.id, PlanID: op.planID,
		State: stateName(rec.State), Done: int64(rec.Progress), Total: op.total}
	if rec.State == store.RestoreCommitted {
		note.Done = op.total
	}
	for _, x := range res {
		if x.Outcome == restore.Skipped {
			note.Skipped = append(note.Skipped, proto.RestorePath{Path: x.Path, Reason: string(x.Reason)})
		}
	}
	if err != nil {
		note.Error = err.Error()
	}
	if unrecorded {
		note.Error += "; the journal still holds it applying, and the next start of the capture resumes it"
	}
	op.notify(note)
}

func (op *restoreOp) notify(p proto.RestoreProgressParams) {
	if notify := op.r.notifyRestore.Load(); notify != nil {
		(*notify)(p)
	}
}

// opJournal is the journal of a restoreOp: it tells restore.apply the
// restore id once the restore is recorded, and sends the progress of each
// batch.
type opJournal struct {
	restore.Journal
	op *restoreOp
}

func (j opJournal) Begin(ctx context.Context, p restore.Plan, policy restore.ConflictPolicy, pre []restore.Snapshot) (int64, error) {
	id, err := j.Journal.Begin(ctx, p, policy, pre)
	if err == nil {
		j.recorded(id)
	}
	return id, err
}

func (j opJournal) Restart(ctx context.Context, id int64) error {
	err := j.Journal.Restart(ctx, id)
	if err == nil {
		j.recorded(id)
	}
	return err
}

func (j opJournal) recorded(id int64) {
	j.op.id = id
	j.op.started <- id
	if hold := j.op.r.holdRestore; hold != nil {
		hold(j.op.c.ctx)
	}
}

func (j opJournal) BatchDone(ctx context.Context, id int64, n int) error {
	err := j.Journal.BatchDone(ctx, id, n)
	if err == nil {
		j.op.notify(proto.RestoreProgressParams{WorkspaceID: j.op.c.id, RestoreID: id, PlanID: j.op.planID,
			State: proto.RestoreApplying, Done: int64(n), Total: j.op.total})
	}
	return err
}

// stateName is the protocol name of a restore state.
func stateName(s store.RestoreState) string {
	switch s {
	case store.RestoreApplying:
		return proto.RestoreApplying
	case store.RestoreCommitted:
		return proto.RestoreCommitted
	case store.RestoreRolledBack:
		return proto.RestoreRolledBack
	case store.RestoreFailed:
		return proto.RestoreFailed
	}
	return fmt.Sprintf("state_%d", int64(s))
}

// restoreListLimit is how many restores restore.list returns.
const restoreListLimit = 20

// restoreList is restore.list. It only reads, so it also works while paused
// and on a workspace unregistered with its history kept.
func (r *registry) restoreList(ctx context.Context, p proto.RestoreListParams) (proto.RestoreListResult, *rpcError) {
	var none proto.RestoreListResult
	r.mu.Lock()
	defer r.mu.Unlock()
	meta, rerr := r.openReadable(ctx, p.WorkspaceID)
	if rerr != nil {
		return none, rerr
	}
	defer meta.Close()
	rows, err := meta.RecentRestores(ctx, p.SinceMS, restoreListLimit)
	if err != nil {
		r.log.Error("restore.list failed", "workspace_id", p.WorkspaceID, "err", err)
		return none, internalError(err)
	}
	res := proto.RestoreListResult{Restores: make([]proto.RestoreListItem, 0, len(rows))}
	for _, row := range rows {
		item := proto.RestoreListItem{RestoreID: row.ID, State: stateName(row.State),
			CreatedAtMS: row.CreatedAtMS, FinishedAtMS: row.FinishedAtMS}
		// A restore rolled back at start can be reopened, or resumed again:
		// recovered is given only while its state is the one it ended in.
		if rec, ok := r.recovered[recoveredKey{p.WorkspaceID, row.ID, row.CreatedAtMS}]; ok &&
			(rec.Outcome == proto.RecoveredResumed && row.State == store.RestoreCommitted ||
				rec.Outcome == proto.RecoveredRolledBack && row.State == store.RestoreRolledBack) {
			item.Recovered = &rec
		}
		res.Restores = append(res.Restores, item)
	}
	return res, nil
}

// actionGet is action.get. It only reads, so it also works while paused
// and on a workspace unregistered with its history kept (T1.2.17).
func (r *registry) actionGet(ctx context.Context, p proto.ActionGetParams) (proto.ActionGetResult, *rpcError) {
	var none proto.ActionGetResult
	r.mu.Lock()
	meta, rerr := r.openReadable(ctx, p.WorkspaceID)
	var labels *store.LabelCipher
	var since int64
	if rerr == nil {
		var err error
		if labels, err = r.labelCipher(p.WorkspaceID); err != nil {
			meta.Close()
			r.log.Error("action.get: cannot open the label key", "workspace_id", p.WorkspaceID, "err", err)
			rerr = internalError(err)
		}
		if c := r.captures[p.WorkspaceID]; c != nil {
			since = c.completeSince()
		}
	}
	r.mu.Unlock()
	if rerr != nil {
		return none, rerr
	}
	defer meta.Close()
	a, ok, err := meta.Action(ctx, labels, p.ActionID)
	if err != nil {
		r.log.Error("action.get failed", "workspace_id", p.WorkspaceID, "err", err)
		return none, internalError(err)
	}
	if !ok {
		return none, invalidParams(fmt.Errorf("no action %d", p.ActionID))
	}
	if a.LabelErr != nil {
		r.log.Warn("an action label cannot be decrypted", "workspace_id", p.WorkspaceID, "action_id", a.ID, "err", a.LabelErr)
	}
	if a.PausedRow {
		return r.pausedActionGet(ctx, meta, since, a)
	}
	files, ids, err := meta.ActionFiles(ctx, a.ID, a.StartedSeq)
	if err != nil {
		r.log.Error("action.get failed", "workspace_id", p.WorkspaceID, "err", err)
		return none, internalError(err)
	}
	why, n, err := restorableOf(ctx, meta, since, ids)
	if err != nil {
		r.log.Error("action.get failed", "workspace_id", p.WorkspaceID, "err", err)
		return none, internalError(err)
	}
	res := proto.ActionGetResult{Action: timelineAction(a), Files: make([]proto.ActionFile, 0, len(files))}
	res.Action.Restorable = &n
	for _, f := range files {
		change := "temporary"
		switch {
		case f.Existed && f.Exists:
			change = "modified"
		case f.Exists:
			change = "created"
		case f.Existed:
			change = "deleted"
		}
		reason := why[f.Path]
		res.Files = append(res.Files, proto.ActionFile{Path: f.Path, Change: change, Before: f.Before, After: f.After,
			Restorable: reason == "", Reason: string(reason)})
	}
	return res, nil
}

// pausedActionGet is action.get of a, an action taken while paused: each
// path with how the Timeline counts it, its copy from before the pause as
// before, and whether the undo restores it by the rule of restore.plan
// (Planner.PausedRestorable), which the protection summary counts.
// Nothing on disk is read.
func (r *registry) pausedActionGet(ctx context.Context, meta *store.Meta, since int64, a store.TimelineAction) (proto.ActionGetResult, *rpcError) {
	files, err := meta.PausedFiles(ctx, a.ID, a.StartedSeq)
	if err != nil {
		r.log.Error("action.get failed", "action_id", a.ID, "err", err)
		return proto.ActionGetResult{}, internalError(err)
	}
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	entries, _, _, err := (&restore.Planner{Meta: meta, CompleteSince: since}).PausedRestorable(ctx, pausedOf(a, paths))
	if err != nil {
		r.log.Error("action.get failed", "action_id", a.ID, "err", err)
		return proto.ActionGetResult{}, internalError(err)
	}
	why := make(map[string]restore.Reason, len(entries))
	var n int64
	for _, e := range entries {
		why[e.Path] = e.Reason
		if e.Reason == "" {
			n++
		}
	}
	res := proto.ActionGetResult{Action: timelineAction(a), Files: make([]proto.ActionFile, 0, len(files))}
	res.Action.Restorable = &n
	for _, f := range files {
		change := "temporary"
		switch exists := f.Change.Exists(); {
		case f.Existed && exists:
			change = "modified"
		case exists:
			change = "created"
		case f.Existed:
			change = "deleted"
		}
		reason := why[f.Path]
		res.Files = append(res.Files, proto.ActionFile{Path: f.Path, Change: change, Before: f.Before,
			Restorable: reason == "", Reason: string(reason)})
	}
	return res, nil
}

// restorableOf says, for the action holding versionIDs, why each of its
// paths that its history cannot undo is not restorable, and how many paths
// are (section 5.6, protection summary): the rule of action.get, which
// timeline.list counts too. since is the capture's CompleteSince.
func restorableOf(ctx context.Context, meta *store.Meta, since int64, versionIDs []int64) (map[string]restore.Reason, int64, error) {
	why := map[string]restore.Reason{}
	if len(versionIDs) == 0 {
		return why, 0, nil
	}
	entries, err := (&restore.Planner{Meta: meta, CompleteSince: since}).Restorable(ctx, versionIDs)
	if err != nil {
		return nil, 0, err
	}
	var n int64
	for _, e := range entries {
		if e.Reason == "" {
			n++
		} else {
			why[e.Path] = e.Reason
		}
	}
	return why, n, nil
}
