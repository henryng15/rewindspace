//go:build failpoint

package daemon

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/failpoint"
	"github.com/henryng15/rewindspace/internal/restore"
	"github.com/henryng15/rewindspace/internal/store"
)

// T1.4.4 review, finding 4: a group commit of the checkpoint's versions
// that fails takes no checkpoint.
func TestPreRestoreCheckpointCommitFails(t *testing.T) {
	t.Cleanup(failpoint.Reset)
	r, id, _, _, _ := failingStore(t)
	checkpoints := queryInt(t, r, id, `SELECT count(*) FROM checkpoints`)
	if err := failpoint.Set("object-commit", failpoint.Error, 1); err != nil {
		t.Fatal(err)
	}
	if got, err := captureOf(r, id).Snapshot(context.Background(), []string{"f1", "f2"}); err == nil {
		t.Errorf("snapshot %+v with a failed commit: no error", got)
	}
	if n := queryInt(t, r, id, `SELECT count(*) FROM checkpoints`); n != checkpoints {
		t.Errorf("%d checkpoints, want %d: none taken", n, checkpoints)
	}
}

// T1.4.5: when Begin fails, the restore is never recorded and changes
// nothing: its pre-restore copies stay in no action, also after a
// restart, instead of being grouped as another source's changes.
func TestCopiesOfARestoreNotBegunStayOutOfTheTimeline(t *testing.T) {
	t.Cleanup(failpoint.Reset)
	r, id, root, _, v1 := failingStore(t)
	ctx := context.Background()
	c := captureOf(r, id)
	plan, err := (&restore.Planner{Meta: c.meta, Objects: c.objs}).File(ctx, v1)
	if err != nil || len(plan.Items) != 1 {
		t.Fatalf("plan %+v, %v", plan, err)
	}
	before := newestVersion(t, r, id, "f1")
	if err := failpoint.Set("restore.begin", failpoint.Error, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := c.applier().Apply(ctx, plan, restore.PolicySkip); err == nil {
		t.Fatal("apply whose Begin fails: no error")
	}
	cp := newestVersion(t, r, id, "f1")
	if cp == before {
		t.Fatal("no pre-restore copy of f1 stored")
	}
	r = restart(t, r)
	writeFile(t, filepath.Join(root, "after"), "after")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	waitInAction(t, r, id, newestVersion(t, r, id, "after"))
	if a := actionOfVersion(t, r, id, cp); a != 0 {
		t.Errorf("the copy of a restore never recorded is in action %d (kind %d), want none", a, actionKind(t, r, id, cp))
	}
}

// T1.4.5: the writes of a failed restore that the user resumes join the
// restore's action.
func TestResumedRestoreJoinsItsAction(t *testing.T) {
	t.Cleanup(failpoint.Reset)
	r, id, root, plan := restoreF(t)
	ctx := context.Background()
	if err := failpoint.Set("restore.replace", failpoint.Error, 1); err != nil {
		t.Fatal(err)
	}
	a := captureOf(r, id).applier()
	if _, err := a.Apply(ctx, plan, restore.PolicySkip); err == nil {
		t.Fatal("apply whose replace fails: no error")
	}
	failpoint.Reset()
	rid := lastRestore(t, r, id)
	if res, err := a.Resume(ctx, rid, restore.PolicySkip); err != nil || len(res) != 1 || res[0].Outcome != restore.Applied {
		t.Fatalf("resume: %+v, %v", res, err)
	}
	if got := readFileOr(t, filepath.Join(root, "f")); got != "v1" {
		t.Fatalf("f = %q after the resume", got)
	}
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "f", content("v1"))
	write, cp := newestVersion(t, r, id, "f"), copyOf(t, r, id, 0)
	waitInAction(t, r, id, write)
	if a, want := actionOfVersion(t, r, id, write), actionOfVersion(t, r, id, cp); a != want {
		t.Errorf("the resumed write is in action %d (kind %d), want the restore's action %d", a, actionKind(t, r, id, write), want)
	}
}

// T1.4.5 review, S3: the resume at daemon start writes an item the plan
// listed as uncovered and then fails, and the rollback cannot bring that
// item back: its content is still the restore's write, which the
// reconcile scan of the start records in the restore's action.
func TestRestoreRolledBackAtStartKeepsUncoveredWrites(t *testing.T) {
	t.Cleanup(failpoint.Reset)
	r, id, root := idle(t)
	ctx := context.Background()
	writeFile(t, filepath.Join(root, "a"), "small")
	writeFile(t, filepath.Join(root, "b"), "b1")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	va, vb := newestVersion(t, r, id, "a"), newestVersion(t, r, id, "b")
	mustSet(t, r, id, "maxFileSizeMiB", "1")
	writeFile(t, filepath.Join(root, "a"), strings.Repeat("x", 2<<20)) // over the limit: uncovered
	writeFile(t, filepath.Join(root, "b"), "b2")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	time.Sleep(capture.RecheckDelay + 200*time.Millisecond)
	c := captureOf(r, id)
	planner := &restore.Planner{Meta: c.meta, Objects: c.objs}
	var plan restore.Plan
	for _, v := range []int64{va, vb} {
		p, err := planner.File(ctx, v)
		if err != nil || len(p.Items) != 1 {
			t.Fatalf("plan of version %d: %+v, %v", v, p, err)
		}
		plan.Items = append(plan.Items, p.Items...)
		plan.Uncovered = append(plan.Uncovered, p.Uncovered...)
	}
	if len(plan.Uncovered) != 1 || plan.Uncovered[0].Path != "a" {
		t.Fatalf("uncovered %+v, want a", plan.Uncovered)
	}
	actx, cancel := context.WithCancel(ctx)
	a := c.applier()
	a.Journal = cancelAfterBegin{a.Journal, cancel}
	if _, err := a.Apply(actx, plan, restore.PolicySkip); err == nil {
		t.Fatal("canceled apply: no error")
	}
	rid, cp := lastRestore(t, r, id), copyOf(t, r, id, 1)
	// The resume at start writes a, then fails on b.
	if err := failpoint.Set("restore.replace", failpoint.Error, 2); err != nil {
		t.Fatal(err)
	}
	r = restart(t, r)
	if st := queryInt(t, r, id, `SELECT state FROM restores WHERE id = ?`, rid); st != int64(store.RestoreRolledBack) {
		t.Fatalf("restore state %d, want rolled back", st)
	}
	if got := readFileOr(t, filepath.Join(root, "a")); got != "small" {
		t.Fatalf("a = %q after the rollback, want the restore's write", got)
	}
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "a", content("small"))
	write := newestVersion(t, r, id, "a")
	waitInAction(t, r, id, write)
	waitInAction(t, r, id, cp)
	if a, want := actionOfVersion(t, r, id, write), actionOfVersion(t, r, id, cp); a != want {
		t.Errorf("the restore's write of the uncovered a is in action %d (kind %d), want the restore's action %d", a,
			actionKind(t, r, id, write), want)
	}
}
