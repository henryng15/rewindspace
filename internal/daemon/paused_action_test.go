package daemon

// Tests of the actions taken while paused (T1.3.8, P1-FR-93, P1-FR-41;
// phase 1 section 5.6, "While paused").

import (
	"context"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// pausedNoted waits for the action.risky of an action taken while paused
// that names its actions row, the first note or its update, and returns
// it.
func pausedNoted(t *testing.T, notes *riskyNotes) proto.ActionRiskyParams {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		for _, n := range notes.all() {
			if n.p.Paused && n.p.ActionID > 0 {
				return n.p
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no action.risky with an action_id: %+v", notes.all())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The paused writer stores each action it closes as a paused actions row,
// at the seq after the last one stored before the pause, with every path
// the watcher reported and how it changed, and no version.
func TestPausedWriterStoresActions(t *testing.T) {
	h := newWriterAt(t)
	h.missed("seed", 0) // seq 1, before the pause
	w, _ := pausedWriterAt(t, h)
	ev := func(op capture.Op, rel string, cookie uint32, ms int64) {
		w.pausedEvent(capture.Event{Op: op, Path: rel, Cookie: cookie}, h.at(ms))
	}
	ev(capture.OpCreate, "tmp/t", 0, 0)
	ev(capture.OpDelete, "tmp/t", 0, 10)
	ev(capture.OpMovedFrom, "m/a", 7, 20)
	ev(capture.OpMovedTo, "n/a", 7, 20)
	ev(capture.OpDelete, "d/x", 0, 30)
	ev(capture.OpCreate, "c/new", 0, 40)
	ev(capture.OpMovedTo, "in/f", 0, 50)
	ev(capture.OpMovedFrom, "d/out", 99, 60)
	ev(capture.OpDelete, "d/again", 0, 70)
	ev(capture.OpCreate, "d/again", 0, 80)
	w.pausedEvent(capture.Event{Op: capture.OpDelete, Path: "d", Dir: true}, h.at(90))
	if err := w.write(context.Background(), h.at(4000), time.Time{}, false, false); err != nil {
		t.Fatal(err)
	}
	page, _, err := h.m.Timeline(context.Background(), h.labels, store.TimelineQuery{Before: math.MaxInt64, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 {
		t.Fatalf("timeline %+v, want one paused action", page)
	}
	a := page[0]
	if !a.PausedRow || !a.Paused || a.Kind != store.ActionExternalBurst || a.StartedSeq != 2 || a.EndedSeq != 2 ||
		a.StartedAtMS != h.at(0).UnixMilli() || a.EndedAtMS != h.at(80).UnixMilli() ||
		a.Files != 8 || a.Created != 3 || a.Modified != 1 || a.Deleted != 3 {
		t.Errorf("paused action %+v", a)
	}
	files, err := h.m.PausedFiles(context.Background(), a.ID, a.StartedSeq)
	if err != nil {
		t.Fatal(err)
	}
	var got []store.PausedPath
	for _, f := range files {
		got = append(got, f.PausedPath)
	}
	want := []store.PausedPath{
		{Path: "c/new", Change: store.PausedCreated},
		{Path: "d/again", Change: store.PausedCreated, Existed: true},
		{Path: "d/out", Change: store.PausedMovedAway, Existed: true},
		{Path: "d/x", Change: store.PausedDeleted, Existed: true},
		{Path: "in/f", Change: store.PausedMovedIn},
		{Path: "m/a", Change: store.PausedMovedAway, Existed: true},
		{Path: "n/a", Change: store.PausedMovedIn},
		{Path: "tmp/t", Change: store.PausedDeleted},
	}
	if !slices.Equal(got, want) {
		t.Errorf("paths\n got %+v\nwant %+v", got, want)
	}
	if n, err := h.m.LastSeq(context.Background()); err != nil || n != 1 {
		t.Errorf("last seq %d, %v; want 1: no version stored", n, err)
	}
}

// A risky action taken while paused and sent while open is sent again once
// it closes and is stored, as an update that names its actions row, which
// is marked risky; started_seq stays 0.
func TestPausedRiskyUpdate(t *testing.T) {
	h := newWriterAt(t)
	w, notes := pausedWriterAt(t, h)
	h.start("c1", "rm -rf d", 0)
	for i := range 20 {
		w.pausedEvent(capture.Event{Op: capture.OpDelete, Path: fmt.Sprintf("d/f%02d", i)}, h.at(int64(10+i)))
	}
	if err := w.write(context.Background(), h.at(3500), time.Time{}, false, false); err != nil {
		t.Fatal(err)
	}
	got := notes.all()
	if len(got) != 1 || got[0].p.ActionID != 0 || got[0].p.Update || !got[0].p.Paused {
		t.Fatalf("notifications %+v, want one sent while open", got)
	}
	first := got[0].p
	h.end("c1", "rm -rf d", 0, 4000)
	if err := w.write(context.Background(), h.at(6500), time.Time{}, false, false); err != nil {
		t.Fatal(err)
	}
	got = notes.all()
	if len(got) != 2 {
		t.Fatalf("notifications %+v, want the update", got)
	}
	p := got[1].p
	if !p.Update || !p.Paused || p.ActionID <= 0 || p.StartedSeq != 0 || p.StartedAtMS != first.StartedAtMS ||
		p.Files != 20 || p.Kind != "terminal_command" {
		t.Errorf("update %+v after %+v", p, first)
	}
	page, _, err := h.m.Timeline(context.Background(), h.labels, store.TimelineQuery{Before: math.MaxInt64, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 || page[0].ID != p.ActionID || !page[0].Risky || !page[0].PausedRow || page[0].Deleted != 20 {
		t.Errorf("timeline %+v, want the risky paused action %d", page, p.ActionID)
	}
}

// T1.3.8 over a running daemon: a command deletes 20 files while paused, 8
// of them captured before the pause. Nothing is read or stored while
// paused but the actions rows; action.risky names the row. After the
// resume, timeline.list and action.get give the action with paused true,
// its 20 deleted paths and 8 copies from before the pause; restore.plan
// of its undo is a paused_action plan that the reconcile scan of the
// resume allows, and its apply brings the 8 copies back byte for byte.
func TestPausedActionStored(t *testing.T) {
	r, id, root := idle(t)
	notes := collectRisky(r)
	for i := range 8 {
		writeFile(t, filepath.Join(root, "d", fmt.Sprintf("old%d", i)), fileData("old", i))
	}
	wantOK(t, barrier(t, r, id, 20*time.Second))
	pause(t, r, id)
	versions := countVersions(t, r, id)
	objects := queryInt(t, r, id, `SELECT count(*) FROM objects`)
	for i := range 12 {
		writeFile(t, filepath.Join(root, "d", fmt.Sprintf("new%d", i)), "made while paused")
	}
	time.Sleep(500 * time.Millisecond)
	runCommand(t, r, root, "p.1", "rm -f d/*", func() {
		ents, err := os.ReadDir(filepath.Join(root, "d"))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			if err := os.Remove(filepath.Join(root, "d", e.Name())); err != nil {
				t.Fatal(err)
			}
		}
	})
	p := pausedNoted(t, notes)
	if p.Change != proto.RiskyDeleted || p.Files != 20 || p.Restorable != 8 || p.StartedSeq != 0 {
		t.Errorf("action.risky = %+v, want 20 deleted, 8 with a copy", p)
	}
	aid := p.ActionID
	if n := countVersions(t, r, id); n != versions {
		t.Errorf("%d versions while paused, want %d: no content is stored", n, versions)
	}
	if n := queryInt(t, r, id, `SELECT count(*) FROM objects`); n != objects {
		t.Errorf("%d objects while paused, want %d: no content is stored", n, objects)
	}
	if n := queryInt(t, r, id, `SELECT count(*) FROM versions v JOIN actions a ON a.id = v.action_id WHERE a.paused = 1`); n != 0 {
		t.Errorf("%d versions in paused actions, want none", n)
	}

	resume(t, r, id)
	waitCaughtUp(t, r, id)
	var resumed int64
	waitFor(t, "the resumed seq", func() bool {
		resumed = queryInt(t, r, id, `SELECT coalesce(resumed_seq, 0) FROM actions WHERE id = ?`, aid)
		return resumed > 0
	})
	started := queryInt(t, r, id, `SELECT started_seq FROM actions WHERE id = ?`, aid)
	if gone := queryInt(t, r, id, `SELECT max(v.seq) FROM versions v JOIN paths p ON p.id = v.path_id
		WHERE p.rel_path LIKE 'd/old%' AND v.kind = 1`); resumed <= gone || gone < started {
		t.Fatalf("resumed_seq %d, want above the tombstones of the reconcile scan (newest %d, from %d on)", resumed, gone, started)
	}
	cl := newIPCClient(t, r)

	var tl proto.TimelineListResult
	cl.must(proto.MethodTimelineList, proto.TimelineListParams{WorkspaceID: id, Limit: 100}, &tl)
	i := slices.IndexFunc(tl.Actions, func(a proto.TimelineAction) bool { return a.ActionID == aid })
	if i < 0 {
		t.Fatalf("timeline.list %+v has no action %d", tl.Actions, aid)
	}
	if a := tl.Actions[i]; !a.Paused || !a.Risky || a.Kind != "terminal_command" || a.Label != "rm -f d/*" ||
		a.Files != 20 || a.Deleted != 20 {
		t.Errorf("timeline.list action %+v, want paused and risky, 20 deleted", a)
	}
	if n := restorableListed(t, r, id, aid); n != 8 {
		t.Errorf("timeline.list restorable %d, want 8 with a copy", n)
	}

	var ag proto.ActionGetResult
	cl.must(proto.MethodActionGet, proto.ActionGetParams{WorkspaceID: id, ActionID: aid}, &ag)
	if !ag.Action.Paused || ag.Action.Restorable == nil || *ag.Action.Restorable != 8 || len(ag.Files) != 20 {
		t.Fatalf("action.get %+v", ag)
	}
	for _, f := range ag.Files {
		old := f.Path[:len("d/old")] == "d/old"
		if f.Change != "deleted" || f.After != 0 || f.Restorable != old || old != (f.Before > 0) ||
			!old && f.Reason != "no_copy_before_pause" {
			t.Errorf("action.get file %+v", f)
		}
	}

	// The plan needs the reconcile scan of the resume.
	db := openDB(t, r, id)
	if _, err := db.Exec(`UPDATE actions SET resumed_seq = NULL WHERE id = ?`, aid); err != nil {
		t.Fatal(err)
	}
	cl.fails(proto.CodeInvalidParams, proto.MethodRestorePlan, proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindActionUndo, ActionID: aid})
	if _, err := db.Exec(`UPDATE actions SET resumed_seq = ? WHERE id = ?`, resumed, aid); err != nil {
		t.Fatal(err)
	}

	sel := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindSelection, ActionID: aid, Paths: []string{"d/old0"}})
	if !sel.PausedAction || !slices.Equal(sel.ItemsPreview, []proto.RestoreItem{{Path: "d/old0", Change: "write"}}) {
		t.Errorf("selection plan %+v", sel)
	}
	cl.fails(proto.CodeInvalidParams, proto.MethodRestorePlan, proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindSelection, ActionID: aid, Paths: []string{"seed"}})

	plan := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindActionUndo, ActionID: aid})
	var items []proto.RestoreItem
	for i := range 8 {
		items = append(items, proto.RestoreItem{Path: fmt.Sprintf("d/old%d", i), Change: "write"})
	}
	if !plan.PausedAction || !slices.Equal(plan.ItemsPreview, items) || len(plan.NotRestorable) != 12 {
		t.Fatalf("plan %+v, want a paused_action plan of the 8 copies", plan)
	}
	for _, e := range plan.NotRestorable {
		if e.Reason != "no_copy_before_pause" {
			t.Errorf("not restorable %+v", e)
		}
	}
	cl.applied(plan.PlanID)
	for i := range 8 {
		wantFile(t, filepath.Join(root, "d", fmt.Sprintf("old%d", i)), fileData("old", i))
	}
	for i := range 12 {
		if _, err := os.Lstat(filepath.Join(root, "d", fmt.Sprintf("new%d", i))); !os.IsNotExist(err) {
			t.Errorf("d/new%d: %v, want it absent", i, err)
		}
	}
}

// Review of T1.3.8, S1: the update of a paused action repeats the kind of
// its first note, which names it with its start in the extension, also
// when a command row read late turns the burst into a command.
func TestPausedRiskyUpdateKeepsKind(t *testing.T) {
	h := newWriterAt(t)
	w, notes := pausedWriterAt(t, h)
	for i := range 20 {
		w.pausedEvent(capture.Event{Op: capture.OpDelete, Path: fmt.Sprintf("d/f%02d", i)}, h.at(int64(150*i)))
	}
	if err := w.write(context.Background(), h.at(3500), time.Time{}, false, false); err != nil {
		t.Fatal(err)
	}
	got := notes.all()
	if len(got) != 1 || got[0].p.Kind != "external_burst" || got[0].p.ActionID != 0 {
		t.Fatalf("notifications %+v, want one burst sent while open", got)
	}
	h.start("c1", "rm -rf d", 0)
	h.end("c1", "rm -rf d", 0, 2900)
	if err := w.write(context.Background(), h.at(8000), time.Time{}, false, false); err != nil {
		t.Fatal(err)
	}
	got = notes.all()
	if len(got) != 2 {
		t.Fatalf("notifications %+v, want the update", got)
	}
	if p := got[1].p; !p.Update || p.ActionID <= 0 || p.Kind != "external_burst" || p.StartedAtMS != got[0].p.StartedAtMS {
		t.Errorf("update %+v, want the kind and start of the first note %+v", p, got[0].p)
	}
}

// Review of T1.3.8, S2: the protection summary of a paused action and the
// reasons of action.get follow the rule of its undo plan: a path whose
// first version after the pause is older than the retention cutoff is
// history_expired, and one whose state at the end of the reconcile scan of
// the resume is a missed marker is missed_version, as restore.plan says.
func TestPausedSummaryMatchesPlan(t *testing.T) {
	r, id, root := idle(t)
	notes := collectRisky(r)
	for i := range 20 {
		writeFile(t, filepath.Join(root, "d", fmt.Sprintf("f%02d", i)), fileData("f", i))
	}
	wantOK(t, barrier(t, r, id, 20*time.Second))
	pause(t, r, id)
	if err := os.RemoveAll(filepath.Join(root, "d")); err != nil {
		t.Fatal(err)
	}
	aid := pausedNoted(t, notes).ActionID
	resume(t, r, id)
	waitCaughtUp(t, r, id)
	var resumed int64
	waitFor(t, "the resumed seq", func() bool {
		resumed = queryInt(t, r, id, `SELECT coalesce(resumed_seq, 0) FROM actions WHERE id = ?`, aid)
		return resumed > 0
	})
	db := openDB(t, r, id)
	// d/f00: its tombstone from the resume is older than the retention; d/f01:
	// the resume recorded a missed marker.
	old := time.Now().Add(-8 * 24 * time.Hour).UnixMilli()
	for _, q := range []string{
		`UPDATE versions SET captured_at_ms = ? WHERE kind = 1 AND path_id = (SELECT id FROM paths WHERE rel_path = 'd/f00')`,
		`UPDATE versions SET kind = 3 WHERE kind = 1 AND path_id = (SELECT id FROM paths WHERE rel_path = 'd/f01') AND ? > 0`,
	} {
		if _, err := db.Exec(q, old); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	cl := newIPCClient(t, r)
	var ag proto.ActionGetResult
	cl.must(proto.MethodActionGet, proto.ActionGetParams{WorkspaceID: id, ActionID: aid}, &ag)
	plan := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindActionUndo, ActionID: aid})
	refused := map[string]string{}
	for _, e := range plan.NotRestorable {
		refused[e.Path] = e.Reason
	}
	if refused["d/f00"] != "history_expired" || refused["d/f01"] != "missed_version" || len(refused) != 2 {
		t.Fatalf("plan not restorable %+v, want d/f00 history_expired and d/f01 missed_version", plan.NotRestorable)
	}
	for _, f := range ag.Files {
		if f.Restorable != (refused[f.Path] == "") || f.Reason != refused[f.Path] {
			t.Errorf("action.get file %+v, restore.plan reason %q", f, refused[f.Path])
		}
	}
	if ag.Action.Restorable == nil || *ag.Action.Restorable != 18 {
		t.Errorf("action.get restorable %v, want 18", ag.Action.Restorable)
	}
	if n := restorableListed(t, r, id, aid); n != 18 {
		t.Errorf("timeline.list restorable %d, want 18 as restore.plan", n)
	}
}

