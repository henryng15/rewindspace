package main

// Integration tests: each test runs the real rewindspaced binary in its own
// temp XDG_RUNTIME_DIR and XDG_STATE_HOME and talks to it over the socket.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
)

const testVersion = "1.2.3-test"

// bin is the daemon binary built once by TestMain.
var bin string

func TestMain(m *testing.M) {
	noNetworkChild() // returns at once except in a child of nonetwork_test.go
	dir, err := os.MkdirTemp("", "rwsbin")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	bin = filepath.Join(dir, "rewindspaced")
	args := []string{"build", "-o", bin, "-ldflags", "-X main.version=" + testVersion}
	if raceEnabled {
		args = append(args, "-race")
	}
	if out, err := exec.Command("go", append(args, ".")...).CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "go build: %v\n%s", err, out)
		os.Exit(1)
	}
	// Every daemon in these tests inherits the most permissive umask, so the
	// mode checks prove the daemon sets its modes itself.
	syscall.Umask(0)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// TestVersionFlag checks that --version prints the injected version.
func TestVersionFlag(t *testing.T) {
	out, err := exec.Command(bin, "--version").Output()
	if err != nil {
		t.Fatalf("rewindspaced --version: %v", err)
	}
	if got, want := string(out), "rewindspaced "+testVersion+"\n"; got != want {
		t.Errorf("rewindspaced --version printed %q, want %q", got, want)
	}
}

// env is one isolated set of XDG directories.
type env struct{ root string }

func newEnv(t *testing.T) env {
	t.Helper()
	// os.MkdirTemp keeps the socket path well below the 108 byte limit,
	// unlike t.TempDir, whose name includes the test name.
	root, err := os.MkdirTemp("", "rws")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	if err := os.Mkdir(filepath.Join(root, "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	return env{root: root}
}

func (e env) stateDir() string { return filepath.Join(e.root, "run", "rewindspace") }
func (e env) sock() string     { return filepath.Join(e.stateDir(), "daemon.sock") }
func (e env) lock() string     { return filepath.Join(e.stateDir(), "daemon.lock") }
func (e env) logDir() string   { return filepath.Join(e.root, "state", "rewindspace", "logs") }
func (e env) logFile() string  { return filepath.Join(e.logDir(), "daemon.log") }
func (e env) dataDir() string  { return filepath.Join(e.root, "data", "rewindspace") }

func (e env) command() *exec.Cmd {
	c := exec.Command(bin)
	c.Env = append(os.Environ(),
		"HOME="+filepath.Join(e.root, "home"),
		"XDG_RUNTIME_DIR="+filepath.Join(e.root, "run"),
		"XDG_STATE_HOME="+filepath.Join(e.root, "state"),
		"XDG_DATA_HOME="+filepath.Join(e.root, "data"),
		// A session bus that does not answer: the OS keychain fails and
		// a new store keeps its key in $DATA_DIR/keys/master.key, so no
		// test touches the user's real keychain.
		"DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(e.root, "no-bus"),
		// A -race build sleeps 1 s at exit by default; a race exits 66.
		"GORACE=atexit_sleep_ms=0 halt_on_error=1",
	)
	return c
}

// proc is a running daemon.
type proc struct {
	cmd    *exec.Cmd
	stderr *bytes.Buffer
	done   chan struct{}
	err    error // set when done is closed
}

// start runs a daemon and waits until its socket accepts connections.
func start(t *testing.T, e env) *proc {
	t.Helper()
	return startCmd(t, e, e.command())
}

// startCmd is start with a command made from e.command.
func startCmd(t *testing.T, e env, cmd *exec.Cmd) *proc {
	t.Helper()
	p := &proc{cmd: cmd, stderr: new(bytes.Buffer), done: make(chan struct{})}
	p.cmd.Stderr = p.stderr
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.err = p.cmd.Wait(); close(p.done) }()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			p.cmd.Process.Kill()
			<-p.done
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.Dial("unix", e.sock())
		if err == nil {
			c.Close()
			return p
		}
		select {
		case <-p.done:
			t.Fatalf("daemon exited before it was ready: %v\nstderr: %s", p.err, p.stderr)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon not ready after 5 s: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// wait waits for the daemon to exit and returns its exit code.
func (p *proc) wait(t *testing.T) int {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not exit within 10 s")
	}
	if p.err == nil {
		return 0
	}
	var ee *exec.ExitError
	if !errors.As(p.err, &ee) {
		t.Fatalf("wait: %v", p.err)
	}
	return ee.ExitCode()
}

type rpcReply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
}

type client struct {
	conn net.Conn
	r    *bufio.Reader
	id   int
}

func dial(t *testing.T, e env) *client {
	t.Helper()
	c, err := net.Dial("unix", e.sock())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return &client{conn: c, r: bufio.NewReader(c)}
}

func (c *client) send(line string) error {
	c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := io.WriteString(c.conn, line+"\n")
	return err
}

// recvRaw reads one reply line.
func (c *client) recvRaw() (string, error) {
	c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	return c.r.ReadString('\n')
}

func (c *client) call(method string, params any) (rpcReply, string, error) {
	c.id++
	req := map[string]any{"jsonrpc": "2.0", "id": c.id, "method": method}
	if params != nil {
		req["params"] = params
	}
	b, _ := json.Marshal(req)
	if err := c.send(string(b)); err != nil {
		return rpcReply{}, "", err
	}
	raw, err := c.recvRaw()
	if err != nil {
		return rpcReply{}, raw, err
	}
	var r rpcReply
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return r, raw, fmt.Errorf("reply %q: %w", raw, err)
	}
	if string(r.ID) != fmt.Sprint(c.id) {
		return r, raw, fmt.Errorf("reply id %s, want %d", r.ID, c.id)
	}
	return r, raw, nil
}

