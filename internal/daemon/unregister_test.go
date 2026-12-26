package daemon

// Tests of workspace.unregister (T1.2.17, P1-FR-08).

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

func unregister(r *registry, id string, keep bool) *rpcError {
	_, rerr := r.unregister(context.Background(), proto.WorkspaceUnregisterParams{WorkspaceID: id, KeepHistory: &keep})
	return rerr
}

func mustUnregister(t *testing.T, r *registry, id string, keep bool) {
	t.Helper()
	if rerr := unregister(r, id, keep); rerr != nil {
		t.Fatalf("workspace.unregister %s keep %v: %+v", id, keep, rerr)
	}
}

// dbState is what the database of workspace id says about the workspace:
// its row, its gaps and its checkpoints.
func dbState(t *testing.T, r *registry, id string) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var b strings.Builder
	for _, q := range []string{
		`SELECT root, protect_secrets, paused_at_ms, unregistered_at_ms, exclude, max_file_size_mib FROM workspace`,
		`SELECT id, from_ms, to_ms, scope, reason FROM gaps ORDER BY id`,
		`SELECT id, seq, reason FROM checkpoints ORDER BY id`,
	} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&b, vals...)
		}
		rows.Close()
	}
	return b.String()
}

// openGaps are the reasons of the open gaps of workspace id.
func openGaps(t *testing.T, r *registry, id string) []string {
	t.Helper()
	rows, err := metaDB(t, r, id).Query(`SELECT reason FROM gaps WHERE to_ms IS NULL ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// wantUnregisteredStatus checks group (B): Unprotected, with the cause
// unregistered.
func wantUnregisteredStatus(t *testing.T, r *registry, id string) {
	t.Helper()
	st := statusOf(t, r, id)
	if st.State != proto.StateUnprotected || !slices.ContainsFunc(st.Reasons, func(x proto.StatusReason) bool { return x.Cause == "unregistered" }) {
		t.Errorf("status of an unregistered workspace: %+v, want unprotected with cause unregistered", st)
	}
}

// T1.2.17: unregister with keep stops capture and takes the root out of
// the map for good, also after a restart; the history stays readable by
// id, the status says why nothing is captured, and the open gap is
// unregistered, not daemon_stopped. The same root registers again under a
// new id, which a restart keeps.
func TestUnregisterKeep(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id, root := workspaceWithHistory(t, r)
	other, otherRoot := workspaceWithHistory(t, r)
	mustUnregister(t, r, id, true)

	if r.captures[id] != nil {
		t.Error("capture still runs after unregister")
	}
	if got, ok := r.roots[root]; ok {
		t.Errorf("root still maps to %s after unregister", got)
	}
	wantUnregisteredStatus(t, r, id)
	if got := openGaps(t, r, id); !slices.Equal(got, []string{store.GapUnregistered}) {
		t.Errorf("open gaps after unregister: %q, want one unregistered gap", got)
	}
	if !hasOld(t, r, id) {
		t.Error("unregister with keep deleted history")
	}
	if r.captures[other] == nil || r.roots[otherRoot] != other {
		t.Error("another workspace was changed")
	}
	wantFiles(t, root)

	n := restart(t, r)
	if n.captures[id] != nil {
		t.Error("an unregistered workspace is captured after a restart")
	}
	if _, ok := n.roots[root]; ok {
		t.Error("an unregistered root is in the map after a restart")
	}
	wantUnregisteredStatus(t, n, id)
	if got := openGaps(t, n, id); !slices.Equal(got, []string{store.GapUnregistered}) {
		t.Errorf("open gaps after a restart: %q, want one unregistered gap", got)
	}
	if !hasOld(t, n, id) {
		t.Error("history gone after a restart")
	}

	fresh := register(t, n, root, true)
	if fresh == id {
		t.Fatalf("register after unregister gave the old id %s", id)
	}
	n = restart(t, n)
	if got := n.roots[root]; got != fresh {
		t.Errorf("after a restart the root maps to %q, want the new id %s", got, fresh)
	}
	info, ok, err := store.ReadWorkspace(context.Background(), filepath.Join(n.dataDir, workspacesDir, id))
	if err != nil || !ok || info.Root != root || info.UnregisteredAtMS == 0 {
		t.Errorf("unregistered database: %+v, %v, %v; want root %s and unregistered_at_ms set", info, ok, err, root)
	}
	wantUnregisteredStatus(t, n, id)
	if st := statusOf(t, n, fresh); st.State == proto.StateUnprotected {
		t.Errorf("the new workspace of the root is unprotected: %+v", st)
	}
}

// T1.2.17 group (E): the calls that act on capture are refused on an
// unregistered workspace and change nothing.
func TestUnregisterRefusesCapture(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id, root := workspaceWithHistory(t, r)
	mustUnregister(t, r, id, true)
	before := dbState(t, r, id)
	ctx := context.Background()
	for name, call := range map[string]func() *rpcError{
		"settings.set": func() *rpcError { return setSetting(r, id, "exclude", `["gen/"]`) },
		"checkpoint.barrier": func() *rpcError {
			_, rerr := r.barrier(ctx, proto.CheckpointBarrierParams{WorkspaceID: id})
			return rerr
		},
		"workspace.pause": func() *rpcError {
			_, rerr := r.pause(ctx, proto.WorkspacePauseParams{WorkspaceID: id})
			return rerr
		},
		"workspace.resume": func() *rpcError {
			_, rerr := r.resume(ctx, proto.WorkspaceResumeParams{WorkspaceID: id})
			return rerr
		},
		"a second unregister with keep":   func() *rpcError { return unregister(r, id, true) },
		"a second unregister with delete": func() *rpcError { return unregister(r, id, false) },
	} {
		if rerr := call(); rerr == nil || rerr.Code != proto.CodeInvalidParams {
			t.Errorf("%s on an unregistered workspace: %+v, want invalid params", name, rerr)
		}
		if after := dbState(t, r, id); after != before {
			t.Errorf("%s changed the database:\n%s\nwant\n%s", name, after, before)
		}
		if r.captures[id] != nil || r.roots[root] != "" {
			t.Errorf("%s registered the workspace again", name)
		}
	}
	if !hasOld(t, r, id) {
		t.Error("history was deleted")
	}
}

// T1.2.17 group (C): history.purge deletes kept history, by id and with
// all; the store of an unregistered workspace is removed entirely.
func TestUnregisterPurgeKept(t *testing.T) {
	r := testRegistry(t, rootExt4)
	a, rootA := workspaceWithHistory(t, r)
	b, rootB := workspaceWithHistory(t, r)
	c, rootC := workspaceWithHistory(t, r)
	mustUnregister(t, r, a, true)
	mustUnregister(t, r, b, true)
	ws := filepath.Join(r.dataDir, workspacesDir)

	res := prepare(t, r, proto.HistoryPurgePrepareParams{WorkspaceID: a})
	if len(res.Workspaces) != 1 || res.Workspaces[0] != (proto.PurgeWorkspace{WorkspaceID: a, Root: rootA, Unregistered: true}) || res.Bytes <= 0 {
		t.Fatalf("prepare of an unregistered workspace: %+v", res)
	}
	if rerr := purge(r, proto.HistoryPurgeParams{WorkspaceID: a, ConfirmToken: res.ConfirmToken}); rerr != nil {
		t.Fatalf("purge of an unregistered workspace: %+v", rerr)
	}
	if _, err := os.Lstat(filepath.Join(ws, a)); !os.IsNotExist(err) {
		t.Errorf("kept history still on disk after its purge: %v", err)
	}
	if _, ok := r.unregistered[a]; ok {
		t.Error("a purged workspace is still listed as unregistered")
	}

	res = prepare(t, r, proto.HistoryPurgePrepareParams{All: true})
	got := map[string]proto.PurgeWorkspace{}
	for _, w := range res.Workspaces {
		got[w.WorkspaceID] = w
	}
	if len(got) != 2 || got[b] != (proto.PurgeWorkspace{WorkspaceID: b, Root: rootB, Unregistered: true}) ||
		got[c] != (proto.PurgeWorkspace{WorkspaceID: c, Root: rootC}) {
		t.Fatalf("prepare all: %+v, want %s (unregistered) and %s", res.Workspaces, b, c)
	}
	if rerr := purge(r, proto.HistoryPurgeParams{All: true, ConfirmToken: res.ConfirmToken}); rerr != nil {
		t.Fatalf("purge all: %+v", rerr)
	}
	if _, err := os.Lstat(filepath.Join(ws, b)); !os.IsNotExist(err) {
		t.Errorf("kept history still on disk after purge all: %v", err)
	}
	if hasOld(t, r, c) || r.roots[rootC] != c {
		t.Error("purge all did not purge the registered workspace, or unregistered it")
	}
	if l := leftovers(t, r); len(l) != 0 {
		t.Errorf("left on disk: %v", l)
	}
	wantFiles(t, rootA)
	wantFiles(t, rootB)
}

// T1.2.17: unregister with delete stops capture and removes the
// workspace store; the files are not touched, and the root registers
// again under a new id with no history.
func TestUnregisterDelete(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id, root := workspaceWithHistory(t, r)
	other, _ := workspaceWithHistory(t, r)
	mustUnregister(t, r, id, false)

	if _, err := os.Lstat(filepath.Join(r.dataDir, workspacesDir, id)); !os.IsNotExist(err) {
		t.Errorf("workspace store still on disk: %v", err)
	}
	if l := leftovers(t, r); len(l) != 0 {
		t.Errorf("left on disk: %v", l)
	}
	if r.captures[id] != nil || r.roots[root] != "" {
		t.Error("the workspace is still registered or captured")
	}
	if _, rerr := r.status(context.Background(), proto.WorkspaceStatusParams{WorkspaceID: id}); rerr == nil || rerr.Code != proto.CodeInvalidParams {
		t.Errorf("status of a deleted workspace: %+v, want invalid params", rerr)
	}
	if !hasOld(t, r, other) {
		t.Error("another workspace lost its history")
	}
	wantFiles(t, root)

	n := restart(t, r)
	fresh := register(t, n, root, true)
	if fresh == id {
		t.Fatalf("register after a delete gave the old id %s", id)
	}
	waitLatest(t, n, fresh, "keep.txt", content("keep content"))
	if hasOld(t, n, fresh) {
		t.Error("the new workspace has the deleted history")
	}
}

// T1.2.17: an unknown or malformed workspace_id, or no keep_history, gets
// -32602 and changes nothing.
func TestUnregisterRefuses(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id, root := workspaceWithHistory(t, r)
	before := dbState(t, r, id)
	keep := true
	for name, p := range map[string]proto.WorkspaceUnregisterParams{
		"unknown id":      {WorkspaceID: newID(), KeepHistory: &keep},
		"not an id":       {WorkspaceID: "../x", KeepHistory: &keep},
		"no id":           {KeepHistory: &keep},
		"no keep_history": {WorkspaceID: id},
	} {
		if _, rerr := r.unregister(context.Background(), p); rerr == nil || rerr.Code != proto.CodeInvalidParams {
			t.Errorf("%s: %+v, want invalid params", name, rerr)
		}
	}
	if r.captures[id] == nil || r.roots[root] != id {
		t.Error("a refused unregister stopped the workspace")
	}
	if after := dbState(t, r, id); after != before {
		t.Errorf("a refused unregister changed the database:\n%s\nwant\n%s", after, before)
	}
	if !hasOld(t, r, id) {
		t.Error("a refused unregister deleted history")
	}
}

// A restore that is being applied needs its workspace protected and its
// copies: unregister is refused either way.
func TestUnregisterRestoreApplying(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id, root := workspaceWithHistory(t, r)
	if _, err := metaDB(t, r, id).Exec(`INSERT INTO restores(id, state, plan, created_at_ms) VALUES (7, 1, x'00', 1)`); err != nil {
		t.Fatal(err)
	}
	for _, keep := range []bool{true, false} {
		if rerr := unregister(r, id, keep); rerr == nil || rerr.Code != proto.CodeRestoreApplying {
			t.Errorf("unregister keep %v during a restore: %+v, want restore_applying", keep, rerr)
		}
	}
	if r.captures[id] == nil || r.roots[root] != id || !hasOld(t, r, id) {
		t.Error("a refused unregister changed the workspace")
	}
}

// A store that cannot be fully removed is not reported as deleted; the
// root is unregistered anyway, and the next start removes what is left.
func TestUnregisterRemovalFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes files from a read-only folder")
	}
	r := testRegistry(t, rootExt4)
	id, root := workspaceWithHistory(t, r)
	stuck := filepath.Join(r.dataDir, workspacesDir, id, "stuck")
	writeStoreFile(t, filepath.Join(stuck, "file"), "x")
	if err := os.Chmod(stuck, 0o500); err != nil {
		t.Fatal(err)
	}
	unstick := func() {
		m, _ := filepath.Glob(filepath.Join(r.dataDir, workspacesDir, newPrefix+"*", "stuck"))
		for _, p := range append(m, stuck) {
			os.Chmod(p, 0o700)
		}
	}
	t.Cleanup(unstick)
	rerr := unregister(r, id, false)
	if rerr == nil || rerr.Code != proto.CodeInternalError || !strings.Contains(rerr.Message, "still on disk") {
		t.Fatalf("unregister that cannot remove: %+v", rerr)
	}
	if r.captures[id] != nil || r.roots[root] != "" {
		t.Error("the workspace is still registered after its store was moved away")
	}
	unstick()
	n := restart(t, r)
	if l := leftovers(t, n); len(l) != 0 {
		t.Errorf("left after the next start: %v", l)
	}
	if got := register(t, n, root, true); got == id {
		t.Errorf("register gave the old id %s", id)
	}
}

// T1.2.17 group (A): the read-only timeline.list returns the kept data of
// an unregistered workspace, also after a restart.
func TestUnregisterTimeline(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id, _ := workspaceWithHistory(t, r)
	seedActions(t, r, id)
	mustUnregister(t, r, id, true)
	check := func(name string, reg *registry) {
		t.Helper()
		res, rerr := reg.timeline(context.Background(), proto.TimelineListParams{WorkspaceID: id, Limit: 10})
		// The 3 seeded actions, then the bursts of the workspace's own
		// versions, which the timeline writer (T1.3.7) wrote, at the
		// latest at the stop.
		bursts := 0
		if rerr == nil && len(res.Actions) >= 4 {
			for _, a := range res.Actions[3:] {
				if a.Kind == "external_burst" {
					bursts++
				}
			}
		}
		if rerr != nil || len(res.Actions) < 4 || res.Actions[0].ActionID != 1003 || res.Actions[1].ActionID != 1002 ||
			res.Actions[2].ActionID != 1001 || bursts != len(res.Actions)-3 {
			t.Errorf("timeline.list %s: %+v %+v, want the 3 kept actions and bursts", name, res, rerr)
		}
		var ungrouped int // of the workspace's own versions, not the seeded ones
		db := openDB(t, reg, id)
		if err := db.QueryRow(`SELECT count(*) FROM versions WHERE action_id IS NULL AND seq < 100000`).Scan(&ungrouped); err != nil || ungrouped != 0 {
			t.Errorf("%s: %d versions in no action, %v", name, ungrouped, err)
		}
	}
	check("after unregister", r)
	check("after a restart", restart(t, r))
}

// T1.2.17 review (f8d5990), nit 2: when the store cannot be moved away,
// unregister with delete says nothing was deleted, and the folder stays
// registered and captured.
func TestUnregisterDeleteRenameFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root renames in a read-only folder")
	}
	r := testRegistry(t, rootExt4)
	id, root := workspaceWithHistory(t, r)
	ws := filepath.Join(r.dataDir, workspacesDir)
	if err := os.Chmod(ws, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(ws, 0o700) })
	rerr := unregister(r, id, false)
	if rerr == nil || rerr.Code != proto.CodeInternalError || !strings.Contains(rerr.Message, "nothing was deleted") {
		t.Fatalf("unregister whose rename fails: %+v", rerr)
	}
	if err := os.Chmod(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	if r.captures[id] == nil || r.roots[root] != id {
		t.Fatal("the folder is no longer registered or captured")
	}
	if !hasOld(t, r, id) {
		t.Error("history was deleted")
	}
	writeFile(t, filepath.Join(root, "after.txt"), "after")
	waitLatest(t, r, id, "after.txt", content("after"))
}

// T1.2.17 with T1.6.1 (P1-FR-81): on a refused store, workspace.unregister
// (both keep_history values), the read of kept history and a purge of it
// get store_permissions, and nothing under $DATA_DIR changes.
func TestUnregisterRefusedStore(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id, _ := workspaceWithHistory(t, r)
	kept, _ := workspaceWithHistory(t, r)
	mustUnregister(t, r, kept, true)
	r.stop()
	wsDir := filepath.Join(r.dataDir, workspacesDir, id)
	if err := os.Chmod(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(wsDir, 0o700) })
	before := storeModes(t, r.dataDir)
	n := restart(t, r)
	ctx := context.Background()
	for _, keep := range []bool{true, false} {
		for _, wid := range []string{id, kept} {
			wantStorePermissions(t, fmt.Sprintf("unregister %s keep %v", wid, keep), unregister(n, wid, keep), wsDir)
		}
	}
	_, rerr := n.timeline(ctx, proto.TimelineListParams{WorkspaceID: kept, Limit: 10})
	wantStorePermissions(t, "timeline.list of kept history", rerr, wsDir)
	for name, p := range map[string]proto.HistoryPurgePrepareParams{"one": {WorkspaceID: kept}, "all": {All: true}} {
		_, rerr := n.purgePrepare(ctx, p)
		wantStorePermissions(t, "history.purge.prepare "+name, rerr, wsDir)
	}
	sameModes(t, "calls on a refused store", before, storeModes(t, n.dataDir))
	if captureOf(n, id) != nil {
		t.Error("a capture runs on the refused store")
	}
}
