package daemon

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/restore"
	"github.com/henryng15/rewindspace/internal/store"
)

// restoreList is restore.list.
func (cl *ipcClient) restoreList(ws string, since int64) proto.RestoreListResult {
	cl.t.Helper()
	var res proto.RestoreListResult
	cl.must(proto.MethodRestoreList, proto.RestoreListParams{WorkspaceID: ws, SinceMS: since}, &res)
	return res
}

// T1.7.12: restore.list gives the restores recorded since a time, newest
// first, and for those the daemon's start resumed, how: the items it left
// as they were, and how many were done before the interruption. A failed
// restore and one of an earlier start have no recovered.
func TestRestoreList(t *testing.T) {
	r, id, root := idle(t, "d")
	ctx := context.Background()
	before := time.Now().UnixMilli()
	if got := newIPCClient(t, r).restoreList(id, 0); len(got.Restores) != 0 || got.DaemonStartedAtMS < before {
		t.Fatalf("with no restore: %+v", got)
	}
	meta, err := store.OpenExistingMeta(ctx, filepath.Join(r.dataDir, workspacesDir, id))
	if err != nil {
		t.Fatal(err)
	}
	defer meta.Close()
	j := &restore.MetaJournal{Meta: meta}
	// Items that delete a file: done at once when it is gone, a conflict
	// when another file is there.
	begin := func(rels ...string) int64 {
		var plan restore.Plan
		var pre []restore.Snapshot
		for _, rel := range rels {
			plan.Items = append(plan.Items, restore.Item{Path: rel, Expected: restore.State{Object: [32]byte{1}}})
			pre = append(pre, restore.Snapshot{State: restore.State{Absent: true}})
		}
		rid, err := j.Begin(ctx, plan, restore.PolicySkip, pre)
		if err != nil {
			t.Fatal(err)
		}
		return rid
	}
	writeFile(t, filepath.Join(root, "busy"), "mine")
	failed := begin("x")
	if err := j.Failed(ctx, failed, &restore.BatchError{End: 1}); err != nil {
		t.Fatal(err)
	}
	applying := begin("a", "busy")
	if err := j.BatchDone(ctx, applying, 1); err != nil {
		t.Fatal(err)
	}
	r = restart(t, r)
	cl := newIPCClient(t, r)
	got := cl.restoreList(id, before)
	if len(got.Restores) != 2 {
		t.Fatalf("restores %+v, want 2", got.Restores)
	}
	a, f := got.Restores[0], got.Restores[1]
	if a.RestoreID != applying || a.State != proto.RestoreCommitted || a.CreatedAtMS < before ||
		a.CreatedAtMS >= got.DaemonStartedAtMS || a.FinishedAtMS < a.CreatedAtMS || a.Recovered == nil {
		t.Fatalf("resumed restore %+v, daemon started %d", a, got.DaemonStartedAtMS)
	}
	rec := a.Recovered
	want := proto.RestorePath{Path: "busy", Reason: "conflict"}
	if rec.Outcome != proto.RecoveredResumed || rec.Done != 1 || rec.Total != 2 || rec.Unreported != 1 ||
		len(rec.Skipped) != 1 || rec.Skipped[0] != want {
		t.Errorf("recovered %+v", rec)
	}
	if f.RestoreID != failed || f.State != proto.RestoreFailed || f.FinishedAtMS != 0 || f.Recovered != nil {
		t.Errorf("failed restore %+v", f)
	}
	if after := cl.restoreList(id, time.Now().UnixMilli()+1); len(after.Restores) != 0 {
		t.Errorf("since later: %+v", after.Restores)
	}
	// Recovered is kept in memory only.
	r = restart(t, r)
	got = newIPCClient(t, r).restoreList(id, before)
	if len(got.Restores) != 2 || got.Restores[0].State != proto.RestoreCommitted || got.Restores[0].Recovered != nil {
		t.Errorf("after another start: %+v", got.Restores)
	}
}
