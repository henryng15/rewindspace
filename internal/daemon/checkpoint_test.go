package daemon

// T1.4.7 (second pull request): checkpoint.create over the socket.

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
)

// checkpointAction finds the action of the timeline that starts at seq.
func checkpointAction(t *testing.T, cl *ipcClient, id string, seq int64) proto.TimelineAction {
	t.Helper()
	var res proto.TimelineListResult
	cl.must(proto.MethodTimelineList, proto.TimelineListParams{WorkspaceID: id, Limit: proto.TimelineMaxLimit}, &res)
	for _, a := range res.Actions {
		if a.StartedSeq == seq && a.Kind == "manual_checkpoint" {
			return a
		}
	}
	t.Fatalf("no manual_checkpoint action at seq %d in %+v", seq, res.Actions)
	return proto.TimelineAction{}
}

func checkpointCount(t *testing.T, db *sql.DB) (n int64) {
	t.Helper()
	if err := db.QueryRow(`SELECT count(*) FROM checkpoints`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// checkpointCreate is checkpoint.create, which has to succeed.
func (cl *ipcClient) checkpointCreate(id, label string) proto.CheckpointCreateResult {
	cl.t.Helper()
	var res proto.CheckpointCreateResult
	cl.must(proto.MethodCheckpointCreate, proto.CheckpointCreateParams{WorkspaceID: id, Label: label}, &res)
	return res
}

// T1.4.7: checkpoint.create runs a barrier and stores a manual checkpoint
// (P1-FR-45) that timeline.list lists as a manual_checkpoint action with
// its label, trimmed, and its barrier_ok, at the seq it returns; other
// actions carry no barrier_ok. restore.plan of the kind checkpoint brings
// a file back to its state at the checkpoint. An empty label is allowed.
func TestCheckpointCreate(t *testing.T) {
	r, id, root := idle(t)
	cl := newIPCClient(t, r)
	f := filepath.Join(root, "f")
	writeFile(t, f, "one") // no barrier: the checkpoint's own makes it durable
	res := cl.checkpointCreate(id, "  before the refactor ")
	if res.CheckpointID == 0 || res.Seq == 0 || !res.BarrierOK || res.Gaps == nil || len(res.Gaps) != 0 {
		t.Fatalf("checkpoint.create %+v, want a checkpoint with barrier_ok and no gaps", res)
	}
	a := checkpointAction(t, cl, id, res.Seq)
	if a.Label != "before the refactor" || a.BarrierOK == nil || !*a.BarrierOK || a.Files != 0 || a.Paused {
		t.Errorf("the checkpoint's action %+v, want its label, barrier_ok true, no files", a)
	}
	if a.Restorable == nil || *a.Restorable != 0 {
		t.Errorf("the checkpoint's summary %v, want 0 at once", a.Restorable)
	}
	var tl proto.TimelineListResult
	cl.must(proto.MethodTimelineList, proto.TimelineListParams{WorkspaceID: id, Limit: proto.TimelineMaxLimit}, &tl)
	for _, o := range tl.Actions {
		if o.Kind != "manual_checkpoint" && o.BarrierOK != nil {
			t.Errorf("action %+v of kind %s carries barrier_ok", o, o.Kind)
		}
	}
	var got proto.ActionGetResult
	cl.must(proto.MethodActionGet, proto.ActionGetParams{WorkspaceID: id, ActionID: a.ActionID}, &got)
	if got.Action.BarrierOK == nil || !*got.Action.BarrierOK || len(got.Files) != 0 {
		t.Errorf("action.get of the checkpoint %+v, want barrier_ok and no files", got)
	}

	writeFile(t, f, "two")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	plan := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindCheckpoint, CheckpointID: res.CheckpointID})
	if len(plan.ItemsPreview) != 1 || plan.ItemsPreview[0] != (proto.RestoreItem{Path: "f", Change: "write"}) {
		t.Fatalf("restore.plan of the checkpoint %+v", plan)
	}
	cl.applied(plan.PlanID)
	wantFile(t, f, "one")

	empty := cl.checkpointCreate(id, "")
	if e := checkpointAction(t, cl, id, empty.Seq); e.Label != "" || empty.CheckpointID == res.CheckpointID {
		t.Errorf("a checkpoint without a label: %+v, action %+v", empty, e)
	}
}

