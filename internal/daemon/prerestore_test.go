package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/restore"
	"github.com/henryng15/rewindspace/internal/store"
)

// queryInt runs a query of one integer on the database of workspace id.
func queryInt(t *testing.T, r *registry, id, query string, args ...any) int64 {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int64
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// T1.4.4: the pre-restore checkpoint stores the current state of each
// path as a version, with its mode and mtime, and a checkpoint at a seq
// right after those versions; it captures a symlink as its target and an
// absent path as absent. It stores nothing of a secret file, a folder or
// a file over the size limit, and skips a file the quota refuses with
// reason quota_reached (spec section 4.3 step 1). A paused workspace takes no checkpoint.
func TestPreRestoreCheckpoint(t *testing.T) {
	r, id, root := idle(t, "d")
	ctx := context.Background()
	writeFile(t, filepath.Join(root, "d/f"), "current")
	if err := os.Symlink("d/f", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "big"), strings.Repeat("x", 2<<20))
	writeFile(t, filepath.Join(root, "huge"), strings.Repeat("x", 4<<20))
	writeFile(t, filepath.Join(root, "k.pem"), "secret")
	mustSet(t, r, id, "maxFileSizeMiB", "3")
	c := captureOf(r, id)
	c.refuseAt.Store(1 << 20)
	paths := []string{"big", "d", "d/f", "gone", "huge", "k.pem", "link"}
	got, err := c.Snapshot(ctx, paths)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(paths) {
		t.Fatalf("snapshot of %d paths: %+v", len(paths), got)
	}
	for i, want := range []restore.Reason{restore.QuotaReached, restore.IsDirectory, "", "", restore.OverSize, restore.SecretFile, ""} {
		if got[i].Reason != want || want != "" && (got[i].Copy != nil || got[i].State != restore.State{}) {
			t.Errorf("%s: %+v, want reason %q and nothing captured", paths[i], got[i], want)
		}
	}
	if !got[3].State.Absent || got[3].Copy != nil {
		t.Errorf("gone: %+v, want absent", got[3])
	}
	cp := queryInt(t, r, id, `SELECT max(id) FROM checkpoints`)
	cpSeq := queryInt(t, r, id, `SELECT seq FROM checkpoints WHERE id = ?`, cp)
	if n := queryInt(t, r, id, `SELECT count(*) FROM checkpoints WHERE id = ? AND reason = ? AND barrier_ok = 0`, cp, preRestoreReason); n != 1 {
		t.Errorf("newest checkpoint is not a pre-restore one")
	}
	for i, want := range map[int]struct {
		content string
		link    bool
	}{2: {"current", false}, 6: {"d/f", true}} {
		s, rel := got[i], paths[i]
		var st unix.Stat_t
		if err := unix.Lstat(filepath.Join(root, rel), &st); err != nil {
			t.Fatal(err)
		}
		if s.Copy == nil || s.State.Absent || s.State.Symlink != want.link || s.State.Object != s.Copy.Object ||
			s.Copy.Symlink != want.link || s.Copy.Mode != int64(st.Mode) || s.Copy.MtimeNS != st.Mtim.Nano() || s.Copy.Size != st.Size {
			t.Errorf("%s: %+v, copy %+v; want its state and stat", rel, s, s.Copy)
			continue
		}
		b, err := c.objs.Get(ctx, s.Copy.Object)
		if err != nil || string(b) != want.content {
			t.Errorf("%s: copy %q, %v; want %q", rel, b, err, want.content)
		}
		seq := queryInt(t, r, id, `SELECT seq FROM versions WHERE id = ? AND object_id = ?`, s.Copy.ID, s.Copy.Object[:])
		// The checkpoint keeps this version from GC: no other version of
		// the path comes between them.
		if between := queryInt(t, r, id, `SELECT count(*) FROM versions v JOIN paths p ON p.id = v.path_id
			WHERE p.rel_path = ? AND v.seq > ? AND v.seq <= ?`, rel, seq, cpSeq); seq >= cpSeq || between != 0 {
			t.Errorf("%s: version seq %d, checkpoint seq %d, %d versions between", rel, seq, cpSeq, between)
		}
	}
	if vs := versionsOf(t, r, id, "k.pem"); len(vs) != 0 {
		t.Errorf("secret file stored: %v", vs)
	}

	pause(t, r, id)
	if _, err := captureOf(r, id).Snapshot(ctx, []string{"d/f"}); err == nil {
		t.Error("a paused workspace took a pre-restore checkpoint")
	}
}

// lastRestore is the id of the newest restore of workspace id.
func lastRestore(t *testing.T, r *registry, id string) int64 {
	t.Helper()
	return queryInt(t, r, id, `SELECT max(id) FROM restores`)
}

