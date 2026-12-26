package restore

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/store"
)

// T1.4.4: the plan of Undo restore puts back the pre-restore copy of each
// item whose checkpoint captured a state other than the restore's target,
// expecting the target; an item the checkpoint did not capture is left
// out of the items and listed as not restorable with the checkpoint's
// reason, one captured without its copy is not restorable, and a path whose
// current content cannot be captured is expected as the target on disk
// (section 5.7.5).
func TestUndoRestorePlan(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, j := e.journaled()
	snap := a.Snapshots.(*storing)
	snap.fail = map[string]Reason{"refused": QuotaReached}
	snap.noCopy = map[string]bool{"nocopy": true}
	items := []Item{
		e.write("a", "old", "new"), e.remove("b", "old"), e.write("c", "", "new"),
		e.write("same", "new", "new"), e.write("refused", "old", "new"), e.write("nocopy", "old", "new"),
		e.write("k.pem", "old", "new"), e.write("changed.pem", "old", "new"),
	}
	e.apply(a, PolicySkip, items...)
	committed := j.id
	e.disk("changed.pem", "mine")
	rec := e.load(j, committed)
	copyOf := func(rel string) *Version {
		for i, it := range rec.Plan.Items {
			if it.Path == rel {
				return rec.Pre[i].Copy
			}
		}
		return nil
	}

	p, err := e.p.UndoRestore(ctx, committed)
	e.must(err)
	if p.Kind != KindUndo || p.Undoes != committed || p.Rewrite || p.Files != 3 || p.Deletes != 1 {
		t.Errorf("plan %+v", p)
	}
	want := map[string]Item{
		"a":     {Path: "a", Target: copyOf("a"), Expected: State{Object: e.id("new")}},
		"b":     {Path: "b", Target: copyOf("b"), Expected: State{Absent: true}},
		"c":     {Path: "c", Expected: State{Object: e.id("new")}},
		"k.pem": {Path: "k.pem", Target: copyOf("k.pem"), Expected: State{Object: e.id("new")}},
	}
	if len(p.Items) != len(want) {
		t.Errorf("items %+v, want %d", p.Items, len(want))
	}
	for _, it := range p.Items {
		w, ok := want[it.Path]
		if !ok || it.Expected != w.Expected || (it.Target == nil) != (w.Target == nil) ||
			it.Target != nil && (it.Target.Object != w.Target.Object || it.Target.Mode != w.Target.Mode || it.Target.MtimeNS != w.Target.MtimeNS) {
			t.Errorf("item %+v (target %+v), want %+v (target %+v)", it, it.Target, w, w.Target)
		}
	}
	wantEntries(t, "uncovered", p.Uncovered, Entry{"k.pem", SecretFile})
	// T1.4.4 review, finding 2: a path the checkpoint did not capture is
	// listed with its reason, since the undo leaves it as it is.
	wantEntries(t, "not restorable", p.NotRestorable, Entry{"changed.pem", ChangedSince}, Entry{"nocopy", Corrupt},
		Entry{"refused", QuotaReached})

	// An applying restore cannot be undone, nor an unknown one.
	applying, err := j.Begin(ctx, Plan{Items: []Item{{Path: "x", Expected: State{Absent: true}}}}, PolicySkip,
		[]Snapshot{{State: State{Absent: true}}})
	e.must(err)
	if _, err := e.p.UndoRestore(ctx, applying); !errors.Is(err, store.ErrRestoreNotUndoable) {
		t.Errorf("undo of an applying restore: %v, want ErrRestoreNotUndoable", err)
	}
	if _, err := e.p.UndoRestore(ctx, 99); !errors.Is(err, store.ErrNoRestore) {
		t.Errorf("undo of an unknown restore: %v, want ErrNoRestore", err)
	}
}