func mustCall(t *testing.T, c *client, method string, params any) rpcReply {
	t.Helper()
	r, _, err := c.call(method, params)
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return r
}

func hello(protocol int) proto.HelloParams {
	return proto.HelloParams{Client: "test", ClientVersion: "0", Protocol: protocol}
}

// checkHello fails unless the daemon answers a fresh connection's hello.
func checkHello(t *testing.T, e env) {
	t.Helper()
	r := mustCall(t, dial(t, e), proto.MethodHello, hello(proto.ProtocolVersion))
	if r.Error != nil {
		t.Fatalf("hello: %+v", r.Error)
	}
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode()
}

// lockFree fails unless nobody holds the daemon lock.
func lockFree(t *testing.T, e env) {
	t.Helper()
	f, err := os.Open(e.lock())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("lock still held after exit: %v", err)
	}
}

func noSocket(t *testing.T, e env) {
	t.Helper()
	if _, err := os.Lstat(e.sock()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket left behind after exit: %v", err)
	}
}

// logLines returns the daemon log as decoded JSON lines.
func logLines(t *testing.T, e env) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(e.logFile())
	if err != nil {
		t.Fatal(err)
	}
	lines, err := parseLogLines(b)
	if err != nil {
		t.Fatal(err)
	}
	return lines
}

// parseLogLines parses the complete JSON lines of a log file. A read can
// race the daemon's write, so a trailing line without its newline is not
// yet a line and is left out (issue #84).
func parseLogLines(b []byte) ([]map[string]any, error) {
	s := string(b)
	s = s[:strings.LastIndexByte(s, '\n')+1]
	var lines []map[string]any
	for _, l := range strings.Split(strings.TrimSuffix(s, "\n"), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			return nil, fmt.Errorf("log line %q is not JSON: %v", l, err)
		}
		lines = append(lines, m)
	}
	return lines, nil
}

