package daemon

// Tests of the timeline writer (T1.3.7).

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// ingest stores the events of p through events.ingest, at root.
func ingest(t *testing.T, r *registry, root string, p proto.EventsIngestParams) {
	t.Helper()
	p.Root = root
	if _, rerr := r.ingestEvents(context.Background(), p); rerr != nil {
		t.Fatalf("events.ingest: %+v", rerr)
	}
}

// runCommand sends the start of the terminal command id with line in the
// root folder, calls f, and sends its end, as the extension does.
func runCommand(t *testing.T, r *registry, root, id, line string, f func()) {
	t.Helper()
	cmd := proto.TerminalCommandEvent{ID: id, Line: line, Cwd: ".", StartMS: time.Now().UnixMilli()}
	ingest(t, r, root, proto.EventsIngestParams{Commands: []proto.TerminalCommandEvent{cmd}})
	f()
	cmd.EndMS = time.Now().UnixMilli()
	ingest(t, r, root, proto.EventsIngestParams{Commands: []proto.TerminalCommandEvent{cmd}})
}

// openDB opens the database of workspace id for the test to read.
func openDB(t *testing.T, r *registry, id string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(r.dataDir, workspacesDir, id, store.MetaFileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// storedAction is an actions row with the paths of its versions.
type storedAction struct {
	id    int64
	kind  store.ActionKind
	paths []string
}

// actionsAfter returns the actions with an id above after, by id, and how
// many versions belong to no action.
func actionsAfter(t *testing.T, db *sql.DB, after int64) (actions []storedAction, ungrouped int) {
	t.Helper()
	rows, err := db.Query(`SELECT a.id, a.kind, coalesce(group_concat(p.rel_path, '|'), '') FROM actions a
		LEFT JOIN (SELECT v.action_id, p.rel_path FROM versions v JOIN paths p ON p.id = v.path_id ORDER BY p.rel_path) p
		ON p.action_id = a.id WHERE a.id > ? GROUP BY a.id ORDER BY a.id`, after)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var a storedAction
		var paths string
		if err := rows.Scan(&a.id, &a.kind, &paths); err != nil {
			t.Fatal(err)
		}
		a.paths = strings.Split(paths, "|")
		actions = append(actions, a)
	}
	if err := db.QueryRow(`SELECT count(*) FROM versions WHERE action_id IS NULL`).Scan(&ungrouped); err != nil {
		t.Fatal(err)
	}
	return actions, ungrouped
}

// waitAction waits until a new action after after holds path and every
// version is in an action, and returns the new actions.
func waitAction(t *testing.T, db *sql.DB, after int64, path string) []storedAction {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		actions, ungrouped := actionsAfter(t, db, after)
		has := slices.ContainsFunc(actions, func(a storedAction) bool { return slices.Contains(a.paths, path) })
		if has && ungrouped == 0 {
			return actions
		}
		if time.Now().After(deadline) {
			t.Fatalf("no action holding %s after action %d: actions %+v, %d versions in none", path, after, actions, ungrouped)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitVersion waits until a version of path is stored.
func waitVersion(t *testing.T, db *sql.DB, path string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM versions v JOIN paths p ON p.id = v.path_id WHERE p.rel_path = ?`, path).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no version of %s", path)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func lastActionID(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	var id int64
	if err := db.QueryRow(`SELECT coalesce(max(id), 0) FROM actions`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestTimelineWriterGroupsCapturedVersions: a terminal command, a git
// checkout and an external burst, one after the other in a protected
// workspace, give one actions row each, with versions.action_id set on
// every version.
func TestTimelineWriterGroupsCapturedVersions(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	gitIn(t, root, "init", "-q", "-b", "main")
	writeFile(t, filepath.Join(root, "a.txt"), "a main\n")
	writeFile(t, filepath.Join(root, "b.txt"), "b main\n")
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-q", "-m", "first")
	gitIn(t, root, "checkout", "-q", "-b", "fix")
	writeFile(t, filepath.Join(root, "a.txt"), "a fix\n")
	writeFile(t, filepath.Join(root, "b.txt"), "b fix\n")
	gitIn(t, root, "commit", "-q", "-am", "fix")
	gitIn(t, root, "checkout", "-q", "main")
	id := register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	db := openDB(t, r, id)
	waitAction(t, db, 0, "a.txt") // the initial ingest

	base := lastActionID(t, db)
	runCommand(t, r, root, "w1.1", "make build TOKEN=s3cr3tvalue1234567890abcdef", func() {
		writeFile(t, filepath.Join(root, "out/one.o"), "1")
		writeFile(t, filepath.Join(root, "out/two.o"), "2")
		time.Sleep(300 * time.Millisecond)
	})
	waitAction(t, db, base, "out/two.o")
	time.Sleep(capture.RecheckDelay) // past the second reads, outside every window

	gitBase := lastActionID(t, db)
	gitIn(t, root, "checkout", "-q", "fix")
	waitAction(t, db, gitBase, "b.txt")
	time.Sleep(capture.RecheckDelay)

	burstBase := lastActionID(t, db)
	writeFile(t, filepath.Join(root, "ext/x.txt"), "x")
	writeFile(t, filepath.Join(root, "ext/y.txt"), "y")
	waitAction(t, db, burstBase, "ext/y.txt")
	time.Sleep(capture.RecheckDelay)

	actions, ungrouped := actionsAfter(t, db, base)
	if ungrouped != 0 {
		t.Errorf("%d versions in no action", ungrouped)
	}
	if len(actions) != 3 {
		t.Fatalf("actions = %+v, want 3", actions)
	}
	term, git, burst := actions[0], actions[1], actions[2]
	if term.kind != store.ActionTerminalCommand || !slices.Equal(term.paths, []string{"out/one.o", "out/two.o"}) {
		t.Errorf("terminal command = %+v", term)
	}
	if git.kind != store.ActionGitOp || !slices.Contains(git.paths, "a.txt") || !slices.Contains(git.paths, "b.txt") {
		t.Errorf("git checkout = %+v", git)
	}
	for _, p := range git.paths {
		if p != "a.txt" && p != "b.txt" && !strings.HasPrefix(p, ".git/") {
			t.Errorf("git checkout holds %s", p)
		}
	}
	if burst.kind != store.ActionExternalBurst || !slices.Equal(burst.paths, []string{"ext/x.txt", "ext/y.txt"}) {
		t.Errorf("external burst = %+v", burst)
	}

	res, rerr := r.timeline(context.Background(), proto.TimelineListParams{WorkspaceID: id, Limit: 3})
	if rerr != nil || len(res.Actions) != 3 {
		t.Fatalf("timeline.list: %+v %+v", res, rerr)
	}
	labels := map[string]string{}
	for _, a := range res.Actions {
		labels[a.Kind] = a.Label
	}
	want := map[string]string{"external_burst": "", "git_op": "checkout: moving from main to fix", "terminal_command": "make build TOKEN=…"}
	if fmt.Sprint(labels) != fmt.Sprint(want) {
		t.Errorf("labels = %q, want %q", labels, want)
	}
}

// TestTimelineListDecryptsLabel: timeline.list returns the masked
// plaintext of a label the writer stored encrypted, also when the capture
// of the workspace does not run.
func TestTimelineListDecryptsLabel(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	db := openDB(t, r, id)

	token := "ghp_" + strings.Repeat("FAKE0", 8) // joined, so no scanner reads it as a token
	runCommand(t, r, root, "w1.1", "gh auth login --with-token "+token, func() {
		writeFile(t, filepath.Join(root, "auth.json"), "{}")
		time.Sleep(300 * time.Millisecond)
	})
	waitAction(t, db, 0, "auth.json")

	var stored []byte
	if err := db.QueryRow(`SELECT label FROM actions WHERE kind = ?`, int64(store.ActionTerminalCommand)).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stored), "FAKE0") || strings.Contains(string(stored), "auth login") {
		t.Errorf("stored label holds the command: %q", stored)
	}
	want := "gh auth login --with-token ghp_…"
	check := func(when string) {
		t.Helper()
		res, rerr := r.timeline(context.Background(), proto.TimelineListParams{WorkspaceID: id, Limit: 10})
		if rerr != nil || len(res.Actions) != 1 || res.Actions[0].Label != want || res.Actions[0].Kind != "terminal_command" {
			t.Errorf("%s: timeline.list = %+v %+v, want the label %q", when, res, rerr, want)
		}
	}
	check("capture running")
	r.mu.Lock()
	r.stopCapture(id)
	r.mu.Unlock()
	check("capture stopped")
}

// TestTimelineWriterEventRows: the rows events.ingest stores group the
// versions. A command's start holds its versions while it runs, past the
// window a burst would have; its start and end sent twice give one
// terminal_command; a save in VS Code gives an editor_session, written at
// the stop.
func TestTimelineWriterEventRows(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	db := openDB(t, r, id)

	cmd := proto.TerminalCommandEvent{ID: "w1.1", Line: "npm run build", Cwd: ".", StartMS: time.Now().UnixMilli()}
	start := proto.EventsIngestParams{Commands: []proto.TerminalCommandEvent{cmd}}
	ingest(t, r, root, start)
	ingest(t, r, root, start)
	writeFile(t, filepath.Join(root, "dist/app.js"), "built")
	time.Sleep(4 * time.Second) // a burst closes after 2 s, written 1 s later
	if actions, ungrouped := actionsAfter(t, db, 0); len(actions) != 0 || ungrouped == 0 {
		t.Fatalf("while the command runs: actions %+v, %d versions in none; want none written", actions, ungrouped)
	}
	cmd.EndMS = time.Now().UnixMilli()
	end := proto.EventsIngestParams{Commands: []proto.TerminalCommandEvent{cmd}}
	ingest(t, r, root, end)
	ingest(t, r, root, end)
	actions := waitAction(t, db, 0, "dist/app.js")
	if len(actions) != 1 || actions[0].kind != store.ActionTerminalCommand || !slices.Equal(actions[0].paths, []string{"dist/app.js"}) {
		t.Fatalf("actions = %+v, want one terminal_command", actions)
	}
	time.Sleep(capture.RecheckDelay)

	base := lastActionID(t, db)
	writeFile(t, filepath.Join(root, "src/main.go"), "package main\n")
	ingest(t, r, root, proto.EventsIngestParams{Saves: []proto.EditorSaveEvent{{AtMS: time.Now().UnixMilli(), Path: "src/main.go"}}})
	waitVersion(t, db, "src/main.go")
	time.Sleep(100 * time.Millisecond) // handed to the writer after its commit
	r.mu.Lock()
	r.stopCapture(id)
	r.mu.Unlock()
	actions, ungrouped := actionsAfter(t, db, base)
	if ungrouped != 0 || len(actions) != 1 || actions[0].kind != store.ActionEditorSession || !slices.Equal(actions[0].paths, []string{"src/main.go"}) {
		t.Errorf("after the stop: actions %+v, %d versions in none; want one editor_session", actions, ungrouped)
	}
	res, rerr := r.timeline(context.Background(), proto.TimelineListParams{WorkspaceID: id, Limit: 10})
	if rerr != nil || len(res.Actions) != 2 || res.Actions[1].Label != "npm run build" {
		t.Errorf("timeline.list = %+v %+v, want the command's label", res, rerr)
	}
}

// writerAt is a timeline writer over a new database, at the times of the
// test.
type writerAt struct {
	t       *testing.T
	dir     string
	m       *store.Meta
	labels  *store.LabelCipher
	payload *store.PayloadCipher
	w       *timelineWriter
	t0      time.Time
	seq     int64
	path    map[int64]string // version id to path
}

func newWriterAt(t *testing.T) *writerAt {
	t.Helper()
	dir := t.TempDir()
	m, err := store.OpenMeta(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	// The workspace row, whose settings the plan builders read (the risky
	// action detector's restorable count, T1.3.9).
	if err := m.SetWorkspace(context.Background(), dir, false); err != nil {
		t.Fatal(err)
	}
	labels, err := store.NewLabelCipher([store.MasterKeySize]byte{1}, [16]byte{2})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := store.NewPayloadCipher([store.MasterKeySize]byte{3}, [16]byte{2})
	if err != nil {
		t.Fatal(err)
	}
	h := &writerAt{t: t, dir: dir, m: m, labels: labels, payload: payload, t0: time.UnixMilli(1_800_000_000_000), path: map[int64]string{}}
	h.restart(0)
	return h
}

func (h *writerAt) at(ms int64) time.Time { return h.t0.Add(time.Duration(ms) * time.Millisecond) }

// restart replaces the writer with a new one starting at ms, as a daemon
// that starts again.
func (h *writerAt) restart(ms int64) {
	h.t.Helper()
	w, err := newTimelineWriter(context.Background(), h.t.TempDir(), h.m, h.labels, h.payload, slog.New(slog.DiscardHandler), h.at(ms))
	if err != nil {
		h.t.Fatal(err)
	}
	h.w = w
}

// missed stores a version of rel that changed at ms after t0, and returns
// it as Ungrouped lists it.
func (h *writerAt) missed(rel string, ms int64) store.Change {
	h.t.Helper()
	h.seq++
	if err := h.m.AddMissed(context.Background(), []store.Missed{{Path: rel, Seq: h.seq, AtMS: h.at(ms).UnixMilli()}}); err != nil {
		h.t.Fatal(err)
	}
	all, err := h.m.Ungrouped(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	if len(all) == 0 {
		h.t.Fatalf("Ungrouped does not list the version of %s", rel)
	}
	c := all[len(all)-1]
	h.path[c.VersionID] = rel
	return c
}

// change stores a version of rel that changed at ms after t0 and hands it
// to the writer.
func (h *writerAt) change(rel string, ms int64) {
	h.t.Helper()
	h.w.add(h.missed(rel, ms))
}

// row stores an events row at ms after t0, as events.ingest does.
func (h *writerAt) row(src store.EventSource, ms int64, d store.EventData) {
	h.t.Helper()
	h.seq++
	if err := h.m.AddEvents(context.Background(), h.payload, []store.Event{{Seq: h.seq, Source: src, AtMS: h.at(ms).UnixMilli(), Data: d}}); err != nil {
		h.t.Fatal(err)
	}
}

// start stores the row of the start of command id at ms.
func (h *writerAt) start(id, line string, ms int64) {
	h.row(store.SourceTerminal, ms, store.EventData{CommandID: id, Line: line, Cwd: ".", StartMS: h.at(ms).UnixMilli()})
}

// end stores the row of the end of command id, started at start and ended
// at end.
func (h *writerAt) end(id, line string, start, end int64) {
	code := int64(0)
	h.row(store.SourceTerminal, end, store.EventData{CommandID: id, Line: line, Cwd: ".",
		StartMS: h.at(start).UnixMilli(), EndMS: h.at(end).UnixMilli(), ExitCode: &code})
}

// save stores the row of a save of rel in VS Code at ms.
func (h *writerAt) save(rel string, ms int64) {
	h.row(store.SourceEditor, ms, store.EventData{Path: rel})
}

// gitEvent feeds the detector a change of .git/rel at ms.
func (h *writerAt) gitEvent(op capture.Op, rel string, ms int64) {
	h.w.event(capture.Event{Op: op, Path: ".git/" + rel}, h.at(ms))
}

// write calls write at ms, with the oldest unread change at unread ms when
// unread is not negative.
func (h *writerAt) write(ms, unread int64, final bool) error {
	return h.w.write(context.Background(), h.at(ms), h.at(unread), unread >= 0, final)
}

// mustWrite is write that fails the test on an error.
func (h *writerAt) mustWrite(ms int64) {
	h.t.Helper()
	if err := h.write(ms, -1, false); err != nil {
		h.t.Fatal(err)
	}
}

// actions returns the written actions as "kind[paths]", oldest first.
func (h *writerAt) actions() []string {
	h.t.Helper()
	page, _, err := h.m.Timeline(context.Background(), h.labels, store.TimelineQuery{Before: math.MaxInt64, Limit: 100})
	if err != nil {
		h.t.Fatal(err)
	}
	var out []string
	for _, a := range slices.Backward(page) {
		s := fmt.Sprintf("%s[%d]", a.Kind, a.Files)
		if a.Label != "" {
			s += " " + a.Label
		}
		if a.EndedSeq == 0 {
			s += " open"
		}
		out = append(out, s)
	}
	return out
}

func (h *writerAt) want(when string, want ...string) {
	h.t.Helper()
	if got := h.actions(); !slices.Equal(got, want) {
		h.t.Errorf("%s: actions %q, want %q", when, got, want)
	}
}

// An action is written once its window has closed and the changes that
// could still join it are known: timelineSettle after the end of the
// window.
func TestTimelineWriterWritesClosedActions(t *testing.T) {
	h := newWriterAt(t)
	h.change("a", 0)
	h.change("b", 500)
	// The burst closes at 2500, so 3500 is the first write that has it.
	if err := h.write(3499, -1, false); err != nil {
		t.Fatal(err)
	}
	h.want("before the window closed")
	if err := h.write(3500, -1, false); err != nil {
		t.Fatal(err)
	}
	h.want("after", "external_burst[2]")
	if len(h.w.pending) != 0 {
		t.Errorf("pending = %+v after the write", h.w.pending)
	}
}

// A change waiting to be read holds back the actions it could join, for at
// most timelineMaxHold.
func TestTimelineWriterUnreadHolds(t *testing.T) {
	h := newWriterAt(t)
	h.change("a", 0) // closes at 2000
	if err := h.write(5000, 1000, false); err != nil {
		t.Fatal(err)
	}
	h.want("an unread change at 1000")
	if err := h.write(5000, 2000, false); err != nil {
		t.Fatal(err)
	}
	h.want("an unread change at 2000, after the window", "external_burst[1]")

	h.change("b", 20000) // closes at 22000
	if err := h.write(31999, 21000, false); err != nil {
		t.Fatal(err)
	}
	h.want("held up to 10 s", "external_burst[1]")
	if err := h.write(32000, 21000, false); err != nil {
		t.Fatal(err)
	}
	h.want("held no longer", "external_burst[1]", "external_burst[1]")
}

// A Git run still open holds back the changes from its start: a checkout
// that holds the index lock writes the worktree for longer than any other
// window, and only when the lock is written and closed is it an operation.
func TestTimelineWriterGitRunHolds(t *testing.T) {
	h := newWriterAt(t)
	h.gitEvent(capture.OpCreate, "index.lock", 0)
	h.change("a", 200)
	h.change("b", 3000)
	if err := h.write(6000, -1, false); err != nil {
		t.Fatal(err)
	}
	h.want("while the lock is written")
	h.gitEvent(capture.OpCloseWrite, "index.lock", 6100)
	h.gitEvent(capture.OpModify, "HEAD", 6200)
	h.gitEvent(capture.OpMovedTo, "index", 6200)
	if err := h.write(8200, -1, false); err != nil {
		t.Fatal(err)
	}
	h.want("the window closes at 7201, the horizon is 7200")
	if err := h.write(8201, -1, false); err != nil {
		t.Fatal(err)
	}
	h.want("after", "git_op[2]")
	if len(h.w.ops) != 0 {
		t.Errorf("ops kept: %+v", h.w.ops)
	}
}

// A terminal command from the events rows keeps its versions until its
// tail ends; a start-only row holds them while the command runs, and a stop
// writes a command that still runs.
func TestTimelineWriterCommands(t *testing.T) {
	h := newWriterAt(t)
	h.start("w1.1", "npm test", 0)
	h.change("a", 100)
	h.mustWrite(60000)
	h.want("while it runs")
	h.end("w1.1", "npm test", 0, 61000)
	h.mustWrite(62500)
	h.want("in its tail")
	h.mustWrite(62501)
	h.want("after its tail", "terminal_command[1] npm test")

	h.start("w1.2", "make", 69000)
	h.change("b", 70000)
	if err := h.write(70100, -1, true); err != nil {
		t.Fatal(err)
	}
	h.want("at a stop", "terminal_command[1] npm test", "terminal_command[1] make")
}

// The rows of a call the extension sent again are one command: the start
// and the end stored twice, and a start stored again after the end, give
// one terminal_command, never "2 terminal commands". The line of the end
// wins, since VS Code may correct it by then, and an end whose start was
// dropped is a command too.
func TestTimelineWriterCommandRows(t *testing.T) {
	h := newWriterAt(t)
	h.start("w1.1", "npm tes", 0)
	h.start("w1.1", "npm tes", 0)
	h.change("a", 100)
	h.end("w1.1", "npm test", 0, 1000)
	h.start("w1.1", "npm tes", 0)
	h.end("w1.1", "npm test", 0, 1000)
	h.mustWrite(5000)
	h.want("duplicates", "terminal_command[1] npm test")

	h.change("b", 10500)
	h.end("w1.2", "go vet", 10000, 11000) // its start was dropped
	h.mustWrite(13000)
	h.want("an end alone", "terminal_command[1] npm test", "terminal_command[1] go vet")
}

// A command whose end never comes (its terminal closed, its end dropped)
// holds its changes for at most timelineCommandMaxOpen from its start; an
// end that comes later is ignored.
func TestTimelineWriterCommandBound(t *testing.T) {
	h := newWriterAt(t)
	open := timelineCommandMaxOpen.Milliseconds()
	h.start("w1.1", "npm run dev", 0)
	h.change("a", 100)
	h.mustWrite(open)
	h.want("before the bound")
	// Cut at the bound, the command's tail ends at open+500.
	h.mustWrite(open + 1501)
	h.want("cut at the bound", "terminal_command[1] npm run dev")
	h.change("b", open+5000)
	h.end("w1.1", "npm run dev", 0, open+6000)
	h.mustWrite(open + 8000)
	h.want("a late end", "terminal_command[1] npm run dev", "external_burst[1]")
}

// A version is an editor save when a save row of its path lies at most
// timelineSaveWindow from its change time, before or after, so it groups
// into an editor_session, written 5 min after the file's last save.
func TestTimelineWriterEditorSaves(t *testing.T) {
	h := newWriterAt(t)
	h.change("a", 1000)
	h.save("a", 1800) // reported after the write
	h.save("b", 2200) // before the change time, as when the watcher is behind
	h.change("b", 3000)
	h.change("c", 5000)
	h.save("c", 6200) // too late
	h.change("d", 5000)
	h.save("x", 5000) // another file
	h.mustWrite(8000)
	h.want("the burst", "external_burst[2]")
	h.mustWrite(1000 + 5*60*1000)
	h.want("a's session still open", "external_burst[2]")
	h.mustWrite(1000 + 5*60*1000 + 1000)
	h.want("a's session", "editor_session[1]", "external_burst[2]")
	h.mustWrite(3000 + 5*60*1000 + 1000)
	h.want("b's session", "editor_session[1]", "editor_session[1]", "external_burst[2]")
}

// An events row whose payload does not open is skipped, logged, and does
// not stop the rows after it.
func TestTimelineWriterSkipsBadEventRow(t *testing.T) {
	h := newWriterAt(t)
	h.start("w1.1", "make", 0)
	h.save("a", 200)
	h.change("a", 500)
	h.end("w1.1", "make", 0, 1000)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(h.dir, store.MetaFileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// at_ms is bound into the payload's associated data.
	if _, err := db.Exec(`UPDATE events SET at_ms = at_ms + 1 WHERE source = ?`, int64(store.SourceEditor)); err != nil {
		t.Fatal(err)
	}
	h.mustWrite(3000)
	h.want("past the bad row", "terminal_command[1] make")
}

// After a restart the writer reads the events rows again from
// timelineCommandMaxOpen before the oldest version in no action, so a
// command that started before the stop still claims its versions.
func TestTimelineWriterEventsAfterRestart(t *testing.T) {
	h := newWriterAt(t)
	h.start("w1.0", "old", -30*60*1000)
	h.start("w1.1", "make", 0)
	h.missed("a", 1000) // in no action when the daemon stopped
	h.restart(2000)
	h.end("w1.1", "make", 0, 2500)
	h.mustWrite(5000)
	h.want("after the restart", "terminal_command[1] make")
}

// A write that fails keeps its versions, and a later write stores them.
func TestTimelineWriterFailedWriteKept(t *testing.T) {
	h := newWriterAt(t)
	h.change("a", 0)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(h.dir, store.MetaFileName)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER no_actions BEFORE INSERT ON actions BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	if err := h.write(5000, -1, false); err == nil {
		t.Fatal("write succeeded with actions refused")
	}
	if len(h.w.pending) != 1 {
		t.Errorf("pending = %+v, want the version kept", h.w.pending)
	}
	if _, err := db.Exec(`DROP TRIGGER no_actions`); err != nil {
		t.Fatal(err)
	}
	if err := h.write(5250, -1, false); err != nil {
		t.Fatal(err)
	}
	h.want("written later", "external_burst[1]")
}

// TestTimelineWriterGroupsAfterRestart: versions in no action when the
// capture starts, such as those of a crash, are grouped by their
// captured_at_ms.
func TestTimelineWriterGroupsAfterRestart(t *testing.T) {
	r, id, _ := idle(t)
	r.mu.Lock()
	r.stopCapture(id)
	r.mu.Unlock()
	m, err := store.OpenExistingMeta(context.Background(), filepath.Join(r.dataDir, workspacesDir, id))
	if err != nil {
		t.Fatal(err)
	}
	last, err := m.LastSeq(context.Background())
	if err == nil {
		at := time.Now().Add(-time.Minute).UnixMilli()
		err = m.AddMissed(context.Background(), []store.Missed{{Path: "lost/a", Seq: last + 1, AtMS: at}, {Path: "lost/b", Seq: last + 2, AtMS: at + 10}})
	}
	m.Close()
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.captureRegistered(context.Background(), id)
	r.mu.Unlock()
	// The first action groups the two markers; the reconcile scan of the
	// start then finds both files gone, and their tombstones are another.
	actions := waitAction(t, openDB(t, r, id), 0, "lost/b")
	if len(actions) == 0 || actions[0].kind != store.ActionExternalBurst || !slices.Equal(actions[0].paths, []string{"lost/a", "lost/b"}) {
		t.Errorf("actions = %+v, want first a burst of both markers", actions)
	}
}

// The earliest hold wins: a change waiting to be read for longer than
// timelineMaxHold does not lift the hold of an open Git run.
func TestTimelineWriterHoldsCombine(t *testing.T) {
	h := newWriterAt(t)
	h.change("a", 100) // a burst closing at 2100, before the run
	h.gitEvent(capture.OpCreate, "index.lock", 5000)
	h.change("b", 6000) // in the run, which may become an operation
	if err := h.write(20000, 50, false); err != nil {
		t.Fatal(err)
	}
	h.want("held at the run's start", "external_burst[1]")
	if len(h.w.pending) != 1 || h.path[h.w.pending[0].VersionID] != "b" {
		t.Errorf("pending = %+v, want b", h.w.pending)
	}
}

// TestTimelineWriterUnregisterAndPurge: a purge stops the writer after it
// wrote what it held, and the capture over the emptied store runs a new
// one; an unregister that keeps the history writes what the writer held,
// with a command still running, and leaves no capture, so no writer.
func TestTimelineWriterUnregisterAndPurge(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	start := func(cmdID, line string) {
		ingest(t, r, root, proto.EventsIngestParams{Commands: []proto.TerminalCommandEvent{
			{ID: cmdID, Line: line, Cwd: ".", StartMS: time.Now().UnixMilli()}}})
	}

	start("w1.1", "make")
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	waitVersion(t, openDB(t, r, id), "a.txt")
	res := prepare(t, r, proto.HistoryPurgePrepareParams{WorkspaceID: id})
	if rerr := purge(r, proto.HistoryPurgeParams{WorkspaceID: id, ConfirmToken: res.ConfirmToken}); rerr != nil {
		t.Fatalf("purge: %+v", rerr)
	}
	waitStatus(t, r, id, inState(proto.StateProtected))
	db := openDB(t, r, id) // the database of the emptied store
	writeFile(t, filepath.Join(root, "b.txt"), "b")
	actions := waitAction(t, db, 0, "b.txt")
	if len(actions) != 1 || actions[0].kind != store.ActionExternalBurst {
		t.Fatalf("after the purge: actions %+v, want one burst", actions)
	}
	time.Sleep(capture.RecheckDelay)

	base := lastActionID(t, db)
	start("w1.2", "npm run dev")
	writeFile(t, filepath.Join(root, "c.txt"), "c")
	waitVersion(t, db, "c.txt")
	time.Sleep(100 * time.Millisecond) // handed to the writer after its commit
	mustUnregister(t, r, id, true)
	r.mu.Lock()
	running := r.captures[id] != nil
	r.mu.Unlock()
	if running {
		t.Fatal("a capture runs for a workspace unregistered with its history kept")
	}
	actions, ungrouped := actionsAfter(t, db, base)
	if ungrouped != 0 || len(actions) != 1 || actions[0].kind != store.ActionTerminalCommand || !slices.Equal(actions[0].paths, []string{"c.txt"}) {
		t.Errorf("after the unregister: actions %+v, %d versions in none; want the running command's", actions, ungrouped)
	}
	tl, rerr := r.timeline(context.Background(), proto.TimelineListParams{WorkspaceID: id, Limit: 10})
	if rerr != nil || len(tl.Actions) == 0 || tl.Actions[0].Label != "npm run dev" {
		t.Errorf("timeline.list of the kept history = %+v %+v", tl, rerr)
	}
	last := lastActionID(t, db)
	writeFile(t, filepath.Join(root, "d.txt"), "d")
	time.Sleep(2 * time.Second)
	if got := lastActionID(t, db); got != last {
		t.Errorf("an action was written after the unregister: %d, was %d", got, last)
	}
}

// A change from another source ends the file's editor session even once
// the action of that change is written: a save, a formatter run from the
// terminal that changes the file, and a later save give two sessions with
// the command between them, never one session across the command.
func TestTimelineWriterWrittenEndsSession(t *testing.T) {
	h := newWriterAt(t)
	h.save("p", 1000)
	h.change("p", 1000)
	h.start("w1.1", "npm run format", 10000)
	h.change("p", 10200)
	h.end("w1.1", "npm run format", 10000, 10500)
	h.mustWrite(12100) // the command closes at 11001
	h.want("after the command", "editor_session[1]", "terminal_command[1] npm run format")
	h.save("p", 60000)
	h.change("p", 60000)
	h.mustWrite(60000 + 5*60*1000 + 1000)
	h.want("after the second save", "editor_session[1]", "terminal_command[1] npm run format", "editor_session[1]")
}

// The same for a burst: a command that changes one of its files ends it,
// and a later external change starts another burst.
func TestTimelineWriterWrittenEndsBurst(t *testing.T) {
	h := newWriterAt(t)
	h.change("f", 0)
	h.start("w1.1", "make", 500)
	h.change("f", 800)
	h.end("w1.1", "make", 500, 1000)
	h.change("g", 1600)
	h.mustWrite(2600)
	h.want("after the command", "external_burst[1]", "terminal_command[1] make")
	h.mustWrite(5000)
	h.want("after the second burst", "external_burst[1]", "terminal_command[1] make", "external_burst[1]")
}

// A command that runs (a dev server) does not claim the user's saves.
func TestTimelineWriterSaveNotClaimed(t *testing.T) {
	h := newWriterAt(t)
	h.start("w1.1", "npm run dev", 0)
	h.save("p", 1000)
	h.change("p", 1000)
	if err := h.write(2000, -1, true); err != nil {
		t.Fatal(err)
	}
	h.want("at a stop", "editor_session[1]")
}

// A version has no event of its own when a scan, the ingest or a second
// read found it, or a scan found the file gone.
func TestTimelineNoEvent(t *testing.T) {
	at := time.UnixMilli(1_800_000_000_000)
	for _, tc := range []struct {
		name string
		w    capture.Work
		want bool
	}{
		{"read of an event", capture.Work{Kind: capture.WorkRead, LastEvent: at}, false},
		{"read of the reconcile scan", capture.Work{Kind: capture.WorkRead, Reconcile: true}, true},
		{"read of the scan of a new folder", capture.Work{Kind: capture.WorkRead, Reconcile: true, LastEvent: at}, false},
		{"read of the ingest", capture.Work{Kind: capture.WorkRead, Ingest: true}, true},
		{"second read", capture.Work{Kind: capture.WorkRead, Recheck: true}, true},
		{"tombstone of an event", capture.Work{Kind: capture.WorkTombstone}, false},
		{"tombstone the reconcile scan found", capture.Work{Kind: capture.WorkTombstone, Reconcile: true}, true},
		{"tombstone the scan of a folder found", capture.Work{Kind: capture.WorkTombstone, Reconcile: true, LastEvent: at}, false},
		{"missed marker", capture.Work{Kind: capture.WorkMissed, LastEvent: at}, false},
	} {
		if got := noEvent(tc.w); got != tc.want {
			t.Errorf("%s: noEvent = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestTimelineWriterFolderMovedOut: a folder moved out of the workspace
// by a command (mv node_modules /tmp/nm && npm ci) gives tombstones that
// the command claims, with the files it then writes, so undoing the
// command brings the folder back.
func TestTimelineWriterFolderMovedOut(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	parent := realTemp(t)
	root := filepath.Join(parent, "ws")
	writeFile(t, filepath.Join(root, "build/a.o"), "a")
	writeFile(t, filepath.Join(root, "build/sub/b.o"), "b")
	id := register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	db := openDB(t, r, id)
	waitAction(t, db, 0, "build/sub/b.o") // the initial ingest
	time.Sleep(capture.RecheckDelay)

	base := lastActionID(t, db)
	runCommand(t, r, root, "w1.1", "mv build ../old && make", func() {
		if err := os.Rename(filepath.Join(root, "build"), filepath.Join(parent, "old")); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(root, "out.o"), "new")
		time.Sleep(time.Second) // past the pairing window of the move
	})
	actions := waitAction(t, db, base, "out.o")
	if len(actions) != 1 || actions[0].kind != store.ActionTerminalCommand ||
		!slices.Equal(actions[0].paths, []string{"build/a.o", "build/sub/b.o", "out.o"}) {
		t.Errorf("actions = %+v, want one terminal_command with the tombstones and out.o", actions)
	}
}

// A save row stored late (the extension host busy) still joins its
// session: a session that a change ended is written with the action of
// that change, not 1 ms after it, so the row has the window of that
// action to come.
func TestTimelineWriterLateSaveRow(t *testing.T) {
	h := newWriterAt(t)
	h.save("p", 1000)
	h.change("p", 1000)
	h.change("p", 60000) // its save row is not stored yet
	h.mustWrite(61250)
	h.mustWrite(61500)
	h.save("p", 60000)
	h.mustWrite(61750)
	h.mustWrite(362000)
	h.want("after the late row", "editor_session[1]")
	if len(h.w.pending) != 0 {
		t.Errorf("pending = %+v, want both versions written", h.w.pending)
	}
}

// TestTimelineWriterLateTombstone (issue #167): a delete that the capture
// takes late, past the 500 ms tail of the terminal command that made it
// and past the time the writer would write that command, still joins the
// command with the deletes taken in time. Its tombstone has the time the
// delete was received, not the time a worker took it, and the writer waits
// for it: rm -rf dist/ data/ under load was split into a terminal_command
// and an external_burst, which one undo could not restore together.
func TestTimelineWriterLateTombstone(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	held, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if w.Kind != capture.WorkTombstone || w.Path != "b.txt" {
			return
		}
		once.Do(func() { close(held) })
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	writeFile(t, filepath.Join(root, "b.txt"), "b")
	id := register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	db := openDB(t, r, id)
	waitAction(t, db, 0, "b.txt") // the initial ingest

	base := lastActionID(t, db)
	cmd := proto.TerminalCommandEvent{ID: "w1.1", Line: "rm a.txt b.txt", Cwd: ".", StartMS: time.Now().UnixMilli()}
	ingest(t, r, root, proto.EventsIngestParams{Commands: []proto.TerminalCommandEvent{cmd}})
	for _, n := range []string{"a.txt", "b.txt"} {
		if err := os.Remove(filepath.Join(root, n)); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-held: // the delete of b.txt was received
	case <-time.After(captureTimeout):
		t.Fatal("the tombstone of b.txt was never taken")
	}
	cmd.EndMS = time.Now().UnixMilli()
	ingest(t, r, root, proto.EventsIngestParams{Commands: []proto.TerminalCommandEvent{cmd}})

	// Hold b.txt until the writer has written the command with a.txt alone,
	// or would have: its window closes 501 ms after its end, and the writer
	// writes it once now less timelineSettle passes that, at its next tick.
	written := time.UnixMilli(cmd.EndMS + 501).Add(timelineSettle + 2*timelineTick)
	for time.Now().Before(written) {
		if actions, _ := actionsAfter(t, db, base); slices.ContainsFunc(actions, func(a storedAction) bool {
			return slices.Contains(a.paths, "a.txt")
		}) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(release)

	actions := waitAction(t, db, base, "b.txt")
	if len(actions) != 1 || actions[0].kind != store.ActionTerminalCommand ||
		!slices.Equal(actions[0].paths, []string{"a.txt", "b.txt"}) {
		t.Errorf("actions = %+v, want one terminal_command with a.txt and b.txt", actions)
	}
}

// TestTimelineWriterLateRename (issue #167): the same for a rename that
// capture takes late. Its version has the time the rename was received,
// and the writer waits for it, so mv of many files under load is one
// action.
func TestTimelineWriterLateRename(t *testing.T) {
	fastStatus(t)
	r := testRegistry(t, rootExt4)
	held, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if w.Kind != capture.WorkRename || w.Path != "b2.txt" {
			return
		}
		once.Do(func() { close(held) })
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	root := realTemp(t)
	writeFile(t, filepath.Join(root, "a.txt"), "a")
	writeFile(t, filepath.Join(root, "b.txt"), "b")
	id := register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	db := openDB(t, r, id)
	waitAction(t, db, 0, "b.txt") // the initial ingest

	base := lastActionID(t, db)
	cmd := proto.TerminalCommandEvent{ID: "w1.1", Line: "mv a.txt a2.txt; mv b.txt b2.txt", Cwd: ".", StartMS: time.Now().UnixMilli()}
	ingest(t, r, root, proto.EventsIngestParams{Commands: []proto.TerminalCommandEvent{cmd}})
	for _, n := range []string{"a", "b"} {
		if err := os.Rename(filepath.Join(root, n+".txt"), filepath.Join(root, n+"2.txt")); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-held: // the rename of b.txt was received
	case <-time.After(captureTimeout):
		t.Fatal("the rename of b.txt was never taken")
	}
	cmd.EndMS = time.Now().UnixMilli()
	ingest(t, r, root, proto.EventsIngestParams{Commands: []proto.TerminalCommandEvent{cmd}})

	// Held until the writer has written the command with a.txt alone, or
	// would have (TestTimelineWriterLateTombstone).
	written := time.UnixMilli(cmd.EndMS + 501).Add(timelineSettle + 2*timelineTick)
	for time.Now().Before(written) {
		if actions, _ := actionsAfter(t, db, base); slices.ContainsFunc(actions, func(a storedAction) bool {
			return slices.Contains(a.paths, "a2.txt")
		}) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(release)

	actions := waitAction(t, db, base, "b.txt")
	want := []string{"a.txt", "a2.txt", "b.txt", "b2.txt"}
	if len(actions) != 1 || actions[0].kind != store.ActionTerminalCommand ||
		!slices.Equal(actions[0].paths, want) {
		t.Errorf("actions = %+v, want one terminal_command with %v", actions, want)
	}
}