// T1.4.4 (spec section 4.3 step 6): a batch fails after half its renames;
// Undo restore reverts those items too, closes the failed restore as
// rolled back as its apply starts, and writes again from the store the
// items that hold their pre-restore copy already (section 5.7.7, a
// rollback whose sync failed). The undo is itself undoable.
func TestUndoRestoreOfAFailedBatch(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, j := e.journaled()
	items := []Item{e.write("a", "old a", "new"), e.write("b", "old b", "new"), e.write("c", "old c", "new"), e.remove("d", "old d")}
	fail := true
	hookRename(t, func(n int, rename func() error) error {
		if fail && n == 3 {
			return unix.ENOSPC
		}
		return rename()
	})
	if _, err := a.Apply(ctx, Plan{Items: items}, PolicySkip); !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("apply: %v, want ENOSPC", err)
	}
	failed := j.id
	if rec := e.load(j, failed); rec.State != store.RestoreFailed || rec.Progress != 0 {
		t.Fatalf("restore %+v, want failed in its first batch", rec)
	}
	for rel, want := range map[string]string{"a": "new", "b": "new", "c": "old c", "d": "old d"} {
		if got := e.read(rel); got != want {
			t.Fatalf("%s = %q after the failed batch, want %q", rel, got, want)
		}
	}
	fail = false
	inode := e.inode("c")

	p, err := e.p.UndoRestore(ctx, failed)
	e.must(err)
	if !p.Rewrite || len(p.Items) != 4 {
		t.Fatalf("plan %+v, want 4 items written again", p)
	}
	res, err := a.Apply(ctx, p, PolicySkip)
	e.must(err)
	undo := j.id
	for _, r := range res {
		if r.Outcome == Skipped {
			t.Errorf("undo skipped %+v", r)
		}
	}
	for rel, want := range map[string]string{"a": "old a", "b": "old b", "c": "old c", "d": "old d"} {
		if got := e.read(rel); got != want {
			t.Errorf("%s = %q after the undo, want %q", rel, got, want)
		}
	}
	if e.inode("c") == inode {
		t.Error("c, which held its pre-restore copy, was not written again from the store")
	}
	if rec := e.load(j, failed); rec.State != store.RestoreRolledBack {
		t.Errorf("failed restore is %v after its undo, want rolled back", rec.State)
	}
	if rec := e.load(j, undo); rec.State != store.RestoreCommitted || rec.Plan.Undoes != failed {
		t.Errorf("undo %+v, want committed", rec)
	}
	if _, err := a.Resume(ctx, failed, PolicySkip); !errors.Is(err, ErrNotFailed) {
		t.Errorf("resume of the undone restore: %v, want ErrNotFailed", err)
	}
	e.noTemps()

	// Undo of the undo: the restore's content again.
	p, err = e.p.UndoRestore(ctx, undo)
	e.must(err)
	if p.Rewrite || len(p.Items) != 2 {
		t.Errorf("plan of the undo of the undo %+v, want a and b", p)
	}
	_, err = a.Apply(ctx, p, PolicySkip)
	e.must(err)
	for rel, want := range map[string]string{"a": "new", "b": "new", "c": "old c", "d": "old d"} {
		if got := e.read(rel); got != want {
			t.Errorf("%s = %q after the undo of the undo, want %q", rel, got, want)
		}
	}
}