// T1.4.7: a checkpoint whose barrier does not cover a folder (mode 000)
// is stored with barrier_ok false and the barrier's gaps, and the
// Timeline says barrier_ok false, so it is best-effort, not L2.
func TestCheckpointCreateGaps(t *testing.T) {
	skipRoot(t)
	r, id, root := idle(t, "denied")
	cl := newIPCClient(t, r)
	dir := filepath.Join(root, "denied")
	chmod(t, dir, 0)
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	res := cl.checkpointCreate(id, "with a gap")
	want := proto.BarrierGap{Path: "denied", Reason: proto.BarrierPermissionDenied}
	if res.BarrierOK || len(res.Gaps) != 1 || res.Gaps[0] != want {
		t.Fatalf("checkpoint.create %+v, want barrier_ok false and the gap %+v", res, want)
	}
	if a := checkpointAction(t, cl, id, res.Seq); a.BarrierOK == nil || *a.BarrierOK {
		t.Errorf("the checkpoint's action %+v, want barrier_ok false", a)
	}
}

// T1.4.7: checkpoint.create refuses, and stores nothing for, a malformed
// or unknown workspace_id and a label too long or with a
// control character (-32602); a paused workspace (workspace_paused,
// -32002, with its data); and a workspace unregistered with its history
// kept (-32602, T1.2.17 group E). A label of exactly the limit is taken.
func TestCheckpointCreateRefuses(t *testing.T) {
	r, id, _ := idle(t)
	cl := newIPCClient(t, r)
	db := openDB(t, r, id)
	before := checkpointCount(t, db)
	for _, p := range []proto.CheckpointCreateParams{
		{WorkspaceID: "nope", Label: "x"},
		{WorkspaceID: "0123456789abcdef0123456789abcdef", Label: "x"},
		{WorkspaceID: id, Label: strings.Repeat("é", proto.CheckpointMaxLabelBytes/2) + "x"},
		{WorkspaceID: id, Label: "two\nlines"},
		{WorkspaceID: id, Label: "bell\a"},
		{WorkspaceID: id, Label: "del\u007f inside"},
	} {
		cl.fails(proto.CodeInvalidParams, proto.MethodCheckpointCreate, p)
	}
	if n := checkpointCount(t, db); n != before {
		t.Errorf("checkpoints after refused calls: %d, want %d", n, before)
	}
	cl.checkpointCreate(id, strings.Repeat("é", proto.CheckpointMaxLabelBytes/2))
	before++

	pause(t, r, id)
	rerr := cl.fails(proto.CodeWorkspacePaused, proto.MethodCheckpointCreate, proto.CheckpointCreateParams{WorkspaceID: id, Label: "x"})
	var data proto.WorkspacePausedData
	if b, _ := json.Marshal(rerr.Data); json.Unmarshal(b, &data) != nil || data.WorkspaceID != id || data.PausedAt == 0 {
		t.Errorf("workspace_paused data %+v", rerr.Data)
	}
	if n := checkpointCount(t, db); n != before {
		t.Errorf("checkpoints after a refused call while paused: %d, want %d", n, before)
	}
	resume(t, r, id)
	mustUnregister(t, r, id, true)
	cl.fails(proto.CodeInvalidParams, proto.MethodCheckpointCreate, proto.CheckpointCreateParams{WorkspaceID: id, Label: "x"})
	if n := checkpointCount(t, db); n != before {
		t.Errorf("checkpoints after a refused call on kept history: %d, want %d", n, before)
	}
}

// T1.4.7 review: the label of a manual checkpoint is stored encrypted, as
// every label (architecture section 4.2), and no label is stored as NULL.
func TestCheckpointLabelAtRest(t *testing.T) {
	r, id, _ := idle(t)
	cl := newIPCClient(t, r)
	db := openDB(t, r, id)
	labelOf := func(seq int64) []byte {
		t.Helper()
		var label []byte
		if err := db.QueryRow(`SELECT label FROM actions WHERE kind = 5 AND started_seq = ?`, seq).Scan(&label); err != nil {
			t.Fatal(err)
		}
		return label
	}
	res := cl.checkpointCreate(id, "before the refactor")
	if label := labelOf(res.Seq); label == nil || strings.Contains(string(label), "before the refactor") {
		t.Errorf("stored label %q, want it sealed", label)
	}
	if label := labelOf(cl.checkpointCreate(id, "").Seq); label != nil {
		t.Errorf("stored label %q for no label, want NULL", label)
	}
}