// T1.4.4 (spec section 7, Pause; phase 1 section 5.7.2): the undo of an
// action taken while paused replaces a file edited while paused after the
// action; the pre-restore checkpoint captured that edit first, so Undo
// restore brings it back.
func TestUndoPausedActionThenUndoRestore(t *testing.T) {
	r, id, root := idle(t)
	ctx := context.Background()
	f := filepath.Join(root, "f")
	writeFile(t, f, "before")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "f", content("before"))
	pausedSeq := captureOf(r, id).seq.Load()
	pause(t, r, id)
	writeFile(t, f, "action")
	writeFile(t, f, "edited while paused")
	resume(t, r, id)
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "f", content("edited while paused"))
	c := captureOf(r, id)
	planner := &restore.Planner{Meta: c.meta, Objects: c.objs}
	plan, err := planner.UndoPausedAction(ctx, restore.PausedAction{Paths: []string{"f"}, PausedSeq: pausedSeq, ResumedSeq: c.seq.Load()})
	if err != nil {
		t.Fatal(err)
	}
	if !plan.PausedAction || len(plan.Items) != 1 {
		t.Fatalf("plan %+v", plan)
	}
	a := c.applier()
	res, err := a.Apply(ctx, plan, restore.PolicySkip)
	if err != nil || len(res) != 1 || res[0].Outcome != restore.Applied {
		t.Fatalf("undo of the paused action: %+v, %v", res, err)
	}
	if got := readFileOr(t, f); got != "before" {
		t.Fatalf("f = %q after the undo, want the copy from before the pause", got)
	}
	undone := lastRestore(t, r, id)
	rec, err := (&restore.MetaJournal{Meta: c.meta}).Load(ctx, undone)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := c.objs.Get(ctx, rec.Pre[0].Copy.Object); err != nil || string(b) != "edited while paused" {
		t.Errorf("pre-restore copy %q, %v", b, err)
	}

	undo, err := planner.UndoRestore(ctx, undone)
	if err != nil {
		t.Fatal(err)
	}
	res, err = a.Apply(ctx, undo, restore.PolicySkip)
	if err != nil || len(res) != 1 || res[0].Outcome != restore.Applied {
		t.Fatalf("undo restore: %+v, %v", res, err)
	}
	if got := readFileOr(t, f); got != "edited while paused" {
		t.Errorf("f = %q after Undo restore, want the edit made while paused", got)
	}
	if st := queryInt(t, r, id, `SELECT state FROM restores WHERE id = ?`, undone); st != int64(store.RestoreCommitted) {
		t.Errorf("undone restore state %d, want committed", st)
	}
}

// failingStore is a workspace whose store write of a file's content fails
// with the error of fail[rel] once armed, with f1 at "v1" and then "v2"
// captured and the capture caught up. It returns the id of the version v1.
func failingStore(t *testing.T) (r *registry, id, root string, arm func(map[string]error), v1 int64) {
	t.Helper()
	return failingStoreHook(t, nil)
}

// failingStoreHook is failingStore with hook, when not nil, called first
// at each store write of a file's content.
func failingStoreHook(t *testing.T, hook func(rel string)) (r *registry, id, root string, arm func(map[string]error), v1 int64) {
	t.Helper()
	fastStatus(t)
	r = testRegistry(t, rootExt4)
	var mu sync.Mutex
	var fail map[string]error
	r.failPut = func(rel string) error {
		if hook != nil {
			hook(rel)
		}
		mu.Lock()
		defer mu.Unlock()
		return fail[rel]
	}
	root = realTemp(t)
	writeFile(t, filepath.Join(root, "f1"), "v1")
	id = register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	writeFile(t, filepath.Join(root, "f2"), "two")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	v1 = queryInt(t, r, id, `SELECT v.id FROM versions v JOIN paths p ON p.id = v.path_id WHERE p.rel_path = 'f1' ORDER BY v.seq LIMIT 1`)
	writeFile(t, filepath.Join(root, "f1"), "v2")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "f1", content("v2"))
	time.Sleep(capture.RecheckDelay + 200*time.Millisecond) // past the second reads
	arm = func(m map[string]error) {
		mu.Lock()
		defer mu.Unlock()
		fail = m
	}
	return r, id, root, arm, v1
}