// T1.4.4: a crash during the undo of a failed restore leaves the undo
// applying with the redo of every batch, so daemon start writes again
// the items that hold their pre-restore copy; the failed restore stays
// rolled back.
func TestUndoRestoreRedoSurvivesACrash(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, j := e.journaled()
	items := []Item{e.write("a", "old a", "new"), e.write("b", "old b", "new"), e.write("c", "old c", "new")}
	fail := true
	hookRename(t, func(n int, rename func() error) error {
		if fail && n == 2 {
			return unix.ENOSPC
		}
		return rename()
	})
	if _, err := a.Apply(ctx, Plan{Items: items}, PolicySkip); !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("apply: %v, want ENOSPC", err)
	}
	failed := j.id
	fail = false
	p, err := e.p.UndoRestore(ctx, failed)
	e.must(err)
	// The crash comes right after the undo's first rename.
	e.interruptedPlan(a, 1, p)
	undo := j.id
	if rec := e.load(j, undo); rec.State != store.RestoreApplying || rec.Redo != 0 {
		t.Fatalf("undo after the crash %+v, want applying with redo 0", rec)
	}
	if rec := e.load(j, failed); rec.State != store.RestoreRolledBack {
		t.Fatalf("failed restore is %v, want rolled back once its undo started", rec.State)
	}
	inode := e.inode("b")
	got := e.recover(a)
	if len(got) != 1 || got[0].ID != undo || got[0].State != store.RestoreCommitted {
		t.Fatalf("recovered %+v", got)
	}
	for rel, want := range map[string]string{"a": "old a", "b": "old b", "c": "old c"} {
		if got := e.read(rel); got != want {
			t.Errorf("%s = %q after the recovery, want %q", rel, got, want)
		}
	}
	if e.inode("b") == inode {
		t.Error("b, which held its pre-restore copy, was not written again at the resume")
	}
}

// T1.4.4: the undo of a failed restore that has nothing to revert (no
// item the checkpoint captured) still closes it as rolled back, so it
// does not stay partial, and its plan lists every path as not
// restorable with the checkpoint's reason (review, finding 2).
func TestUndoRestoreWithNothingToRevert(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, j := e.journaled()
	a.Snapshots.(*storing).fail = map[string]Reason{"a": QuotaReached, "c": StoreFull}
	hook(t, func(int) error { return unix.EIO })
	items := []Item{e.write("a", "old", "new"), e.write("c", "old", "new")}
	if _, err := a.Apply(ctx, Plan{Items: items}, PolicySkip); !errors.Is(err, unix.EIO) {
		t.Fatalf("apply: %v, want EIO", err)
	}
	failed := j.id
	p, err := e.p.UndoRestore(ctx, failed)
	e.must(err)
	if len(p.Items) != 0 {
		t.Fatalf("plan %+v, want no items", p)
	}
	wantEntries(t, "not restorable", p.NotRestorable, Entry{"a", QuotaReached}, Entry{"c", StoreFull})
	if _, err := a.Apply(ctx, p, PolicySkip); err != nil {
		t.Fatal(err)
	}
	if rec := e.load(j, failed); rec.State != store.RestoreRolledBack {
		t.Errorf("failed restore is %v after its undo, want rolled back", rec.State)
	}
	if rec := e.load(j, j.id); j.id == failed || rec.State != store.RestoreCommitted {
		t.Errorf("undo %d: %+v, want committed", j.id, rec)
	}
}

// failedRestore applies a, b, c and the delete of d, and fails the batch
// at the rename of c: a and b hold the restore's content, c and d not.
// The returned switch turns the renames that fail on and off.
func failedRestore(t *testing.T, e *env, a *Applier, j *spy) (id int64, fail *bool) {
	t.Helper()
	fail = new(bool)
	*fail = true
	hookRename(t, func(n int, rename func() error) error {
		if *fail {
			if n == 3 {
				return unix.ENOSPC
			}
		}
		return rename()
	})
	items := []Item{e.write("a", "old a", "new"), e.write("b", "old b", "new"), e.write("c", "old c", "new"), e.remove("d", "old d")}
	if _, err := a.Apply(context.Background(), Plan{Items: items}, PolicySkip); !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("apply: %v, want ENOSPC", err)
	}
	*fail = false
	return j.id, fail
}

