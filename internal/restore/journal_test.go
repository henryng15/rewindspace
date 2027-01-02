package restore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"pgregory.net/rapid"

	"github.com/henryng15/rewindspace/internal/osfs"
	"github.com/henryng15/rewindspace/internal/store"
)

// storing is a pre-restore checkpoint that stores what it captures, with
// its mode and mtime, as T1.4.4 will.
type storing struct {
	e      *env
	fail   map[string]Reason
	noCopy map[string]bool // captured, but given without the copy
}

func (s *storing) Snapshot(ctx context.Context, paths []string) ([]Snapshot, error) {
	out := make([]Snapshot, len(paths))
	for i, p := range paths {
		if why := s.fail[p]; why != "" {
			out[i] = Snapshot{Reason: why}
			continue
		}
		full := filepath.Join(s.e.root, p)
		var st unix.Stat_t
		switch err := unix.Lstat(full, &st); {
		case errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR):
			out[i] = Snapshot{State: State{Absent: true}}
			continue
		case err != nil:
			return nil, err
		}
		link := st.Mode&unix.S_IFMT == unix.S_IFLNK
		var content []byte
		if link {
			target, err := os.Readlink(full)
			if err != nil {
				return nil, err
			}
			content = []byte(target)
		} else {
			var err error
			if content, err = os.ReadFile(full); err != nil {
				return nil, err
			}
		}
		id, err := s.e.objs.Put(ctx, content)
		if err != nil {
			return nil, err
		}
		s.e.objs.Release(id)
		out[i] = Snapshot{State: State{Symlink: link, Object: id},
			Copy: &Version{Symlink: link, Object: id, Size: int64(len(content)), Mode: int64(st.Mode), MtimeNS: st.Mtim.Nano()}}
		if s.noCopy[p] {
			out[i].Copy = nil
		}
	}
	return out, nil
}

// spy is the journal of a workspace that logs the batches recorded and
// keeps the id of the restore it began.
type spy struct {
	*MetaJournal
	id  int64
	log *[]string
	// batchDone runs before a batch is recorded; its error is the
	// journal's.
	batchDone func(n int) error
}

func (s *spy) Begin(ctx context.Context, p Plan, policy ConflictPolicy, pre []Snapshot) (int64, error) {
	id, err := s.MetaJournal.Begin(ctx, p, policy, pre)
	s.id = id
	return id, err
}

func (s *spy) BatchDone(ctx context.Context, id int64, n int) error {
	*s.log = append(*s.log, fmt.Sprint("batch-done ", n))
	if s.batchDone != nil {
		if err := s.batchDone(n); err != nil {
			return err
		}
	}
	return s.MetaJournal.BatchDone(ctx, id, n)
}

// journaled is an applier with the journal of e and a checkpoint that
// stores.
func (e *env) journaled() (*Applier, *spy) {
	root, err := filepath.EvalSymlinks(e.root)
	e.must(err)
	j := &spy{MetaJournal: &MetaJournal{Meta: e.meta}, log: new([]string)}
	return &Applier{Root: root, Objects: e.objs, GitLinks: filepath.Join(e.dir, "gitlinks"), Snapshots: &storing{e: e},
		Journal: j}, j
}

func (e *env) load(j Journal, id int64) Record {
	e.t.Helper()
	rec, err := j.Load(context.Background(), id)
	e.must(err)
	return rec
}

func setBatch(t *testing.T, n int) {
	old := batchItems
	t.Cleanup(func() { batchItems = old })
	batchItems = n
}

func (e *env) inode(rel string) uint64 {
	e.t.Helper()
	var st unix.Stat_t
	e.must(unix.Lstat(filepath.Join(e.root, rel), &st))
	return st.Ino
}

// hookRename runs fn at each call of renameat, with the call to make.
func hookRename(t *testing.T, fn func(n int, rename func() error) error) {
	old, n := renameat, 0
	t.Cleanup(func() { renameat = old })
	renameat = func(fd int, from string, dirfd int, to string) error {
		n++
		return fn(n, func() error { return old(fd, from, dirfd, to) })
	}
}

// interrupted applies items with policy skip and stops, as a crash would,
// right after the n-th rename over an existing file: the restore stays
// applying. The rename must not be the last item of its batch.
func (e *env) interrupted(a *Applier, n int, items ...Item) {
	e.t.Helper()
	e.interruptedPlan(a, n, Plan{Items: items})
}

