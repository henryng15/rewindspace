package model

// The harness of the model-based capture test: a real daemon process
// (cmd/rewindspaced, built once, with -race when the test is), a
// workspace registered over its socket, barriers over the same protocol
// as the extension, and read-only queries of the workspace database. A
// process, so that a crash is a real SIGKILL.

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zeebo/blake3"
	_ "modernc.org/sqlite"

	"github.com/henryng15/rewindspace/internal/daemon"
	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// barrierTimeout is the timeout of each barrier: long, so that a slow
// machine or the race detector does not turn a barrier into a timeout
// gap.
const barrierTimeout = 30 * time.Second

var (
	daemonOnce sync.Once
	daemonBin  string
	daemonErr  error
)

// TestMain removes the daemon binary that daemonBinary built.
func TestMain(m *testing.M) {
	code := m.Run()
	if daemonBin != "" {
		os.RemoveAll(filepath.Dir(daemonBin))
	}
	os.Exit(code)
}

// daemonBinary builds rewindspaced once, with the race detector when this
// test binary has it.
func daemonBinary(t fataler) string {
	t.Helper()
	daemonOnce.Do(func() {
		dir, err := os.MkdirTemp("", "rwsmodel")
		if err != nil {
			daemonErr = err
			return
		}
		daemonBin = filepath.Join(dir, "rewindspaced")
		args := []string{"build", "-o", daemonBin}
		if raceEnabled {
			args = append(args, "-race")
		}
		out, err := exec.Command("go", append(args, "../../cmd/rewindspaced")...).CombinedOutput()
		if err != nil {
			daemonErr = fmt.Errorf("go build: %v\n%s", err, out)
		}
	})
	if daemonErr != nil {
		t.Fatalf("%v", daemonErr)
	}
	return daemonBin
}

// fataler is what the harness needs of a *testing.T or a *rapid.T.
type fataler interface {
	Helper()
	Fatalf(format string, args ...any)
}

// env is one daemon with one registered workspace. root is the workspace
// root and out a folder outside it, for renames into and out of the
// workspace.
type env struct {
	base      string // holds everything of this env; removed by stop
	root, out string
	paths     daemon.Paths
	proc      *exec.Cmd
	stderr    *bytes.Buffer // of the running daemon
	done      chan error
	id        string
	idKey     [32]byte // the keyed BLAKE3 key of object ids
	db        *sql.DB
	sequences int
}

// noKeychain makes the store keep its key in keys/master.key, so the
// user's real keychain is never used.
type noKeychain struct{}

func (noKeychain) Get(string, string) (string, error) { return "", errors.New("no keychain") }
func (noKeychain) Set(string, string, string) error   { return errors.New("no keychain") }