// waitLog returns the log lines once one of them has msg (and key = value
// when key is set). The daemon writes a line after the socket or exit that a
// test waits for, so a single read can come too early (issue #84).
func waitLog(t *testing.T, e env, msg, key string, value any) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		lines := logLines(t, e)
		if hasLog(lines, msg, key, value) || time.Now().After(deadline) {
			return lines
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func hasLog(lines []map[string]any, msg string, key string, value any) bool {
	for _, l := range lines {
		if l["msg"] == msg && (key == "" || l[key] == value) {
			return true
		}
	}
	return false
}

// P0-FR-02: a second daemon exits 3 and names the first one's pid.
func TestSingleInstance(t *testing.T) {
	e := newEnv(t)
	first := start(t, e)

	second := e.command()
	var stderr bytes.Buffer
	second.Stderr = &stderr
	err := second.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 3 {
		t.Fatalf("second daemon: %v, want exit code 3\nstderr: %s", err, stderr.String())
	}
	if got, want := stderr.String(), fmt.Sprintf("already running (pid %d)\n", first.cmd.Process.Pid); got != want {
		t.Errorf("second daemon printed %q, want %q", got, want)
	}
	// The loser must not have touched the winner's socket.
	checkHello(t, e)
}

// P0-FR-03: modes under umask 000, also when the directories already exist
// with wider modes. The log holds the startup line.
func TestModesAndLog(t *testing.T) {
	e := newEnv(t)
	for _, d := range []string{e.stateDir(), e.logDir()} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	p := start(t, e)

	for _, c := range []struct {
		path string
		want os.FileMode
	}{
		{e.stateDir(), os.ModeDir | 0o700},
		{e.sock(), os.ModeSocket | 0o600},
		{e.lock(), 0o600},
		{e.logDir(), os.ModeDir | 0o700},
		{e.logFile(), 0o600},
	} {
		if got := mode(t, c.path); got != c.want {
			t.Errorf("%s: mode %v, want %v", c.path, got, c.want)
		}
	}
	lines := waitLog(t, e, "daemon started", "pid", float64(p.cmd.Process.Pid))
	if !hasLog(lines, "daemon started", "pid", float64(p.cmd.Process.Pid)) {
		t.Errorf("log has no startup line with the pid: %v", lines)
	}
}

func TestRefusesSymlinkedStateDir(t *testing.T) {
	e := newEnv(t)
	target := filepath.Join(e.root, "elsewhere")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, e.stateDir()); err != nil {
		t.Fatal(err)
	}
	cmd := e.command()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Fatalf("daemon on a symlinked state dir: %v, want exit code 1\n%s", err, stderr.String())
	}
	// The reason, not only the code: any startup error exits 1.
	if want := "rewindspaced: " + e.stateDir() + " is not a directory\n"; stderr.String() != want {
		t.Errorf("daemon printed %q, want %q", stderr.String(), want)
	}
	if _, err := os.Lstat(filepath.Join(target, "daemon.sock")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("daemon bound a socket through the symlink: %v", err)
	}
}

// P0-FR-03 stale: a daemon killed with SIGKILL leaves its socket file; the
// next daemon replaces it.
func TestStaleSocketAfterKill(t *testing.T) {
	e := newEnv(t)
	p := start(t, e)
	p.cmd.Process.Kill()
	p.wait(t)
	if mode(t, e.sock())&os.ModeSocket == 0 {
		t.Fatal("expected a stale socket file after SIGKILL")
	}
	if _, err := net.Dial("unix", e.sock()); err == nil {
		t.Fatal("stale socket still accepts connections")
	}
	start(t, e)
	checkHello(t, e)
}

// P0-FR-04 over the socket.
func TestHelloAndStatus(t *testing.T) {
	e := newEnv(t)
	p := start(t, e)
	c := dial(t, e)

	r, raw, err := c.call(proto.MethodHello, hello(proto.ProtocolVersion))
	if err != nil || r.Error != nil {
		t.Fatalf("hello: %v %+v", err, r.Error)
	}
	if !strings.Contains(raw, `"capabilities":[]`) {
		t.Errorf("hello reply %s must carry \"capabilities\":[]", raw)
	}
	var h proto.HelloResult
	if err := json.Unmarshal(r.Result, &h); err != nil {
		t.Fatal(err)
	}
	if h.DaemonVersion != testVersion || h.Protocol != proto.ProtocolVersion {
		t.Errorf("hello result %+v", h)
	}

	r = mustCall(t, c, proto.MethodStatus, nil)
	var s proto.StatusResult
	if r.Error != nil || json.Unmarshal(r.Result, &s) != nil {
		t.Fatalf("status: %s %+v", r.Result, r.Error)
	}
	if s.DaemonVersion != testVersion || s.Protocol != proto.ProtocolVersion || s.PID != p.cmd.Process.Pid || s.UptimeMS < 0 {
		t.Errorf("status result %+v, want pid %d", s, p.cmd.Process.Pid)
	}

	r = mustCall(t, c, proto.MethodHello, hello(2))
	if r.Error == nil || r.Error.Code != proto.CodeProtocolMismatch {
		t.Fatalf("hello with protocol 2: %s %+v", r.Result, r.Error)
	}
	var d proto.ProtocolMismatchData
	if err := json.Unmarshal(r.Error.Data, &d); err != nil || d != (proto.ProtocolMismatchData{DaemonProtocol: 1, ClientProtocol: 2}) {
		t.Errorf("mismatch data %s: %v", r.Error.Data, err)
	}

	r = mustCall(t, c, "daemon.nope", nil)
	if r.Error == nil || r.Error.Code != proto.CodeMethodNotFound {
		t.Errorf("unknown method: %s %+v", r.Result, r.Error)
	}
}