// interruptedPlan is interrupted with the plan p.
func (e *env) interruptedPlan(a *Applier, n int, p Plan) {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := renameat
	defer func() { renameat = old }()
	calls := 0
	renameat = func(fd int, from string, dirfd int, to string) error {
		err := old(fd, from, dirfd, to)
		if calls++; calls == n {
			cancel()
		}
		return err
	}
	if _, err := a.Apply(ctx, p, PolicySkip); !errors.Is(err, context.Canceled) {
		e.t.Fatalf("interrupted apply: %v, want canceled", err)
	}
}

func (e *env) recover(a *Applier) []Recovered {
	e.t.Helper()
	got, err := a.Recover(context.Background())
	e.must(err)
	return got
}

func TestJournalRecordsTheRestore(t *testing.T) {
	setBatch(t, 2)
	e := newEnv(t)
	a, j := e.journaled()
	items := []Item{e.write("a", "old", "new"), e.remove("b", "old"), e.write("c", "", "new")}
	e.apply(a, PolicyOverwrite, items...)
	rec := e.load(j, j.id)
	if rec.State != store.RestoreCommitted || rec.Progress != 3 || rec.Redo != -1 || rec.Policy != PolicyOverwrite {
		t.Errorf("record %+v", rec)
	}
	if len(rec.Plan.Items) != 3 || rec.Plan.Items[1].Path != "b" || rec.Plan.Items[1].Target != nil ||
		*rec.Plan.Items[0].Target != *items[0].Target || rec.Plan.Items[2].Expected != (State{Absent: true}) {
		t.Errorf("plan %+v", rec.Plan.Items)
	}
	if len(rec.Pre) != 3 || rec.Pre[0].Copy == nil || rec.Pre[0].State.Object != e.id("old") || !rec.Pre[2].State.Absent {
		t.Errorf("checkpoint %+v", rec.Pre)
	}
	if !slices.Equal(*j.log, []string{"batch-done 2", "batch-done 3"}) {
		t.Errorf("batches %v", *j.log)
	}
	if ids, err := j.Unfinished(context.Background()); err != nil || len(ids) != 0 {
		t.Errorf("unfinished %v, %v", ids, err)
	}
}

// T1.4.3: a Failed restore is not resumed on daemon start, and its
// temporary files are removed.
func TestRecoverLeavesAFailedRestore(t *testing.T) {
	e := newEnv(t)
	a, j := e.journaled()
	items := []Item{e.write("a", "old", "new"), e.write("d/b", "old", "new")}
	hookRename(t, func(int, func() error) error { return unix.ENOSPC })
	if _, err := a.Apply(context.Background(), Plan{Items: items}, PolicySkip); !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("apply: %v", err)
	}
	renameat = unix.Renameat
	id := j.id
	for _, name := range []string{fmt.Sprintf(".a.rws-tmp-%d", id), fmt.Sprintf("d/.b~1.rws-tmp-%d", id), ".a.rws-tmp-99"} {
		e.disk(name, "left")
	}
	got := e.recover(a)
	if len(got) != 1 || got[0].ID != id || got[0].State != store.RestoreFailed || got[0].Err != nil || len(got[0].Results) != 0 {
		t.Errorf("recovered %+v", got)
	}
	if rec := e.load(j, id); rec.State != store.RestoreFailed {
		t.Errorf("state %v", rec.State)
	}
	if e.read("a") != "old" || e.read("d/b") != "old" {
		t.Errorf("resumed: %q %q", e.read("a"), e.read("d/b"))
	}
	if e.read(".a.rws-tmp-99") != "left" {
		t.Error("the temporary file of another restore was removed")
	}
	e.must(os.Remove(filepath.Join(e.root, ".a.rws-tmp-99")))
	e.noTemps()
}

