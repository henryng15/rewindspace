package e2e

// The harness of the scenario suite (T1.8.1, phase 1 section 8.2): a real
// daemon process (cmd/rewindspaced, built once per build tag set, with
// -race when the test is) on temp HOME and XDG folders with a session bus
// that does not answer, driven over its socket with the protocol of the
// extension. Every temp folder comes from os.MkdirTemp(""), so TMPDIR moves
// the workspace and the store (T1.8.9). Pieces copied from
// tests/model/harness_test.go.

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/zeebo/blake3"
	_ "modernc.org/sqlite"

	"github.com/henryng15/rewindspace/internal/daemon"
	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
	"github.com/henryng15/rewindspace/tests/internal/host"
)

// waitLong bounds every wait of the suite for the daemon: long, so that a
// loaded machine or the race detector does not fail a test that would
// pass.
const waitLong = 90 * time.Second

var (
	binMu   sync.Mutex
	binDir  string
	daemons = map[string]string{} // build tags to binary
)

// TestMain removes the daemon binaries that daemonBinary built.
func TestMain(m *testing.M) {
	code := m.Run()
	if binDir != "" {
		os.RemoveAll(binDir)
	}
	os.Exit(code)
}

// daemonBinary builds rewindspaced with the build tags, once, with the race
// detector when this test binary has it.
func daemonBinary(t *testing.T, tags string) string {
	t.Helper()
	binMu.Lock()
	defer binMu.Unlock()
	if bin, ok := daemons[tags]; ok {
		return bin
	}
	if binDir == "" {
		dir, err := os.MkdirTemp("", "rwse2ebin")
		if err != nil {
			t.Fatal(err)
		}
		binDir = dir
	}
	bin := filepath.Join(binDir, "rewindspaced"+strings.ReplaceAll(tags, ",", "-"))
	args := []string{"build", "-o", bin}
	if raceEnabled {
		args = append(args, "-race")
	}
	if tags != "" {
		args = append(args, "-tags", tags)
	}
	cmd := exec.Command("go", append(args, "../../cmd/rewindspaced")...)
	// The test's GOFLAGS (for example -tags failpoint) must not change the
	// default binary.
	cmd.Env = append(os.Environ(), "GOFLAGS=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	daemons[tags] = bin
	return bin
}

// noKeychain makes the store keep its key in keys/master.key, so the
// user's real keychain is never used.
type noKeychain struct{}

func (noKeychain) Get(string, string) (string, error) { return "", errors.New("no keychain") }
func (noKeychain) Set(string, string, string) error   { return errors.New("no keychain") }

// lockedBuffer holds the daemon's stderr: the copy goroutine of exec.Cmd
// writes it while a failing test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureStderr gives cmd, the daemon, a new stderr buffer, e.stderr.
func (e *env) captureStderr(cmd *exec.Cmd) {
	e.stderr = &lockedBuffer{}
	cmd.Stderr = e.stderr
}

// opts changes how newEnv starts the daemon.
type opts struct {
	tags string // build tags of the daemon binary
	// wrap runs the daemon as wrap... <binary>: a command that execs its
	// last argument, such as unshare, so the daemon keeps its pid.
	wrap []string
	env  []string // more environment of the daemon, KEY=value
	// noRegister leaves the env without a workspace.
	noRegister bool
	// dataOutside: the store is not readable from the test (S-12), so no
	// database or key is opened.
	dataOutside bool
	// prepare, when set, runs after the folders are made and before the
	// daemon starts.
	prepare func(*env)
}

// env is one daemon with one registered workspace.
type env struct {
	t      *testing.T
	o      opts
	base   string // holds everything of this env
	root   string // the workspace root
	paths  daemon.Paths
	proc   *exec.Cmd
	stderr *lockedBuffer
	done   chan error
	c      *client // connected after each start
	id     string
	dbh    *sql.DB
	// settleWait bounds barrier and settle instead of waitLong when longer: a
	// test that writes many files raises it (S-18).
	settleWait time.Duration
	// after is the newest action when settle returned: waitAction looks
	// only at newer ones.
	after int64
	idKey *[32]byte // the keyed BLAKE3 key of object ids, once read
}

// newEnv starts a daemon and registers an empty workspace, unless
// o.noRegister. It skips the test when the temp directory is on a
// filesystem registration refuses.
func newEnv(t *testing.T, o opts) *env {
	t.Helper()
	// Short: the socket path must stay below 108 bytes.
	base, err := os.MkdirTemp("", "rwse")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	if base, err = filepath.EvalSymlinks(base); err != nil {
		t.Fatal(err)
	}
	skipRefused(t, base)
	e := &env{t: t, o: o, base: base, root: filepath.Join(base, "ws")}
	e.paths, err = daemon.DefaultPaths(e.getenv)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{e.root, filepath.Join(base, "home"), filepath.Join(base, "data")} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if o.prepare != nil {
		o.prepare(e)
	}
	e.start()
	t.Cleanup(e.stop)
	if !o.noRegister {
		e.register()
	}
	return e
}

// register registers e.root and keeps its workspace id.
func (e *env) register() {
	e.t.Helper()
	var res proto.WorkspaceRegisterResult
	e.must(e.c.call(proto.MethodWorkspaceRegister, proto.WorkspaceRegisterParams{Root: e.root}, &res))
	e.id = res.WorkspaceID
}

// getenv is the daemon's environment: its own XDG folders, and a session
// bus that does not exist, so the key goes to keys/master.key.
func (e *env) getenv(key string) string {
	switch key {
	case "HOME":
		return filepath.Join(e.base, "home")
	case "XDG_RUNTIME_DIR":
		return filepath.Join(e.base, "run")
	case "XDG_STATE_HOME":
		return filepath.Join(e.base, "state")
	case "XDG_DATA_HOME":
		return filepath.Join(e.base, "data")
	case "DBUS_SESSION_BUS_ADDRESS":
		return "unix:path=" + filepath.Join(e.base, "no-bus")
	}
	return ""
}

// skipRefused skips the test when dir is on a filesystem that
// registration refuses (issue #48).
func skipRefused(t *testing.T, dir string) {
	t.Helper()
	list, err := host.Mounts()
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := mounts.For(list, dir); !ok || m.Class().Refused() {
		t.Skipf("skipped: the temp directory %s is on %q, which registration refuses; set TMPDIR to a folder on a supported filesystem", dir, m.Type)
	}
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

// start runs the daemon, waits for its socket and connects e.c.
func (e *env) start() {
	e.t.Helper()
	if err := os.MkdirAll(filepath.Join(e.base, "run"), 0o700); err != nil {
		e.t.Fatal(err)
	}
	argv := append(append([]string{}, e.o.wrap...), daemonBinary(e.t, e.o.tags))
	cmd := exec.Command(argv[0], argv[1:]...)
	// The daemon dies with the test process, also when it is killed.
	host.DieWithParent(cmd)
	cmd.Env = os.Environ()
	for _, k := range []string{"HOME", "XDG_RUNTIME_DIR", "XDG_STATE_HOME", "XDG_DATA_HOME", "DBUS_SESSION_BUS_ADDRESS"} {
		cmd.Env = append(cmd.Env, k+"="+e.getenv(k))
	}
	cmd.Env = append(cmd.Env, e.o.env...)
	e.captureStderr(cmd)
	if err := cmd.Start(); err != nil {
		e.t.Fatalf("start the daemon: %v", err)
	}
	e.proc, e.done = cmd, make(chan error, 1)
	go func() { e.done <- cmd.Wait() }()
	deadline := time.Now().Add(30 * time.Second)
	for {
		c, err := dial(e.sock())
		if err == nil {
			e.c = c
			return
		}
		select {
		case err := <-e.done:
			e.proc = nil
			e.t.Fatalf("daemon ended before it was ready: %v\n%s", err, e.stderr)
		default:
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("daemon not ready after 30 s: %v\n%s", err, e.stderr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// end sends sig to the daemon and waits for it to exit. It reports a data
// race the daemon found, and, unless the daemon was killed, an exit that
// is not clean.
func (e *env) end(sig syscall.Signal) {
	e.t.Helper()
	if e.c != nil {
		e.c.close()
		e.c = nil
	}
	if e.proc == nil {
		return
	}
	e.proc.Process.Signal(sig)
	e.wait(sig)
}

// wait waits for the daemon to exit after sig, sent by the test or by a
// failpoint.
func (e *env) wait(sig syscall.Signal) {
	e.t.Helper()
	var err error
	select {
	case err = <-e.done:
	case <-time.After(time.Minute):
		e.proc.Process.Kill()
		<-e.done
		e.proc = nil
		e.t.Fatalf("daemon still running 1 min after %v\n%s", sig, e.stderr)
		return
	}
	e.proc = nil
	if strings.Contains(e.stderr.String(), "WARNING: DATA RACE") {
		e.t.Fatalf("the daemon found a data race:\n%s", e.stderr)
	}
	if sig != syscall.SIGKILL && err != nil {
		e.t.Fatalf("daemon exited with %v after %v:\n%s", err, sig, e.stderr)
	}
}

// stop ends the daemon cleanly.
func (e *env) stop() {
	if e.dbh != nil {
		e.dbh.Close()
		e.dbh = nil
	}
	e.end(syscall.SIGTERM)
}

func (e *env) sock() string { return filepath.Join(e.paths.StateDir, daemon.SocketName) }

// client is one connection that opened with daemon.hello: it sends
// requests and keeps every notification the daemon sends.
type client struct {
	conn    net.Conn
	writeMu sync.Mutex
	nextID  atomic.Int64

	mu      sync.Mutex
	pending map[int64]chan reply
	notes   []note
	changed chan struct{} // closed and replaced when a note arrives
	err     error         // the read error that ended the connection
}

// note is a notification and when it arrived.
type note struct {
	method string
	params json.RawMessage
	at     time.Time
}

type reply struct {
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// rpcError is an error reply.
type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("error %d %s %s", e.Code, e.Message, e.Data)
}

// dial connects to the daemon and opens the connection with daemon.hello.
func dial(sock string) (*client, error) {
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return nil, err
	}
	c := &client{conn: conn, pending: map[int64]chan reply{}, changed: make(chan struct{})}
	go c.read()
	var hello proto.HelloResult
	if err := c.call(proto.MethodHello, proto.HelloParams{Client: "e2e", ClientVersion: "0", Protocol: proto.ProtocolVersion}, &hello); err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

func (c *client) close() { c.conn.Close() }

// read hands each reply to its call and keeps each notification.
func (c *client) read() {
	r := bufio.NewReaderSize(c.conn, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			c.mu.Lock()
			c.err = err
			for id, ch := range c.pending {
				close(ch)
				delete(c.pending, id)
			}
			close(c.changed)
			c.changed = nil
			c.mu.Unlock()
			return
		}
		var m struct {
			ID     *int64          `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			reply
		}
		if json.Unmarshal(line, &m) != nil {
			continue
		}
		c.mu.Lock()
		if m.ID == nil && m.Method != "" {
			c.notes = append(c.notes, note{m.Method, m.Params, time.Now()})
			close(c.changed)
			c.changed = make(chan struct{})
		} else if m.ID != nil {
			if ch, ok := c.pending[*m.ID]; ok {
				ch <- m.reply
				delete(c.pending, *m.ID)
			}
		}
		c.mu.Unlock()
	}
}

// call sends one request and decodes its result; an error reply is an
// *rpcError.
func (c *client) call(method string, params, result any) error {
	return c.callWithin(waitLong+time.Minute, method, params, result)
}

// callWithin is call with the reply awaited for at most d.
func (c *client) callWithin(d time.Duration, method string, params, result any) error {
	id := c.nextID.Add(1)
	ch := make(chan reply, 1)
	c.mu.Lock()
	if c.changed == nil {
		c.mu.Unlock()
		return fmt.Errorf("%s: connection closed: %v", method, c.err)
	}
	c.pending[id] = ch
	c.mu.Unlock()
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	_, err = c.conn.Write(append(b, '\n'))
	c.writeMu.Unlock()
	if err != nil {
		return err
	}
	select {
	case r, ok := <-ch:
		if !ok {
			return fmt.Errorf("%s: connection closed: %v", method, c.err)
		}
		if r.Error != nil {
			return fmt.Errorf("%s: %w", method, r.Error)
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(r.Result, result)
	case <-time.After(d):
		return fmt.Errorf("%s: no reply", method)
	}
}

// waitNote returns the first notification of method, in arrival order,
// whose params match, waiting at most d.
func (c *client) waitNote(t *testing.T, d time.Duration, method string, match func(json.RawMessage) bool) note {
	t.Helper()
	deadline := time.After(d)
	seen := 0
	for {
		c.mu.Lock()
		notes, changed := c.notes, c.changed
		c.mu.Unlock()
		for ; seen < len(notes); seen++ {
			if n := notes[seen]; n.method == method && match(n.params) {
				return n
			}
		}
		if changed == nil {
			t.Fatalf("connection closed while waiting for %s: %v", method, c.err)
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatalf("no matching %s within %v", method, d)
		}
	}
}

// notesOf returns the notifications of method so far.
func (c *client) notesOf(method string) []note {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []note
	for _, n := range c.notes {
		if n.method == method {
			out = append(out, n)
		}
	}
	return out
}

// call calls method on the env's connection, failing the test on an error.
func (e *env) call(method string, params, result any) {
	e.t.Helper()
	if err := e.c.call(method, params, result); err != nil {
		e.t.Fatal(err)
	}
}

// barrier runs checkpoint.barrier and fails unless barrier_ok.
func (e *env) barrier() proto.CheckpointBarrierResult {
	e.t.Helper()
	var res proto.CheckpointBarrierResult
	d := max(waitLong, e.settleWait)
	if err := e.c.callWithin(d+time.Minute, proto.MethodCheckpointBarrier, proto.CheckpointBarrierParams{
		WorkspaceID: e.id, TimeoutMS: d.Milliseconds(),
	}, &res); err != nil {
		e.t.Fatal(err)
	}
	if !res.BarrierOK {
		e.t.Fatalf("barrier not ok: %+v\n%s", res, e.stderr)
	}
	return res
}

// status returns workspace.status.
func (e *env) status() proto.WorkspaceStatusResult {
	e.t.Helper()
	var st proto.WorkspaceStatusResult
	e.call(proto.MethodWorkspaceStatus, proto.WorkspaceStatusParams{WorkspaceID: e.id}, &st)
	return st
}

// waitStatus polls workspace.status until ok holds.
func (e *env) waitStatus(what string, ok func(proto.WorkspaceStatusResult) bool) proto.WorkspaceStatusResult {
	e.t.Helper()
	var st proto.WorkspaceStatusResult
	until(e.t, what, func() bool {
		st = e.status()
		return ok(st)
	}, func() string { return fmt.Sprintf("last status %+v", st) })
	return st
}

// hasCause says whether st names cause.
func hasCause(st proto.WorkspaceStatusResult, cause string) bool {
	for _, r := range st.Reasons {
		if r.Cause == cause {
			return true
		}
	}
	return false
}

// report returns workspace.report.
func (e *env) report() proto.WorkspaceReportResult {
	e.t.Helper()
	var r proto.WorkspaceReportResult
	e.call(proto.MethodWorkspaceReport, proto.WorkspaceReportParams{WorkspaceID: e.id}, &r)
	return r
}

// setting sets one setting of the workspace.
func (e *env) setting(key string, value any) {
	e.t.Helper()
	b, err := json.Marshal(value)
	e.must(err)
	e.call(proto.MethodSettingsSet, proto.SettingsSetParams{WorkspaceID: e.id, Key: key, Value: b}, nil)
}

// timeline returns the newest actions, newest first.
func (e *env) timeline() []proto.TimelineAction {
	e.t.Helper()
	var res proto.TimelineListResult
	e.call(proto.MethodTimelineList, proto.TimelineListParams{WorkspaceID: e.id, Limit: proto.TimelineMaxLimit}, &res)
	return res.Actions
}

// waitAction polls the Timeline until an action newer than the last
// settle matches, and returns it.
func (e *env) waitAction(what string, match func(proto.TimelineAction) bool) proto.TimelineAction {
	e.t.Helper()
	var found proto.TimelineAction
	var last []proto.TimelineAction
	until(e.t, what, func() bool {
		last = e.timeline()
		for _, a := range last {
			if a.ActionID > e.after && match(a) {
				found = a
				return true
			}
		}
		return false
	}, func() string { return fmt.Sprintf("timeline %+v", last) })
	return found
}

// action returns action.get of id.
func (e *env) action(id int64) proto.ActionGetResult {
	e.t.Helper()
	var res proto.ActionGetResult
	e.call(proto.MethodActionGet, proto.ActionGetParams{WorkspaceID: e.id, ActionID: id}, &res)
	return res
}

// settle waits until every change so far is stored (a barrier) and every
// version is in a written action, so the next change starts an action of
// its own.
func (e *env) settle() {
	e.t.Helper()
	e.barrier()
	var n int64
	untilWithin(e.t, max(waitLong, e.settleWait), "every version in a written action", func() bool {
		n = e.queryInt(`SELECT count(*) FROM versions WHERE action_id IS NULL`)
		return n == 0
	}, func() string { return fmt.Sprintf("%d versions in no action", n) })
	for _, a := range e.timeline() {
		e.after = max(e.after, a.ActionID)
	}
}

// command sends the start of a terminal command run in the root, runs f,
// then sends its end, as the extension does for a VS Code terminal.
func (e *env) command(id, line string, f func()) (ended time.Time) {
	e.t.Helper()
	cmd := proto.TerminalCommandEvent{ID: id, Line: line, Cwd: ".", StartMS: time.Now().UnixMilli()}
	e.call(proto.MethodEventsIngest, proto.EventsIngestParams{Root: e.root, Commands: []proto.TerminalCommandEvent{cmd}}, nil)
	f()
	ended = time.Now()
	cmd.EndMS = ended.UnixMilli()
	exit := int64(0)
	cmd.ExitCode = &exit
	e.call(proto.MethodEventsIngest, proto.EventsIngestParams{Root: e.root, Commands: []proto.TerminalCommandEvent{cmd}}, nil)
	return ended
}

// plan asks for a restore plan.
func (e *env) plan(p proto.RestorePlanParams) proto.RestorePlanResult {
	e.t.Helper()
	p.WorkspaceID = e.id
	var res proto.RestorePlanResult
	e.call(proto.MethodRestorePlan, p, &res)
	return res
}

// apply applies a plan with the skip policy and waits for the end of the
// restore; it returns the last progress.
func (e *env) apply(plan string) proto.RestoreProgressParams {
	e.t.Helper()
	var res proto.RestoreApplyResult
	e.call(proto.MethodRestoreApply, proto.RestoreApplyParams{PlanID: plan, ConflictPolicy: "skip"}, &res)
	return e.restoreEnd(res.RestoreID)
}

// restoreEnd waits for the restore.progress that ends restore id.
func (e *env) restoreEnd(id int64) proto.RestoreProgressParams {
	e.t.Helper()
	var end proto.RestoreProgressParams
	e.c.waitNote(e.t, waitLong, proto.NotifyRestoreProgress, func(b json.RawMessage) bool {
		var p proto.RestoreProgressParams
		if json.Unmarshal(b, &p) != nil || p.RestoreID != id || p.State == proto.RestoreApplying {
			return false
		}
		end = p
		return true
	})
	return end
}

// undo plans the undo of action id, applies it and wants it committed. It
// returns the time from the plan request to the end of the restore.
func (e *env) undo(id int64) (proto.RestorePlanResult, proto.RestoreProgressParams, time.Duration) {
	e.t.Helper()
	// The plan expects the newest stored state on disk.
	e.barrier()
	began := time.Now()
	plan := e.plan(proto.RestorePlanParams{Kind: proto.RestoreKindActionUndo, ActionID: id})
	end := e.apply(plan.PlanID)
	took := time.Since(began)
	if end.State != proto.RestoreCommitted {
		e.t.Fatalf("undo of action %d ended %+v", id, end)
	}
	return plan, end, took
}

// history returns the versions of rel, newest first (at most 500).
func (e *env) history(rel string) proto.FileHistoryResult {
	e.t.Helper()
	var res proto.FileHistoryResult
	e.call(proto.MethodFileHistory, proto.FileHistoryParams{WorkspaceID: e.id, Path: rel, Limit: proto.FileHistoryMaxLimit}, &res)
	return res
}

// readVersion reads the whole content of a version with object.read.
func (e *env) readVersion(id int64) []byte {
	e.t.Helper()
	var out []byte
	for {
		var res proto.ObjectReadResult
		e.call(proto.MethodObjectRead, proto.ObjectReadParams{WorkspaceID: e.id, VersionID: id, Offset: int64(len(out)), Length: proto.ObjectReadInlineMax}, &res)
		switch {
		case res.DataB64 != nil:
			b, err := base64.StdEncoding.DecodeString(*res.DataB64)
			e.must(err)
			out = append(out, b...)
		case res.TempPath != "":
			b, err := os.ReadFile(res.TempPath)
			e.must(err)
			os.Remove(res.TempPath)
			out = append(out, b...)
		}
		if res.EOF {
			return out
		}
	}
}

// db opens the workspace database read-only, again after a restart.
func (e *env) db() *sql.DB {
	e.t.Helper()
	if e.o.dataOutside {
		e.t.Fatal("the store is not readable from the test")
	}
	if e.dbh == nil {
		path := filepath.Join(e.paths.DataDir, "workspaces", e.id, store.MetaFileName)
		db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(10000)")
		e.must(err)
		e.dbh = db
	}
	return e.dbh
}

// queryInt runs a query of one integer on the workspace database.
func (e *env) queryInt(q string, args ...any) int64 {
	e.t.Helper()
	var n int64
	if err := e.db().QueryRow(q, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
	return n
}

// until polls cond every 50 ms until it holds, for at most waitLong.
func until(t *testing.T, what string, cond func() bool, last func() string) {
	t.Helper()
	untilWithin(t, waitLong, what, cond, last)
}

// untilWithin is until for at most d.
func untilWithin(t *testing.T, d time.Duration, what string, cond func() bool, last func() string) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s: %s", d, what, last())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// path is the absolute path of the workspace path rel.
func (e *env) path(rel string) string { return filepath.Join(e.root, filepath.FromSlash(rel)) }

// write writes the workspace file rel, making its folders.
func (e *env) write(rel string, data []byte) {
	e.t.Helper()
	p := e.path(rel)
	e.must(os.MkdirAll(filepath.Dir(p), 0o755))
	e.must(os.WriteFile(p, data, 0o644))
}

// read reads the workspace file rel; nil when it is missing.
func (e *env) read(rel string) []byte {
	e.t.Helper()
	b, err := os.ReadFile(e.path(rel))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	e.must(err)
	return b
}

// run runs a command in the workspace with a temp HOME and no Git config
// of the user, and returns its output.
func (e *env) run(name string, args ...string) string {
	e.t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = e.root
	cmd.Env = append(os.Environ(),
		"HOME="+filepath.Join(e.base, "home"),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=e2e", "GIT_AUTHOR_EMAIL=e2e@example.invalid",
		"GIT_COMMITTER_NAME=e2e", "GIT_COMMITTER_EMAIL=e2e@example.invalid",
		"LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		e.t.Fatalf("%s %q: %v\n%s", name, args, err, out)
	}
	return string(out)
}

// content is the deterministic content of file i of a set named tag.
func content(tag string, i int) []byte {
	return []byte(fmt.Sprintf("%s file %d\n%s\n", tag, i, strings.Repeat(fmt.Sprintf("%s-%d ", tag, i), 1+i%97)))
}

// random returns n pseudo-random, incompressible bytes from seed.
func random(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	b := make([]byte, n)
	for i := 0; i+8 <= n; i += 8 {
		v := r.Uint64()
		for j := range 8 {
			b[i+j] = byte(v >> (8 * j))
		}
	}
	return b
}

// lookPath skips the test when a tool it needs is missing.
func lookPath(t *testing.T, name string) {
	t.Helper()
	if _, err := exec.LookPath(name); err != nil {
		t.Skipf("skipped: %s is not installed", name)
	}
}

// objectID is the object id of content b: the keyed BLAKE3 hash of the
// plaintext (spec section 3), with the store's key.
func (e *env) objectID(b []byte) []byte {
	e.t.Helper()
	if e.idKey == nil {
		storeID, reason, err := daemon.CheckStore(e.paths.DataDir)
		if err != nil || storeID == "" {
			e.t.Fatalf("store id: %q %q %v", storeID, reason, err)
		}
		master, _, err := store.OpenMasterKey(e.paths.DataDir, storeID, noKeychain{})
		e.must(err)
		k := store.DeriveKeys(master).ObjectID
		e.idKey = &k
	}
	h, err := blake3.NewKeyed(e.idKey[:])
	e.must(err)
	h.Write(b)
	return h.Sum(nil)
}

// latestObjects returns the object id of the latest version of every
// stored path under the folder dir, keyed by path; nil for a tombstone or
// a missed marker.
func (e *env) latestObjects(dir string) map[string][]byte {
	e.t.Helper()
	rows, err := e.db().Query(`SELECT p.rel_path, v.object_id FROM paths p JOIN versions v ON v.path_id = p.id
		WHERE p.rel_path GLOB ? AND v.seq = (SELECT max(seq) FROM versions WHERE path_id = p.id)`, dir+"/*")
	e.must(err)
	defer rows.Close()
	out := map[string][]byte{}
	for rows.Next() {
		var rel string
		var id []byte
		e.must(rows.Scan(&rel, &id))
		out[rel] = id
	}
	e.must(rows.Err())
	return out
}

// The daemon's stderr, as start sets it up, can be read by a Fatalf of a
// failing test while the copy goroutine of exec.Cmd still writes it (the
// data race the race detector found in S-18 on CI). Run it with -race.
func TestStderrReadWhileWritten(t *testing.T) {
	e := &env{t: t}
	cmd := exec.Command("sh", "-c", `i=0; while [ $i -lt 2000 ]; do echo line >&2; i=$((i+1)); done`)
	e.captureStderr(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for reading := true; reading; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			reading = false
		default:
			_ = e.stderr.String() // as Fatalf reads it
		}
	}
	if got := strings.Count(e.stderr.String(), "line\n"); got != 2000 {
		t.Fatalf("stderr holds %d lines, want 2000", got)
	}
}
