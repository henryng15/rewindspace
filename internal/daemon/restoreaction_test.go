package daemon

// Tests of the restore's own writes on the Timeline (T1.4.5, spec section
// 4.3, phase 1 section 5.7.10).

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/restore"
	"github.com/henryng15/rewindspace/internal/store"
)

// newestVersion is the id of the newest version of rel.
func newestVersion(t *testing.T, r *registry, id, rel string) int64 {
	t.Helper()
	return queryInt(t, r, id, `SELECT v.id FROM versions v JOIN paths p ON p.id = v.path_id
		WHERE p.rel_path = ? ORDER BY v.seq DESC LIMIT 1`, rel)
}

// actionKind is the kind of the action of version v, -1 when it is in
// none.
func actionKind(t *testing.T, r *registry, id string, v int64) int64 {
	t.Helper()
	return queryInt(t, r, id, `SELECT coalesce((SELECT a.kind FROM versions v JOIN actions a ON a.id = v.action_id
		WHERE v.id = ?), -1)`, v)
}

// actionOfVersion is the action id of version v, 0 when it is in none.
func actionOfVersion(t *testing.T, r *registry, id string, v int64) int64 {
	t.Helper()
	return queryInt(t, r, id, `SELECT coalesce(action_id, 0) FROM versions WHERE id = ?`, v)
}

// waitGrouped waits until every version is in an action.
func waitGrouped(t *testing.T, r *registry, id string) {
	t.Helper()
	waitFor(t, "every version in an action", func() bool {
		return queryInt(t, r, id, `SELECT count(*) FROM versions WHERE action_id IS NULL`) == 0
	})
}

// waitInAction waits until version v is in an action.
func waitInAction(t *testing.T, r *registry, id string, v int64) {
	t.Helper()
	waitFor(t, fmt.Sprintf("action of version %d", v), func() bool { return actionOfVersion(t, r, id, v) != 0 })
}

// noTemps fails the test when a temporary file of a restore has a paths
// row: the capture stored a version of it.
func noTemps(t *testing.T, r *registry, id string) {
	t.Helper()
	if n := queryInt(t, r, id, `SELECT count(*) FROM paths WHERE rel_path LIKE '%.rws-tmp-%'`); n != 0 {
		t.Errorf("%d temporary files of a restore captured", n)
	}
}

// restoreF is a workspace whose file f was "v1" and is "v2", captured, and
// the plan that restores f to v1.
func restoreF(t *testing.T) (r *registry, id, root string, plan restore.Plan) {
	t.Helper()
	r, id, root = idle(t)
	f := filepath.Join(root, "f")
	writeFile(t, f, "v1")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	v1 := newestVersion(t, r, id, "f")
	writeFile(t, f, "v2")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	time.Sleep(capture.RecheckDelay + 200*time.Millisecond) // past the second reads
	c := captureOf(r, id)
	plan, err := (&restore.Planner{Meta: c.meta, Objects: c.objs}).File(context.Background(), v1)
	if err != nil || len(plan.Items) != 1 {
		t.Fatalf("plan %+v, %v", plan, err)
	}
	return r, id, root, plan
}

// copyOf is the version id of the pre-restore copy of item i of the newest
// restore.
func copyOf(t *testing.T, r *registry, id string, i int) int64 {
	t.Helper()
	c := captureOf(r, id)
	rec, err := (&restore.MetaJournal{Meta: c.meta}).Load(context.Background(), lastRestore(t, r, id))
	if err != nil {
		t.Fatal(err)
	}
	if rec.Pre[i].Copy == nil {
		t.Fatalf("item %d of restore %d has no copy", i, rec.ID)
	}
	return rec.Pre[i].Copy.ID
}