// Malformed JSON gets -32700 and the connection stays usable; an oversize
// line gets -32600 and the connection is closed; the daemon keeps serving.
func TestBadInput(t *testing.T) {
	e := newEnv(t)
	start(t, e)
	c := dial(t, e)

	if err := c.send(`{"jsonrpc":"2.0","id":1,"method":`); err != nil {
		t.Fatal(err)
	}
	raw, err := c.recvRaw()
	if err != nil || !strings.Contains(raw, fmt.Sprint(proto.CodeParseError)) {
		t.Fatalf("malformed JSON: reply %q, %v", raw, err)
	}
	if r := mustCall(t, c, proto.MethodStatus, nil); r.Error != nil {
		t.Fatalf("status after a parse error: %+v", r.Error)
	}

	big := dial(t, e)
	go func() {
		// The daemon may close before it reads all of it; ignore the error.
		big.send(`{"jsonrpc":"2.0","id":1,"method":"daemon.status","params":{"x":"` + strings.Repeat("a", 2<<20) + `"}}`)
	}()
	raw, err = big.recvRaw()
	if err != nil || !strings.Contains(raw, fmt.Sprint(proto.CodeInvalidRequest)) {
		t.Fatalf("oversize line: reply %q, %v", raw, err)
	}
	// The daemon closes with unread input, so the kernel may report a
	// reset instead of EOF; both mean closed.
	if _, err := big.recvRaw(); !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("after an oversize line the daemon must close the connection, got %v", err)
	}
	checkHello(t, e)
}

func TestConcurrentClients(t *testing.T) {
	e := newEnv(t)
	start(t, e)
	const clients, calls = 64, 20
	var wg sync.WaitGroup
	errs := make(chan error, clients)
	for range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := net.Dial("unix", e.sock())
			if err != nil {
				errs <- err
				return
			}
			defer conn.Close()
			c := &client{conn: conn, r: bufio.NewReader(conn)}
			for i := range calls {
				method, params := proto.MethodStatus, any(nil)
				if i == 0 {
					method, params = proto.MethodHello, hello(proto.ProtocolVersion)
				}
				r, _, err := c.call(method, params)
				if err == nil && r.Error != nil {
					err = fmt.Errorf("%s: %+v", method, r.Error)
				}
				if err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// P0-FR-04 shutdown: reply, exit 0, socket removed, lock released, idle
// clients disconnected, and a new daemon can start.
func TestShutdownRPC(t *testing.T) {
	e := newEnv(t)
	p := start(t, e)
	idle := dial(t, e)

	r := mustCall(t, dial(t, e), proto.MethodShutdown, proto.ShutdownParams{Reason: "test"})
	if r.Error != nil || string(r.Result) != "{}" {
		t.Fatalf("shutdown reply: %s %+v", r.Result, r.Error)
	}
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit code %d, want 0\nstderr: %s", code, p.stderr)
	}
	noSocket(t, e)
	lockFree(t, e)
	if _, err := idle.recvRaw(); !errors.Is(err, io.EOF) {
		t.Errorf("idle client: %v, want EOF", err)
	}
	lines := waitLog(t, e, "daemon stopped", "reason", "test")
	if !hasLog(lines, "daemon stopped", "reason", "test") {
		t.Errorf("log has no stop line with reason test: %v", lines)
	}

	start(t, e)
	checkHello(t, e)
}

func TestShutdownSignal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			e := newEnv(t)
			p := start(t, e)
			dial(t, e) // an idle client must not hold up the exit
			if err := p.cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			if code := p.wait(t); code != 0 {
				t.Fatalf("exit code %d, want 0\nstderr: %s", code, p.stderr)
			}
			noSocket(t, e)
			lockFree(t, e)
		})
	}
}