// T1.4.3: a resume after a crash between the renames of a batch treats the
// already-renamed and already-unlinked items as done, and runs the
// batch's second syncfs before it records the batch, also when every item
// of it is done.
func TestRecoverAfterCrashBetweenRenames(t *testing.T) {
	t.Run("between renames", func(t *testing.T) {
		e := newEnv(t)
		a, j := e.journaled()
		e.interrupted(a, 2, e.write("a", "old", "new"), e.remove("b", "old"), e.write("c", "old", "new"), e.write("d", "old", "new"))
		if e.read("a") != "new" || e.read("b") != "-" || e.read("c") != "new" || e.read("d") != "old" {
			t.Fatalf("after the interruption: %q %q %q %q", e.read("a"), e.read("b"), e.read("c"), e.read("d"))
		}
		e.disk(fmt.Sprintf(".d.rws-tmp-%d", j.id), "torn") // a crash leaves it
		*j.log = nil
		hook(t, func(int) error { *j.log = append(*j.log, "syncfs"); return nil })
		got := e.recover(a)
		if len(got) != 1 || got[0].State != store.RestoreCommitted || got[0].Err != nil {
			t.Fatalf("recovered %+v", got)
		}
		wantOutcomes(t, outcomes(got[0].Results), map[string]string{"a": "done", "b": "done", "c": "done", "d": "applied"})
		if !slices.Equal(*j.log, []string{"syncfs", "syncfs", "batch-done 4"}) {
			t.Errorf("order %v", *j.log)
		}
		if e.read("d") != "new" || e.load(j, j.id).State != store.RestoreCommitted {
			t.Errorf("d %q", e.read("d"))
		}
		e.noTemps()
	})
	t.Run("all done", func(t *testing.T) {
		e := newEnv(t)
		a, j := e.journaled()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		j.batchDone = func(int) error { cancel(); return context.Canceled }
		if _, err := a.Apply(ctx, Plan{Items: []Item{e.write("a", "old", "new"), e.remove("b", "old")}}, PolicySkip); err == nil {
			t.Fatal("apply recorded its batch")
		}
		j.batchDone = nil
		if rec := e.load(j, j.id); rec.State != store.RestoreApplying || rec.Progress != 0 {
			t.Fatalf("record %+v", rec)
		}
		*j.log = nil
		hook(t, func(int) error { *j.log = append(*j.log, "syncfs"); return nil })
		got := e.recover(a)
		wantOutcomes(t, outcomes(got[0].Results), map[string]string{"a": "done", "b": "done"})
		if !slices.Equal(*j.log, []string{"syncfs", "syncfs", "batch-done 2"}) || got[0].State != store.RestoreCommitted {
			t.Errorf("order %v, recovered %+v", *j.log, got)
		}
	})
}

// failedWithRedo applies a, b, c and the delete of d in batches of two,
// with the second syncfs of the second batch failing: the restore is
// failed with a redo of that batch.
func (e *env) failedWithRedo(a *Applier, j *spy) {
	e.t.Helper()
	setBatch(e.t, 2)
	items := []Item{e.write("a", "old", "new"), e.write("b", "old", "new"), e.write("c", "old", "new"), e.remove("d", "old")}
	old := syncfs
	defer func() { syncfs = old }()
	n := 0
	syncfs = func(fd int) error {
		if n++; n == 4 {
			return unix.EIO
		}
		return old(fd)
	}
	_, err := a.Apply(context.Background(), Plan{Items: items}, PolicySkip)
	var be *BatchError
	if !errors.As(err, &be) || !be.Redo || be.Start != 2 {
		e.t.Fatalf("apply: %v", err)
	}
	if rec := e.load(j, j.id); rec.State != store.RestoreFailed || rec.Progress != 2 || rec.Redo != 2 {
		e.t.Fatalf("record %+v", rec)
	}
}

// T1.4.3: after a syncfs error the batch is redone from the store: its
// items that already hold their target are written again, and a pending
// redo stays when the resume fails for another reason.
func TestResumeRedoesTheBatchAfterSyncfsError(t *testing.T) {
	e := newEnv(t)
	a, j := e.journaled()
	e.failedWithRedo(a, j)
	ino := map[string]uint64{"a": e.inode("a"), "b": e.inode("b"), "c": e.inode("c")}
	if e.read("c") != "new" || e.read("d") != "-" {
		t.Fatalf("after the failure: %q %q", e.read("c"), e.read("d"))
	}
	hookRename(t, func(int, func() error) error { return unix.ENOSPC })
	if _, err := a.Resume(context.Background(), j.id, PolicySkip); !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("resume: %v", err)
	}
	if rec := e.load(j, j.id); rec.State != store.RestoreFailed || rec.Redo != 2 {
		t.Fatalf("record %+v", rec)
	}
	renameat = unix.Renameat
	res, err := a.Resume(context.Background(), j.id, PolicySkip)
	e.must(err)
	wantOutcomes(t, outcomes(res), map[string]string{"c": "applied", "d": "done"})
	if e.inode("c") == ino["c"] || e.inode("a") != ino["a"] || e.inode("b") != ino["b"] {
		t.Errorf("rewritten: c %v, a %v, b %v", e.inode("c") != ino["c"], e.inode("a") != ino["a"], e.inode("b") != ino["b"])
	}
	if rec := e.load(j, j.id); rec.State != store.RestoreCommitted || rec.Redo != -1 || rec.Progress != 4 {
		t.Errorf("record %+v", rec)
	}
	if e.read("c") != "new" || e.read("d") != "-" {
		t.Errorf("content %q %q", e.read("c"), e.read("d"))
	}
	e.noTemps()
}

