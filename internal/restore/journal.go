// Restore journal, resume, rollback and temporary file cleanup (phase 1
// section 5.7.4, T1.4.3; spec sections 4.1 and 4.3). The journal is the
// restores table of the workspace's meta.sqlite3; the plan, the conflict
// policy and the pre-restore checkpoint go in restores.plan, gob-encoded.

package restore

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/failpoint"
	"github.com/henryng15/rewindspace/internal/store"
)

// Record is what the journal holds of one restore.
type Record struct {
	ID       int64
	State    store.RestoreState
	Plan     Plan // items sorted by path
	Policy   ConflictPolicy
	Pre      []Snapshot // one per item
	Progress int        // items done with
	Redo     int        // first item of the lowest batch to write again in full, with every later one; -1 for none
	// CreatedAtMS is when the restore started, right after its
	// pre-restore checkpoint.
	CreatedAtMS int64
}

// ErrPolicyMismatch is a resume asked with another conflict policy than the
// restore was started with. restore.apply answers it with -32602 invalid
// params (section 5.7.4).
var ErrPolicyMismatch = errors.New("restore: the conflict policy differs from the one the restore was started with")

// ErrNotFailed is a resume of a restore that is not failed.
var ErrNotFailed = errors.New("restore: not failed")

// MetaJournal is the Journal of a workspace, on its metadata database.
type MetaJournal struct {
	Meta *store.Meta
}

// entry is what restores.plan holds.
type entry struct {
	Plan   Plan
	Policy ConflictPolicy
	Pre    []Snapshot
}

// Begin records the restore as applying with its plan, policy and
// pre-restore checkpoint, whose stored copies get the restore's id in the
// same transaction (T1.4.5).
func (j *MetaJournal) Begin(ctx context.Context, p Plan, policy ConflictPolicy, pre []Snapshot) (int64, error) {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(entry{p, policy, pre}); err != nil {
		return 0, fmt.Errorf("encode the plan: %w", err)
	}
	if err := failpoint.Inject("restore.begin"); err != nil {
		return 0, err
	}
	var copies []int64
	for _, s := range pre {
		if s.Copy != nil && s.Copy.ID != 0 {
			copies = append(copies, s.Copy.ID)
		}
	}
	if p.Undoes == 0 && !p.Rewrite {
		return j.Meta.AddRestore(ctx, buf.Bytes(), time.Now().UnixMilli(), copies...)
	}
	// Undo restore: the restore it undoes is closed in the same
	// transaction, and a resume writes every batch again, as this apply
	// does (section 5.7.8). When the restore undone is itself an undo,
	// closing it reopens the restore it undid.
	redo := -1
	if p.Rewrite {
		redo = 0
	}
	undone, err := j.Load(ctx, p.Undoes)
	if err != nil {
		return 0, err
	}
	return j.Meta.AddUndoRestore(ctx, buf.Bytes(), time.Now().UnixMilli(), p.Undoes, undone.Plan.Undoes, redo, copies...)
}

// BatchDone records the progress.
func (j *MetaJournal) BatchDone(ctx context.Context, id int64, n int) error {
	if err := failpoint.Inject("restore.batch-done"); err != nil {
		return err
	}
	return j.Meta.SetRestoreProgress(ctx, id, n)
}

// Failed marks the restore failed, with the redo of the batch when a sync
// failed, in one statement.
func (j *MetaJournal) Failed(ctx context.Context, id int64, e *BatchError) error {
	if err := failpoint.Inject("restore.failed"); err != nil {
		return err
	}
	redo := -1
	if e.Redo {
		redo = e.Start
	}
	return j.Meta.FailRestore(ctx, id, redo)
}

// Committed marks the restore committed.
func (j *MetaJournal) Committed(ctx context.Context, id int64) error {
	if err := failpoint.Inject("restore.committed"); err != nil {
		return err
	}
	return j.Meta.FinishRestore(ctx, id, store.RestoreCommitted, time.Now().UnixMilli())
}

// Load reads and decodes restore id.
func (j *MetaJournal) Load(ctx context.Context, id int64) (Record, error) {
	row, err := j.Meta.Restore(ctx, id)
	if err != nil {
		return Record{}, err
	}
	var e entry
	if err := gob.NewDecoder(bytes.NewReader(row.Plan)).Decode(&e); err != nil {
		return Record{}, fmt.Errorf("restore %d: decode the plan: %w", id, err)
	}
	if len(e.Pre) != len(e.Plan.Items) {
		return Record{}, fmt.Errorf("restore %d: %d checkpoint states for %d items", id, len(e.Pre), len(e.Plan.Items))
	}
	return Record{ID: id, State: row.State, Plan: e.Plan, Policy: e.Policy, Pre: e.Pre,
		Progress: row.Progress, Redo: row.RedoBatch, CreatedAtMS: row.CreatedAtMS}, nil
}