// stall pipelines requests on c without reading the replies until a write
// stalls: then every socket buffer is full and the daemon is blocked
// writing a reply, so a shutdown has to wait for its grace period.
func stall(t *testing.T, c *client) {
	t.Helper()
	batch := strings.Repeat(`{"jsonrpc":"2.0","id":1,"method":"daemon.status"}`+"\n", 100)
	for written := 0; ; written += len(batch) {
		if written > 64<<20 {
			t.Fatal("64 MiB written and the daemon still keeps up; cannot make it block")
		}
		c.conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
		if _, err := io.WriteString(c.conn, batch); err != nil {
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatal(err)
			}
			return
		}
	}
}

// While the first signal's shutdown waits for a busy connection, a second
// signal ends the daemon at once with the default action.
func TestSecondSignalForcesExit(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			e := newEnv(t)
			p := start(t, e)
			stall(t, dial(t, e))
			first := time.Now()
			if err := p.cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			// The shutdown has begun once the socket is gone.
			for {
				if _, err := os.Lstat(e.sock()); errors.Is(err, os.ErrNotExist) {
					break
				}
				if time.Since(first) > 5*time.Second {
					t.Fatal("socket still there 5 s after the first signal")
				}
				time.Sleep(10 * time.Millisecond)
			}
			// Repeat the second signal: one sent before the daemon resets
			// its handler is taken by the first shutdown and dropped.
			tick := time.NewTicker(50 * time.Millisecond)
			defer tick.Stop()
		wait:
			for {
				p.cmd.Process.Signal(sig)
				select {
				case <-p.done:
					break wait
				case <-tick.C:
				}
				if time.Since(first) > 10*time.Second {
					t.Fatal("daemon still running 10 s after the first signal")
				}
			}
			if elapsed := time.Since(first); elapsed > 3*time.Second {
				t.Errorf("daemon exited %v after the first signal; a second signal must not wait for the 5 s grace", elapsed)
			}
			var ee *exec.ExitError
			if !errors.As(p.err, &ee) {
				t.Fatalf("daemon exited with %v, want death by %v", p.err, sig)
			}
			if ws, ok := ee.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != sig {
				t.Errorf("daemon exit %v, want death by %v", ee, sig)
			}
			lockFree(t, e)
		})
	}
}

// Clients that vanish mid-request must not hurt the daemon.
func TestClientDisconnects(t *testing.T) {
	e := newEnv(t)
	p := start(t, e)

	// Half a request, then gone.
	c := dial(t, e)
	io.WriteString(c.conn, `{"jsonrpc":"2.0","id":1,"method":"daemon.st`)
	c.conn.Close()

	// A full request, gone before the reply.
	c = dial(t, e)
	c.send(`{"jsonrpc":"2.0","id":1,"method":"daemon.status"}`)
	c.conn.Close()

	// Many pipelined requests, never read, then gone: replies hit a closed
	// socket.
	c = dial(t, e)
	c.send(strings.Repeat(`{"jsonrpc":"2.0","id":1,"method":"daemon.status"}`+"\n", 2000))
	c.conn.Close()

	checkHello(t, e)
	r := mustCall(t, dial(t, e), proto.MethodShutdown, nil)
	if r.Error != nil {
		t.Fatalf("shutdown: %+v", r.Error)
	}
	if code := p.wait(t); code != 0 {
		t.Fatalf("exit code %d, want 0\nstderr: %s", code, p.stderr)
	}
}

// TestParseLogLinesIncompleteRead is the regression test of issue #84: a
// log read before the daemon's first write is empty, and one during a write
// ends in a partial line. Neither is a malformed log.
func TestParseLogLinesIncompleteRead(t *testing.T) {
	for _, c := range []struct {
		in   string
		want int
	}{
		{"", 0},
		{`{"msg":"a"}` + "\n", 1},
		{`{"msg":"a"}` + "\n" + `{"msg":"da`, 1},
		{`{"msg":"a"}` + "\n" + `{"msg":"b"}` + "\n", 2},
	} {
		got, err := parseLogLines([]byte(c.in))
		if err != nil || len(got) != c.want {
			t.Errorf("parseLogLines(%q) = %d lines, %v; want %d lines", c.in, len(got), err, c.want)
		}
	}
	if _, err := parseLogLines([]byte("not json\n")); err == nil {
		t.Error("parseLogLines accepted a complete line that is not JSON")
	}
}