// T1.4.3: a kill during the redo leads to a second full redo at the next
// resume.
func TestKillDuringRedoRedoesAgain(t *testing.T) {
	e := newEnv(t)
	a, j := e.journaled()
	e.failedWithRedo(a, j)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hookRename(t, func(n int, rename func() error) error {
		err := rename()
		cancel()
		return err
	})
	if _, err := a.Resume(ctx, j.id, PolicySkip); !errors.Is(err, context.Canceled) {
		t.Fatalf("resume: %v", err)
	}
	renameat = unix.Renameat
	if rec := e.load(j, j.id); rec.State != store.RestoreApplying || rec.Redo != 2 {
		t.Fatalf("record %+v", rec)
	}
	ino := e.inode("c")
	got := e.recover(a)
	wantOutcomes(t, outcomes(got[0].Results), map[string]string{"c": "applied", "d": "done"})
	if e.inode("c") == ino || got[0].State != store.RestoreCommitted {
		t.Errorf("c rewritten %v, recovered %+v", e.inode("c") != ino, got)
	}
}

// T1.4.3: an interrupted restore whose resume fails at daemon start is
// rolled back to its pre-restore checkpoint, not marked failed.
func TestRecoverRollsBackWhenTheResumeFails(t *testing.T) {
	e := newEnv(t)
	a, j := e.journaled()
	items := []Item{e.write("a", "old", "new"), e.remove("b", "old"), e.write("c", "old", "new"),
		e.write("d/n", "", "new"), e.write("q", "old", "new"), e.write("z", "old", "new")}
	e.disk("q", "new") // already restored: nothing to roll back
	e.interrupted(a, 2, items...)
	hook(t, func(n int) error {
		if n == 1 {
			return unix.EIO
		}
		return nil
	})
	got := e.recover(a)
	if len(got) != 1 || got[0].State != store.RestoreRolledBack || !errors.Is(got[0].Err, unix.EIO) {
		t.Fatalf("recovered %+v", got)
	}
	wantOutcomes(t, outcomes(got[0].Rollback), map[string]string{"a": "applied", "b": "applied", "c": "applied", "d/n": "done", "z": "done"})
	for p, want := range map[string]string{"a": "old", "b": "old", "c": "old", "d/n": "-", "q": "new", "z": "old"} {
		if e.read(p) != want {
			t.Errorf("%s = %q, want %q", p, e.read(p), want)
		}
	}
	fi, err := os.Stat(filepath.Join(e.root, "a"))
	e.must(err)
	if fi.Mode().Perm() != 0o644 || fi.ModTime().UnixNano() != 7 {
		t.Errorf("a: mode %v, mtime %d", fi.Mode(), fi.ModTime().UnixNano())
	}
	if rec := e.load(j, j.id); rec.State != store.RestoreRolledBack {
		t.Errorf("state %v", rec.State)
	}
	e.noTemps()
}