// T1.3.8, before merge: the paused action.risky counts its restorable
// files by the rule of the undo plan (restore.Planner.PausedRestorable,
// before the resume: no copy, history expired, corrupt), as action.get
// and timeline.list do, so a count that fails sends restorable 0, which
// claims nothing, as for an active action (T1.3.9).
func TestPausedRiskyCountFailureStillNotifies(t *testing.T) {
	h := newWriterAt(t)
	db := openMeta(t, h)
	for i := range 25 {
		h.stored(db, fmt.Sprintf("d/f%02d", i), int64(i+1), -60_000)
	}
	w, notes := pausedWriterAt(t, h)
	// The plan builders read the workspace settings: with no row, the
	// count fails, while the detector's own read does not.
	if _, err := db.Exec(`DELETE FROM workspace`); err != nil {
		t.Fatal(err)
	}
	for i := range 25 {
		w.pausedEvent(capture.Event{Op: capture.OpDelete, Path: fmt.Sprintf("d/f%02d", i)}, h.at(int64(i)))
	}
	if err := w.write(context.Background(), h.at(4000), time.Time{}, false, false); err != nil {
		t.Fatal(err)
	}
	got := notes.all()
	if len(got) != 1 {
		t.Fatalf("notifications %+v, want 1", got)
	}
	if p := got[0].p; !p.Paused || p.ActionID <= 0 || p.Change != proto.RiskyDeleted || p.Files != 25 || p.Restorable != 0 {
		t.Errorf("action.risky %+v, want 25 deleted files with restorable 0", p)
	}
}