// holdRead holds the next read of rel until release is closed, once armed.
func holdRead(r *registry, rel string) (armed *atomic.Bool, held chan struct{}, release chan struct{}) {
	armed, held, release = &atomic.Bool{}, make(chan struct{}), make(chan struct{})
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if w.Kind != capture.WorkRead || w.Path != rel || !armed.CompareAndSwap(true, false) {
			return
		}
		close(held)
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	return armed, held, release
}

// T1.4.5 (spec section 4.3): the restore's writes, a changed file, a file
// created and a file deleted, are recorded as the restore's `restore`
// action, with its pre-restore copies, and never as another source's
// changes; no temporary file of the restore is captured. Every version of
// the action carries the restore's id.
func TestRestoreWritesJoinTheRestoreAction(t *testing.T) {
	r, id, root := idle(t)
	ctx := context.Background()
	for rel, data := range map[string]string{"f": "v1", "gone": "gone", "extra": "extra"} {
		writeFile(t, filepath.Join(root, rel), data)
	}
	wantOK(t, barrier(t, r, id, 10*time.Second))
	v1, gone := newestVersion(t, r, id, "f"), newestVersion(t, r, id, "gone")
	writeFile(t, filepath.Join(root, "f"), "v2")
	if err := os.Remove(filepath.Join(root, "gone")); err != nil {
		t.Fatal(err)
	}
	wantOK(t, barrier(t, r, id, 10*time.Second))
	time.Sleep(capture.RecheckDelay + 200*time.Millisecond)
	c := captureOf(r, id)
	planner := &restore.Planner{Meta: c.meta, Objects: c.objs}
	var plan restore.Plan
	for _, v := range []int64{v1, gone} {
		p, err := planner.File(ctx, v)
		if err != nil || len(p.Items) != 1 {
			t.Fatalf("plan of version %d: %+v, %v", v, p, err)
		}
		plan.Items = append(plan.Items, p.Items...)
	}
	extra, err := c.objs.ObjectID(strings.NewReader("extra"))
	if err != nil {
		t.Fatal(err)
	}
	plan.Items = append(plan.Items, restore.Item{Path: "extra", Expected: restore.State{Object: extra}})
	res, err := c.applier().Apply(ctx, plan, restore.PolicySkip)
	if err != nil || len(res) != 3 {
		t.Fatalf("apply: %+v, %v", res, err)
	}
	for _, x := range res {
		if x.Outcome != restore.Applied {
			t.Fatalf("apply: %+v, want every item applied", res)
		}
	}
	rid := lastRestore(t, r, id)
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "f", content("v1"))
	latestIs(t, r, id, "gone", content("gone"))
	latestIs(t, r, id, "extra", version{kind: store.VersionTombstone})
	waitGrouped(t, r, id)

	// Items by path: extra, f, gone. gone was absent, so it has no copy.
	copies := []int64{copyOf(t, r, id, 0), copyOf(t, r, id, 1)}
	action := actionOfVersion(t, r, id, copies[0])
	if n := queryInt(t, r, id, `SELECT count(*) FROM actions WHERE kind = ?`, store.ActionRestore); n != 1 {
		t.Errorf("%d restore actions, want 1", n)
	}
	if k := actionKind(t, r, id, copies[0]); k != int64(store.ActionRestore) {
		t.Fatalf("the pre-restore copy is in an action of kind %d", k)
	}
	for _, rel := range []string{"extra", "f", "gone"} {
		if a := actionOfVersion(t, r, id, newestVersion(t, r, id, rel)); a != action {
			t.Errorf("the restore's write of %s is in action %d (kind %d), want the restore's action %d", rel, a,
				actionKind(t, r, id, newestVersion(t, r, id, rel)), action)
		}
	}
	if a := actionOfVersion(t, r, id, copies[1]); a != action {
		t.Errorf("the copy of f is in action %d, want %d", a, action)
	}
	if n := queryInt(t, r, id, `SELECT count(*) FROM versions WHERE action_id = ? AND restore_id IS NOT ?`, action, rid); n != 0 {
		t.Errorf("%d versions of the restore's action do not carry restore id %d", n, rid)
	}
	page, _, err := c.meta.Timeline(ctx, c.labels, store.TimelineQuery{Before: math.MaxInt64, Limit: 1})
	if err != nil || len(page) != 1 {
		t.Fatalf("timeline: %+v, %v", page, err)
	}
	if a := page[0]; a.ID != action || a.Files != 3 || a.Created != 1 || a.Modified != 1 || a.Deleted != 1 {
		t.Errorf("newest action %+v, want the restore (%d) with 3 files: 1 created, 1 modified, 1 deleted", a, action)
	}
	noTemps(t, r, id)
}