// Restart marks a failed restore applying again.
func (j *MetaJournal) Restart(ctx context.Context, id int64) error {
	if err := failpoint.Inject("restore.restart"); err != nil {
		return err
	}
	ok, err := j.Meta.RestartRestore(ctx, id)
	if err == nil && !ok {
		err = fmt.Errorf("restore %d: %w", id, ErrNotFailed)
	}
	return err
}

// RollingBack sets the progress back to 0, with the redo of a batch.
func (j *MetaJournal) RollingBack(ctx context.Context, id int64, redo int) error {
	if err := failpoint.Inject("restore.rollback"); err != nil {
		return err
	}
	return j.Meta.ResetRestoreProgress(ctx, id, redo)
}

// Redo records the redo of a batch of an applying restore.
func (j *MetaJournal) Redo(ctx context.Context, id int64, start int) error {
	return j.Meta.SetRestoreRedo(ctx, id, start)
}

// RolledBack marks the restore rolled back. The rollback of an undo
// puts back the partial result of the restore it closed, which is
// reopened as failed in the same transaction (section 5.7.8).
func (j *MetaJournal) RolledBack(ctx context.Context, id int64) error {
	if err := failpoint.Inject("restore.rolled-back"); err != nil {
		return err
	}
	rec, err := j.Load(ctx, id)
	if err != nil {
		return err
	}
	return j.Meta.RollBackRestore(ctx, id, rec.Plan.Undoes, time.Now().UnixMilli())
}

// Unfinished lists the applying and failed restores.
func (j *MetaJournal) Unfinished(ctx context.Context) ([]int64, error) {
	return j.Meta.UnfinishedRestores(ctx)
}

// Resume applies a failed restore again: a second restore.apply of its
// plan, with the conflict policy it was started with (section 5.7.4). It
// goes on from the journal's progress, in the same restore, and writes
// again in full every batch from a pending redo on. A batch that fails marks the
// restore failed again.
func (a *Applier) Resume(ctx context.Context, id int64, policy ConflictPolicy) ([]Result, error) {
	rec, err := a.Journal.Load(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("restore resume: %w", err)
	}
	if policy != rec.Policy {
		return nil, fmt.Errorf("restore resume %d: %w: %q, started with %q", id, ErrPolicyMismatch, policy, rec.Policy)
	}
	if rec.State != store.RestoreFailed {
		return nil, fmt.Errorf("restore resume %d: %w", id, ErrNotFailed)
	}
	if err := a.Journal.Restart(ctx, id); err != nil {
		return nil, fmt.Errorf("restore resume: journal: %w", err)
	}
	a.removeTemps(rec.ID, rec.Plan.Items)
	r := a.newRun(rec.Plan, rec.Policy, rec.Pre)
	r.id = rec.ID
	return r.forward(ctx, rec.Progress, rec.Redo, true)
}

// Recovered is what Recover did with one unfinished restore.
type Recovered struct {
	ID       int64
	State    store.RestoreState // the state it is left in, -1 when it cannot be read
	Results  []Result           // of the resume
	Rollback []Result           // of the rollback, after a resume that failed
	Err      error              // why the resume failed, or why nothing was done
	// What restore.list reports (T1.7.12): when the restore was recorded,
	// its items, how many were done with before the resume began, and, after
	// a rollback, the items it left as they are for want of a copy.
	CreatedAtMS int64
	Total, From int
	Left        []Result
}

// Recover is what daemon start runs for the restores of a workspace (spec
// section 4.3 step 5). It removes the temporary files of every unfinished
// restore. It resumes each applying one, which a crash interrupted, and
// rolls it back to its pre-restore checkpoint when the resume fails; such
// a restore is marked failed only when the rollback fails too. A failed
// restore is left as it is (step 6). A canceled ctx leaves the restore
// applying, for the next start.
func (a *Applier) Recover(ctx context.Context) ([]Recovered, error) {
	ids, err := a.Journal.Unfinished(ctx)
	if err != nil {
		return nil, fmt.Errorf("restore recover: %w", err)
	}
	var out []Recovered
	for _, id := range ids {
		rec, err := a.Journal.Load(ctx, id)
		if err != nil {
			out = append(out, Recovered{ID: id, State: -1, Err: err})
			continue
		}
		a.removeTemps(rec.ID, rec.Plan.Items)
		got := Recovered{ID: id, State: rec.State}
		if rec.State == store.RestoreApplying {
			got = a.recover(ctx, rec)
		}
		got.CreatedAtMS, got.Total, got.From = rec.CreatedAtMS, len(rec.Plan.Items), rec.Progress
		if got.State == store.RestoreRolledBack {
			for i, it := range rec.Plan.Items {
				if why := rec.Pre[i].Reason; why != "" {
					got.Left = append(got.Left, Result{it.Path, Skipped, why})
				}
			}
		}
		out = append(out, got)
		if err := ctx.Err(); err != nil {
			return out, err
		}
	}
	return out, nil
}

