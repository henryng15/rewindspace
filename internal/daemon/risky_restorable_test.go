package daemon

// Tests of T1.3.9: action.risky counts restorable by the restorability
// rule of the plan builders (restore.Planner), the rule of action.get and
// of the protection summary of timeline.list (P1-FR-41, P1-FR-46).

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/restore"
	"github.com/henryng15/rewindspace/internal/store"
)

// stored stores a content version of rel at seq, captured at ms after t0,
// whose object is in the index, and returns it. The path is first seen at
// seq if it is new.
func (h *writerAt) stored(db *sql.DB, rel string, seq, ms int64) store.Change {
	h.t.Helper()
	var obj [32]byte
	copy(obj[:], fmt.Sprintf("%s@%d", rel, seq))
	if _, err := db.Exec(`INSERT INTO objects(id, kind, plain_len) VALUES (?, 0, 10) ON CONFLICT(id) DO NOTHING`, obj[:]); err != nil {
		h.t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO paths(rel_path, first_seen_seq) VALUES (?, ?) ON CONFLICT(rel_path) DO NOTHING`, rel, seq); err != nil {
		h.t.Fatal(err)
	}
	res, err := db.Exec(`INSERT INTO versions(path_id, seq, kind, object_id, size, mode, mtime_ns, captured_at_ms)
		SELECT id, ?, ?, ?, 10, 420, 1, ? FROM paths WHERE rel_path = ?`, seq, store.VersionContent, obj[:], h.at(ms).UnixMilli(), rel)
	if err != nil {
		h.t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		h.t.Fatal(err)
	}
	h.path[id] = rel
	return store.Change{VersionID: id, Seq: seq, Path: rel, AtMS: h.at(ms).UnixMilli()}
}

// gone stores a tombstone of rel at the next seq, at ms after t0, and hands
// it to the writer.
func (h *writerAt) gone(db *sql.DB, rel string, ms int64) {
	h.t.Helper()
	h.seq++
	res, err := db.Exec(`INSERT INTO versions(path_id, seq, kind, captured_at_ms) SELECT id, ?, ?, ? FROM paths WHERE rel_path = ?`,
		h.seq, store.VersionTombstone, h.at(ms).UnixMilli(), rel)
	if err != nil {
		h.t.Fatal(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		h.t.Fatal(err)
	}
	h.path[id] = rel
	h.w.add(store.Change{VersionID: id, Seq: h.seq, Path: rel, AtMS: h.at(ms).UnixMilli()})
}

// actionGetCount is the restorable count of action.get for the action id
// that started at startedSeq, with since as the capture's CompleteSince,
// and the reason of each path it refuses.
func (h *writerAt) actionGetCount(id, startedSeq, since int64) (int64, map[string]restore.Reason) {
	h.t.Helper()
	ctx := context.Background()
	_, ids, err := h.m.ActionFiles(ctx, id, startedSeq)
	if err != nil {
		h.t.Fatal(err)
	}
	why, n, err := restorableOf(ctx, h.m, since, ids)
	if err != nil {
		h.t.Fatal(err)
	}
	return n, why
}

// T1.3.9: a delete of 25 files, 24 of them with a stored copy. The plan
// builders refuse two: one whose history holds another action's version
// since the action started (the detector of T1.3.4 counted its copy), and
// one whose copy is a missed marker. action.risky gives the count of
// action.get. T1.7.14: not_restorable counts the two refused by reason.
func TestRiskyRestorableIsThePlanners(t *testing.T) {
	h, notes := riskyWriter(t)
	db := openMeta(t, h)
	for i := range 24 {
		h.stored(db, fmt.Sprintf("d/f%02d", i), -2_000_000+int64(i), -60_000)
	}
	if err := h.m.AddMissed(context.Background(), []store.Missed{{Path: "d/f24", Seq: -1_500_000, AtMS: h.at(-60_000).UnixMilli()}}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < 25; i++ {
		h.gone(db, fmt.Sprintf("d/f%02d", i), int64(i*10))
	}
	h.seq++
	h.stored(db, "d/f00", h.seq, 245) // another action's, not handed to the writer
	h.gone(db, "d/f00", 250)
	h.mustWrite(4000)
	got := notes.all()
	if len(got) != 1 {
		t.Fatalf("notifications %+v, want 1", got)
	}
	p := got[0].p
	n, why := h.actionGetCount(p.ActionID, p.StartedSeq, 0)
	if p.ActionID <= 0 || p.Change != proto.RiskyDeleted || p.Files != 25 || p.Restorable != n || n != 23 {
		t.Errorf("action.risky %+v; action.get counts %d restorable, want 23 in both", p, n)
	}
	want := map[string]int64{string(restore.OtherActionBetween): 1, string(restore.MissedVersion): 1}
	if !maps.Equal(p.NotRestorable, want) || p.Files-p.Restorable != 2 {
		t.Errorf("not_restorable %v of %d files, %d restorable; want %v", p.NotRestorable, p.Files, p.Restorable, want)
	}
	if why["d/f00"] != restore.OtherActionBetween || why["d/f24"] != restore.MissedVersion {
		t.Errorf("action.get refuses %v, want d/f00 %s and d/f24 %s", why, restore.OtherActionBetween, restore.MissedVersion)
	}
}

// T1.3.9: the files an action created are restorable (the undo deletes
// them) only when the daemon knows that every file was stored before the
// action (the capture's CompleteSince), as for action.get.
func TestRiskyRestorableCompleteSince(t *testing.T) {
	h, notes := riskyWriter(t)
	h.w.risky(h.w.riskRoot, "ws", notes.add, func() riskLimits { return riskLimits{minDeleted: 20, minChangedMiB: 0} })
	db := openMeta(t, h)
	create := func(ms int64) {
		for i := range 3 {
			h.seq++
			h.w.add(h.stored(db, fmt.Sprintf("new%d/f%d", ms, i), h.seq, ms+int64(i)))
		}
	}
	var since int64
	h.w.since = func() int64 { return since }
	create(0)
	h.mustWrite(4000)
	since = h.seq // every file was stored by now
	create(10_000)
	h.mustWrite(14_000)
	got := notes.all()
	if len(got) != 2 {
		t.Fatalf("notifications %+v, want 2", got)
	}
	for k, want := range []struct{ since, n int64 }{{0, 0}, {since, 3}} {
		p := got[k].p
		n, _ := h.actionGetCount(p.ActionID, p.StartedSeq, want.since)
		if p.ActionID <= 0 || p.Change != proto.RiskyChanged || p.Files != 3 || p.Restorable != n || n != want.n {
			t.Errorf("CompleteSince %d: action.risky %+v; action.get counts %d restorable, want %d in both", want.since, p, n, want.n)
		}
	}
}

// T1.3.9: over the socket, the action.risky of a command that deletes 25
// files, one of whose copies is marked corrupt, gives the restorable count
// of action.get and of the protection summary of timeline.list.
func TestRiskyRestorableMatchesActionGet(t *testing.T) {
	r, id, root := idle(t)
	notes := collectRisky(r)
	for i := range 25 {
		writeFile(t, filepath.Join(root, "d", fmt.Sprintf("f%02d", i)), fileData("d", i))
	}
	wantOK(t, barrier(t, r, id, 20*time.Second))
	time.Sleep(capture.RecheckDelay + 3*time.Second) // their actions are written
	if got := notes.all(); len(got) != 0 {
		t.Fatalf("creating the files notified %+v", got)
	}
	db := openDB(t, r, id)
	if _, err := db.Exec(`UPDATE objects SET corrupt = 1 WHERE id IN
		(SELECT v.object_id FROM versions v JOIN paths p ON p.id = v.path_id WHERE p.rel_path = 'd/f00')`); err != nil {
		t.Fatal(err)
	}
	runCommand(t, r, root, "t139.1", "rm -rf d", func() {
		if err := os.RemoveAll(filepath.Join(root, "d")); err != nil {
			t.Fatal(err)
		}
	})
	var p proto.ActionRiskyParams
	within(t, 10*time.Second, "an action.risky with its action", func() bool {
		for _, x := range notes.all() {
			if x.p.ActionID > 0 {
				p = x.p
				return true
			}
		}
		return false
	})
	var res proto.ActionGetResult
	newIPCClient(t, r).must(proto.MethodActionGet, proto.ActionGetParams{WorkspaceID: id, ActionID: p.ActionID}, &res)
	listed := restorableListed(t, r, id, p.ActionID)
	if p.Change != proto.RiskyDeleted || p.Files != 25 || res.Action.Restorable == nil ||
		p.Restorable != *res.Action.Restorable || p.Restorable != listed || p.Restorable != 24 {
		t.Errorf("action.risky %+v, action.get %+v, timeline.list restorable %d; want 24 restorable in each", p, res.Action, listed)
	}
}

// BenchmarkRiskyCheck20k measures, on the timeline writer, the check of a
// risky action that deleted 20k files, each with a stored copy: "check" is
// the detector's own read (FileChanges and assessRisk), "count" the plan
// builders' count of restorable files that T1.3.9 adds to it.
func BenchmarkRiskyCheck20k(b *testing.B) {
	const files = 20_000
	ctx := context.Background()
	dir := b.TempDir()
	m, err := store.OpenMeta(ctx, dir)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { m.Close() })
	root := b.TempDir()
	if err := m.SetWorkspace(ctx, root, false); err != nil {
		b.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, store.MetaFileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	now := time.Now().UnixMilli()
	var ids []int64
	for i := range files {
		rel := fmt.Sprintf("data/d%03d/f%05d.csv", i%100, i)
		var obj [32]byte
		copy(obj[:], rel)
		if _, err := tx.Exec(`INSERT INTO paths(id, rel_path, first_seen_seq) VALUES (?, ?, ?)`, i+1, rel, i+1); err != nil {
			b.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO objects(id, kind, plain_len) VALUES (?, 0, 100)`, obj[:]); err != nil {
			b.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO versions(path_id, seq, kind, object_id, size, captured_at_ms) VALUES (?, ?, 0, ?, 100, ?)`,
			i+1, i+1, obj[:], now-60_000); err != nil {
			b.Fatal(err)
		}
		res, err := tx.Exec(`INSERT INTO versions(path_id, seq, kind, captured_at_ms) VALUES (?, ?, 1, ?)`, i+1, files+i+1, now)
		if err != nil {
			b.Fatal(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			b.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	lim := riskLimits{minDeleted: 20, minChangedMiB: 50}
	check := func() []string {
		fc, err := m.FileChanges(ctx, files+1, ids)
		if err != nil {
			b.Fatal(err)
		}
		p, rels, ok := assessRisk(root, fc, lim, false)
		if !ok || p.Files != files {
			b.Fatalf("assessRisk = %+v, %v", p, ok)
		}
		return rels
	}
	rels := check()
	b.Run("check", func(b *testing.B) {
		for b.Loop() {
			check()
		}
	})
	w := &timelineWriter{meta: m, since: func() int64 { return 0 }}
	b.Run("count", func(b *testing.B) {
		for b.Loop() {
			entries, err := w.entries(ctx, ids, rels)
			if n, _ := countEntries(entries); err != nil || n != files {
				b.Fatalf("restorable = %d, %v; want %d", n, err, files)
			}
		}
	})
}

// T1.3.9 review, S3: a count of restorable files that fails does not drop
// the notification of a risky action: it is logged and sent with
// restorable 0, which claims nothing (not the detector's own count).
func TestRiskyCountFailureStillNotifies(t *testing.T) {
	h, notes := riskyWriter(t)
	db := openMeta(t, h)
	for i := range 25 {
		h.stored(db, fmt.Sprintf("d/f%02d", i), -2_000_000+int64(i), -60_000)
		h.gone(db, fmt.Sprintf("d/f%02d", i), int64(i*10))
	}
	// The plan builders read the workspace settings: with no row, the
	// count fails, while the detector's own read does not.
	if _, err := db.Exec(`DELETE FROM workspace`); err != nil {
		t.Fatal(err)
	}
	h.mustWrite(4000)
	got := notes.all()
	if len(got) != 1 {
		t.Fatalf("notifications %+v, want 1", got)
	}
	if p := got[0].p; p.ActionID <= 0 || p.Change != proto.RiskyDeleted || p.Files != 25 || p.Restorable != 0 {
		t.Errorf("action.risky %+v, want 25 deleted files with restorable 0", p)
	}
}

// T1.3.9 review, S2: over the socket, a risky change that created files
// after the initial ingest and its reconcile, so the daemon knows every
// file was stored before it (the capture's complete-since seq): the
// files are restorable (the undo deletes them) in action.risky as in
// action.get. Without the seq, the plan builders would refuse them
// (absence_unknown).
func TestRiskyRestorableCreatedFiles(t *testing.T) {
	r, id, root := idle(t)
	notes := collectRisky(r)
	mustSet(t, r, id, "riskyAction.minChangedMiB", "1")
	c := captureOf(r, id)
	within(t, captureTimeout, "the complete-since seq", func() bool { return c.completeSince() > 0 })
	big := strings.Repeat("x", 400<<10)
	for i := range 3 {
		writeFile(t, filepath.Join(root, "new", fmt.Sprintf("f%d", i)), fmt.Sprintf("%d%s", i, big))
	}
	var p proto.ActionRiskyParams
	within(t, 15*time.Second, "an action.risky with its action", func() bool {
		for _, x := range notes.all() {
			if x.p.ActionID > 0 {
				p = x.p
				return true
			}
		}
		return false
	})
	var res proto.ActionGetResult
	newIPCClient(t, r).must(proto.MethodActionGet, proto.ActionGetParams{WorkspaceID: id, ActionID: p.ActionID}, &res)
	if p.Change != proto.RiskyChanged || p.Files != 3 || res.Action.Restorable == nil ||
		p.Restorable != *res.Action.Restorable || p.Restorable != 3 {
		t.Errorf("action.risky %+v, action.get %+v; want 3 restorable in both", p, res.Action)
	}
}

// BenchmarkRiskyCheckDeep is BenchmarkRiskyCheck20k over deep histories
// (T1.3.9 review, S1): a risky change of 5k files that each have 100
// versions, the action holding the newest of each.
func BenchmarkRiskyCheckDeep(b *testing.B) {
	const files, depth = 5_000, 100
	ctx := context.Background()
	dir := b.TempDir()
	m, err := store.OpenMeta(ctx, dir)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { m.Close() })
	root := b.TempDir()
	if err := m.SetWorkspace(ctx, root, false); err != nil {
		b.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, store.MetaFileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	now := time.Now().UnixMilli()
	start := int64(files*(depth-1) + 1)
	var ids []int64
	for i := range files {
		rel := fmt.Sprintf("gen/d%02d/f%04d.bin", i%50, i)
		if _, err := tx.Exec(`INSERT INTO paths(id, rel_path, first_seen_seq) VALUES (?, ?, ?)`, i+1, rel, i+1); err != nil {
			b.Fatal(err)
		}
		for k := range depth {
			var obj [32]byte
			copy(obj[:], fmt.Sprintf("%s#%d", rel, k))
			if _, err := tx.Exec(`INSERT INTO objects(id, kind, plain_len) VALUES (?, 0, 20000)`, obj[:]); err != nil {
				b.Fatal(err)
			}
			seq := int64(k*files + i + 1)
			res, err := tx.Exec(`INSERT INTO versions(path_id, seq, kind, object_id, size, captured_at_ms) VALUES (?, ?, 0, ?, 20000, ?)`,
				i+1, seq, obj[:], now-int64(depth-k)*1000)
			if err != nil {
				b.Fatal(err)
			}
			if k == depth-1 {
				id, err := res.LastInsertId()
				if err != nil {
					b.Fatal(err)
				}
				ids = append(ids, id)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	lim := riskLimits{minDeleted: 20, minChangedMiB: 50}
	check := func() []string {
		fc, err := m.FileChanges(ctx, start, ids)
		if err != nil {
			b.Fatal(err)
		}
		p, rels, ok := assessRisk(root, fc, lim, false)
		if !ok || p.Change != proto.RiskyChanged || p.Files != files {
			b.Fatalf("assessRisk = %+v, %v", p, ok)
		}
		return rels
	}
	rels := check()
	b.Run("check", func(b *testing.B) {
		for b.Loop() {
			check()
		}
	})
	w := &timelineWriter{meta: m, since: func() int64 { return 0 }}
	b.Run("count", func(b *testing.B) {
		for b.Loop() {
			entries, err := w.entries(ctx, ids, rels)
			if n, _ := countEntries(entries); err != nil || n != files {
				b.Fatalf("restorable = %d, %v; want %d", n, err, files)
			}
		}
	})
}