// T1.3.8, before merge: over the socket, a paused delete of 20 files whose
// copy of one is marked corrupt: action.risky, action.get and the undo plan
// give one count, 19.
func TestPausedRiskyCountMatchesPlan(t *testing.T) {
	r, id, root := idle(t)
	notes := collectRisky(r)
	for i := range 20 {
		writeFile(t, filepath.Join(root, "d", fmt.Sprintf("f%02d", i)), fileData("f", i))
	}
	wantOK(t, barrier(t, r, id, 20*time.Second))
	db := openDB(t, r, id)
	if _, err := db.Exec(`UPDATE objects SET corrupt = 1 WHERE id = (SELECT v.object_id FROM versions v
		JOIN paths p ON p.id = v.path_id WHERE p.rel_path = 'd/f00' ORDER BY v.seq DESC LIMIT 1)`); err != nil {
		t.Fatal(err)
	}
	pause(t, r, id)
	if err := os.RemoveAll(filepath.Join(root, "d")); err != nil {
		t.Fatal(err)
	}
	p := pausedNoted(t, notes)
	resume(t, r, id)
	waitCaughtUp(t, r, id)
	waitFor(t, "the resumed seq", func() bool {
		return queryInt(t, r, id, `SELECT coalesce(resumed_seq, 0) FROM actions WHERE id = ?`, p.ActionID) > 0
	})
	cl := newIPCClient(t, r)
	var ag proto.ActionGetResult
	cl.must(proto.MethodActionGet, proto.ActionGetParams{WorkspaceID: id, ActionID: p.ActionID}, &ag)
	plan := cl.plan(proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindActionUndo, ActionID: p.ActionID})
	if len(plan.NotRestorable) != 1 || plan.NotRestorable[0].Path != "d/f00" || plan.NotRestorable[0].Reason != "corrupt" {
		t.Fatalf("plan not restorable %+v, want d/f00 corrupt", plan.NotRestorable)
	}
	if p.Files != 20 || p.Restorable != 19 || ag.Action.Restorable == nil || *ag.Action.Restorable != 19 {
		t.Errorf("action.risky files %d restorable %d, action.get restorable %v; want 20 and 19 in both", p.Files, p.Restorable, ag.Action.Restorable)
	}
	if want := map[string]int64{"corrupt": 1}; !maps.Equal(p.NotRestorable, want) {
		t.Errorf("action.risky not_restorable %v, want %v", p.NotRestorable, want)
	}
}
