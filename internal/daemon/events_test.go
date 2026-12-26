package daemon

// Tests of events.ingest (T1.3.1).

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// fakeToken looks like a GitHub token; joined, so no scanner reads it as one.
var fakeToken = "ghp_" + strings.Repeat("FAKE1", 8)

// loggedWorkspace is a protected workspace whose daemon logs at debug level
// into the returned buffer.
func loggedWorkspace(t *testing.T) (r *registry, id, root string, log *lockedBuffer) {
	t.Helper()
	fastStatus(t)
	r = testRegistry(t, rootExt4)
	log = &lockedBuffer{}
	r.log = slog.New(slog.NewJSONHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	root = realTemp(t)
	writeFile(t, filepath.Join(root, "seed"), "seed")
	id = register(t, r, root, false)
	waitStatus(t, r, id, inState(proto.StateProtected))
	return r, id, root, log
}

// storedEvents reads the events rows of workspace id back, opening each
// payload with the cipher derived from the store's master key as
// architecture section 4.2 says.
func storedEvents(t *testing.T, r *registry, id string) []store.Event {
	t.Helper()
	storeID, _, err := CheckStore(r.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	master, _, err := store.OpenMasterKey(r.dataDir, storeID, r.kc)
	if err != nil {
		t.Fatal(err)
	}
	var ws [16]byte
	if _, err := hex.Decode(ws[:], []byte(id)); err != nil {
		t.Fatal(err)
	}
	c, err := store.NewPayloadCipher(store.DeriveKeys(master).Payload, ws)
	if err != nil {
		t.Fatal(err)
	}
	m, err := store.OpenExistingMeta(context.Background(), filepath.Join(r.dataDir, workspacesDir, id))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	evs, err := m.Events(context.Background(), c, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

// socketClient serves r on a real Unix socket and returns a connection
// that has said hello.
func socketClient(t *testing.T, r *registry) (call func(method string, params any) (json.RawMessage, *rpcError)) {
	t.Helper()
	dir, err := os.MkdirTemp("", "rwsev")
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
	t.Cleanup(func() {
		conn.Close()
		cancel()
		<-done
	})
	rd := bufio.NewReader(conn)
	id := 0
	call = func(method string, params any) (json.RawMessage, *rpcError) {
		t.Helper()
		id++
		line, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := conn.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
		for {
			reply, err := rd.ReadBytes('\n')
			if err != nil {
				t.Fatal(err)
			}
			var resp struct {
				ID     *int            `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *rpcError       `json:"error"`
			}
			if err := json.Unmarshal(reply, &resp); err != nil {
				t.Fatalf("reply %s: %v", reply, err)
			}
			if resp.ID == nil { // a notification
				continue
			}
			return resp.Result, resp.Error
		}
	}
	if _, rerr := call(proto.MethodHello, proto.HelloParams{Client: "test", ClientVersion: "0", Protocol: proto.ProtocolVersion}); rerr != nil {
		t.Fatalf("hello: %+v", rerr)
	}
	return call
}

func ptr[T any](v T) *T { return &v }

// Each source sent over the socket is stored as one events row with the
// workspace sequence, and its payload reads back decrypted. The command
// line reaches neither the log nor the database in plain text.
func TestEventsIngestOverSocket(t *testing.T) {
	r, id, root, log := loggedWorkspace(t)
	call := socketClient(t, r)
	// A root given through a symlink is resolved as workspace.register
	// resolves it.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}

	// An empty call stores nothing.
	if res, rerr := call(proto.MethodEventsIngest, proto.EventsIngestParams{Root: link}); rerr != nil || string(res) != "{}" {
		t.Fatalf("empty events.ingest = %s, %+v", res, rerr)
	}
	if evs := storedEvents(t, r, id); len(evs) != 0 {
		t.Fatalf("an empty call stored %+v", evs)
	}

	seqBefore := captureOf(r, id).seq.Load()
	base := time.Now().UnixMilli() - 10_000
	line := "gh auth login --with-token " + fakeToken
	commit := strings.Repeat("3f2a9c4e", 5)
	params := proto.EventsIngestParams{
		Root:  link,
		Saves: []proto.EditorSaveEvent{{AtMS: base, Path: "src/main.go"}},
		Commands: []proto.TerminalCommandEvent{
			{ID: "w1-1", Line: line, Cwd: "src", StartMS: base + 1000},
			{ID: "w1-1", Line: line, Cwd: "src", StartMS: base + 1000, EndMS: base + 1500, ExitCode: ptr[int64](2)},
		},
		Git:     []proto.GitStateEvent{{AtMS: base + 2000, Repo: ".", Branch: "fix", Commit: commit}},
		Dropped: 3,
	}
	if res, rerr := call(proto.MethodEventsIngest, params); rerr != nil || string(res) != "{}" {
		t.Fatalf("events.ingest = %s, %+v", res, rerr)
	}

	got := storedEvents(t, r, id)
	want := []store.Event{
		{Source: store.SourceEditor, AtMS: base, Data: store.EventData{Path: "src/main.go"}},
		{Source: store.SourceTerminal, AtMS: base + 1000, Data: store.EventData{CommandID: "w1-1", Line: line, Cwd: "src", StartMS: base + 1000}},
		{Source: store.SourceTerminal, AtMS: base + 1500, Data: store.EventData{CommandID: "w1-1", Line: line, Cwd: "src",
			StartMS: base + 1000, EndMS: base + 1500, ExitCode: ptr[int64](2)}},
		{Source: store.SourceGit, AtMS: base + 2000, Data: store.EventData{Repo: ".", Branch: "fix", Commit: commit}},
	}
	if len(got) != len(want) {
		t.Fatalf("stored %d events, want %d: %+v", len(got), len(want), got)
	}
	last := seqBefore
	for i := range got {
		if got[i].Seq <= last {
			t.Errorf("event %d: seq %d, want more than %d", i, got[i].Seq, last)
		}
		last = got[i].Seq
		want[i].ID, want[i].Seq = got[i].ID, got[i].Seq
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stored events:\n got %+v\nwant %+v", got, want)
	}
	// The workspace sequence goes on after the events.
	if next := captureOf(r, id).seq.Load(); next < last {
		t.Errorf("capture seq %d after events up to %d", next, last)
	}

	// The extension's drop count is logged, the command line is not.
	logged := log.String()
	if strings.Contains(logged, fakeToken) || strings.Contains(logged, "gh auth") {
		t.Errorf("the daemon log holds the command line:\n%s", logged)
	}
	if !strings.Contains(logged, `"dropped":3`) {
		t.Errorf("the daemon log does not say the extension dropped 3 events:\n%s", logged)
	}
	for _, f := range []string{store.MetaFileName, store.MetaFileName + "-wal"} {
		b, err := os.ReadFile(filepath.Join(r.dataDir, workspacesDir, id, f))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(fakeToken)) {
			t.Errorf("%s holds the command line in plain text", f)
		}
	}
}

// A call that breaks any rule is refused whole with -32602 and stores
// nothing; its error names no command line.
func TestEventsIngestInvalidParams(t *testing.T) {
	r, id, root, log := loggedWorkspace(t)
	s := newServer("test", r.log, r)
	now := time.Now().UnixMilli()
	other := realTemp(t)
	save := func(path string, at int64) proto.EventsIngestParams {
		return proto.EventsIngestParams{Root: root, Saves: []proto.EditorSaveEvent{{AtMS: at, Path: path}}}
	}
	cmd := func(c proto.TerminalCommandEvent) proto.EventsIngestParams {
		return proto.EventsIngestParams{Root: root, Commands: []proto.TerminalCommandEvent{c}}
	}
	okCmd := proto.TerminalCommandEvent{ID: "w-1", Line: "make " + fakeToken, Cwd: ".", StartMS: now - 2000}
	withCmd := func(f func(*proto.TerminalCommandEvent)) proto.EventsIngestParams {
		c := okCmd
		f(&c)
		return cmd(c)
	}
	git := func(g proto.GitStateEvent) proto.EventsIngestParams {
		return proto.EventsIngestParams{Root: root, Git: []proto.GitStateEvent{g}}
	}
	okGit := proto.GitStateEvent{AtMS: now - 1000, Repo: ".", Branch: "main", Commit: strings.Repeat("a", 40)}
	withGit := func(f func(*proto.GitStateEvent)) proto.EventsIngestParams {
		g := okGit
		f(&g)
		return git(g)
	}
	many := proto.EventsIngestParams{Root: root}
	for range proto.EventsMaxPerCall + 1 {
		many.Saves = append(many.Saves, proto.EditorSaveEvent{AtMS: now, Path: "a"})
	}
	mixed := proto.EventsIngestParams{Root: root, Saves: many.Saves[:proto.EventsMaxPerCall], Commands: []proto.TerminalCommandEvent{okCmd}}

	tests := []struct {
		name   string
		params any
	}{
		{"no root", proto.EventsIngestParams{Saves: save("a", now).Saves}},
		{"relative root", proto.EventsIngestParams{Root: "app", Saves: save("a", now).Saves}},
		{"missing root", proto.EventsIngestParams{Root: filepath.Join(other, "gone"), Saves: save("a", now).Saves}},
		{"root not protected", proto.EventsIngestParams{Root: other, Saves: save("a", now).Saves}},
		{"too many events", many},
		{"too many events across lists", mixed},
		{"negative dropped", proto.EventsIngestParams{Root: root, Dropped: -1}},
		{"save: empty path", save("", now)},
		{"save: the root", save(".", now)},
		{"save: absolute path", save("/etc/passwd", now)},
		{"save: dot dot", save("../x", now)},
		{"save: dot dot alone", save("..", now)},
		{"save: dot dot inside", save("a/../b", now)},
		{"save: double slash", save("a//b", now)},
		{"save: trailing slash", save("a/", now)},
		{"save: dot segment", save("./a", now)},
		{"save: NUL", save("a\x00b", now)},
		{"save: path too long", save(strings.Repeat("a", proto.EventsMaxPathBytes+1), now)},
		{"save: no time", save("a", 0)},
		{"save: negative time", save("a", -5)},
		{"command: no id", withCmd(func(c *proto.TerminalCommandEvent) { c.ID = "" })},
		{"command: id too long", withCmd(func(c *proto.TerminalCommandEvent) { c.ID = strings.Repeat("a", proto.EventsMaxIDBytes+1) })},
		{"command: id with a space", withCmd(func(c *proto.TerminalCommandEvent) { c.ID = "a b" })},
		{"command: line too long", withCmd(func(c *proto.TerminalCommandEvent) { c.Line = strings.Repeat("x", proto.EventsMaxLineBytes+1) })},
		{"command: absolute cwd", withCmd(func(c *proto.TerminalCommandEvent) { c.Cwd = "/tmp" })},
		{"command: cwd outside", withCmd(func(c *proto.TerminalCommandEvent) { c.Cwd = "../x" })},
		{"command: no start", withCmd(func(c *proto.TerminalCommandEvent) { c.StartMS = 0 })},
		{"command: end before start", withCmd(func(c *proto.TerminalCommandEvent) { c.EndMS = c.StartMS - 1 })},
		{"command: exit code without end", withCmd(func(c *proto.TerminalCommandEvent) { c.ExitCode = ptr[int64](0) })},
		{"git: absolute repo", withGit(func(g *proto.GitStateEvent) { g.Repo = "/srv/repo" })},
		{"git: repo outside", withGit(func(g *proto.GitStateEvent) { g.Repo = ".." })},
		{"git: NUL in branch", withGit(func(g *proto.GitStateEvent) { g.Branch = "a\x00" })},
		{"git: branch too long", withGit(func(g *proto.GitStateEvent) { g.Branch = strings.Repeat("b", proto.EventsMaxBranchBytes+1) })},
		{"git: commit not hex", withGit(func(g *proto.GitStateEvent) { g.Commit = strings.Repeat("z", 40) })},
		{"git: commit upper case", withGit(func(g *proto.GitStateEvent) { g.Commit = strings.Repeat("A", 40) })},
		{"git: commit short", withGit(func(g *proto.GitStateEvent) { g.Commit = strings.Repeat("a", 39) })},
		{"git: no time", withGit(func(g *proto.GitStateEvent) { g.AtMS = 0 })},
		{"wrong type", map[string]any{"root": root, "saves": "a.go"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params, err := json.Marshal(tt.params)
			if err != nil {
				t.Fatal(err)
			}
			reply := s.handle([]byte(`{"jsonrpc":"2.0","id":1,"method":"events.ingest","params":` + string(params) + `}`))
			var resp struct {
				Result json.RawMessage `json:"result"`
				Error  *rpcError       `json:"error"`
			}
			if err := json.Unmarshal(reply, &resp); err != nil {
				t.Fatalf("reply %s: %v", reply, err)
			}
			if resp.Error == nil || resp.Error.Code != proto.CodeInvalidParams {
				t.Fatalf("reply %s, want error %d", reply, proto.CodeInvalidParams)
			}
			if strings.Contains(resp.Error.Message, fakeToken) {
				t.Fatalf("the error message holds the command line: %s", resp.Error.Message)
			}
		})
	}
	if evs := storedEvents(t, r, id); len(evs) != 0 {
		t.Fatalf("refused calls stored %d events: %+v", len(evs), evs)
	}
	if strings.Contains(log.String(), fakeToken) {
		t.Errorf("the daemon log holds a command line:\n%s", log.String())
	}

	// The limits themselves are allowed: a call of EventsMaxPerCall saves
	// and a line of EventsMaxLineBytes.
	edge := proto.EventsIngestParams{Root: root, Saves: many.Saves[:proto.EventsMaxPerCall-1],
		Commands: []proto.TerminalCommandEvent{{ID: strings.Repeat("a", proto.EventsMaxIDBytes), Line: strings.Repeat("x", proto.EventsMaxLineBytes),
			Cwd: strings.Repeat("c", proto.EventsMaxPathBytes), StartMS: now}}}
	if _, rerr := r.ingestEvents(context.Background(), edge); rerr != nil {
		t.Fatalf("a call at the limits: %+v", rerr)
	}
	if evs := storedEvents(t, r, id); len(evs) != proto.EventsMaxPerCall {
		t.Fatalf("a call at the limits stored %d events, want %d", len(evs), proto.EventsMaxPerCall)
	}
}

// Events do not hold workspace content, so a paused workspace still takes
// them: an action taken while paused keeps its command (spec section 7).
func TestEventsIngestWhilePaused(t *testing.T) {
	r, id, root := idle(t)
	pause(t, r, id)
	at := time.Now().UnixMilli()
	if _, rerr := r.ingestEvents(context.Background(), proto.EventsIngestParams{Root: root,
		Commands: []proto.TerminalCommandEvent{{ID: "p-1", Line: "rm -rf data", Cwd: ".", StartMS: at}}}); rerr != nil {
		t.Fatalf("events.ingest while paused: %+v", rerr)
	}
	evs := storedEvents(t, r, id)
	if len(evs) != 1 || evs[0].Data.Line != "rm -rf data" {
		t.Fatalf("stored while paused: %+v", evs)
	}
}

// A time later than the daemon's clock allows, as after the wall clock
// stepped back while the events waited in the extension's queue, is stored
// as the daemon's now instead of refusing the call (review of T1.3.1,
// should-fix 1). A time within the allowance is kept.
func TestEventsIngestFutureTimeClamped(t *testing.T) {
	r, id, root := idle(t)
	before := time.Now().UnixMilli()
	near := before + proto.EventsMaxFutureMS/2
	far := before + 3_600_000
	if _, rerr := r.ingestEvents(context.Background(), proto.EventsIngestParams{Root: root,
		Saves:    []proto.EditorSaveEvent{{AtMS: far, Path: "a"}, {AtMS: near, Path: "b"}},
		Commands: []proto.TerminalCommandEvent{{ID: "c-1", Line: "make", Cwd: ".", StartMS: far, EndMS: far + 1000, ExitCode: ptr[int64](0)}},
		Git:      []proto.GitStateEvent{{AtMS: far, Repo: ".", Branch: "main"}},
	}); rerr != nil {
		t.Fatalf("events.ingest with future times: %+v", rerr)
	}
	after := time.Now().UnixMilli()
	evs := storedEvents(t, r, id)
	if len(evs) != 4 {
		t.Fatalf("stored %d events, want 4: %+v", len(evs), evs)
	}
	// Clamped to the end of the allowance, so a time within it never
	// comes after a clamped one.
	clamped := func(ms int64) bool {
		return ms >= before+proto.EventsMaxFutureMS && ms <= after+proto.EventsMaxFutureMS
	}
	for _, e := range evs {
		switch {
		case e.Data.Path == "b":
			if e.AtMS != near {
				t.Errorf("a time within the allowance: at_ms %d, want %d", e.AtMS, near)
			}
		case e.Source == store.SourceTerminal:
			d := e.Data
			if !clamped(d.StartMS) || !clamped(d.EndMS) || d.EndMS < d.StartMS || e.AtMS != d.EndMS {
				t.Errorf("command: at_ms %d, start %d, end %d; want both in [%d, %d], end not before start", e.AtMS, d.StartMS, d.EndMS,
					before+proto.EventsMaxFutureMS, after+proto.EventsMaxFutureMS)
			}
		default:
			if !clamped(e.AtMS) {
				t.Errorf("%+v: at_ms %d, want it in [%d, %d]", e.Data, e.AtMS, before+proto.EventsMaxFutureMS, after+proto.EventsMaxFutureMS)
			}
		}
	}
}

// The clamp keeps the order of the times of a call: a command that starts
// within the allowance and ends beyond it is stored, not refused for an end
// before its start, and a save and a Git row keep their order (second
// review of T1.3.1).
func TestEventsIngestClampKeepsOrder(t *testing.T) {
	r, id, root := idle(t)
	now := time.Now().UnixMilli()
	start, end := now+45_000, now+90_000
	save, git := now+50_000, now+120_000
	if _, rerr := r.ingestEvents(context.Background(), proto.EventsIngestParams{Root: root,
		Saves:    []proto.EditorSaveEvent{{AtMS: save, Path: "a"}},
		Commands: []proto.TerminalCommandEvent{{ID: "c-1", Line: "make", Cwd: ".", StartMS: start, EndMS: end, ExitCode: ptr[int64](0)}},
		Git:      []proto.GitStateEvent{{AtMS: git, Repo: ".", Branch: "main"}},
	}); rerr != nil {
		t.Fatalf("events.ingest with a command ending past the allowance: %+v", rerr)
	}
	evs := storedEvents(t, r, id)
	if len(evs) != 3 {
		t.Fatalf("stored %d events, want 3: %+v", len(evs), evs)
	}
	// Rows take seq in time order: the command (at its end) and the Git
	// row, both clamped, come after the save.
	if evs[0].Data.Path != "a" || evs[0].AtMS != save {
		t.Errorf("first row %+v, want the save at %d", evs[0], save)
	}
	for _, e := range evs[1:] {
		if e.AtMS < save {
			t.Errorf("%+v: at_ms %d before the save at %d", e.Data, e.AtMS, save)
		}
		if e.Source == store.SourceTerminal && (e.Data.StartMS != start || e.Data.EndMS < e.Data.StartMS) {
			t.Errorf("command: start %d, end %d; want start %d and end not before it", e.Data.StartMS, e.Data.EndMS, start)
		}
	}
}