// failedRollback leaves a restore of a (new) and b (old to new), in
// batches of one, failed after a rollback at daemon start that failed too:
// its progress is 0 and the redo of batch 1 is pending.
func failedRollback(t *testing.T) (*env, *Applier, *spy) {
	t.Helper()
	setBatch(t, 1)
	e := newEnv(t)
	a, j := e.journaled()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	j.batchDone = func(n int) error {
		if n == 2 {
			cancel()
			return context.Canceled
		}
		return nil
	}
	if _, err := a.Apply(ctx, Plan{Items: []Item{e.write("a", "", "new"), e.write("b", "old", "new")}}, PolicySkip); err == nil {
		t.Fatal("apply recorded its last batch")
	}
	j.batchDone = nil
	if rec := e.load(j, j.id); rec.State != store.RestoreApplying || rec.Progress != 1 {
		t.Fatalf("record %+v", rec)
	}
	undoSync := failSyncfsAt(1)
	defer undoSync()
	oldRename := renameat
	defer func() { renameat = oldRename }()
	renameat = func(int, string, int, string) error { return unix.ENOSPC }
	got := e.recover(a)
	if len(got) != 1 || got[0].State != store.RestoreFailed || !errors.Is(got[0].Err, unix.ENOSPC) {
		t.Fatalf("recovered %+v", got)
	}
	if rec := e.load(j, j.id); rec.State != store.RestoreFailed || rec.Progress != 0 || rec.Redo != 1 {
		t.Fatalf("record %+v", rec)
	}
	if e.read("a") != "-" || e.read("b") != "new" {
		t.Fatalf("after the rollback: %q %q", e.read("a"), e.read("b"))
	}
	return e, a, j
}

// failSyncfsAt makes the n-th call of syncfs from now fail, until undo.
func failSyncfsAt(n int) (undo func()) {
	old, calls := syncfs, 0
	syncfs = func(fd int) error {
		if calls++; calls == n {
			return unix.EIO
		}
		return old(fd)
	}
	return func() { syncfs = old }
}

// T1.4.3: when the rollback after a failed resume also fails, the restore
// is marked failed. The rollback set its progress back to 0, so the resume
// the user starts later applies again the items it rolled back.
func TestRecoverMarksFailedWhenTheRollbackFails(t *testing.T) {
	e, a, j := failedRollback(t)
	res, err := a.Resume(context.Background(), j.id, PolicySkip)
	e.must(err)
	wantOutcomes(t, outcomes(res), map[string]string{"a": "applied", "b": "applied"})
	if e.read("a") != "new" || e.read("b") != "new" || e.load(j, j.id).State != store.RestoreCommitted {
		t.Errorf("after the resume: %q %q", e.read("a"), e.read("b"))
	}
}