// T1.4.8: the pre-restore checkpoint captures a Git object path where
// nothing is as absent, so the restore of the object from its link is
// covered and its undo removes it; an object file that is there is never
// stored, and is not captured.
func TestPreRestoreCheckpointGitObjects(t *testing.T) {
	r, id, root := idle(t, "d")
	writeFile(t, filepath.Join(root, ".git/objects/ab/cdef"), "object")
	c := captureOf(r, id)
	paths := []string{".git/objects/ab/cdef", ".git/objects/pack/pack-1.pack"}
	got, err := c.Snapshot(context.Background(), paths)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Reason != restore.Excluded || got[0].Copy != nil ||
		got[1].Reason != "" || !got[1].State.Absent || got[1].Copy != nil {
		t.Errorf("snapshot %+v, want the object there not captured and the missing one absent", got)
	}
	if vs := versionsOf(t, r, id, ".git/objects/ab/cdef"); len(vs) != 0 {
		t.Errorf("an object file was stored: %+v", vs)
	}
}

// T1.4.4 review, finding 4: a full store disk skips the path with reason
// store_disk_full (spec section 4.3 step 1) and the other paths are
// still captured.
func TestPreRestoreCheckpointStoreFull(t *testing.T) {
	r, id, _, arm, _ := failingStore(t)
	arm(map[string]error{"f1": fmt.Errorf("write pack: %w", syscall.ENOSPC)})
	got, err := captureOf(r, id).Snapshot(context.Background(), []string{"f1", "f2"})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Reason != restore.StoreFull || got[0].Copy != nil || got[1].Reason != "" || got[1].Copy == nil {
		t.Errorf("snapshot %+v, want f1 store_disk_full and f2 captured", got)
	}
}

// T1.4.4 review, finding 4: any other store error takes no checkpoint, and
// the apply does not start: no restore is recorded and the file keeps its
// content (no path the plan showed as covered changes without a copy).
func TestPreRestoreCheckpointStoreError(t *testing.T) {
	r, id, root, arm, v1 := failingStore(t)
	ctx := context.Background()
	c := captureOf(r, id)
	plan, err := (&restore.Planner{Meta: c.meta, Objects: c.objs}).File(ctx, v1)
	if err != nil || len(plan.Items) != 1 {
		t.Fatalf("plan %+v, %v", plan, err)
	}
	checkpoints := queryInt(t, r, id, `SELECT count(*) FROM checkpoints`)
	arm(map[string]error{"f1": errors.New("injected store failure")})
	if _, err := c.applier().Apply(ctx, plan, restore.PolicySkip); err == nil {
		t.Fatal("apply with a store that fails: no error")
	}
	if n := queryInt(t, r, id, `SELECT count(*) FROM restores`); n != 0 {
		t.Errorf("%d restores recorded, want none", n)
	}
	if n := queryInt(t, r, id, `SELECT count(*) FROM checkpoints`); n != checkpoints {
		t.Errorf("%d checkpoints, want %d: none taken", n, checkpoints)
	}
	if got := readFileOr(t, filepath.Join(root, "f1")); got != "v2" {
		t.Errorf("f1 = %q, want v2 unchanged", got)
	}
}

// T1.4.4 second review, finding 1: the pre-restore copies join the
// restore's action (Change.RestoreID), so after a restart no other action,
// such as an external_burst or a command, holds them and shows the
// restored files as changed by someone else.
func TestPreRestoreCopiesJoinTheRestoreAction(t *testing.T) {
	r, id, root, _, v1 := failingStore(t)
	ctx := context.Background()
	c := captureOf(r, id)
	plan, err := (&restore.Planner{Meta: c.meta, Objects: c.objs}).File(ctx, v1)
	if err != nil || len(plan.Items) != 1 {
		t.Fatalf("plan %+v, %v", plan, err)
	}
	if _, err := c.applier().Apply(ctx, plan, restore.PolicySkip); err != nil {
		t.Fatal(err)
	}
	if got := readFileOr(t, filepath.Join(root, "f1")); got != "v1" {
		t.Fatalf("f1 = %q after the restore", got)
	}
	rec, err := (&restore.MetaJournal{Meta: c.meta}).Load(ctx, lastRestore(t, r, id))
	if err != nil {
		t.Fatal(err)
	}
	copyID := rec.Pre[0].Copy.ID
	r = restart(t, r)
	deadline := time.Now().Add(captureTimeout)
	for queryInt(t, r, id, `SELECT count(*) FROM versions WHERE id = ? AND action_id IS NOT NULL`, copyID) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the pre-restore copy %d is in no action", copyID)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if kind := queryInt(t, r, id, `SELECT a.kind FROM actions a JOIN versions v ON v.action_id = a.id WHERE v.id = ?`, copyID); kind != int64(store.ActionRestore) {
		t.Errorf("the pre-restore copy is in an action of kind %d, want the restore's (%d)", kind, store.ActionRestore)
	}
}