// T1.4.5 review note: the restore's action closes 1 ms after its last
// change, so it is written with the copies alone about 1 s after Begin; a
// write captured more than 1.5 s after Begin still joins that action, and
// no second restore action is made.
func TestRestoreWriteJoinsAfterTheActionIsWritten(t *testing.T) {
	r, id, root, plan := restoreF(t)
	armed, held, release := holdRead(r, "f")
	armed.Store(true)
	begin := time.Now()
	if _, err := captureOf(r, id).applier().Apply(context.Background(), plan, restore.PolicySkip); err != nil {
		t.Fatal(err)
	}
	if got := readFileOr(t, filepath.Join(root, "f")); got != "v1" {
		t.Fatalf("f = %q after the restore", got)
	}
	<-held
	cp := copyOf(t, r, id, 0)
	waitInAction(t, r, id, cp)
	time.Sleep(time.Until(begin.Add(1600 * time.Millisecond)))
	close(release)
	waitFor(t, "the restore's write of f", func() bool {
		vs := versionsOf(t, r, id, "f")
		return len(vs) > 0 && vs[len(vs)-1] == content("v1")
	})
	write := newestVersion(t, r, id, "f")
	waitInAction(t, r, id, write)
	if a, want := actionOfVersion(t, r, id, write), actionOfVersion(t, r, id, cp); a != want {
		t.Errorf("the late write is in action %d (kind %d), want the restore's action %d", a, actionKind(t, r, id, write), want)
	}
	if n := queryInt(t, r, id, `SELECT count(*) FROM actions WHERE kind = ?`, store.ActionRestore); n != 1 {
		t.Errorf("%d restore actions, want 1", n)
	}
}

// T1.4.5 (spec section 4.3): a write that is not the restore's own is
// still captured, as another source's change: one made to a restored
// file before the capture read the restore's write, and one to a file the
// restore does not touch.
func TestRestoreDoesNotHideOtherWrites(t *testing.T) {
	r, id, root, plan := restoreF(t)
	armed, held, release := holdRead(r, "f")
	armed.Store(true)
	if _, err := captureOf(r, id).applier().Apply(context.Background(), plan, restore.PolicySkip); err != nil {
		t.Fatal(err)
	}
	<-held
	writeFile(t, filepath.Join(root, "f"), "other")
	writeFile(t, filepath.Join(root, "u"), "unrelated")
	close(release)
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "f", content("other"))
	latestIs(t, r, id, "u", content("unrelated"))
	waitGrouped(t, r, id)
	for _, rel := range []string{"f", "u"} {
		if k := actionKind(t, r, id, newestVersion(t, r, id, rel)); k == int64(store.ActionRestore) {
			t.Errorf("the change of %s by another writer is in the restore's action", rel)
		}
	}
}

