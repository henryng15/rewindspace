package daemon

// Tests of the risky action detector (T1.3.4, P1-FR-46, P1-FR-93; phase 1
// section 5.6, "Risky action").

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/restore"
	"github.com/henryng15/rewindspace/internal/store"
)

// riskyNotes collects the action.risky notifications sent, with the time
// each was sent.
type riskyNotes struct {
	mu  sync.Mutex
	got []riskyNote
}

type riskyNote struct {
	p  proto.ActionRiskyParams
	at time.Time
}

func (n *riskyNotes) add(p proto.ActionRiskyParams) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.got = append(n.got, riskyNote{p: p, at: time.Now()})
}

func (n *riskyNotes) all() []riskyNote {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.got)
}

// first returns the notifications that are not updates.
func (n *riskyNotes) first() []proto.ActionRiskyParams {
	var out []proto.ActionRiskyParams
	for _, x := range n.all() {
		if !x.p.Update {
			out = append(out, x.p)
		}
	}
	return out
}

// collectRisky makes r send its action.risky notifications to the result.
func collectRisky(r *registry) *riskyNotes {
	n := &riskyNotes{}
	f := n.add
	r.notifyRisky.Store(&f)
	return n
}

// wait waits for the first notification, at most timeout.
func (n *riskyNotes) wait(t *testing.T, timeout time.Duration) riskyNote {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if got := n.all(); len(got) > 0 {
			return got[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("no action.risky within %v", timeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// fileData is the content of file i of a test folder.
func fileData(dir string, i int) string {
	return fmt.Sprintf("%s file %d\n%s", dir, i, bytes.Repeat([]byte{byte('a' + i%26)}, 100+i))
}

// countVersions is the number of versions rows of workspace id.
func countVersions(t *testing.T, r *registry, id string) int64 {
	t.Helper()
	return queryInt(t, r, id, `SELECT count(*) FROM versions`)
}

// Scenario S-01 (phase 1 section 8.2): an untracked data/ of 300 files and
// dist/ are deleted by "rm -rf dist/ data/" in a VS Code terminal. The
// risky notification comes within 3 s of the command's end, names the
// stored action, and the undo of that action restores all 300 files byte
// for byte.
func TestRiskyScenarioS01(t *testing.T) {
	scenarioS01(t, func(r *registry, root string, rm func()) {
		runCommand(t, r, root, "s01.1", "rm -rf dist/ data/", rm)
	})
}

// Scenario S-01 with the start reported late, as spike S5 measured in bash
// (up to 133 ms): the deletes happen, then the start arrives, stamped
// 150 ms after the deletes began. The command still claims every delete
// (phase 1 section 5.6, "Start lead").
func TestRiskyScenarioS01LateStart(t *testing.T) {
	scenarioS01(t, func(r *registry, root string, rm func()) {
		t0 := time.Now()
		rm()
		start := t0.Add(150 * time.Millisecond)
		time.Sleep(time.Until(start))
		cmd := proto.TerminalCommandEvent{ID: "s01.2", Line: "rm -rf dist/ data/", Cwd: ".", StartMS: start.UnixMilli()}
		ingest(t, r, root, proto.EventsIngestParams{Commands: []proto.TerminalCommandEvent{cmd}})
		cmd.EndMS = time.Now().UnixMilli()
		ingest(t, r, root, proto.EventsIngestParams{Commands: []proto.TerminalCommandEvent{cmd}})
	})
}

// scenarioS01 runs scenario S-01, with run sending the command around rm,
// the deletes.
func scenarioS01(t *testing.T, run func(r *registry, root string, rm func())) {
	r, id, root := idle(t, "seed")
	notes := collectRisky(r)
	for i := range 300 {
		writeFile(t, filepath.Join(root, "data", fmt.Sprintf("f%03d.csv", i)), fileData("data", i))
	}
	for i := range 5 {
		writeFile(t, filepath.Join(root, "dist", fmt.Sprintf("b%d.js", i)), fileData("dist", i))
	}
	wantOK(t, barrier(t, r, id, 20*time.Second))
	time.Sleep(capture.RecheckDelay + 3*time.Second) // their actions are written
	if got := notes.all(); len(got) != 0 {
		t.Fatalf("creating the files notified %+v", got)
	}

	var ended time.Time
	run(r, root, func() {
		if err := os.RemoveAll(filepath.Join(root, "dist")); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(filepath.Join(root, "data")); err != nil {
			t.Fatal(err)
		}
		ended = time.Now()
	})
	n := notes.wait(t, 10*time.Second)
	if late := n.at.Sub(ended); late > 3*time.Second {
		t.Errorf("notified %v after the command ended, want within 3 s", late)
	}
	p := n.p
	if p.WorkspaceID != id || p.ActionID <= 0 || p.Kind != "terminal_command" || p.Label != "rm -rf dist/ data/" ||
		p.Change != proto.RiskyDeleted || p.Files != 305 || p.Restorable != 305 || p.Paused || p.Bytes <= 0 ||
		p.Root != captureOf(r, id).root || p.StartedSeq <= 0 || p.Update {
		t.Fatalf("action.risky = %+v", p)
	}
	time.Sleep(time.Second)
	if got := notes.all(); len(got) != 1 {
		t.Errorf("notifications %+v, want one per action", got)
	}
	if n := queryInt(t, r, id, `SELECT risky FROM actions WHERE id = ?`, p.ActionID); n != 1 {
		t.Errorf("actions.risky = %d, want 1", n)
	}
	// The ingest of the seed found it; the watcher reported data/.
	noEvent := `SELECT v.no_event FROM versions v JOIN paths p ON p.id = v.path_id WHERE p.rel_path = ? ORDER BY v.id LIMIT 1`
	if a, b := queryInt(t, r, id, noEvent, "seed/seed"), queryInt(t, r, id, noEvent, "data/f000.csv"); a != 1 || b != 0 {
		t.Errorf("no_event of the ingest's version %d, of the watcher's %d, want 1 and 0", a, b)
	}

	c := captureOf(r, id)
	ctx := context.Background()
	var ids []int64
	rows, err := openDB(t, r, id).Query(`SELECT id FROM versions WHERE action_id = ?`, p.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, v)
	}
	rows.Close()
	plan, err := (&restore.Planner{Meta: c.meta, Objects: c.objs}).UndoAction(ctx, ids, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.applier().Apply(ctx, plan, restore.PolicySkip)
	if err != nil {
		t.Fatal(err)
	}
	applied := 0
	for _, x := range res {
		if x.Outcome == restore.Applied {
			applied++
		}
	}
	if applied != 305 {
		t.Errorf("undo applied %d items, want 305: %+v", applied, res)
	}
	for i := range 300 {
		if got := readFileOr(t, filepath.Join(root, "data", fmt.Sprintf("f%03d.csv", i))); got != fileData("data", i) {
			t.Fatalf("data/f%03d.csv = %q after the undo", i, got)
		}
	}
}

// P1-FR-93: while paused, a command that deletes 20 files, 8 of them
// captured before the pause, is notified as taken while paused: no new
// version, and 8 files with a copy from before the pause. Its actions row
// holds no version (T1.3.8). Files renamed inside the workspace in the
// same command are not counted as deleted.
func TestRiskyWhilePaused(t *testing.T) {
	r, id, root := idle(t)
	notes := collectRisky(r)
	for i := range 8 {
		writeFile(t, filepath.Join(root, "d", fmt.Sprintf("old%d", i)), fileData("old", i))
	}
	for i := range 25 {
		writeFile(t, filepath.Join(root, "m", fmt.Sprintf("r%02d", i)), "renamed")
	}
	if err := os.MkdirAll(filepath.Join(root, "m2"), 0o755); err != nil {
		t.Fatal(err)
	}
	wantOK(t, barrier(t, r, id, 20*time.Second))
	pause(t, r, id)
	for i := range 12 {
		writeFile(t, filepath.Join(root, "d", fmt.Sprintf("new%d", i)), "made while paused")
	}
	// Their creates are an action of their own, before the command: the
	// command's deletes of them are of files that existed before it.
	time.Sleep(500 * time.Millisecond)
	versions := countVersions(t, r, id)
	runCommand(t, r, root, "p.1", "rm -f d/*", func() {
		for i := range 25 {
			name := fmt.Sprintf("r%02d", i)
			if err := os.Rename(filepath.Join(root, "m", name), filepath.Join(root, "m2", name)); err != nil {
				t.Fatal(err)
			}
		}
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
	p := notes.wait(t, 10*time.Second).p
	if p.WorkspaceID != id || !p.Paused || p.Kind != "terminal_command" || p.Label != "rm -f d/*" ||
		p.Change != proto.RiskyDeleted || p.Files != 20 || p.Restorable != 8 {
		t.Fatalf("action.risky = %+v, want 20 deleted while paused, 8 with a copy", p)
	}
	var want int64
	for i := range 8 {
		want += int64(len(fileData("old", i)))
	}
	if p.Bytes != want {
		t.Errorf("bytes = %d, want %d, the size of the copies from before the pause", p.Bytes, want)
	}
	stored := pausedNoted(t, notes)
	time.Sleep(time.Second)
	if got := notes.first(); len(got) != 1 {
		t.Errorf("notifications %+v, want one", got)
	}
	if n := countVersions(t, r, id); n != versions {
		t.Errorf("%d versions while paused, want %d: nothing is stored", n, versions)
	}
	if n := queryInt(t, r, id, `SELECT count(*) FROM versions WHERE action_id = ?`, stored.ActionID); n != 0 {
		t.Errorf("%d versions in the paused action, want none", n)
	}
	// The reconcile scan of the resume finds the files gone, which was
	// notified already.
	resume(t, r, id)
	wantOK(t, barrier(t, r, id, 20*time.Second))
	time.Sleep(capture.RecheckDelay + 3*time.Second)
	if got := notes.first(); len(got) != 1 {
		t.Errorf("notifications %+v after the resume, want one", got)
	}
}

// The detector rule: deletes, bytes changed, or an entire folder of at
// least 10 files deleted.
func TestAssessRisk(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "kept"), 0o755); err != nil {
		t.Fatal(err)
	}
	lim := riskLimits{minDeleted: 20, minChangedMiB: 50}
	deleted := func(dir string, n, copies int) []store.FileChange {
		var fs []store.FileChange
		for i := range n {
			fs = append(fs, store.FileChange{Path: fmt.Sprintf("%s/f%d", dir, i), Before: true, Copy: i < copies, BeforeSize: 10})
		}
		return fs
	}
	moved := func(n int) []store.FileChange {
		fs := deleted("gone", n, n)
		for i := range fs {
			fs[i].Moved = true
		}
		return fs
	}
	big := store.FileChange{Path: "big", Before: true, After: true, Copy: true, BeforeSize: 1, AfterSize: 50 << 20}
	created := store.FileChange{Path: "new", After: true, AfterSize: 50 << 20}
	for _, c := range []struct {
		name   string
		files  []store.FileChange
		paused bool
		risky  bool
		want   proto.ActionRiskyParams
	}{
		{name: "20 deleted", files: deleted("a/b", 20, 15), risky: true,
			want: proto.ActionRiskyParams{Change: proto.RiskyDeleted, Files: 20, Bytes: 200, Restorable: 15}},
		{name: "19 deleted", files: deleted("kept", 19, 19)},
		{name: "20 moved", files: moved(20)},
		{name: "folder of 10 gone", files: deleted("gone", 10, 0), risky: true,
			want: proto.ActionRiskyParams{Change: proto.RiskyDeleted, Files: 10, Bytes: 100}},
		{name: "folder of 10 still there", files: deleted("kept", 10, 10)},
		{name: "folder of 9 gone", files: deleted("gone", 9, 9)},
		{name: "deleted with a big change", files: append(deleted("x", 20, 20), big), risky: true,
			want: proto.ActionRiskyParams{Change: proto.RiskyDeleted, Files: 20, Bytes: 200, Restorable: 20}},
		{name: "50 MiB changed", files: []store.FileChange{big, created, {Path: "brief"}}, risky: true,
			want: proto.ActionRiskyParams{Change: proto.RiskyChanged, Files: 2, Bytes: 100 << 20, Restorable: 2}},
		{name: "under 50 MiB", files: []store.FileChange{{Path: "f", Before: true, After: true, AfterSize: 50<<20 - 1}}},
		{name: "paused", files: deleted("p", 20, 8), paused: true, risky: true,
			want: proto.ActionRiskyParams{Change: proto.RiskyDeleted, Files: 20, Bytes: 200, Restorable: 8, Paused: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, _, risky := assessRisk(root, c.files, lim, c.paused)
			if risky != c.risky || risky && !reflect.DeepEqual(got, c.want) {
				t.Errorf("assessRisk = %+v, %v; want %+v, %v", got, risky, c.want, c.risky)
			}
		})
	}
	if _, _, risky := assessRisk(root, deleted("x", 5, 5), riskLimits{minDeleted: 5, minChangedMiB: 50}, false); !risky {
		t.Error("5 deleted with minDeletedFiles 5 is not risky")
	}
	if _, _, risky := assessRisk(root, []store.FileChange{created}, riskLimits{minDeleted: 20, minChangedMiB: 51}, false); risky {
		t.Error("50 MiB with minChangedMiB 51 is risky")
	}
	// Git's own churn under a root .git/ that is still there is not
	// counted (git gc, the end of a rebase); the root .git/ gone (rm -rf
	// .git, scenario S-16) is.
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	churn := append(deleted(".git/objects/pack", 15, 0), deleted(".git/rebase-merge", 15, 15)...)
	if got, _, risky := assessRisk(root, churn, lim, false); risky {
		t.Errorf("Git's churn is risky: %+v", got)
	}
	noGit := t.TempDir()
	want := proto.ActionRiskyParams{Change: proto.RiskyDeleted, Files: 30, Bytes: 300, Restorable: 15}
	if got, _, risky := assessRisk(noGit, churn, lim, false); !risky || !reflect.DeepEqual(got, want) {
		t.Errorf("the root .git/ gone: assessRisk = %+v, %v; want %+v", got, risky, want)
	}
}

// Scenario S-16: rm -rf .git is notified, since the root .git/ is gone.
func TestRiskyRmGit(t *testing.T) {
	r, id, root := idle(t)
	notes := collectRisky(r)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	gitIn(t, root, "init", "-q")
	gitIn(t, root, "add", ".")
	gitIn(t, root, "commit", "-q", "-m", "one")
	wantOK(t, barrier(t, r, id, 20*time.Second))
	time.Sleep(capture.RecheckDelay + 3*time.Second) // their actions are written
	if got := notes.all(); len(got) != 0 {
		t.Fatalf("git init notified %+v", got)
	}
	gitFiles := queryInt(t, r, id, `SELECT count(*) FROM paths WHERE rel_path LIKE '.git/%'`)
	if gitFiles < riskyDirFiles {
		t.Fatalf("%d paths of .git/ known, want at least %d", gitFiles, riskyDirFiles)
	}
	if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
		t.Fatal(err)
	}
	if p := notes.wait(t, 10*time.Second).p; p.Change != proto.RiskyDeleted || p.Files < riskyDirFiles {
		t.Errorf("action.risky = %+v", p)
	}
}

// riskyWriter is a writerAt whose writer sends its notifications to the
// result, with the default thresholds.
func riskyWriter(t *testing.T) (*writerAt, *riskyNotes) {
	h := newWriterAt(t)
	n := &riskyNotes{}
	h.w.risky(h.t.TempDir(), "ws", n.add, func() riskLimits { return riskLimits{minDeleted: 20, minChangedMiB: 50} })
	return h, n
}

// deleted stores a missed marker of rel with a seq below every change of
// the test, so the file existed before them, and a tombstone of it at ms,
// which it hands to the writer.
func (h *writerAt) deleted(rel string, ms int64) {
	h.t.Helper()
	h.w.add(h.tombstone(rel, ms))
}

// tombstone is deleted without the handover: it returns the change.
func (h *writerAt) tombstone(rel string, ms int64) store.Change {
	h.t.Helper()
	before := -1_000_000 + h.seq
	if err := h.m.AddMissed(context.Background(), []store.Missed{{Path: rel, Seq: before, AtMS: h.at(-60_000).UnixMilli()}}); err != nil {
		h.t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(h.dir, store.MetaFileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		h.t.Fatal(err)
	}
	defer db.Close()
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
	return store.Change{VersionID: id, Seq: h.seq, Path: rel, AtMS: h.at(ms).UnixMilli()}
}

// A closed risky action is notified once, with its actions row.
func TestRiskyClosedActionNotifiedOnce(t *testing.T) {
	h, notes := riskyWriter(t)
	for i := range 25 {
		h.deleted(fmt.Sprintf("d/f%02d", i), int64(i*10))
	}
	h.mustWrite(1000)
	if got := notes.all(); len(got) != 0 {
		t.Fatalf("notified %+v while the burst is open for less than 3 s", got)
	}
	h.mustWrite(3500) // the burst closed at 2240
	got := notes.all()
	if len(got) != 1 {
		t.Fatalf("notifications %+v, want 1", got)
	}
	p := got[0].p
	if p.WorkspaceID != "ws" || p.ActionID <= 0 || p.Kind != "external_burst" || p.Files != 25 ||
		p.Change != proto.RiskyDeleted || p.Restorable != 0 || p.Paused || p.StartedAtMS != h.at(0).UnixMilli() ||
		p.Root != h.w.riskRoot || p.StartedSeq <= 0 || p.Update {
		t.Errorf("action.risky = %+v", p)
	}
	if got := h.risky(); !slices.Equal(got, []bool{true}) {
		t.Errorf("timeline risky = %v, want [true]", got)
	}
	h.mustWrite(4000)
	h.mustWrite(10_000)
	if got := notes.all(); len(got) != 1 {
		t.Errorf("notifications %+v, want one per action", got)
	}
}

// An action still open 3 s after its first change is notified then, with
// no actions row, and not again when it closes.
func TestRiskyOpenActionAfter3s(t *testing.T) {
	h, notes := riskyWriter(t)
	h.start("c1", "rm -rf build", 0)
	for i := range 25 {
		h.deleted(fmt.Sprintf("build/f%02d", i), int64(100+i))
	}
	h.mustWrite(3000) // 2.9 s after the first change
	if got := notes.all(); len(got) != 0 {
		t.Fatalf("notified %+v before 3 s", got)
	}
	h.mustWrite(3200)
	got := notes.all()
	if len(got) != 1 {
		t.Fatalf("notifications %+v, want 1 once the action is open for 3 s", got)
	}
	first := got[0].p
	if first.ActionID != 0 || first.Kind != "terminal_command" || first.Label != "rm -rf build" || first.Files != 25 ||
		first.StartedSeq <= 0 || first.Update {
		t.Errorf("action.risky = %+v", first)
	}
	h.end("c1", "rm -rf build", 0, 5000)
	h.mustWrite(8000)
	h.want("closed", "terminal_command[25] rm -rf build")
	got = notes.all()
	if len(got) != 2 {
		t.Fatalf("notifications %+v, want the first and its update", got)
	}
	if p := got[1].p; !p.Update || p.ActionID <= 0 || p.StartedSeq != first.StartedSeq || p.Files != 25 || p.Kind != "terminal_command" {
		t.Errorf("update = %+v", p)
	}
	if got := h.risky(); !slices.Equal(got, []bool{true}) {
		t.Errorf("timeline risky = %v, want [true]", got)
	}
	h.mustWrite(12_000)
	if got := notes.all(); len(got) != 2 {
		t.Errorf("notifications %+v, want one update", got)
	}
}

// risky is the risky flag of each action of the timeline, newest first.
func (h *writerAt) risky() []bool {
	h.t.Helper()
	page, _, err := h.m.Timeline(context.Background(), h.labels, store.TimelineQuery{Before: math.MaxInt64, Limit: 100})
	if err != nil {
		h.t.Fatal(err)
	}
	var out []bool
	for _, a := range page {
		out = append(out, a.Risky)
	}
	return out
}

// An open action that a Git operation found later takes from is the same
// action: it is not notified again, and its update names the git_op that
// holds most of its versions.
func TestRiskyRegroupNotifiedOnce(t *testing.T) {
	h, notes := riskyWriter(t)
	h.start("c1", "git rebase main", 0)
	h.change("f", 100)
	for i := range 25 {
		h.deleted(fmt.Sprintf("g/f%02d", i), int64(2000+i))
	}
	h.mustWrite(5100)
	got := notes.all()
	if len(got) != 1 || got[0].p.Kind != "terminal_command" {
		t.Fatalf("notifications %+v, want 1 of the command", got)
	}
	// The Git run is seen late: its window holds the deletes.
	h.gitEvent(capture.OpCreate, "index.lock", 1500)
	h.gitEvent(capture.OpCloseWrite, "index.lock", 2900)
	h.gitEvent(capture.OpModify, "HEAD", 2900)
	h.gitEvent(capture.OpMovedTo, "index", 2900)
	h.mustWrite(6000)
	h.end("c1", "git rebase main", 0, 7000)
	h.mustWrite(10_000)
	h.want("regrouped", "terminal_command[1] git rebase main", "git_op[25]")
	got = notes.all()
	if len(got) != 2 {
		t.Fatalf("notifications %+v, want the first and one update", got)
	}
	if p := got[1].p; !p.Update || p.Kind != "git_op" || p.ActionID <= 0 || p.StartedSeq != got[0].p.StartedSeq {
		t.Errorf("update = %+v", p)
	}
}

// The wait between the checks of an open action is at most 60 s.
func TestRiskyOpenWaitCapped(t *testing.T) {
	h, notes := riskyWriter(t)
	h.start("c1", "make clean", 0)
	for i := range 5 {
		h.deleted(fmt.Sprintf("a%02d", i), int64(100+i))
	}
	// Checks at 4 s, 10 s, 22 s, 46 s, 94 s, then 154 s.
	for ms := int64(1000); ms <= 153_000; ms += 1000 {
		if ms == 100_000 {
			for i := range 20 {
				h.deleted(fmt.Sprintf("b%02d", i), 100_000+int64(i))
			}
		}
		h.mustWrite(ms)
	}
	if got := notes.all(); len(got) != 0 {
		t.Fatalf("notified %+v before the check due at 154 s", got)
	}
	h.mustWrite(154_000)
	if got := notes.all(); len(got) != 1 || got[0].p.Files != 25 {
		t.Errorf("notifications %+v, want 1 of 25 files at 154 s", got)
	}
}

// A tombstone that a reconcile scan wrote (store.Change.NoEvent, with
// scanDelete) counts: an overflow of the watcher's queue during a large
// delete does not hide it.
func TestRiskyScanDeletesCounted(t *testing.T) {
	h, notes := riskyWriter(t)
	for i := range 25 {
		c := h.tombstone(fmt.Sprintf("f%02d", i), int64(i))
		c.NoEvent = true
		h.w.scanDelete(c.VersionID)
		h.w.add(c)
	}
	h.mustWrite(4000)
	if got := notes.all(); len(got) != 1 || got[0].p.Files != 25 {
		t.Errorf("notifications %+v, want 1 of 25 files", got)
	}
}

// After a restart, the versions no action holds keep NoEvent: the deletes
// a reconcile scan found before a crash are not notified then, while
// those the watcher reported are.
func TestRiskyAfterRestart(t *testing.T) {
	for _, found := range []bool{true, false} {
		t.Run(fmt.Sprint("found=", found), func(t *testing.T) {
			h, _ := riskyWriter(t)
			for i := range 25 {
				c := h.tombstone(fmt.Sprintf("f%02d", i), int64(i))
				if found {
					db := openMeta(t, h)
					if _, err := db.Exec(`UPDATE versions SET no_event = 1 WHERE id = ?`, c.VersionID); err != nil {
						t.Fatal(err)
					}
				}
			}
			h.restart(5000)
			notes := &riskyNotes{}
			h.w.risky(t.TempDir(), "ws", notes.add, func() riskLimits { return riskLimits{minDeleted: 20, minChangedMiB: 50} })
			h.mustWrite(9000)
			if got := notes.all(); (len(got) == 1) == found || len(got) > 1 {
				t.Errorf("notifications %+v", got)
			}
		})
	}
}

// openMeta opens the database of h for a test's own statements.
func openMeta(t *testing.T, h *writerAt) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(h.dir, store.MetaFileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// maxQueued is the inotify queue size; a test that must overflow it is
// skipped when it is too large to overflow quickly.
func maxQueued(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile("/proc/sys/fs/inotify/max_queued_events")
	if err != nil {
		t.Fatal(err)
	}
	queue, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	if queue > 1<<17 {
		t.Skipf("max_queued_events is %d; overflowing it takes too long", queue)
	}
	return queue
}

// overflowDuring overflows the watcher's queue of workspace id, whose
// queue holds queue events, then calls f, so that the events of f are
// lost, and waits for the reconcile scan.
func overflowDuring(t *testing.T, r *registry, id string, queue int, f func()) {
	t.Helper()
	c := captureOf(r, id)
	flood := []string{filepath.Join(c.root, "flood0"), filepath.Join(c.root, "flood1")}
	for _, p := range flood {
		writeFile(t, p, "f")
	}
	wantOK(t, barrier(t, r, id, 20*time.Second))
	c.mu.Lock()
	before := c.overflows
	// The sync event stops the event loop at the lock.
	c.watcher.Sync(1 << 31)
	time.Sleep(20 * time.Millisecond)
	for i := range queue + 3*4096 {
		if err := os.Chmod(flood[i%2], 0o600|os.FileMode(i/2%2)<<3); err != nil {
			t.Error(err)
		}
	}
	f()
	c.mu.Unlock()
	wantOK(t, barrier(t, r, id, 30*time.Second))
	c.mu.Lock()
	overflowed := c.overflows > before
	c.mu.Unlock()
	if !overflowed {
		t.Fatal("the queue did not overflow")
	}
}

// renameAndDelete renames data/ (30 files) to lib/ and deletes gone/ (25
// files) under root.
func renameAndDelete(t *testing.T, root string) {
	t.Helper()
	if err := os.Rename(filepath.Join(root, "data"), filepath.Join(root, "lib")); err != nil {
		t.Error(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "gone")); err != nil {
		t.Error(err)
	}
}

// renameFixture writes data/ (30 files) and gone/ (25 files) and waits
// until their actions are written.
func renameFixture(t *testing.T, r *registry, id, root string) {
	t.Helper()
	for i := range 30 {
		writeFile(t, filepath.Join(root, "data", fmt.Sprintf("f%02d", i)), fileData("data", i))
	}
	for i := range 25 {
		writeFile(t, filepath.Join(root, "gone", fmt.Sprintf("g%02d", i)), fileData("gone", i))
	}
	wantOK(t, barrier(t, r, id, 20*time.Second))
	time.Sleep(capture.RecheckDelay + 3*time.Second)
}

// A folder renamed during an overflow of the watcher's queue: the
// reconcile scan finds its old paths gone and its new paths new, with the
// same content, so it is moved, not deleted. Only the folder deleted with
// it counts.
func TestRiskyOverflowRename(t *testing.T) {
	queue := maxQueued(t)
	r, id, root := idle(t)
	notes := collectRisky(r)
	renameFixture(t, r, id, root)
	overflowDuring(t, r, id, queue, func() { renameAndDelete(t, root) })
	notes.wait(t, 10*time.Second)
	time.Sleep(time.Second)
	if got := notes.first(); len(got) != 1 || got[0].Files != 25 || got[0].Change != proto.RiskyDeleted {
		t.Errorf("notifications %+v, want 1 of the 25 deleted files", got)
	}
}

// A folder renamed while the daemon was down is moved, not deleted, at
// the reconcile scan of the next start; a folder deleted then counts.
func TestRiskyRenameWhileDown(t *testing.T) {
	r, id, root := idle(t)
	renameFixture(t, r, id, root)
	r.stop()
	renameAndDelete(t, root)
	n := newRegistry(r.dataDir, r.kc, r.log)
	n.readMounts, n.procFS = r.readMounts, r.procFS
	notes := collectRisky(n)
	n.start(context.Background())
	t.Cleanup(n.stop)
	waitStatus(t, n, id, inState(proto.StateProtected))
	notes.wait(t, 20*time.Second)
	time.Sleep(time.Second)
	if got := notes.first(); len(got) != 1 || got[0].Files != 25 || got[0].Change != proto.RiskyDeleted {
		t.Errorf("notifications %+v, want 1 of the 25 deleted files", got)
	}
}

// An overflow of the watcher's queue during a large delete: the reconcile
// scan finds the files gone, and the delete is still notified.
func TestRiskyOverflowDelete(t *testing.T) {
	queue := maxQueued(t)
	r, id, root := idle(t)
	notes := collectRisky(r)
	for i := range 30 {
		writeFile(t, filepath.Join(root, "data", fmt.Sprintf("f%02d", i)), fileData("data", i))
	}
	wantOK(t, barrier(t, r, id, 20*time.Second))
	time.Sleep(capture.RecheckDelay + 3*time.Second) // their actions are written
	overflowDuring(t, r, id, queue, func() {
		if err := os.RemoveAll(filepath.Join(root, "data")); err != nil {
			t.Error(err)
		}
	})
	tombs := `SELECT count(*) FROM versions v JOIN paths p ON p.id = v.path_id WHERE p.rel_path LIKE 'data/%' AND v.kind = 1 AND v.no_event = 1`
	if n := queryInt(t, r, id, tombs); n != 30 {
		t.Errorf("%d tombstones of the scan, want 30", n)
	}
	if p := notes.wait(t, 10*time.Second).p; p.Files != 30 || p.Change != proto.RiskyDeleted {
		t.Errorf("action.risky = %+v", p)
	}
}

// An action that is not risky is never notified, nor is a restore.
func TestRiskyNotRisky(t *testing.T) {
	h, notes := riskyWriter(t)
	for i := range 19 {
		h.deleted(fmt.Sprintf("a%02d", i), int64(i))
	}
	h.mustWrite(4000)
	h.mustWrite(20_000)
	if got := notes.all(); len(got) != 0 {
		t.Errorf("19 deleted files notified %+v", got)
	}
}

// What the reconcile scan of the whole root, the initial ingest or a
// second read found (store.Change.NoEvent) is not counted.
func TestRiskyIgnoresFoundChanges(t *testing.T) {
	h, notes := riskyWriter(t)
	for i := range 25 {
		c := h.tombstone(fmt.Sprintf("f%02d", i), int64(i))
		c.NoEvent = i >= 5 // 5 deletes the watcher reported
		h.w.add(c)
	}
	h.mustWrite(4000)
	if got := notes.all(); len(got) != 0 {
		t.Errorf("found deletes notified %+v", got)
	}
}

// The thresholds are read at each check, so settings.set applies at once.
func TestRiskyThresholdsFromSettings(t *testing.T) {
	r, id, root := idle(t)
	notes := collectRisky(r)
	for i := range 5 {
		writeFile(t, filepath.Join(root, "s", fmt.Sprintf("f%d", i)), "x")
	}
	wantOK(t, barrier(t, r, id, 20*time.Second))
	time.Sleep(capture.RecheckDelay + 3*time.Second) // their action is written
	mustSet(t, r, id, "riskyAction.minDeletedFiles", "5")
	if err := os.RemoveAll(filepath.Join(root, "s")); err != nil {
		t.Fatal(err)
	}
	if p := notes.wait(t, 10*time.Second).p; p.Files != 5 || p.Restorable != 5 || p.Kind != "external_burst" {
		t.Errorf("action.risky = %+v", p)
	}
}

// pausedWriterAt is a writer of a paused workspace over the database of h.
func pausedWriterAt(t *testing.T, h *writerAt) (*timelineWriter, *riskyNotes) {
	t.Helper()
	w, err := newPausedWriter(context.Background(), t.TempDir(), h.m, h.labels, h.payload, slog.New(slog.DiscardHandler), h.at(0))
	if err != nil {
		t.Fatal(err)
	}
	n := &riskyNotes{}
	w.risky(t.TempDir(), "ws", n.add, func() riskLimits { return riskLimits{minDeleted: 20, minChangedMiB: 50} })
	return w, n
}

// While paused, the deletes the watcher reports are grouped as actions and
// checked, a file moved inside the workspace is not deleted, and each
// action is written as a paused row with its paths (T1.3.8).
func TestRiskyPausedWriter(t *testing.T) {
	h := newWriterAt(t)
	w, notes := pausedWriterAt(t, h)
	for i := range 30 {
		ev := capture.Event{Op: capture.OpMovedFrom, Path: fmt.Sprintf("m/f%02d", i), Cookie: uint32(i + 1)}
		w.pausedEvent(ev, h.at(int64(i)))
		w.pausedEvent(capture.Event{Op: capture.OpMovedTo, Path: fmt.Sprintf("n/f%02d", i), Cookie: uint32(i + 1)}, h.at(int64(i)))
	}
	for i := range 19 {
		w.pausedEvent(capture.Event{Op: capture.OpDelete, Path: fmt.Sprintf("d/f%02d", i)}, h.at(int64(100+i)))
	}
	w.pausedEvent(capture.Event{Op: capture.OpDelete, Path: "d", Dir: true}, h.at(200))
	// A file moved out of the workspace is gone from it.
	w.pausedEvent(capture.Event{Op: capture.OpMovedFrom, Path: "d/out", Cookie: 99}, h.at(210))
	if err := w.write(context.Background(), h.at(4000), time.Time{}, false, false); err != nil {
		t.Fatal(err)
	}
	got := notes.all()
	if len(got) != 1 {
		t.Fatalf("notifications %+v, want 1", got)
	}
	if p := got[0].p; !p.Paused || p.ActionID <= 0 || p.Files != 20 || p.Restorable != 0 || p.Kind != "external_burst" {
		t.Errorf("action.risky = %+v", p)
	}
	h.want("written as a paused action", "external_burst[80]")
}

// While paused, only the deletes of files in scope that existed before the
// action count: not those of .git (git gc, the end of a rebase), nor of
// excluded paths, nor files the action created and deleted.
func TestRiskyPausedWriterScope(t *testing.T) {
	h := newWriterAt(t)
	w, notes := pausedWriterAt(t, h)
	w.inScope(func(rel string) bool { return !strings.HasPrefix(rel, "node_modules/") })
	ev := func(op capture.Op, rel string, ms int64) { w.pausedEvent(capture.Event{Op: op, Path: rel}, h.at(ms)) }
	for i := range 30 {
		ev(capture.OpDelete, fmt.Sprintf(".git/objects/pack/p%02d.pack", i), int64(i))
		ev(capture.OpDelete, fmt.Sprintf(".git/rebase-merge/x%02d", i), int64(i))
		ev(capture.OpDelete, fmt.Sprintf("node_modules/a/f%02d", i), int64(i))
		ev(capture.OpCreate, fmt.Sprintf("tmp/t%02d", i), int64(i))
		ev(capture.OpDelete, fmt.Sprintf("tmp/t%02d", i), int64(50+i))
	}
	w.pausedEvent(capture.Event{Op: capture.OpDelete, Path: ".git/rebase-merge", Dir: true}, h.at(90))
	for i := range 19 {
		ev(capture.OpDelete, fmt.Sprintf("d/f%02d", i), int64(100+i))
	}
	// d/ and .git/ are still there: not folders deleted whole.
	for _, d := range []string{"d", ".git"} {
		if err := os.Mkdir(filepath.Join(w.riskRoot, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.write(context.Background(), h.at(4000), time.Time{}, false, false); err != nil {
		t.Fatal(err)
	}
	if got := notes.all(); len(got) != 0 {
		t.Fatalf("notifications %+v, want none: 19 files existed before", got)
	}
	for i := range 10 {
		ev(capture.OpCreate, fmt.Sprintf("c/%02d", i), int64(10_000+i))
		ev(capture.OpDelete, fmt.Sprintf("c/%02d", i), int64(10_050+i))
	}
	for i := range 20 {
		ev(capture.OpDelete, fmt.Sprintf("e/f%02d", i), int64(10_100+i))
	}
	if err := w.write(context.Background(), h.at(14_000), time.Time{}, false, false); err != nil {
		t.Fatal(err)
	}
	got := notes.all()
	if len(got) != 1 || got[0].p.Files != 20 {
		t.Errorf("notifications %+v, want 1 of 20 files", got)
	}
}

// While paused too, rm -rf .git is notified: the root .git/ is gone.
func TestRiskyPausedRmGit(t *testing.T) {
	h := newWriterAt(t)
	w, notes := pausedWriterAt(t, h)
	for i := range 15 {
		w.pausedEvent(capture.Event{Op: capture.OpDelete, Path: fmt.Sprintf(".git/refs/heads/b%02d", i)}, h.at(int64(i)))
	}
	w.pausedEvent(capture.Event{Op: capture.OpDelete, Path: ".git", Dir: true}, h.at(20))
	if err := w.write(context.Background(), h.at(4000), time.Time{}, false, false); err != nil {
		t.Fatal(err)
	}
	if got := notes.all(); len(got) != 1 || got[0].p.Files != 15 || !got[0].p.Paused {
		t.Errorf("notifications %+v, want 1 of 15 files", got)
	}
}

// T1.4.5: the restore's own writes, however many, are its `restore`
// action, which the risky action detector leaves out, also the writes
// that join the action after it was written.
func TestRiskyIgnoresRestoreAction(t *testing.T) {
	h, notes := riskyWriter(t)
	db := openMeta(t, h)
	restoreTombstone := func(rel string, ms int64) {
		c := h.tombstone(rel, ms)
		if _, err := db.Exec(`UPDATE versions SET restore_id = 5 WHERE id = ?`, c.VersionID); err != nil {
			t.Fatal(err)
		}
		c.RestoreID = 5
		h.w.add(c)
	}
	for i := range 25 {
		restoreTombstone(fmt.Sprintf("d/f%02d", i), int64(i*10))
	}
	h.mustWrite(3500)
	for i := range 25 {
		restoreTombstone(fmt.Sprintf("d/g%02d", i), 4000+int64(i*10))
	}
	h.mustWrite(10_000)
	if got := notes.all(); len(got) != 0 {
		t.Errorf("notified %+v for the restore's own writes", got)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM actions WHERE kind = ?`, store.ActionRestore).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d restore actions, %v; want 1", n, err)
	}
}