// newEnv starts a daemon and registers an empty workspace. It skips the
// test when the temp directory is on a filesystem registration refuses.
func newEnv(t *testing.T) *env {
	t.Helper()
	// Short: the socket path must stay below 108 bytes.
	base, err := os.MkdirTemp("", "rwsm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	if base, err = filepath.EvalSymlinks(base); err != nil {
		t.Fatal(err)
	}
	skipRefused(t, base)
	e := &env{
		base: base,
		root: filepath.Join(base, "ws"),
		out:  filepath.Join(base, "out"),
	}
	// The daemon resolves these from the environment that start gives it.
	e.paths, err = daemon.DefaultPaths(e.getenv)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{e.root, e.out} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	e.start(t)
	t.Cleanup(func() { e.stop(t) })

	var res proto.WorkspaceRegisterResult
	if err := e.call(proto.MethodWorkspaceRegister, proto.WorkspaceRegisterParams{Root: e.root}, &res); err != nil {
		t.Fatalf("register %s: %v", e.root, err)
	}
	e.id = res.WorkspaceID
	storeID, reason, err := daemon.CheckStore(e.paths.DataDir)
	if err != nil || storeID == "" {
		t.Fatalf("store id: %q %q %v", storeID, reason, err)
	}
	master, _, err := store.OpenMasterKey(e.paths.DataDir, storeID, noKeychain{})
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	e.idKey = store.DeriveKeys(master).ObjectID
	e.openDB(t)
	return e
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

// openDB opens the workspace database read-only, again after a restart.
func (e *env) openDB(t fataler) {
	t.Helper()
	if e.db != nil {
		e.db.Close()
	}
	var err error
	dbPath := filepath.Join(e.paths.DataDir, "workspaces", e.id, store.MetaFileName)
	if e.db, err = sql.Open("sqlite", "file:"+dbPath+"?mode=ro"); err != nil {
		t.Fatalf("%v", err)
	}
}

// skipRefused skips the test when dir is on a filesystem that
// registration refuses (issue #48).
func skipRefused(t *testing.T, dir string) {
	t.Helper()
	f, err := os.Open("/proc/self/mounts")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	list, err := mounts.Parse(f)
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := mounts.For(list, dir); !ok || m.Class().Refused() {
		t.Skipf("model test skipped: the temp directory %s is on %q, which registration refuses; set TMPDIR to an ext4, btrfs or xfs folder", dir, m.Type)
	}
}

// start runs the daemon and waits for its socket.
func (e *env) start(t fataler) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(e.base, "run"), 0o700); err != nil {
		t.Fatalf("%v", err)
	}
	cmd := exec.Command(daemonBinary(t))
	// The daemon dies with the test process, also when it is killed.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	cmd.Env = os.Environ()
	for _, k := range []string{"HOME", "XDG_RUNTIME_DIR", "XDG_STATE_HOME", "XDG_DATA_HOME", "DBUS_SESSION_BUS_ADDRESS"} {
		cmd.Env = append(cmd.Env, k+"="+e.getenv(k))
	}
	e.stderr = &bytes.Buffer{}
	cmd.Stderr = e.stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the daemon: %v", err)
	}
	e.proc, e.done = cmd, make(chan error, 1)
	go func() { e.done <- cmd.Wait() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c, err := net.Dial("unix", e.sock())
		if err == nil {
			c.Close()
			return
		}
		select {
		case err := <-e.done:
			e.proc = nil
			t.Fatalf("daemon ended before it was ready: %v\n%s", err, e.stderr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon not ready after 10 s: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// end sends sig to the daemon and waits for it to exit. It reports a
// data race the daemon found, and, unless the daemon was killed, an exit
// that is not clean.
func (e *env) end(t fataler, sig syscall.Signal) {
	t.Helper()
	if e.proc == nil {
		return
	}
	e.proc.Process.Signal(sig)
	var err error
	select {
	case err = <-e.done:
	case <-time.After(time.Minute):
		e.proc.Process.Kill()
		<-e.done
		e.proc = nil
		t.Fatalf("daemon still running 1 min after %v", sig)
		return
	}
	e.proc = nil
	if strings.Contains(e.stderr.String(), "WARNING: DATA RACE") {
		t.Fatalf("the daemon found a data race:\n%s", e.stderr)
	}
	if sig != syscall.SIGKILL && err != nil {
		t.Fatalf("daemon exited with %v after %v:\n%s", err, sig, e.stderr)
	}
}

// crash kills the daemon with SIGKILL, so nothing in flight is finished,
// and starts it again.
func (e *env) crash(t fataler) {
	t.Helper()
	e.end(t, syscall.SIGKILL)
	e.start(t)
	e.openDB(t)
}

// stop ends the daemon cleanly and removes everything of the env.
func (e *env) stop(t fataler) {
	t.Helper()
	if e.db != nil {
		e.db.Close()
		e.db = nil
	}
	e.end(t, syscall.SIGTERM)
	os.RemoveAll(e.base)
}

func (e *env) sock() string { return filepath.Join(e.paths.StateDir, daemon.SocketName) }

// call sends one request on a new connection and decodes its result.
func (e *env) call(method string, params, result any) error {
	c, err := net.Dial("unix", e.sock())
	if err != nil {
		return err
	}
	defer c.Close()
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return err
	}
	c.SetDeadline(time.Now().Add(barrierTimeout + time.Minute))
	if _, err := c.Write(append(b, '\n')); err != nil {
		return err
	}
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		return err
	}
	var reply struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int             `json:"code"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(line, &reply); err != nil {
		return fmt.Errorf("reply %q: %w", line, err)
	}
	if reply.Error != nil {
		return fmt.Errorf("%s: error %d %s %s", method, reply.Error.Code, reply.Error.Message, reply.Error.Data)
	}
	return json.Unmarshal(reply.Result, result)
}

// barrier runs checkpoint.barrier.
func (e *env) barrier() (proto.CheckpointBarrierResult, error) {
	var res proto.CheckpointBarrierResult
	err := e.call(proto.MethodCheckpointBarrier, proto.CheckpointBarrierParams{
		WorkspaceID: e.id, TimeoutMS: barrierTimeout.Milliseconds(),
	}, &res)
	return res, err
}

// objectID is the object id of content b: the keyed BLAKE3 hash of the
// plaintext (spec section 3).
func (e *env) objectID(b []byte) [32]byte {
	h, err := blake3.NewKeyed(e.idKey[:])
	if err != nil {
		panic(err)
	}
	h.Write(b)
	var id [32]byte
	h.Sum(id[:0])
	return id
}

// latest is the latest version of a path.
type latest struct {
	kind   int64
	object []byte // nil for a tombstone or a missed marker
	mode   int64
}

func (l latest) String() string {
	switch l.kind {
	case store.VersionContent:
		return fmt.Sprintf("content %x mode %o", short(l.object), l.mode)
	case store.VersionTombstone:
		return "tombstone"
	case store.VersionSymlink:
		return fmt.Sprintf("symlink %x", short(l.object))
	case store.VersionMissed:
		return "missed"
	}
	return fmt.Sprintf("kind %d", l.kind)
}

// short is the start of an object id, enough to tell ids apart in a
// message.
func short(id []byte) []byte { return id[:min(len(id), 4)] }

// latestUnder returns the latest version of every stored path under the
// folder dir of the workspace, keyed by the path relative to dir.
func (e *env) latestUnder(dir string) (map[string]latest, error) {
	rows, err := e.db.Query(`SELECT p.rel_path, v.kind, v.object_id, coalesce(v.mode, 0)
		FROM paths p JOIN versions v ON v.path_id = p.id
		WHERE p.rel_path GLOB ? AND v.seq = (SELECT max(seq) FROM versions WHERE path_id = p.id)`,
		globEscape(dir)+"/*")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]latest{}
	for rows.Next() {
		var rel string
		var l latest
		if err := rows.Scan(&rel, &l.kind, &l.object, &l.mode); err != nil {
			return nil, err
		}
		out[strings.TrimPrefix(rel, dir+"/")] = l
	}
	return out, rows.Err()
}

// version is one row of the history of a path.
type version struct {
	seq        int64
	kind       int64
	object     []byte
	capturedMS int64
}

func (v version) String() string {
	switch v.kind {
	case store.VersionContent:
		return fmt.Sprintf("content %x at %d", short(v.object), v.capturedMS)
	case store.VersionSymlink:
		return fmt.Sprintf("symlink %x at %d", short(v.object), v.capturedMS)
	}
	return fmt.Sprintf("%s at %d", latest{kind: v.kind}, v.capturedMS)
}

// history returns the versions of the workspace path rel, in seq order.
func (e *env) history(rel string) ([]version, error) {
	rows, err := e.db.Query(`SELECT v.seq, v.kind, v.object_id, v.captured_at_ms
		FROM versions v JOIN paths p ON p.id = v.path_id WHERE p.rel_path = ? ORDER BY v.seq`, rel)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []version
	for rows.Next() {
		var v version
		if err := rows.Scan(&v.seq, &v.kind, &v.object, &v.capturedMS); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// strayPaths returns the stored paths that are not under a sequence
// folder (sN/): nothing else is ever made in the workspace.
func (e *env) strayPaths() ([]string, error) {
	rows, err := e.db.Query(`SELECT rel_path FROM paths WHERE rel_path NOT GLOB 's[0-9]*/?*'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var rel string
		if err := rows.Scan(&rel); err != nil {
			return nil, err
		}
		out = append(out, rel)
	}
	return out, rows.Err()
}

// gap is a gaps row: a time range in which the folder scope (the whole
// workspace when empty) may have lost changes without a missed marker.
type gap struct {
	fromMS, toMS  int64 // toMS 0: still open
	scope, reason string
}

// gapsSince returns the gaps open at or after ms.
func (e *env) gapsSince(ms int64) ([]gap, error) {
	rows, err := e.db.Query(`SELECT from_ms, coalesce(to_ms, 0), coalesce(scope, ''), reason FROM gaps
		WHERE to_ms IS NULL OR to_ms >= ?`, ms)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []gap
	for rows.Next() {
		var g gap
		if err := rows.Scan(&g.fromMS, &g.toMS, &g.scope, &g.reason); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// covers says whether g covers the workspace path rel.
func (g gap) covers(rel string) bool {
	return g.scope == "" || g.scope == "." || rel == g.scope || strings.HasPrefix(rel, g.scope+"/")
}

// globEscape quotes the GLOB metacharacters of s.
func globEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '*', '?', '[':
			b.WriteString("[" + string(r) + "]")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
