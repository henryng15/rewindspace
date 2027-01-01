package daemon

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/restore"
	"github.com/henryng15/rewindspace/internal/store"
)

// ipcClient is a connection to a daemon serving a registry on a real Unix
// socket, which keeps the restore.progress and storage.gc.finished
// notifications it gets.
type ipcClient struct {
	t        *testing.T
	conn     net.Conn
	id       int
	replies  chan ipcReply
	progress chan proto.RestoreProgressParams
	gcDone   chan proto.StorageGCFinishedParams
	// seen holds the applying notifications ended read.
	seen []proto.RestoreProgressParams
}

type ipcReply struct {
	result json.RawMessage
	err    *rpcError
}

// newIPCClient serves r on a Unix socket and returns a connection that has
// said hello.
func newIPCClient(t *testing.T, r *registry) *ipcClient {
	t.Helper()
	dir, err := os.MkdirTemp("", "rwsri")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, SocketName)
	ln, err := listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		newServer("test", r.log, r).serve(ctx, ln)
	}()
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	cl := &ipcClient{t: t, conn: conn, replies: make(chan ipcReply, 1), progress: make(chan proto.RestoreProgressParams, 1024),
		gcDone: make(chan proto.StorageGCFinishedParams, 64)}
	read := make(chan struct{})
	go func() {
		defer close(read)
		rd := bufio.NewReader(conn)
		for {
			line, err := rd.ReadBytes('\n')
			if err != nil {
				return
			}
			var msg struct {
				ID     *int            `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
				Result json.RawMessage `json:"result"`
				Error  *rpcError       `json:"error"`
			}
			if err := json.Unmarshal(line, &msg); err != nil {
				t.Errorf("message %s: %v", line, err)
				return
			}
			switch {
			case msg.ID != nil:
				cl.replies <- ipcReply{msg.Result, msg.Error}
			case msg.Method == proto.NotifyRestoreProgress:
				var p proto.RestoreProgressParams
				if err := json.Unmarshal(msg.Params, &p); err != nil {
					t.Errorf("restore.progress %s: %v", msg.Params, err)
				}
				cl.progress <- p
			case msg.Method == proto.NotifyStorageGCFinished:
				var p proto.StorageGCFinishedParams
				if err := json.Unmarshal(msg.Params, &p); err != nil {
					t.Errorf("storage.gc.finished %s: %v", msg.Params, err)
				}
				cl.gcDone <- p
			}
		}
	}()
	t.Cleanup(func() {
		conn.Close()
		<-read
		cancel()
		<-done
	})
	cl.must(proto.MethodHello, proto.HelloParams{Client: "test", ClientVersion: "0", Protocol: proto.ProtocolVersion}, nil)
	return cl
}

// call sends one request and returns its reply.
func (cl *ipcClient) call(method string, params any) (json.RawMessage, *rpcError) {
	cl.t.Helper()
	cl.id++
	line, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": cl.id, "method": method, "params": params})
	if err != nil {
		cl.t.Fatal(err)
	}
	if _, err := cl.conn.Write(append(line, '\n')); err != nil {
		cl.t.Fatal(err)
	}
	select {
	case rep := <-cl.replies:
		return rep.result, rep.err
	case <-time.After(captureTimeout):
		cl.t.Fatalf("%s: no reply", method)
		return nil, nil
	}
}

// must sends one request that has to succeed and decodes its result into
// res, when it is not nil.
func (cl *ipcClient) must(method string, params, res any) {
	cl.t.Helper()
	raw, rerr := cl.call(method, params)
	if rerr != nil {
		cl.t.Fatalf("%s %+v: %+v", method, params, rerr)
	}
	if res != nil {
		if err := json.Unmarshal(raw, res); err != nil {
			cl.t.Fatalf("%s: result %s: %v", method, raw, err)
		}
	}
}

// fails sends one request that has to fail with code.
func (cl *ipcClient) fails(code int, method string, params any) *rpcError {
	cl.t.Helper()
	raw, rerr := cl.call(method, params)
	if rerr == nil || rerr.Code != code {
		cl.t.Fatalf("%s %+v: result %s, error %+v; want code %d", method, params, raw, rerr, code)
	}
	return rerr
}

// plan is restore.plan.
func (cl *ipcClient) plan(p proto.RestorePlanParams) proto.RestorePlanResult {
	cl.t.Helper()
	var res proto.RestorePlanResult
	cl.must(proto.MethodRestorePlan, p, &res)
	return res
}

// apply is restore.apply; it returns the restore id.
func (cl *ipcClient) apply(planID, policy string) int64 {
	cl.t.Helper()
	var res proto.RestoreApplyResult
	cl.must(proto.MethodRestoreApply, proto.RestoreApplyParams{PlanID: planID, ConflictPolicy: policy}, &res)
	if res.RestoreID == 0 {
		cl.t.Fatalf("restore.apply of %s: no restore_id", planID)
	}
	return res.RestoreID
}

// undo is restore.undo; it returns the plan id.
func (cl *ipcClient) undo(ws string, restoreID int64) string {
	cl.t.Helper()
	return cl.undoPlan(ws, restoreID).PlanID
}

// undoPlan is restore.undo; it returns the plan with its preview.
func (cl *ipcClient) undoPlan(ws string, restoreID int64) proto.RestoreUndoResult {
	cl.t.Helper()
	var res proto.RestoreUndoResult
	cl.must(proto.MethodRestoreUndo, proto.RestoreUndoParams{WorkspaceID: ws, RestoreID: restoreID}, &res)
	return res
}

// ended waits for the restore.progress notification that says restore id
// ended. The notifications of the restore before it are in cl.seen.
func (cl *ipcClient) ended(id int64) proto.RestoreProgressParams {
	cl.t.Helper()
	deadline := time.After(captureTimeout)
	for {
		select {
		case p := <-cl.progress:
			if p.RestoreID != id {
				continue
			}
			if p.State != proto.RestoreApplying {
				return p
			}
			cl.seen = append(cl.seen, p)
		case <-deadline:
			cl.t.Fatalf("restore %d did not end", id)
		}
	}
}

// applied applies planID with skip, waits for its end and checks that it
// committed. It returns the restore id.
func (cl *ipcClient) applied(planID string) int64 {
	cl.t.Helper()
	id := cl.apply(planID, "skip")
	if end := cl.ended(id); end.State != proto.RestoreCommitted || end.Done != end.Total || len(end.Skipped) != 0 {
		cl.t.Fatalf("restore %d ended %+v, want committed with every item done", id, end)
	}
	return id
}

func wantFile(t *testing.T, p, want string) {
	t.Helper()
	if got := readFileOr(t, p); got != want {
		t.Fatalf("%s = %q, want %q", filepath.Base(p), got, want)
	}
}

// T1.4.6: restore.plan of a file, restore.apply, then restore.undo of that
// restore and restore.apply of its plan, over the socket: the file holds
// the version asked for, then its content from before the restore. A
// committed plan is gone, and its plan_id is unknown.
func TestRestoreIPCFileThenUndo(t *testing.T) {
	r, id, root, _, v1 := failingStore(t)
	cl := newIPCClient(t, r)
	f1 := filepath.Join(root, "f1")

	plan := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1})
	if plan.PlanID == "" || !slices.Equal(plan.ItemsPreview, []proto.RestoreItem{{Path: "f1", Change: "write"}}) ||
		plan.Summary != (proto.RestoreSummary{Files: 1, Bytes: 2}) || len(plan.NotRestorable) != 0 || len(plan.Uncovered) != 0 {
		t.Fatalf("plan %+v", plan)
	}
	restored := cl.applied(plan.PlanID)
	wantFile(t, f1, "v1")
	if want := []proto.RestoreProgressParams{{WorkspaceID: id, RestoreID: restored, PlanID: plan.PlanID,
		State: proto.RestoreApplying, Done: 1, Total: 1}}; !slices.EqualFunc(cl.seen, want, func(a, b proto.RestoreProgressParams) bool {
		return a.WorkspaceID == b.WorkspaceID && a.RestoreID == b.RestoreID && a.PlanID == b.PlanID && a.State == b.State &&
			a.Done == b.Done && a.Total == b.Total && len(a.Skipped) == 0 && a.Error == ""
	}) {
		t.Errorf("progress before the end %+v, want %+v", cl.seen, want)
	}
	cl.fails(proto.CodeInvalidParams, proto.MethodRestoreApply, proto.RestoreApplyParams{PlanID: plan.PlanID, ConflictPolicy: "skip"})

	cl.applied(cl.undo(id, restored))
	wantFile(t, f1, "v2")
}

// waitActionWith waits until one action after after holds every path of
// paths and every version is in an action, and returns its id.
func waitActionWith(t *testing.T, db *sql.DB, after int64, paths ...string) int64 {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		actions, ungrouped := actionsAfter(t, db, after)
		for _, a := range actions {
			if ungrouped == 0 && !slices.ContainsFunc(paths, func(p string) bool { return !slices.Contains(a.paths, p) }) {
				return a.id
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no action holding %v after action %d: actions %+v, %d versions in none", paths, after, actions, ungrouped)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// changedAction is an idle workspace where f held "before", and then one
// action wrote "after" to f and created g with "g". It returns the action.
func changedAction(t *testing.T) (r *registry, id, root string, action int64) {
	t.Helper()
	r, id, root = idle(t)
	writeFile(t, filepath.Join(root, "f"), "before")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	db := openDB(t, r, id)
	waitAction(t, db, 0, "f")
	time.Sleep(capture.RecheckDelay + 200*time.Millisecond) // past the second read, outside the action
	base := lastActionID(t, db)
	writeFile(t, filepath.Join(root, "f"), "after")
	writeFile(t, filepath.Join(root, "g"), "g")
	return r, id, root, waitActionWith(t, db, base, "f", "g")
}

// T1.4.6: the undo of an action over the socket writes back the content a
// file had before the action and deletes the file the action created (the
// plan has the capture seq since which every file was stored, section
// 5.7.5); restore.undo of that restore brings both back.
func TestRestoreIPCActionThenUndo(t *testing.T) {
	r, id, root, action := changedAction(t)
	cl := newIPCClient(t, r)
	f, g := filepath.Join(root, "f"), filepath.Join(root, "g")

	plan := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindActionUndo, ActionID: action})
	if want := []proto.RestoreItem{{Path: "f", Change: "write"}, {Path: "g", Change: "delete"}}; !slices.Equal(plan.ItemsPreview, want) ||
		plan.Summary.Files != 1 || plan.Summary.Deletes != 1 || len(plan.NotRestorable) != 0 {
		t.Fatalf("plan %+v, want items %+v", plan, want)
	}
	restored := cl.applied(plan.PlanID)
	wantFile(t, f, "before")
	if _, err := os.Lstat(g); !os.IsNotExist(err) {
		t.Fatalf("g after the undo of the action that created it: %v", err)
	}

	// restore.undo returns the preview restore.plan returns (T1.7.4): the
	// undo writes f and g back from the pre-restore checkpoint.
	undo := cl.undoPlan(id, restored)
	if want := []proto.RestoreItem{{Path: "f", Change: "write"}, {Path: "g", Change: "write"}}; !slices.Equal(undo.ItemsPreview, want) ||
		undo.Summary != (proto.RestoreSummary{Files: 2, Bytes: int64(len("after") + len("g"))}) || undo.PausedAction ||
		len(undo.NotRestorable) != 0 || len(undo.Uncovered) != 0 {
		t.Fatalf("undo plan %+v, want items %+v", undo, want)
	}
	cl.applied(undo.PlanID)
	wantFile(t, f, "after")
	wantFile(t, g, "g")
}

// T1.4.6: action.get lists each file of the action with its change, its
// versions and restorable. A file the action created whose absence before
// it can no longer be proven, once a scope change starts a reconcile after
// the action, is not restorable, with its reason. It also works while
// paused, and an unknown action_id gives -32602.
func TestActionGet(t *testing.T) {
	r, id, _, action := changedAction(t)
	cl := newIPCClient(t, r)
	get := func() proto.ActionGetResult {
		t.Helper()
		var res proto.ActionGetResult
		cl.must(proto.MethodActionGet, proto.ActionGetParams{WorkspaceID: id, ActionID: action}, &res)
		if res.Action.ActionID != action || res.Action.Files != 2 || res.Action.Modified != 1 || res.Action.Created != 1 {
			t.Fatalf("action %+v", res.Action)
		}
		if len(res.Files) != 2 || res.Files[0].Path != "f" || res.Files[1].Path != "g" {
			t.Fatalf("files %+v", res.Files)
		}
		f, g := res.Files[0], res.Files[1]
		if f.Change != "modified" || f.Before == 0 || f.After == 0 || f.Before == f.After || !f.Restorable || f.Reason != "" {
			t.Errorf("f %+v, want modified with both versions, restorable", f)
		}
		if g.Change != "created" || g.Before != 0 || g.After == 0 {
			t.Errorf("g %+v, want created with a version after only", g)
		}
		return res
	}
	// The protection summary of the Timeline (P1-FR-41) counts the files
	// action.get says are restorable.
	listed := func() int64 {
		t.Helper()
		return restorableListed(t, r, id, action)
	}
	res := get()
	if g := res.Files[1]; !g.Restorable || g.Reason != "" {
		t.Errorf("g %+v, want restorable: the daemon knows every file was stored", g)
	}
	if n := listed(); n != 2 || *res.Action.Restorable != 2 {
		t.Errorf("restorable %d in timeline.list, %d in action.get; want 2", n, *res.Action.Restorable)
	}

	c := captureOf(r, id)
	since := c.completeSince()
	mustSet(t, r, id, "exclude", `["*.log"]`)
	within(t, captureTimeout, "the reconcile of the scope change to end", func() bool { return c.completeSince() > since })
	res = get()
	if g := res.Files[1]; g.Restorable || g.Reason != "absence_unknown" {
		t.Errorf("g %+v, want not restorable with reason absence_unknown", g)
	}
	if n := listed(); n != 1 || *res.Action.Restorable != 1 {
		t.Errorf("restorable %d in timeline.list, %d in action.get after the scope change; want 1", n, *res.Action.Restorable)
	}

	pause(t, r, id)
	get()
	cl.fails(proto.CodeInvalidParams, proto.MethodActionGet, proto.ActionGetParams{WorkspaceID: id, ActionID: action + 1000})
}

// T1.4.6: restore.plan, restore.apply and restore.undo refuse a paused
// workspace with workspace_paused (P1-FR-93, section 5.4 Refusals), and
// change nothing.
func TestRestoreIPCPaused(t *testing.T) {
	r, id, root, _, v1 := failingStore(t)
	cl := newIPCClient(t, r)
	planOf := func() string {
		return cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1}).PlanID
	}
	restored := cl.applied(planOf())
	writeFile(t, filepath.Join(root, "f1"), "v3")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	pending := planOf()
	restores := lastRestore(t, r, id)

	pause(t, r, id)
	for _, call := range []struct {
		method string
		params any
	}{
		{proto.MethodRestorePlan, proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1}},
		{proto.MethodRestoreApply, proto.RestoreApplyParams{PlanID: pending, ConflictPolicy: "skip"}},
		{proto.MethodRestoreUndo, proto.RestoreUndoParams{WorkspaceID: id, RestoreID: restored}},
	} {
		rerr := cl.fails(proto.CodeWorkspacePaused, call.method, call.params)
		var data proto.WorkspacePausedData
		if b, _ := json.Marshal(rerr.Data); json.Unmarshal(b, &data) != nil || data.WorkspaceID != id || data.PausedAt == 0 {
			t.Errorf("%s: error data %+v", call.method, rerr.Data)
		}
	}
	if n := lastRestore(t, r, id); n != restores {
		t.Errorf("newest restore %d while paused, want %d", n, restores)
	}
	wantFile(t, filepath.Join(root, "f1"), "v3")
}

// T1.4.6: a workspace runs one restore operation at a time (section
// 5.7.8): while a restore applies, a second restore.apply and a
// restore.undo get restore_in_progress, and workspace.pause gets
// restore_applying. Once it ended, the second plan applies.
func TestRestoreIPCOneAtATime(t *testing.T) {
	r, id, root, _, v1 := failingStore(t)
	release := make(chan struct{})
	r.holdRestore = func(ctx context.Context) {
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	cl := newIPCClient(t, r)
	first := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1}).PlanID
	second := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindToCopy, VersionID: v1, Dest: "copy"}).PlanID

	running := cl.apply(first, "skip")
	cl.fails(proto.CodeRestoreInProgress, proto.MethodRestoreApply, proto.RestoreApplyParams{PlanID: second, ConflictPolicy: "skip"})
	cl.fails(proto.CodeRestoreInProgress, proto.MethodRestoreUndo, proto.RestoreUndoParams{WorkspaceID: id, RestoreID: running})
	cl.fails(proto.CodeRestoreApplying, proto.MethodWorkspacePause, proto.WorkspacePauseParams{WorkspaceID: id})
	close(release)
	if end := cl.ended(running); end.State != proto.RestoreCommitted {
		t.Fatalf("first restore ended %+v", end)
	}
	cl.applied(second)
	wantFile(t, filepath.Join(root, "f1"), "v1")
	wantFile(t, filepath.Join(root, "copy"), "v1")
}

// T1.4.6: an unknown plan_id, restore_id, action_id, version or plan kind
// gives -32602.
func TestRestoreIPCUnknownIDs(t *testing.T) {
	r, id, _, _, v1 := failingStore(t)
	cl := newIPCClient(t, r)
	for _, call := range []struct {
		method string
		params any
	}{
		{proto.MethodRestoreApply, proto.RestoreApplyParams{PlanID: "0123456789abcdef0123456789abcdef", ConflictPolicy: "skip"}},
		{proto.MethodRestoreUndo, proto.RestoreUndoParams{WorkspaceID: id, RestoreID: 999}},
		{proto.MethodRestorePlan, proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1 + 1000}},
		{proto.MethodRestorePlan, proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindActionUndo, ActionID: 999}},
		{proto.MethodRestorePlan, proto.RestorePlanParams{WorkspaceID: id, Kind: "restore_undo"}},
		{proto.MethodActionGet, proto.ActionGetParams{WorkspaceID: id, ActionID: 999}},
	} {
		cl.fails(proto.CodeInvalidParams, call.method, call.params)
	}
	plan := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1}).PlanID
	cl.fails(proto.CodeInvalidParams, proto.MethodRestoreApply, proto.RestoreApplyParams{PlanID: plan, ConflictPolicy: "ask"})
}

// T1.2.17 group (D) and (A), with T1.4.6: on a workspace unregistered with
// its history kept, restore.plan, restore.apply and restore.undo get
// -32602, and action.get reads the kept history.
func TestRestoreIPCUnregistered(t *testing.T) {
	r, id, root, _, v1 := failingStore(t)
	cl := newIPCClient(t, r)
	restored := cl.applied(cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1}).PlanID)
	pending := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1}).PlanID
	action := waitActionWith(t, openDB(t, r, id), 0, "f1")
	mustUnregister(t, r, id, true)

	cl.fails(proto.CodeInvalidParams, proto.MethodRestorePlan, proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1})
	cl.fails(proto.CodeInvalidParams, proto.MethodRestoreApply, proto.RestoreApplyParams{PlanID: pending, ConflictPolicy: "skip"})
	cl.fails(proto.CodeInvalidParams, proto.MethodRestoreUndo, proto.RestoreUndoParams{WorkspaceID: id, RestoreID: restored})
	var res proto.ActionGetResult
	cl.must(proto.MethodActionGet, proto.ActionGetParams{WorkspaceID: id, ActionID: action}, &res)
	if res.Action.ActionID != action || !slices.ContainsFunc(res.Files, func(f proto.ActionFile) bool { return f.Path == "f1" }) {
		t.Errorf("action.get of kept history: %+v", res)
	}
	wantFile(t, filepath.Join(root, "f1"), "v1")
}

// T1.4.6 review, finding 6: an item skipped as a conflict, because its
// file changed after the plan, reaches the client in the last
// restore.progress, and its file keeps the change.
func TestRestoreIPCSkippedReported(t *testing.T) {
	r, id, root, _, v1 := failingStore(t)
	cl := newIPCClient(t, r)
	plan := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1}).PlanID
	writeFile(t, filepath.Join(root, "f1"), "v3")
	restored := cl.apply(plan, "skip")
	end := cl.ended(restored)
	if end.State != proto.RestoreCommitted || end.Done != 1 || end.Total != 1 ||
		!slices.Equal(end.Skipped, []proto.RestorePath{{Path: "f1", Reason: "conflict"}}) {
		t.Fatalf("restore ended %+v, want committed with f1 skipped as a conflict", end)
	}
	wantFile(t, filepath.Join(root, "f1"), "v3")
}

// T1.4.6 review, finding 6: an apply that fails before its restore is
// recorded (a store error of the pre-restore checkpoint) returns the
// error and releases the workspace: no restore in progress, and a stop of
// the capture (a pause) does not wait for it.
func TestRestoreIPCApplyFailsBeforeRecorded(t *testing.T) {
	r, id, root, arm, v1 := failingStore(t)
	cl := newIPCClient(t, r)
	plan := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1}).PlanID
	arm(map[string]error{"f1": errors.New("injected store failure")})
	cl.fails(proto.CodeInternalError, proto.MethodRestoreApply, proto.RestoreApplyParams{PlanID: plan, ConflictPolicy: "skip"})
	if c := captureOf(r, id); c.restoreRun.Load() {
		t.Error("a restore is still in progress after an apply that failed")
	}
	if n := queryInt(t, r, id, `SELECT count(*) FROM restores`); n != 0 {
		t.Errorf("%d restores recorded, want none", n)
	}
	paused := make(chan struct{})
	go func() {
		defer close(paused)
		r.pause(context.Background(), proto.WorkspacePauseParams{WorkspaceID: id})
	}()
	select {
	case <-paused:
	case <-time.After(captureTimeout):
		t.Fatal("the pause waits for the failed apply")
	}
	resume(t, r, id)
	arm(nil)
	waitStatus(t, r, id, inState(proto.StateProtected))
	cl.applied(plan)
	wantFile(t, filepath.Join(root, "f1"), "v1")
}

// T1.4.6 review, finding 2: a capture that restarts while a restore runs
// (as on a change of the mount that holds the root) cancels the restore,
// which stays applying, and the new capture resumes it as a daemon start
// does: it commits, and the workspace takes a new restore.
func TestRestoreIPCCaptureRestartRecovers(t *testing.T) {
	r, id, root, _, v1 := failingStore(t)
	held := make(chan struct{}, 1)
	var first atomic.Bool
	first.Store(true)
	r.holdRestore = func(ctx context.Context) {
		if first.CompareAndSwap(true, false) {
			held <- struct{}{}
			<-ctx.Done()
		}
	}
	cl := newIPCClient(t, r)
	plan := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1}).PlanID
	restored := cl.apply(plan, "skip")
	<-held
	r.mu.Lock()
	r.restartCapture(context.Background(), id)
	r.mu.Unlock()
	if st := queryInt(t, r, id, `SELECT state FROM restores WHERE id = ?`, restored); st != int64(store.RestoreCommitted) {
		t.Fatalf("restore state %d after the capture restarted, want committed", st)
	}
	wantFile(t, filepath.Join(root, "f1"), "v1")
	if captureOf(r, id).restoreRun.Load() {
		t.Error("the new capture has a restore in progress")
	}
	writeFile(t, filepath.Join(root, "f1"), "v3")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	cl.applied(cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1}).PlanID)
	wantFile(t, filepath.Join(root, "f1"), "v1")
}

// T1.4.6 review, finding 3: a workspace keeps at most restorePlanLimit
// plans, dropping the oldest, and a plan older than restorePlanTTL is
// dropped: its plan_id is unknown.
func TestRestorePlansBounded(t *testing.T) {
	r, id, _, _, v1 := failingStore(t)
	cl := newIPCClient(t, r)
	planOf := func() string {
		return cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1}).PlanID
	}
	var ids []string
	for range restorePlanLimit + 1 {
		ids = append(ids, planOf())
	}
	cl.fails(proto.CodeInvalidParams, proto.MethodRestoreApply, proto.RestoreApplyParams{PlanID: ids[0], ConflictPolicy: "skip"})
	cl.applied(ids[1])

	ttl := restorePlanTTL
	restorePlanTTL = 100 * time.Millisecond
	t.Cleanup(func() { restorePlanTTL = ttl })
	old := planOf()
	time.Sleep(200 * time.Millisecond)
	cl.fails(proto.CodeInvalidParams, proto.MethodRestoreApply, proto.RestoreApplyParams{PlanID: old, ConflictPolicy: "skip"})
}

// T1.4.6 review, finding 5: restore.apply does not hold the registry lock
// while it takes the pre-restore checkpoint: workspace.status and
// timeline.list answer meanwhile, and workspace.pause gets
// restore_in_progress.
func TestRestoreIPCCheckpointUnlocked(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	var armed atomic.Bool
	r, id, _, _, v1 := failingStoreHook(t, func(rel string) {
		if rel == "f1" && armed.Load() {
			entered <- struct{}{}
			<-release
		}
	})
	cl := newIPCClient(t, r)
	plan := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindFile, VersionID: v1}).PlanID
	armed.Store(true)
	applied := make(chan *rpcError, 1)
	go func() {
		_, rerr := r.restoreApply(context.Background(), proto.RestoreApplyParams{PlanID: plan, ConflictPolicy: "skip"})
		applied <- rerr
	}()
	<-entered
	// Each call runs in a goroutine, so a call that waits fails the test
	// instead of hanging it.
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		r.status(context.Background(), proto.WorkspaceStatusParams{WorkspaceID: id})
		r.timeline(context.Background(), proto.TimelineListParams{WorkspaceID: id, Limit: 10})
	}()
	paused := make(chan *rpcError, 1)
	go func() {
		<-answered
		_, rerr := r.pause(context.Background(), proto.WorkspacePauseParams{WorkspaceID: id})
		paused <- rerr
	}()
	select {
	case rerr := <-paused:
		if rerr == nil || rerr.Code != proto.CodeRestoreInProgress {
			t.Errorf("workspace.pause during the checkpoint: %+v, want restore_in_progress", rerr)
		}
	case <-time.After(5 * time.Second):
		t.Error("workspace.status, timeline.list or workspace.pause wait for the pre-restore checkpoint")
	}
	armed.Store(false)
	close(release)
	if rerr := <-applied; rerr != nil {
		t.Fatalf("restore.apply: %+v", rerr)
	}
}

// T1.4.6 review 2, should-fix 2: the daemon keeps at most
// restorePlanBudget plan items across its workspaces. A plan that would
// pass it drops the oldest plans of any workspace first, and a plan bigger
// than the whole budget is kept alone.
func TestRestorePlansBudget(t *testing.T) {
	old := restorePlanBudget
	restorePlanBudget = 10
	t.Cleanup(func() { restorePlanBudget = old })
	var p restorePlans
	plan := func(n int) restore.Plan { return restore.Plan{Items: make([]restore.Item, n)} }
	kept := func(want ...string) {
		t.Helper()
		var got []string
		for id := range p.plans {
			got = append(got, id)
		}
		slices.Sort(got)
		want = slices.Clone(want)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("plans kept %v, want %v", got, want)
		}
	}
	a := p.add("ws1", plan(4), 0)
	b := p.add("ws2", plan(4), 0)
	kept(a, b)
	c := p.add("ws1", plan(4), 0) // 12 items: a, the oldest of any workspace, goes
	kept(b, c)
	d := p.add("ws2", plan(2), 0)
	kept(b, c, d)
	e := p.add("ws1", plan(5), 0) // 15: b, then c go
	kept(d, e)
	big := p.add("ws2", plan(25), 0) // over the whole budget: kept alone
	kept(big)
	f := p.add("ws1", plan(1), 0)
	kept(f)
}

// T1.4.6 with T1.5.7: from the claim of restore.apply, before the restore
// is recorded (the pre-restore checkpoint runs then), the release of Git
// object links removes nothing, as for a restore the journal holds.
func TestQuotaReleaseStopsForRestoreClaim(t *testing.T) {
	q := newLinkQuota(t)
	c := captureOf(q.r, q.id)
	var started atomic.Bool
	c.links.releaseHold = func(string) {
		if !started.Swap(true) {
			c.restoreRun.Store(true) // as restoreApply claims it
		}
	}
	t.Cleanup(func() { c.restoreRun.Store(false) })
	q.slept.Store(int64(8 * 24 * time.Hour))
	q.over.Store(true)
	waitFor(t, "a release that saw a deleted object", started.Load)
	time.Sleep(300 * time.Millisecond) // more runs of the policy
	q.holdsAllGone(t, "with a restore claimed by restore.apply")
}

// T1.4.6 review 2 follow-up: GC of the workspace store sees the claim of
// restore.apply, so no version is removed before the restore is recorded.
func TestGCStopsForRestoreClaim(t *testing.T) {
	r, id, root := idle(t)
	writeFile(t, filepath.Join(root, "f"), "1")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	writeFile(t, filepath.Join(root, "f"), "2")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	c := captureOf(r, id)
	c.restoreRun.Store(true) // as restoreApply claims it
	t.Cleanup(func() { c.restoreRun.Store(false) })
	later := time.Now().Add(400 * 24 * time.Hour) // past the checkpoints of the barriers too
	rep, err := c.objs.GC(context.Background(), later, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Versions != 0 || !rep.Busy {
		t.Fatalf("GC with a restore claimed = %+v, want nothing removed and Busy", rep)
	}
	c.restoreRun.Store(false)
	if rep, err = c.objs.GC(context.Background(), later, time.Hour); err != nil || rep.Versions == 0 {
		t.Fatalf("GC once the claim ended = %+v, %v; want versions expired", rep, err)
	}
}

// restorableListed is the protection summary timeline.list gives for
// action of workspace id, once a background fill has computed it. One fill
// may not be enough: a summary holds for one stamp (the complete-since
// seq, the retention and the gaps rows), which can change before the next
// call, as the gap of a reconcile is recorded after its complete-since seq
// moved (issue #207).
func restorableListed(t *testing.T, r *registry, id string, action int64) int64 {
	t.Helper()
	for end := time.Now().Add(captureTimeout); ; {
		res, rerr := r.timeline(context.Background(), proto.TimelineListParams{WorkspaceID: id, Limit: proto.TimelineMaxLimit})
		if rerr != nil {
			t.Fatalf("timeline.list: %+v", rerr)
		}
		i := slices.IndexFunc(res.Actions, func(a proto.TimelineAction) bool { return a.ActionID == action })
		if i < 0 {
			t.Fatalf("timeline.list has no action %d: %+v", action, res.Actions)
		}
		if n := res.Actions[i].Restorable; n != nil {
			return *n
		}
		if time.Now().After(end) {
			t.Fatalf("action %d has no restorable after the background fills of %v", action, captureTimeout)
		}
		r.fills.Wait()
	}
}

// Issue #207: the stamp of the summaries can change while a background
// fill runs, as when the end of a reconcile records its gap after the
// complete-since seq moved. The fill's summary then no longer holds, the
// next timeline.list gives no restorable and starts another fill, and
// restorableListed waits for that one.
func TestRestorableListedStampChange(t *testing.T) {
	r, id, _ := idle(t)
	seedActions(t, r, id)
	c := captureOf(r, id)
	var changed atomic.Bool
	r.holdFill = func(context.Context) {
		if !changed.Swap(true) {
			now := time.Now().UnixMilli()
			c.addGap(store.Gap{FromMS: now, ToMS: now, Reason: gapReconcile})
		}
	}
	if n := restorableListed(t, r, id, 1002); n != 1 {
		t.Errorf("restorable %d, want 1 for the checkout", n)
	}
}

// T1.4.6 review 2 follow-up: timeline.list gives no restorable for a
// closed action whose summary is not known yet, and a background fill
// computes it for the next call; an open action gets it at once.
func TestTimelineSummaryFill(t *testing.T) {
	r, id, _ := idle(t)
	seedActions(t, r, id)
	list := func() map[int64]*int64 {
		t.Helper()
		res, rerr := r.timeline(context.Background(), proto.TimelineListParams{WorkspaceID: id, Limit: 10})
		if rerr != nil {
			t.Fatalf("timeline.list: %+v", rerr)
		}
		got := map[int64]*int64{}
		for _, a := range res.Actions {
			got[a.ActionID] = a.Restorable
		}
		return got
	}
	first := list()
	if first[1001] != nil || first[1002] != nil {
		t.Errorf("first page restorable %v, %v; want unknown for the closed actions", first[1001], first[1002])
	}
	if first[1003] == nil || *first[1003] != 0 {
		t.Errorf("open checkpoint restorable %v, want 0 at once", first[1003])
	}
	r.fills.Wait()
	second := list()
	if second[1002] == nil || *second[1002] != 1 || second[1001] == nil {
		t.Errorf("after the fill restorable %v, %v; want both known, 1 for the checkout", second[1001], second[1002])
	}
}

// keptSummary puts a summary of a made-up closed action of workspace id
// in the cache and returns a check that it is still kept.
func keptSummary(t *testing.T, r *registry, id string) func() bool {
	t.Helper()
	st := summaryStamp{since: 1, retentionDays: 30}
	now := time.Now().UnixMilli()
	a := store.TimelineAction{ID: 999_999, StartedSeq: 1, EndedSeq: 2, StartedAtMS: now, EndedAtMS: now}
	_, gen, _ := r.summaries.get(id, st, a)
	r.summaries.put(id, gen, st, a, 1, st.cutoffMS(), now, now)
	kept := func() bool {
		_, _, ok := r.summaries.get(id, st, a)
		return ok
	}
	if !kept() {
		t.Fatal("the summary was not kept")
	}
	return kept
}

// T1.4.6 review 3, should-fix 2: a GC that removed versions and then
// failed still drops the protection summaries of the workspace.
func TestQuotaGCErrorDropsSummaries(t *testing.T) {
	fastStatus(t)
	measureWith(t, func(string) int64 { return gib * 11 / 10 })
	old := runGC
	runGC = func(*store.ObjectStore, context.Context, time.Time, time.Duration) (store.GCReport, error) {
		return store.GCReport{Versions: 1}, errors.New("injected GC failure after a removal")
	}
	t.Cleanup(func() { runGC = old })
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	kept := keptSummary(t, r, id)
	mustSet(t, r, id, "quotaGiB", "1")
	waitFor(t, "the summaries dropped", func() bool { return !kept() })
}

// T1.4.6 review 3, nit 4: a compaction that left objects without a record
// (marked corrupt) drops the protection summaries of the workspace.
func TestQuotaCompactionLossDropsSummaries(t *testing.T) {
	fastStatus(t)
	measureWith(t, func(string) int64 { return gib * 11 / 10 })
	oldGC, oldCompact := runGC, runCompact
	runGC = func(*store.ObjectStore, context.Context, time.Time, time.Duration) (store.GCReport, error) {
		return store.GCReport{}, nil
	}
	runCompact = func(*resources, context.Context, *store.ObjectStore) (store.CompactReport, error) {
		return store.CompactReport{Lost: 1}, nil
	}
	t.Cleanup(func() { runGC, runCompact = oldGC, oldCompact })
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	id := register(t, r, root, false)
	waitLatest(t, r, id, "a.txt", content("a"))
	kept := keptSummary(t, r, id)
	mustSet(t, r, id, "quotaGiB", "1")
	waitFor(t, "the summaries dropped", func() bool { return !kept() })
}

// T1.4.6 review 3, nit 4: a stored copy marked corrupt by anything else
// (the open of the store, a scrub) drops the summaries at the next slow
// status refresh, which counts the corrupt objects.
func TestCorruptObjectDropsSummaries(t *testing.T) {
	r, id, root := idle(t)
	writeFile(t, filepath.Join(root, "f"), "1")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	kept := keptSummary(t, r, id)
	time.Sleep(200 * time.Millisecond) // slow refreshes with no new corrupt object
	if !kept() {
		t.Fatal("the summaries were dropped with no corrupt object")
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE objects SET corrupt = 1`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the summaries dropped", func() bool { return !kept() })
}

// T1.4.6 review 3, nit 5: the registry's stop cancels a background fill
// of the summaries instead of waiting for it to end.
func TestStopCancelsSummaryFill(t *testing.T) {
	r, id, _ := idle(t)
	seedActions(t, r, id)
	started, canceled := make(chan struct{}), make(chan bool, 1)
	r.holdFill = func(ctx context.Context) {
		close(started)
		select {
		case <-ctx.Done():
			canceled <- true
		case <-time.After(10 * time.Second):
			canceled <- false
		}
	}
	if _, rerr := r.timeline(context.Background(), proto.TimelineListParams{WorkspaceID: id, Limit: 10}); rerr != nil {
		t.Fatalf("timeline.list: %+v", rerr)
	}
	<-started
	r.stop()
	if !<-canceled {
		t.Fatal("the stop waited for the fill instead of canceling it")
	}
}