// T1.4.3 review: a batch recorded before the batch with a pending redo
// keeps the redo. After a rollback reset the progress below it, a resume
// killed after its first batch still rewrites the redo batch later.
func TestRedoSurvivesAnEarlierBatch(t *testing.T) {
	e, a, j := failedRollback(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	hook(t, func(int) error {
		if calls++; calls == 3 { // the first syncfs of batch 1
			cancel()
		}
		return nil
	})
	if _, err := a.Resume(ctx, j.id, PolicySkip); !errors.Is(err, context.Canceled) {
		t.Fatalf("resume: %v", err)
	}
	if rec := e.load(j, j.id); rec.State != store.RestoreApplying || rec.Progress != 1 || rec.Redo != 1 {
		t.Fatalf("record %+v, want progress 1 and the redo of batch 1", rec)
	}
	syncfs = osfs.SyncFS
	ino := e.inode("b")
	got := e.recover(a)
	wantOutcomes(t, outcomes(got[0].Results), map[string]string{"b": "applied"})
	if e.inode("b") == ino || got[0].State != store.RestoreCommitted {
		t.Errorf("b rewritten %v, recovered %+v", e.inode("b") != ino, got)
	}
	if rec := e.load(j, j.id); rec.Redo != -1 {
		t.Errorf("redo %d after the commit", rec.Redo)
	}
}

// T1.4.3 review: at daemon start, a resume whose syncfs fails while the
// start is canceled records the redo, and the restore stays applying.
func TestRecoverRecordsTheRedoWhenCanceled(t *testing.T) {
	e := newEnv(t)
	a, j := e.journaled()
	e.interrupted(a, 1, e.write("a", "old", "new"), e.write("b", "old", "new"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hook(t, func(n int) error {
		if n == 2 { // the second syncfs, after the renames
			cancel()
			return unix.EIO
		}
		return nil
	})
	got, err := a.Recover(ctx)
	if !errors.Is(err, context.Canceled) || len(got) != 1 || got[0].State != store.RestoreApplying {
		t.Fatalf("recover: %v, %+v", err, got)
	}
	if rec := e.load(j, j.id); rec.State != store.RestoreApplying || rec.Redo != 0 {
		t.Fatalf("record %+v, want applying with the redo of batch 0", rec)
	}
}

// T1.4.3 review: a rollback with an item whose captured state has no
// stored copy fails before it changes anything, so the restore ends failed,
// not rolled back while that path still holds the restore's target.
func TestRollbackFailsOnAnItemWithoutCopy(t *testing.T) {
	e := newEnv(t)
	a, j := e.journaled()
	a.Snapshots.(*storing).noCopy = map[string]bool{"b": true}
	e.interrupted(a, 2, e.write("a", "old", "new"), e.write("b", "old", "new"), e.write("c", "old", "new"))
	defer failSyncfsAt(1)()
	got := e.recover(a)
	if len(got) != 1 || got[0].State != store.RestoreFailed || len(got[0].Rollback) != 0 {
		t.Fatalf("recovered %+v", got)
	}
	if e.read("a") != "new" || e.read("b") != "new" || e.read("c") != "old" {
		t.Errorf("content %q %q %q", e.read("a"), e.read("b"), e.read("c"))
	}
	if rec := e.load(j, j.id); rec.State != store.RestoreFailed {
		t.Errorf("state %v", rec.State)
	}
}

// applyingWithLaterRedo leaves the restore of failedRollback applying, as
// after a kill during the first batch of a resume: progress 0 and the redo
// of batch 1 pending. b holds its target only in the page cache, as far as
// the journal knows.
func applyingWithLaterRedo(t *testing.T) (*env, *Applier, *spy) {
	t.Helper()
	e, a, j := failedRollback(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := syncfs
	defer func() { syncfs = old }()
	syncfs = func(fd int) error { cancel(); return old(fd) }
	if _, err := a.Resume(ctx, j.id, PolicySkip); !errors.Is(err, context.Canceled) {
		t.Fatalf("resume: %v", err)
	}
	if rec := e.load(j, j.id); rec.State != store.RestoreApplying || rec.Progress != 0 || rec.Redo != 1 {
		t.Fatalf("record %+v", rec)
	}
	return e, a, j
}

// rewritesB checks that the resume res, after which the restore must be
// committed, wrote b again from the store: a new file, with its content.
func (e *env) rewritesB(j *spy, ino uint64, res []Result) {
	e.t.Helper()
	if o := outcomes(res)["b"]; o != "applied" || e.inode("b") == ino || e.read("b") != "new" {
		e.t.Errorf("b: %s, rewritten %v, content %q; want it written again from the store", o, e.inode("b") != ino, e.read("b"))
	}
	if rec := e.load(j, j.id); rec.State != store.RestoreCommitted || rec.Redo != -1 {
		e.t.Errorf("record %+v", rec)
	}
}

// T1.4.3 review round 2: a resume whose earlier batch fails on syncfs keeps
// the redo of the later batch: the next resume writes b again.
func TestRedoRangeSurvivesAFailedResume(t *testing.T) {
	e, a, j := failedRollback(t)
	undo := failSyncfsAt(1) // batch 0's first syncfs
	_, err := a.Resume(context.Background(), j.id, PolicySkip)
	undo()
	if !errors.Is(err, unix.EIO) {
		t.Fatalf("resume: %v", err)
	}
	if rec := e.load(j, j.id); rec.State != store.RestoreFailed || rec.Progress != 0 || rec.Redo != 0 {
		t.Fatalf("record %+v", rec)
	}
	ino := e.inode("b")
	res, err := a.Resume(context.Background(), j.id, PolicySkip)
	e.must(err)
	e.rewritesB(j, ino, res)
}

// T1.4.3 review round 2: a canceled daemon start whose resume fails on
// syncfs in an earlier batch keeps the redo of the later batch.
func TestRedoRangeSurvivesACanceledRecover(t *testing.T) {
	e, a, j := applyingWithLaterRedo(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := syncfs
	syncfs = func(int) error { cancel(); return unix.EIO }
	_, err := a.Recover(ctx)
	syncfs = old
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("recover: %v", err)
	}
	if rec := e.load(j, j.id); rec.State != store.RestoreApplying || rec.Redo != 0 {
		t.Fatalf("record %+v", rec)
	}
	ino := e.inode("b")
	got := e.recover(a)
	e.rewritesB(j, ino, got[0].Results)
}

// T1.4.3 review round 2: a rollback that starts with the redo of an earlier
// batch, then fails, keeps the redo of the later batch.
func TestRedoRangeSurvivesAFailedRollback(t *testing.T) {
	e, a, j := applyingWithLaterRedo(t)
	undoSync := failSyncfsAt(1)
	oldRename := renameat
	renameat = func(int, string, int, string) error { return unix.ENOSPC }
	got := e.recover(a)
	undoSync()
	renameat = oldRename
	if len(got) != 1 || got[0].State != store.RestoreFailed {
		t.Fatalf("recovered %+v", got)
	}
	if rec := e.load(j, j.id); rec.State != store.RestoreFailed || rec.Progress != 0 || rec.Redo != 0 {
		t.Fatalf("record %+v", rec)
	}
	ino := e.inode("b")
	res, err := a.Resume(context.Background(), j.id, PolicySkip)
	e.must(err)
	e.rewritesB(j, ino, res)
}

// T1.4.3 review round 3: recording a batch done keeps a lowered redo. A
// resume killed in batch 1, after batch 0 was redone and recorded, leaves
// the redo of batch 0, so the daemon start still writes b again.
func TestRedoRangeSurvivesBatchDone(t *testing.T) {
	e, a, j := failedRollback(t)
	undo := failSyncfsAt(1) // batch 0's first syncfs
	_, err := a.Resume(context.Background(), j.id, PolicySkip)
	undo()
	if !errors.Is(err, unix.EIO) {
		t.Fatalf("resume: %v", err)
	}
	if rec := e.load(j, j.id); rec.State != store.RestoreFailed || rec.Progress != 0 || rec.Redo != 0 {
		t.Fatalf("record %+v", rec)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old, calls := syncfs, 0
	syncfs = func(fd int) error {
		if calls++; calls == 3 { // batch 1's first syncfs
			cancel()
		}
		return old(fd)
	}
	_, err = a.Resume(ctx, j.id, PolicySkip)
	syncfs = old
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("resume: %v", err)
	}
	if rec := e.load(j, j.id); rec.State != store.RestoreApplying || rec.Progress != 1 || rec.Redo != 0 {
		t.Fatalf("record %+v", rec)
	}
	ino := e.inode("b")
	got := e.recover(a)
	if len(got) != 1 {
		t.Fatalf("recovered %+v", got)
	}
	e.rewritesB(j, ino, got[0].Results)
}

// T1.4.3 review round 3: a redo inside a batch, as after a daemon upgrade
// that changed the batch size, still rewrites the batch that holds it.
func TestRedoInsideABatchRewritesIt(t *testing.T) {
	e, a, j := failedRollback(t) // batches of 1, redo 1
	setBatch(t, 2)
	ino := e.inode("b")
	res, err := a.Resume(context.Background(), j.id, PolicySkip)
	e.must(err)
	e.rewritesB(j, ino, res)
}

// T1.4.3: a second apply of a failed restore with the same policy goes on
// in the same restore; another policy is refused (-32602 over IPC).
func TestResumePolicy(t *testing.T) {
	e := newEnv(t)
	a, j := e.journaled()
	hookRename(t, func(int, func() error) error { return unix.ENOSPC })
	if _, err := a.Apply(context.Background(), Plan{Items: []Item{e.write("a", "old", "new")}}, PolicySkip); err == nil {
		t.Fatal("apply did not fail")
	}
	renameat = unix.Renameat
	id := j.id
	if _, err := a.Resume(context.Background(), id, PolicyOverwrite); !errors.Is(err, ErrPolicyMismatch) {
		t.Fatalf("resume with another policy: %v", err)
	}
	if rec := e.load(j, id); rec.State != store.RestoreFailed || e.read("a") != "old" {
		t.Fatalf("after the refusal: %v, %q", rec.State, e.read("a"))
	}
	res, err := a.Resume(context.Background(), id, PolicySkip)
	e.must(err)
	wantOutcomes(t, outcomes(res), map[string]string{"a": "applied"})
	if rec := e.load(j, id); rec.State != store.RestoreCommitted || e.read("a") != "new" {
		t.Errorf("after the resume: %v, %q", rec.State, e.read("a"))
	}
	if _, err := j.Load(context.Background(), id+1); !errors.Is(err, store.ErrNoRestore) {
		t.Errorf("a second restore: %v", err)
	}
	if _, err := a.Resume(context.Background(), id, PolicySkip); !errors.Is(err, ErrNotFailed) {
		t.Errorf("resume of a committed restore: %v", err)
	}
}

// Invariant 6: resuming an interrupted restore any number of times yields
// the same final state as one uninterrupted run.
func TestInvariantIdempotentResume(t *testing.T) {
	e := newEnv(t)
	root, batch := e.root, batchItems
	states := []string{"-", "old", "mine", "new"}
	rapid.Check(t, func(rt *rapid.T) {
		e.root = filepath.Join(root, "w")
		e.must(os.RemoveAll(e.root))
		e.must(os.MkdirAll(e.root, 0o755))
		a, j := e.journaled()
		batchItems = rapid.IntRange(1, 3).Draw(rt, "batch")
		policy := rapid.SampledFrom([]ConflictPolicy{PolicySkip, PolicyOverwrite}).Draw(rt, "policy")
		var plan Plan
		want := map[string]string{}
		for i := range rapid.IntRange(1, 6).Draw(rt, "n") {
			rel := fmt.Sprintf("d%d/f%d", i%2, i)
			draw := func(label string) string { return rapid.SampledFrom(states).Draw(rt, rel+label) }
			expected, target, now := draw("expected"), draw("target"), draw("now")
			it := Item{Path: rel, Expected: State{Absent: true}}
			if expected != "-" {
				it.Expected = State{Object: e.id(expected)}
			}
			if target != "-" {
				it.Target = e.target(target)
			}
			if now != "-" {
				e.disk(rel, now)
			}
			plan.Items = append(plan.Items, it)
			want[rel] = now
			if now == expected || policy == PolicyOverwrite {
				want[rel] = target
			}
		}
		// Each run stops right after the k-th change it makes.
		stops := rapid.SliceOfN(rapid.IntRange(1, 8), 0, 3).Draw(rt, "stops")
		stopAt := func(k int) (context.Context, func()) {
			ctx, cancel := context.WithCancel(context.Background())
			n := 0
			after := func() {
				if n++; n == k {
					cancel()
				}
			}
			renameat = func(fd int, from string, dirfd int, to string) error {
				defer after()
				return unix.Renameat(fd, from, dirfd, to)
			}
			unlinkat = func(fd int, name string, flags int) error {
				defer after()
				return unix.Unlinkat(fd, name, flags)
			}
			syncfs = func(fd int) error {
				defer after()
				return osfs.SyncFS(fd)
			}
			return ctx, cancel
		}
		defer func() { renameat, unlinkat, syncfs, batchItems = unix.Renameat, unix.Unlinkat, osfs.SyncFS, batch }()
		started := false
		for i, k := range stops {
			ctx, cancel := stopAt(k)
			var err error
			if !started {
				_, err = a.Apply(ctx, plan, policy)
				started = true
			} else {
				_, err = a.Recover(ctx)
			}
			stopped := ctx.Err() != nil
			cancel()
			if err != nil && !stopped {
				rt.Fatalf("run %d: %v", i, err)
			}
		}
		renameat, unlinkat, syncfs = unix.Renameat, unix.Unlinkat, osfs.SyncFS
		if !started {
			_, err := a.Apply(context.Background(), plan, policy)
			e.must(err)
		}
		e.recover(a)
		if ids, err := j.Unfinished(context.Background()); err != nil || len(ids) != 0 {
			rt.Fatalf("unfinished %v, %v", ids, err)
		}
		for rel, w := range want {
			if got := e.read(rel); got != w {
				rt.Fatalf("%s = %q, want %q (stops %v)", rel, got, w, stops)
			}
		}
		e.noTemps()
	})
}

func TestRemoveTempsKeepsOtherFiles(t *testing.T) {
	e := newEnv(t)
	a, _ := e.journaled()
	for _, name := range []string{".a.rws-tmp-3", "d/.b~4.rws-tmp-3", "a.rws-tmp-3", ".a.rws-tmp-31", ".a.rws-tmp-3.x", "d/.c.rws-tmp-2"} {
		e.disk(name, "x")
	}
	a.removeTemps(3, []Item{{Path: "a"}, {Path: "d/b"}, {Path: "gone/c"}})
	var left []string
	e.must(filepath.WalkDir(e.root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			left = append(left, strings.TrimPrefix(p, e.root+"/"))
		}
		return err
	}))
	slices.Sort(left)
	if want := []string{".a.rws-tmp-3.x", ".a.rws-tmp-31", "a.rws-tmp-3", "d/.c.rws-tmp-2"}; !slices.Equal(left, want) {
		t.Errorf("left %v, want %v", left, want)
	}
}