// T1.4.5: once another writer changed a restored file, the restore no
// longer claims it: the restored content written there again later (a
// `git checkout`, an editor) is that writer's change, not the restore's.
func TestLaterWriteOfTheRestoredContentIsNotTheRestores(t *testing.T) {
	r, id, root, plan := restoreF(t)
	if _, err := captureOf(r, id).applier().Apply(context.Background(), plan, restore.PolicySkip); err != nil {
		t.Fatal(err)
	}
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "f", content("v1"))
	write := newestVersion(t, r, id, "f")
	waitInAction(t, r, id, write)
	if a, want := actionOfVersion(t, r, id, write), actionOfVersion(t, r, id, copyOf(t, r, id, 0)); a != want {
		t.Fatalf("the restore's write is in action %d (kind %d), want the restore's %d", a, actionKind(t, r, id, write), want)
	}
	f := filepath.Join(root, "f")
	writeFile(t, f, "other")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	writeFile(t, f, "v1")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "f", content("v1"))
	waitGrouped(t, r, id)
	if k := actionKind(t, r, id, newestVersion(t, r, id, "f")); k == int64(store.ActionRestore) {
		t.Error("the restored content written again by another writer is in the restore's action")
	}
}

// T1.4.5: the capture ignores the temporary files of the restore being
// applied, however long they live, and records the file renamed from one
// as the restore's write.
func TestRestoreTempFilesNotCaptured(t *testing.T) {
	r, id, root := idle(t, "d")
	ctx := context.Background()
	c := captureOf(r, id)
	obj, err := c.objs.ObjectID(strings.NewReader("restored"))
	if err != nil {
		t.Fatal(err)
	}
	plan := restore.Plan{Items: []restore.Item{{Path: "d/f", Expected: restore.State{Absent: true},
		Target: &restore.Version{Object: obj, Size: 8, Mode: 0o100644}}}}
	j := c.applier().Journal
	rid, err := j.Begin(ctx, plan, restore.PolicySkip, []restore.Snapshot{{State: restore.State{Absent: true}}})
	if err != nil {
		t.Fatal(err)
	}
	// What the apply engine does, with a temporary file that lives long
	// enough to be read.
	tmp := filepath.Join(root, "d", fmt.Sprintf(".f.rws-tmp-%d", rid))
	writeFile(t, tmp, "restored")
	time.Sleep(500 * time.Millisecond)
	if err := os.Rename(tmp, filepath.Join(root, "d/f")); err != nil {
		t.Fatal(err)
	}
	if err := j.BatchDone(ctx, rid, 1); err != nil {
		t.Fatal(err)
	}
	if err := j.Committed(ctx, rid); err != nil {
		t.Fatal(err)
	}
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "d/f", content("restored"))
	noTemps(t, r, id)
	write := newestVersion(t, r, id, "d/f")
	waitInAction(t, r, id, write)
	if k := actionKind(t, r, id, write); k != int64(store.ActionRestore) {
		t.Errorf("the file renamed from the temporary file is in an action of kind %d, want the restore's", k)
	}
}

// cancelAfterBegin cancels the apply right after its Begin: the restore
// stays applying with nothing written, as after a crash.
type cancelAfterBegin struct {
	restore.Journal
	cancel context.CancelFunc
}

func (j cancelAfterBegin) Begin(ctx context.Context, p restore.Plan, policy restore.ConflictPolicy, pre []restore.Snapshot) (int64, error) {
	id, err := j.Journal.Begin(ctx, p, policy, pre)
	j.cancel()
	return id, err
}

// T1.4.5: the writes of the resume that daemon start runs, before the
// capture starts, are found by the reconcile scan of the start and still
// join the restore's action.
func TestRestoreResumedAtStartJoinsItsAction(t *testing.T) {
	r, id, root, plan := restoreF(t)
	ctx, cancel := context.WithCancel(context.Background())
	a := captureOf(r, id).applier()
	a.Journal = cancelAfterBegin{a.Journal, cancel}
	if _, err := a.Apply(ctx, plan, restore.PolicySkip); err == nil {
		t.Fatal("canceled apply: no error")
	}
	if got := readFileOr(t, filepath.Join(root, "f")); got != "v2" {
		t.Fatalf("f = %q after the canceled apply, want v2", got)
	}
	cp := copyOf(t, r, id, 0)
	r = restart(t, r)
	if got := readFileOr(t, filepath.Join(root, "f")); got != "v1" {
		t.Fatalf("f = %q after the start resumed the restore, want v1", got)
	}
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "f", content("v1"))
	write := newestVersion(t, r, id, "f")
	waitInAction(t, r, id, write)
	waitInAction(t, r, id, cp)
	if a, want := actionOfVersion(t, r, id, write), actionOfVersion(t, r, id, cp); a != want {
		t.Errorf("the resumed write is in action %d (kind %d), want the restore's action %d", a, actionKind(t, r, id, write), want)
	}
}