// partial checks that the workspace holds the partial result of
// failedRestore and that restore id is failed again, and can be resumed.
func (e *env) partial(a *Applier, j *spy, id int64) {
	e.t.Helper()
	for rel, want := range map[string]string{"a": "new", "b": "new", "c": "old c", "d": "old d"} {
		if got := e.read(rel); got != want {
			e.t.Errorf("%s = %q, want the partial restore's %q", rel, got, want)
		}
	}
	if rec := e.load(j, id); rec.State != store.RestoreFailed {
		e.t.Fatalf("restore %d is %v, want failed again: its partial result is back", id, rec.State)
	}
	if _, err := e.p.UndoRestore(context.Background(), id); err != nil {
		e.t.Errorf("undo of the reopened restore: %v", err)
	}
	if _, err := a.Resume(context.Background(), id, PolicySkip); err != nil {
		e.t.Fatalf("resume of the reopened restore: %v", err)
	}
	for rel, want := range map[string]string{"a": "new", "b": "new", "c": "new", "d": "-"} {
		if got := e.read(rel); got != want {
			e.t.Errorf("%s = %q after the resume, want %q", rel, got, want)
		}
	}
}

// T1.4.4 review, finding 1 (orchestrator decision, provisional of
// 2026-12-26): when the undo of a failed restore crashes and daemon
// start rolls it back because its resume fails, the partial restore is
// back on disk, so the restore is reopened as failed in the transaction
// that closes the undo, and can be resumed or undone again.
func TestRollbackOfAnUndoReopensTheRestore(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, j := e.journaled()
	failed, _ := failedRestore(t, e, a, j)
	p, err := e.p.UndoRestore(ctx, failed)
	e.must(err)
	e.interruptedPlan(a, 1, p) // a holds its pre-restore copy, b not
	undo := j.id
	// The resume of the undo fails at its first rename; the rollback works.
	once := true
	hookRename(t, func(_ int, rename func() error) error {
		if once {
			once = false
			return unix.ENOSPC
		}
		return rename()
	})
	got := e.recover(a)
	if len(got) != 1 || got[0].ID != undo || got[0].State != store.RestoreRolledBack {
		t.Fatalf("recovered %+v, want the undo rolled back", got)
	}
	e.partial(a, j, failed)
}

// T1.4.4 review, finding 1: the same when a failed undo of a failed
// restore is itself undone.
func TestUndoOfAFailedUndoReopensTheRestore(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, j := e.journaled()
	failed, fail := failedRestore(t, e, a, j)
	p, err := e.p.UndoRestore(ctx, failed)
	e.must(err)
	*fail = true // the undo's renames: a, then b fails
	hookRename(t, func(n int, rename func() error) error {
		if *fail && n == 2 {
			return unix.ENOSPC
		}
		return rename()
	})
	if _, err := a.Apply(ctx, p, PolicySkip); !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("undo: %v, want ENOSPC", err)
	}
	*fail = false
	undo := j.id
	p, err = e.p.UndoRestore(ctx, undo)
	e.must(err)
	if _, err := a.Apply(ctx, p, PolicySkip); err != nil {
		t.Fatal(err)
	}
	if rec := e.load(j, undo); rec.State != store.RestoreRolledBack {
		t.Errorf("failed undo is %v after its undo, want rolled back", rec.State)
	}
	e.partial(a, j, failed)
}

// T1.4.4 review, finding 3: a committed restore past the checkpoint
// retention cannot be undone, since GC may have removed its pre-restore
// copies; a failed one can, since GC does not run while it is open.
func TestUndoRestorePastRetention(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, j := e.journaled()
	e.apply(a, PolicySkip, e.write("a", "old", "new"))
	committed := j.id
	failed, _ := failedRestore(t, e, a, j)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(e.dir, store.MetaFileName))
	e.must(err)
	defer db.Close()
	old := time.Now().Add(-31 * 24 * time.Hour).UnixMilli()
	_, err = db.Exec(`UPDATE restores SET created_at_ms = ? WHERE id IN (?, ?)`, old, committed, failed)
	e.must(err)
	if p, err := e.p.UndoRestore(ctx, committed); err == nil {
		t.Errorf("undo of a committed restore past retention: plan %+v, want an error", p)
	}
	if _, err := e.p.UndoRestore(ctx, failed); err != nil {
		t.Errorf("undo of an old failed restore: %v", err)
	}
}
