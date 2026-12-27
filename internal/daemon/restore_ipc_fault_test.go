//go:build failpoint

package daemon

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/henryng15/rewindspace/internal/failpoint"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// T1.4.6 (section 5.7.4): a restore whose fsync fails ends Failed; a
// second restore.apply of its plan with another conflict_policy gives
// -32602, and with the same one resumes it, returns the same restore_id
// and commits.
func TestRestoreIPCResumeFailed(t *testing.T) {
	t.Cleanup(failpoint.Reset)
	r, id, root, _, v1 := failingStore(t)
	cl := newIPCClient(t, r)
	plan := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1}).PlanID
	if err := failpoint.Set("restore.fsync", failpoint.Error, 1); err != nil {
		t.Fatal(err)
	}
	failed := cl.apply(plan, "skip")
	if end := cl.ended(failed); end.State != proto.RestoreFailed || !strings.Contains(end.Error, "fsync") {
		t.Fatalf("restore ended %+v, want failed on its fsync", end)
	}
	cl.fails(proto.CodeInvalidParams, proto.MethodRestoreApply, proto.RestoreApplyParams{PlanID: plan, ConflictPolicy: "overwrite"})
	if resumed := cl.apply(plan, "skip"); resumed != failed {
		t.Fatalf("resume gave restore %d, want %d", resumed, failed)
	}
	if end := cl.ended(failed); end.State != proto.RestoreCommitted {
		t.Fatalf("resumed restore ended %+v, want committed", end)
	}
	wantFile(t, filepath.Join(root, "f1"), "v1")
}

// T1.4.6 review, finding 1: a failed restore is resumed after the daemon
// restarted, through a plan of kind resume that names it by restore_id;
// another conflict_policy gives -32602, and a restore that is not failed
// gives no resume plan.
func TestRestoreIPCResumeAfterRestart(t *testing.T) {
	t.Cleanup(failpoint.Reset)
	r, id, root, _, v1 := failingStore(t)
	cl := newIPCClient(t, r)
	plan := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1}).PlanID
	if err := failpoint.Set("restore.fsync", failpoint.Error, 1); err != nil {
		t.Fatal(err)
	}
	failed := cl.apply(plan, "skip")
	if end := cl.ended(failed); end.State != proto.RestoreFailed {
		t.Fatalf("restore ended %+v, want failed", end)
	}
	r = restart(t, r)
	waitStatus(t, r, id, inState(proto.StateProtected))
	cl = newIPCClient(t, r)
	cl.fails(proto.CodeInvalidParams, proto.MethodRestoreApply, proto.RestoreApplyParams{PlanID: plan, ConflictPolicy: "skip"})
	resume := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindResume, RestoreID: failed})
	if !slices.Equal(resume.ItemsPreview, []proto.RestoreItem{{Path: "f1", Change: "write"}}) {
		t.Fatalf("resume plan %+v", resume)
	}
	cl.fails(proto.CodeInvalidParams, proto.MethodRestoreApply, proto.RestoreApplyParams{PlanID: resume.PlanID, ConflictPolicy: "overwrite"})
	if got := cl.apply(resume.PlanID, "skip"); got != failed {
		t.Fatalf("resume gave restore %d, want %d", got, failed)
	}
	if end := cl.ended(failed); end.State != proto.RestoreCommitted || end.Done != 1 {
		t.Fatalf("resumed restore ended %+v, want committed", end)
	}
	wantFile(t, filepath.Join(root, "f1"), "v1")
	cl.fails(proto.CodeInvalidParams, proto.MethodRestorePlan, proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindResume, RestoreID: failed})
}

// T1.4.6 review, finding 2: a journal write that fails after the restore
// is recorded (here its commit) records the restore failed: the last
// restore.progress says failed, nothing is left applying, the workspace
// can be paused, and the restore is resumed.
func TestRestoreIPCJournalWriteFails(t *testing.T) {
	t.Cleanup(failpoint.Reset)
	r, id, root, _, v1 := failingStore(t)
	cl := newIPCClient(t, r)
	plan := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1}).PlanID
	if err := failpoint.Set("restore.committed", failpoint.Error, 1); err != nil {
		t.Fatal(err)
	}
	failed := cl.apply(plan, "skip")
	if end := cl.ended(failed); end.State != proto.RestoreFailed || end.Error == "" {
		t.Fatalf("restore ended %+v, want failed with its error", end)
	}
	if st := queryInt(t, r, id, `SELECT state FROM restores WHERE id = ?`, failed); st != int64(store.RestoreFailed) {
		t.Fatalf("restore state %d, want failed", st)
	}
	pause(t, r, id)
	resume(t, r, id)
	waitStatus(t, r, id, inState(proto.StateProtected))
	cl.applied(cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindResume, RestoreID: failed}).PlanID)
	wantFile(t, filepath.Join(root, "f1"), "v1")
}

// T1.4.6 review 2, should-fix 1: when the engine's write of failed fails
// after a sync error, the write run() makes keeps the redo of the batch.
func TestRestoreIPCFailedWriteKeepsRedo(t *testing.T) {
	t.Cleanup(failpoint.Reset)
	r, id, _, _, v1 := failingStore(t)
	cl := newIPCClient(t, r)
	plan := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1}).PlanID
	if err := failpoint.Set("restore.fsync", failpoint.Error, 1); err != nil {
		t.Fatal(err)
	}
	if err := failpoint.Also("restore.failed", failpoint.Error, 1); err != nil {
		t.Fatal(err)
	}
	failed := cl.apply(plan, "skip")
	if end := cl.ended(failed); end.State != proto.RestoreFailed {
		t.Fatalf("restore ended %+v, want failed", end)
	}
	if n := failpoint.Hits()["restore.failed"]; n != 2 {
		t.Fatalf("restore.failed called %d times, want 2 (the engine's write, then run's)", n)
	}
	if redo := queryInt(t, r, id, `SELECT coalesce(redo_batch, -1) FROM restores WHERE id = ?`, failed); redo != 0 {
		t.Fatalf("redo_batch %d, want 0: the batch whose fsync failed", redo)
	}
}