// writerRestore stores a version of rel that changed at ms after t0,
// written by restore (0: a pre-restore copy whose restore is not
// recorded), and returns it as the capture hands it to the writer.
func (h *writerAt) writerRestore(rel string, ms, restore int64) store.Change {
	h.t.Helper()
	h.seq++
	at := h.at(ms).UnixMilli()
	if err := h.m.AddMissed(context.Background(), []store.Missed{{Path: rel, Seq: h.seq, AtMS: at}}); err != nil {
		h.t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(h.dir, store.MetaFileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		h.t.Fatal(err)
	}
	defer db.Close()
	var id int64
	if err := db.QueryRow(`SELECT id FROM versions WHERE seq = ?`, h.seq).Scan(&id); err != nil {
		h.t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE versions SET restore_id = ? WHERE id = ?`, restore, id); err != nil {
		h.t.Fatal(err)
	}
	h.path[id] = rel
	return store.Change{VersionID: id, Seq: h.seq, Path: rel, AtMS: at, RestoreID: restore}
}

// T1.4.5: a version of a restore handed over after the restore's action
// was written joins that action; after a restart, the versions in no
// action keep their restore id and join their restore's action too, and
// a pre-restore copy of a restore that was never recorded stays in none.
func TestTimelineWriterRestoreJoins(t *testing.T) {
	h := newWriterAt(t)
	h.w.add(h.writerRestore("a", 0, 7))
	h.mustWrite(1500)
	h.want("the copies alone", "restore[1]")
	h.w.add(h.writerRestore("b", 2000, 7))
	h.mustWrite(4000)
	h.want("a write 2 s after the copies", "restore[2]")

	h.writerRestore("c", 5000, 7)
	h.writerRestore("d", 5000, 8)
	h.writerRestore("e", 5000, 0)
	h.restart(6000)
	if err := h.write(6000, -1, true); err != nil {
		t.Fatal(err)
	}
	h.want("after a restart", "restore[3]", "restore[1]")
	got, err := h.m.Ungrouped(context.Background())
	if err != nil || len(got) != 0 {
		t.Errorf("Ungrouped = %+v, %v; want nothing, the copy of the restore not begun left out", got, err)
	}
}

// claimed reports whether the capture still records a version of rel as a
// restore's write.
func claimed(c *wsCapture, rel string) bool {
	c.ownWrites.mu.Lock()
	defer c.ownWrites.mu.Unlock()
	_, ok := c.ownWrites.paths[rel]
	return ok
}

// claims is how many paths the capture still records as a restore's.
func claims(c *wsCapture) int {
	c.ownWrites.mu.Lock()
	defer c.ownWrites.mu.Unlock()
	return len(c.ownWrites.paths)
}

// T1.4.5 review, S1 and S2: a restore whose batch [0, 1) fails never
// reached item b, so the content of b's target written there by another
// writer is not the restore's; once the capture caught up after the
// failure, no claim and no temporary-file filter of the restore is left.
func TestFailedRestoreDropsUnreachedClaims(t *testing.T) {
	r, id, root := idle(t)
	ctx := context.Background()
	c := captureOf(r, id)
	target := func(s string) *restore.Version {
		obj, err := c.objs.ObjectID(strings.NewReader(s))
		if err != nil {
			t.Fatal(err)
		}
		return &restore.Version{Object: obj, Size: int64(len(s)), Mode: 0o100644}
	}
	plan := restore.Plan{Items: []restore.Item{
		{Path: "a", Expected: restore.State{Absent: true}, Target: target("ta")},
		{Path: "b", Expected: restore.State{Absent: true}, Target: target("tb")},
	}}
	j := c.applier().Journal
	absent := restore.Snapshot{State: restore.State{Absent: true}}
	rid, err := j.Begin(ctx, plan, restore.PolicySkip, []restore.Snapshot{absent, absent})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "a"), "ta") // the write of the batch that fails
	if err := j.Failed(ctx, rid, &restore.BatchError{Start: 0, End: 1, Err: fmt.Errorf("injected")}); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "b"), "tb") // another writer
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "b", content("tb"))
	waitGrouped(t, r, id)
	if k := actionKind(t, r, id, newestVersion(t, r, id, "a")); k != int64(store.ActionRestore) {
		t.Errorf("the write of the failed batch is in an action of kind %d, want the restore's", k)
	}
	b := newestVersion(t, r, id, "b")
	if k := actionKind(t, r, id, b); k == int64(store.ActionRestore) {
		t.Error("another writer's write of an item the failed restore never reached is in the restore's action")
	}
	if n := queryInt(t, r, id, `SELECT count(*) FROM versions WHERE id = ? AND restore_id IS NOT NULL`, b); n != 0 {
		t.Error("another writer's write of an item the failed restore never reached has the restore's id")
	}
	waitFor(t, "end of the failed restore's claims", func() bool { return claims(c) == 0 })
	if c.restoreTemp(fmt.Sprintf(".a.rws-tmp-%d", rid)) {
		t.Error("the temporary-file filter of the failed restore outlives it")
	}
}

// T1.4.5 review, S2: once the capture caught up after the commit, the
// restore claims nothing: the restored content written again by another
// writer is that writer's change, and the restore's temporary-file names
// are captured again.
func TestRestoreClaimsEndAfterCatchUp(t *testing.T) {
	r, id, root, plan := restoreF(t)
	c := captureOf(r, id)
	if _, err := c.applier().Apply(context.Background(), plan, restore.PolicySkip); err != nil {
		t.Fatal(err)
	}
	rid := lastRestore(t, r, id)
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "f", content("v1"))
	waitFor(t, "end of the committed restore's claims", func() bool { return claims(c) == 0 })
	if c.restoreTemp(fmt.Sprintf(".f.rws-tmp-%d", rid)) {
		t.Error("the temporary-file filter of the committed restore outlives it")
	}
	writeFile(t, filepath.Join(root, "f"), "v1") // the same content, by another writer
	wantOK(t, barrier(t, r, id, 10*time.Second))
	waitGrouped(t, r, id)
	if vs := rowsOf(t, r, id, "f"); len(vs) < 2 {
		t.Fatalf("versions of f %v: the second write of v1 was not captured", vs)
	}
	if k := actionKind(t, r, id, newestVersion(t, r, id, "f")); k == int64(store.ActionRestore) {
		t.Error("the restored content written again after the restore is in the restore's action")
	}
}

// T1.4.5 review, S2: the claim of an item the apply skipped (a conflict)
// ends at once, before the capture caught up.
func TestSkippedItemClaimDropped(t *testing.T) {
	r, id, root, plan := restoreF(t)
	c := captureOf(r, id)
	writeFile(t, filepath.Join(root, "f"), "v3") // a change the plan did not see
	wantOK(t, barrier(t, r, id, 10*time.Second))
	// The catch-up after the commit waits here until released.
	release := make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)
	r.holdMark = func() {
		if armed.CompareAndSwap(true, false) {
			<-release
		}
	}
	res, err := c.applier().Apply(context.Background(), plan, restore.PolicySkip)
	if err != nil || len(res) != 1 || res[0].Outcome != restore.Skipped || res[0].Reason != restore.Conflict {
		close(release)
		t.Fatalf("apply: %+v, %v; want f skipped as a conflict", res, err)
	}
	if claimed(c, "f") {
		t.Error("the restore still claims f, which it skipped")
	}
	close(release)
	writeFile(t, filepath.Join(root, "f"), "v1") // the target, by another writer
	wantOK(t, barrier(t, r, id, 10*time.Second))
	latestIs(t, r, id, "f", content("v1"))
	waitGrouped(t, r, id)
	if k := actionKind(t, r, id, newestVersion(t, r, id, "f")); k == int64(store.ActionRestore) {
		t.Error("another writer's write of the target of a skipped item is in the restore's action")
	}
}

// countMarks counts the marks that barriers and the catch-ups after a
// restore take from now.
func countMarks(r *registry) *atomic.Int64 {
	n := &atomic.Int64{}
	r.holdMark = func() { n.Add(1) }
	return n
}

// claimsEnd checks that the claims and the temporary-file filter of
// restore rid end within a few seconds, and that no catch-up runs again
// once they did.
func claimsEnd(t *testing.T, c *wsCapture, marks *atomic.Int64, rid int64) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); claims(c) != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the restore's claims did not end in 5s: %d left, %d marks taken", claims(c), marks.Load())
		}
	}
	if c.restoreTemp(fmt.Sprintf(".f.rws-tmp-%d", rid)) {
		t.Error("the temporary-file filter of the restore outlives its claims")
	}
	n := marks.Load()
	time.Sleep(2 * time.Second)
	if m := marks.Load(); m != n {
		t.Errorf("%d marks taken in 2s after the claims ended: the catch-up runs again", m-n)
	}
}

// T1.4.5 review 2, S1: a tombstone or missed marker that failed to store
// before the restore and that no barrier reported does not keep the
// restore's claims: they end once the capture has caught up, and no
// catch-up runs in a loop.
func TestRestoreClaimsEndWithAnUnreportedMarkFailure(t *testing.T) {
	r, id, _, plan := restoreF(t)
	c := captureOf(r, id)
	c.markFailed.Add(1) // one marker failed and was never reported
	marks := countMarks(r)
	if _, err := c.applier().Apply(context.Background(), plan, restore.PolicySkip); err != nil {
		t.Fatal(err)
	}
	claimsEnd(t, c, marks, lastRestore(t, r, id))
}

// T1.4.5 review 2, S1: a path the quota refuses does not keep the
// restore's claims: they end once the capture has caught up, and no
// catch-up runs in a loop.
func TestRestoreClaimsEndWithAQuotaRefusedPath(t *testing.T) {
	var size atomic.Int64
	measureWith(t, func(string) int64 { return size.Load() })
	r, id, root, plan := restoreF(t)
	c := captureOf(r, id)
	size.Store(c.defaultQuota) // at the quota: files from 1 MiB are refused
	c.refuseAt.Store(quotaLargeFile)
	writeFile(t, filepath.Join(root, "big"), strings.Repeat("x", 2<<20))
	waitFor(t, "quota refusal of big", func() bool { return c.sched.Stats().StoreFailedQuota == 1 })
	marks := countMarks(r)
	if _, err := c.applier().Apply(context.Background(), plan, restore.PolicySkip); err != nil {
		t.Fatal(err)
	}
	claimsEnd(t, c, marks, lastRestore(t, r, id))
	latestIs(t, r, id, "f", content("v1"))
}

// T1.4.5 review 3, B1: a restore's write in a folder without a watch,
// which no event reports, is the restore's: the catch-up scans that folder
// before the claims end.
func TestRestoreWriteInUnwatchedFolderIsTheRestores(t *testing.T) {
	unwatchedChild(t, "TestRestoreWriteInUnwatchedFolderIsTheRestores", "RWS_RESTORE_U1", func(t *testing.T, root string) {
		r := testRegistry(t, rootExt4)
		id := register(t, r, root, false)
		waitLatest(t, r, id, "u/seed", content("seed"))
		f := filepath.Join(root, "u/f")
		writeFile(t, f, "v1")
		wantOK(t, barrier(t, r, id, 10*time.Second))
		v1 := newestVersion(t, r, id, "u/f")
		writeFile(t, f, "v2")
		wantOK(t, barrier(t, r, id, 10*time.Second))
		time.Sleep(capture.RecheckDelay + 200*time.Millisecond) // past the second reads
		c := captureOf(r, id)
		plan, err := (&restore.Planner{Meta: c.meta, Objects: c.objs}).File(context.Background(), v1)
		if err != nil || len(plan.Items) != 1 {
			t.Fatalf("plan %+v, %v", plan, err)
		}
		if _, err := c.applier().Apply(context.Background(), plan, restore.PolicySkip); err != nil {
			t.Fatal(err)
		}
		rid := lastRestore(t, r, id)
		waitFor(t, "end of the restore's claims", func() bool { return claims(c) == 0 })
		wantOK(t, barrier(t, r, id, 10*time.Second))
		latestIs(t, r, id, "u/f", content("v1"))
		v := newestVersion(t, r, id, "u/f")
		waitInAction(t, r, id, v)
		got := queryInt(t, r, id, `SELECT coalesce(restore_id, 0) FROM versions WHERE id = ?`, v)
		if k := actionKind(t, r, id, v); got != rid || k != int64(store.ActionRestore) {
			t.Errorf("restore's write of u/f: restore_id %d, action kind %d; want restore %d in a restore action (kind %d)",
				got, k, rid, store.ActionRestore)
		}
	})
}

// T1.4.5 review 3, S1: a folder that stays in scan mode because it cannot
// be read does not hold the catch-up after a restore elsewhere: the claims
// end within a few seconds.
func TestRestoreClaimsEndWithAnUnreadableFolder(t *testing.T) {
	skipRoot(t)
	r, id, root, plan := restoreF(t)
	c := captureOf(r, id)
	writeFile(t, filepath.Join(root, "denied/seed"), "s")
	chmod(t, filepath.Join(root, "denied"), 0)
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "denied"), 0o700) })
	barrier(t, r, id, 10*time.Second) // permission_denied: denied is in scan mode
	marks := countMarks(r)
	if _, err := c.applier().Apply(context.Background(), plan, restore.PolicySkip); err != nil {
		t.Fatal(err)
	}
	claimsEnd(t, c, marks, lastRestore(t, r, id))
}

// T1.4.5 review 3, S1: a catch-up that cannot end, here because the read
// of the restore's write is held, gives up after restoreCatchUp and ends
// the claims and the temporary-file filter anyway.
func TestRestoreCatchUpGivesUp(t *testing.T) {
	old := restoreCatchUp
	restoreCatchUp = time.Second
	t.Cleanup(func() { restoreCatchUp = old })
	r, id, _, plan := restoreF(t)
	c := captureOf(r, id)
	armed, held, release := holdRead(r, "f")
	defer close(release)
	armed.Store(true)
	if _, err := c.applier().Apply(context.Background(), plan, restore.PolicySkip); err != nil {
		t.Fatal(err)
	}
	rid := lastRestore(t, r, id)
	<-held
	start := time.Now()
	waitFor(t, "end of the restore's claims", func() bool { return claims(c) == 0 })
	if d := time.Since(start); d < restoreCatchUp-200*time.Millisecond || d > restoreCatchUp+3*time.Second {
		t.Errorf("the claims ended %v after the read was held, want about %v: the catch-up did not wait for the read", d, restoreCatchUp)
	}
	if c.restoreTemp(fmt.Sprintf(".f.rws-tmp-%d", rid)) {
		t.Error("the temporary-file filter outlives a catch-up that gave up")
	}
}