// recover resumes the applying restore rec, and rolls it back when the
// resume fails.
func (a *Applier) recover(ctx context.Context, rec Record) Recovered {
	got := Recovered{ID: rec.ID, State: store.RestoreApplying}
	r := a.newRun(rec.Plan, rec.Policy, rec.Pre)
	r.id = rec.ID
	got.Results, got.Err = r.forward(ctx, rec.Progress, rec.Redo, false)
	if got.Err == nil {
		got.State = store.RestoreCommitted
		return got
	}
	be := &BatchError{Start: rec.Progress, End: rec.Progress, Err: got.Err}
	errors.As(got.Err, &be)
	if ctx.Err() != nil {
		// A failed sync is recorded even when the start is canceled: the
		// next start must not trust what is in the page cache.
		if be.Redo {
			if err := a.Journal.Redo(context.WithoutCancel(ctx), rec.ID, be.Start); err != nil {
				got.Err = errors.Join(got.Err, fmt.Errorf("restore recover: journal: %w", err))
			}
		}
		return got
	}
	redo := -1
	if be.Redo {
		redo = be.Start
	}
	var err error
	got.Rollback, err = a.rollback(ctx, rec, redo)
	if err == nil {
		got.State = store.RestoreRolledBack
		return got
	}
	got.Err = errors.Join(got.Err, fmt.Errorf("restore rollback: %w", err))
	if ctx.Err() != nil {
		return got
	}
	if err := a.Journal.Failed(context.WithoutCancel(ctx), rec.ID, be); err != nil {
		got.Err = errors.Join(got.Err, fmt.Errorf("restore recover: journal: %w", err))
		return got
	}
	got.State = store.RestoreFailed
	return got
}

// rollback brings back the pre-restore copy of every item of rec that has
// one and holds the restore's target now; the conflict rule skips any
// other (spec section 4.2). An item the checkpoint did not capture stays
// as it is. A captured state without its stored copy fails the rollback
// before it changes anything, so the restore never ends rolled back while
// such a path holds the restore's target. The journal first sets the
// progress to 0, with redo, so that a resume after a crash in the rollback
// checks every item again.
func (a *Applier) rollback(ctx context.Context, rec Record, redo int) ([]Result, error) {
	var items []Item
	var pre []Snapshot
	for i, it := range rec.Plan.Items {
		s, want := rec.Pre[i], targetState(it)
		if s.Reason != "" || s.State == want {
			continue
		}
		back := Item{Path: it.Path, Expected: want}
		if !s.State.Absent {
			if s.Copy == nil {
				return nil, fmt.Errorf("%s: the checkpoint has no copy", it.Path)
			}
			back.Target = s.Copy
		}
		items = append(items, back)
		// The current content, the restore's target, is in the store.
		pre = append(pre, Snapshot{State: want})
	}
	if err := a.Journal.RollingBack(ctx, rec.ID, redo); err != nil {
		return nil, fmt.Errorf("journal: %w", err)
	}
	r := a.newRun(Plan{Items: items}, PolicySkip, pre)
	r.id = rec.ID
	a.removeTemps(rec.ID, items)
	if err := r.batches(ctx, 0, -1, func(int) error { return nil }); err != nil {
		return r.handled(), err
	}
	if err := a.Journal.RolledBack(ctx, rec.ID); err != nil {
		return r.handled(), fmt.Errorf("journal: %w", err)
	}
	return r.handled(), nil
}

// targetState is the state item it restores.
func targetState(it Item) State {
	if it.Target == nil {
		return State{Absent: true}
	}
	return State{Symlink: it.Target.Symlink, Object: it.Target.Object}
}

// removeTemps removes the temporary files of restore id from the folders
// of items: the names that start with a dot and end in .rws-tmp-<id>,
// which both forms of tempName have. A folder that cannot be opened or
// read is left: a temporary file in it makes the next write there fail.
func (a *Applier) removeTemps(id int64, items []Item) {
	r := &run{a: a}
	suffix := ".rws-tmp-" + strconv.FormatInt(id, 10)
	seen := map[string]bool{}
	for _, it := range items {
		dir := path.Dir(it.Path)
		if seen[dir] {
			continue
		}
		seen[dir] = true
		fd, err := r.openParent(it.Path, false)
		if err != nil {
			continue
		}
		dup, err := unix.Dup(fd)
		if err != nil {
			unix.Close(fd)
			continue
		}
		f := os.NewFile(uintptr(dup), dir)
		names, _ := f.Readdirnames(-1)
		f.Close()
		for _, n := range names {
			if strings.HasPrefix(n, ".") && strings.HasSuffix(n, suffix) {
				_ = unix.Unlinkat(fd, n, 0)
			}
		}
		unix.Close(fd)
	}
}
