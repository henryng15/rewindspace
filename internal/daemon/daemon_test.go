package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
)

// rpcReply is a decoded JSON-RPC response as a client sees it.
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

func testServer() *server {
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	return newServer("1.2.3-test", log, newRegistry("", nil, log))
}

func call(t *testing.T, s *server, line string) rpcReply {
	t.Helper()
	raw := s.handle([]byte(line))
	if raw == nil {
		t.Fatalf("handle(%s) returned no reply", line)
	}
	var r rpcReply
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatalf("reply %s is not JSON: %v", raw, err)
	}
	if r.JSONRPC != "2.0" {
		t.Errorf("reply %s: jsonrpc = %q, want 2.0", raw, r.JSONRPC)
	}
	if (r.Error == nil) == (r.Result == nil) {
		t.Errorf("reply %s must hold exactly one of result and error", raw)
	}
	return r
}

func wantError(t *testing.T, r rpcReply, code int, id string) {
	t.Helper()
	if r.Error == nil {
		t.Fatalf("got result %s, want error %d", r.Result, code)
	}
	if r.Error.Code != code {
		t.Errorf("error code = %d (%s), want %d", r.Error.Code, r.Error.Message, code)
	}
	if string(r.ID) != id {
		t.Errorf("id = %s, want %s", r.ID, id)
	}
}

func TestHelloMatch(t *testing.T) {
	s := testServer()
	raw := s.handle([]byte(`{"jsonrpc":"2.0","id":1,"method":"daemon.hello","params":{"client":"test","client_version":"0","protocol":1}}`))
	if !strings.Contains(string(raw), `"capabilities":[]`) {
		t.Errorf("reply %s must carry \"capabilities\":[], not null", raw)
	}
	r := call(t, s, `{"jsonrpc":"2.0","id":1,"method":"daemon.hello","params":{"client":"test","client_version":"0","protocol":1}}`)
	if r.Error != nil {
		t.Fatalf("hello failed: %+v", r.Error)
	}
	var got proto.HelloResult
	if err := json.Unmarshal(r.Result, &got); err != nil {
		t.Fatal(err)
	}
	if got.DaemonVersion != "1.2.3-test" || got.Protocol != proto.ProtocolVersion || got.Capabilities == nil {
		t.Errorf("hello result = %+v", got)
	}
	if string(r.ID) != "1" {
		t.Errorf("id = %s, want 1", r.ID)
	}
}

func TestHelloMismatch(t *testing.T) {
	r := call(t, testServer(), `{"jsonrpc":"2.0","id":"a","method":"daemon.hello","params":{"client":"test","client_version":"0","protocol":2}}`)
	wantError(t, r, proto.CodeProtocolMismatch, `"a"`)
	if r.Error == nil {
		return
	}
	var data proto.ProtocolMismatchData
	if err := json.Unmarshal(r.Error.Data, &data); err != nil {
		t.Fatalf("error data %s: %v", r.Error.Data, err)
	}
	if data != (proto.ProtocolMismatchData{DaemonProtocol: proto.ProtocolVersion, ClientProtocol: 2}) {
		t.Errorf("error data = %+v", data)
	}
}

func TestStatus(t *testing.T) {
	for _, params := range []string{``, `,"params":{}`, `,"params":null`} {
		r := call(t, testServer(), `{"jsonrpc":"2.0","id":7,"method":"daemon.status"`+params+`}`)
		if r.Error != nil {
			t.Fatalf("status with %q failed: %+v", params, r.Error)
		}
		var got proto.StatusResult
		if err := json.Unmarshal(r.Result, &got); err != nil {
			t.Fatal(err)
		}
		if got.DaemonVersion != "1.2.3-test" || got.Protocol != proto.ProtocolVersion || got.PID <= 0 || got.UptimeMS < 0 {
			t.Errorf("status result = %+v", got)
		}
	}
}

func TestShutdownRepliesAndRequestsStop(t *testing.T) {
	s := testServer()
	r := call(t, s, `{"jsonrpc":"2.0","id":3,"method":"daemon.shutdown","params":{"reason":"test"}}`)
	if r.Error != nil || string(r.Result) != "{}" {
		t.Fatalf("shutdown reply: result %s error %+v", r.Result, r.Error)
	}
	select {
	case reason := <-s.shutdownReq:
		if reason != "test" {
			t.Errorf("shutdown reason = %q, want test", reason)
		}
	default:
		t.Fatal("shutdown was not requested")
	}
	// A second shutdown must not block although nobody drains the channel.
	call(t, s, `{"jsonrpc":"2.0","id":4,"method":"daemon.shutdown"}`)
	call(t, s, `{"jsonrpc":"2.0","id":5,"method":"daemon.shutdown"}`)
}

func TestErrors(t *testing.T) {
	cases := []struct {
		name, line string
		code       int
		id         string
	}{
		{"unknown method", `{"jsonrpc":"2.0","id":1,"method":"daemon.nope"}`, proto.CodeMethodNotFound, "1"},
		{"malformed JSON", `{"jsonrpc":"2.0","id":1,"method":`, proto.CodeParseError, "null"},
		{"not JSON", `hello`, proto.CodeParseError, "null"},
		{"batch", `[{"jsonrpc":"2.0","id":1,"method":"daemon.status"}]`, proto.CodeInvalidRequest, "null"},
		{"scalar", `42`, proto.CodeInvalidRequest, "null"},
		{"wrong version", `{"jsonrpc":"1.0","id":1,"method":"daemon.status"}`, proto.CodeInvalidRequest, "1"},
		{"no version", `{"id":1,"method":"daemon.status"}`, proto.CodeInvalidRequest, "1"},
		{"no method", `{"jsonrpc":"2.0","id":1}`, proto.CodeInvalidRequest, "1"},
		{"method not a string", `{"jsonrpc":"2.0","id":1,"method":5}`, proto.CodeInvalidRequest, "null"},
		{"object id", `{"jsonrpc":"2.0","id":{},"method":"daemon.status"}`, proto.CodeInvalidRequest, "null"},
		{"params array", `{"jsonrpc":"2.0","id":1,"method":"daemon.status","params":[]}`, proto.CodeInvalidParams, "1"},
		{"params string", `{"jsonrpc":"2.0","id":1,"method":"daemon.shutdown","params":"x"}`, proto.CodeInvalidParams, "1"},
		{"hello no params", `{"jsonrpc":"2.0","id":1,"method":"daemon.hello"}`, proto.CodeInvalidParams, "1"},
		{"hello no protocol", `{"jsonrpc":"2.0","id":1,"method":"daemon.hello","params":{"client":"x"}}`, proto.CodeInvalidParams, "1"},
		{"hello protocol string", `{"jsonrpc":"2.0","id":1,"method":"daemon.hello","params":{"protocol":"1"}}`, proto.CodeInvalidParams, "1"},
		{"shutdown reason number", `{"jsonrpc":"2.0","id":1,"method":"daemon.shutdown","params":{"reason":1}}`, proto.CodeInvalidParams, "1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer()
			wantError(t, call(t, s, tc.line), tc.code, tc.id)
			select {
			case <-s.shutdownReq:
				t.Error("a rejected request must not stop the daemon")
			default:
			}
		})
	}
}

func TestNullIDGetsReply(t *testing.T) {
	r := call(t, testServer(), `{"jsonrpc":"2.0","id":null,"method":"daemon.nope"}`)
	wantError(t, r, proto.CodeMethodNotFound, "null")
}

func TestNotificationGetsNoReply(t *testing.T) {
	s := testServer()
	for _, line := range []string{
		`{"jsonrpc":"2.0","method":"daemon.status"}`,
		`{"jsonrpc":"2.0","method":"daemon.nope"}`,
	} {
		if raw := s.handle([]byte(line)); raw != nil {
			t.Errorf("notification %s got reply %s", line, raw)
		}
	}
}

func TestDefaultPaths(t *testing.T) {
	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	cases := []struct {
		name string
		env  map[string]string
		want Paths
	}{
		{"xdg", map[string]string{"HOME": "/h", "XDG_RUNTIME_DIR": "/run/user/1", "XDG_STATE_HOME": "/s", "XDG_DATA_HOME": "/d"},
			Paths{StateDir: "/run/user/1/rewindspace", LogDir: "/s/rewindspace/logs", DataDir: "/d/rewindspace"}},
		{"xdg without HOME", map[string]string{"XDG_RUNTIME_DIR": "/run/user/1", "XDG_STATE_HOME": "/s", "XDG_DATA_HOME": "/d"},
			Paths{StateDir: "/run/user/1/rewindspace", LogDir: "/s/rewindspace/logs", DataDir: "/d/rewindspace"}},
		{"fallback", map[string]string{"HOME": "/h"},
			Paths{StateDir: "/h/.local/state/rewindspace/run", LogDir: "/h/.local/state/rewindspace/logs", DataDir: "/h/.local/share/rewindspace"}},
		{"relative xdg ignored", map[string]string{"HOME": "/h", "XDG_RUNTIME_DIR": "run", "XDG_STATE_HOME": "state", "XDG_DATA_HOME": "data"},
			Paths{StateDir: "/h/.local/state/rewindspace/run", LogDir: "/h/.local/state/rewindspace/logs", DataDir: "/h/.local/share/rewindspace"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DefaultPaths(env(tc.env))
			if err != nil || got != tc.want {
				t.Errorf("DefaultPaths = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
	if _, err := DefaultPaths(env(nil)); err == nil {
		t.Error("DefaultPaths with no HOME and no XDG variables must fail")
	}
	// Only commands that use the store need DataDir (review nit on PR 27):
	// without HOME and XDG_DATA_HOME it stays empty and is no error.
	got, err := DefaultPaths(env(map[string]string{"XDG_RUNTIME_DIR": "/r", "XDG_STATE_HOME": "/s"}))
	if want := (Paths{StateDir: "/r/rewindspace", LogDir: "/s/rewindspace/logs"}); err != nil || got != want {
		t.Errorf("no HOME, no XDG_DATA_HOME: DefaultPaths = %+v, %v; want %+v", got, err, want)
	}
}

// pipeConn serves one end of an in-memory connection and returns the other.
func pipeConn(t *testing.T, s *server) net.Conn {
	t.Helper()
	client, srv := net.Pipe()
	s.wg.Add(1)
	go s.serveConn(srv)
	t.Cleanup(func() {
		client.Close()
		s.wg.Wait()
	})
	client.SetDeadline(time.Now().Add(5 * time.Second))
	return client
}

// statusLine returns a daemon.status request exactly n bytes long, without
// the newline.
func statusLine(n int) string {
	prefix := `{"jsonrpc":"2.0","id":1,"method":"daemon.status","params":{"pad":"`
	suffix := `"}}`
	return prefix + strings.Repeat("a", n-len(prefix)-len(suffix)) + suffix
}

// A request line of exactly maxLineBytes (newline not counted) is served;
// one byte more gets CodeInvalidRequest and the connection is closed.
func TestLineLimitBoundary(t *testing.T) {
	cases := []struct {
		name string
		n    int
		ok   bool
	}{
		{"exactly the limit", maxLineBytes, true},
		{"one byte over", maxLineBytes + 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := pipeConn(t, testServer())
			// The daemon stops reading an oversize line, so this write may
			// fail when it closes the connection.
			go io.WriteString(c, statusLine(tc.n)+"\n")
			r := bufio.NewReader(c)
			raw, err := r.ReadString('\n')
			if err != nil {
				t.Fatalf("no reply to a %d byte line: %v", tc.n, err)
			}
			var reply rpcReply
			if err := json.Unmarshal([]byte(raw), &reply); err != nil {
				t.Fatalf("reply %q: %v", raw, err)
			}
			if tc.ok {
				if reply.Error != nil {
					t.Fatalf("%d byte line rejected: %+v", tc.n, reply.Error)
				}
				return
			}
			wantError(t, reply, proto.CodeInvalidRequest, "null")
			if _, err := r.ReadString('\n'); !errors.Is(err, io.EOF) {
				t.Errorf("after an oversize line the connection must close, got %v", err)
			}
		})
	}
}

// A connection whose client never reads its replies keeps the daemon busy
// writing. Shutdown waits shutdownGrace for it, then closes it, and serve
// returns.
func TestShutdownForceClosesBusyConnection(t *testing.T) {
	old := shutdownGrace
	shutdownGrace = 200 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	var serveDone chan struct{} // closed when serve returns; nil until it runs
	t.Cleanup(func() {
		// serve reads shutdownGrace: stop it before restoring the value,
		// also when the test fails early.
		cancel()
		if serveDone != nil {
			select {
			case <-serveDone:
			case <-time.After(10 * time.Second):
				t.Error("serve still running at cleanup; shutdownGrace left short")
				return
			}
		}
		shutdownGrace = old
	})

	dir, err := os.MkdirTemp("", "rwsd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, SocketName)
	ln, err := listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan string, 1)
	serveDone = make(chan struct{})
	go func() {
		defer close(serveDone)
		served <- testServer().serve(ctx, ln)
	}()

	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// Pipeline requests without reading until a write stalls: then every
	// socket buffer is full and the daemon is blocked writing a reply.
	batch := []byte(strings.Repeat(`{"jsonrpc":"2.0","id":1,"method":"daemon.status"}`+"\n", 100))
	for written := 0; ; written += len(batch) {
		if written > 64<<20 {
			t.Fatal("64 MiB written and the daemon still keeps up; cannot make it block")
		}
		c.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
		if _, err := c.Write(batch); err != nil {
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatal(err)
			}
			break
		}
	}

	start := time.Now()
	cancel()
	select {
	case reason := <-served:
		if elapsed := time.Since(start); elapsed < shutdownGrace {
			t.Errorf("serve returned after %v, before the %v grace period", elapsed, shutdownGrace)
		}
		if reason != "signal" {
			t.Errorf("reason %q, want signal", reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return: the busy connection was not force-closed")
	}
	// The daemon closed its end: draining the replies ends in EOF or a
	// reset, never in a timeout.
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.Copy(io.Discard, c); err != nil && !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("draining the closed connection: %v", err)
	}
}

// TestListenKeepsProcessUmask is the regression test for a capture
// goroutine that created a 0700 folder (gitlinks/, packs/) while listen
// had narrowed the process-wide umask to 0177: the folder came out 0600,
// with no execute bit, and later links or packs into it failed. bindHook
// makes that moment deterministic.
func TestListenKeepsProcessUmask(t *testing.T) {
	dir := t.TempDir()
	made := filepath.Join(dir, "gitlinks")
	bindHook = func() {
		if err := os.Mkdir(made, 0o700); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { bindHook = nil })

	sock := filepath.Join(dir, SocketName)
	ln, err := listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	fi, err := os.Stat(made)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o700 {
		t.Errorf("folder created while listen binds: mode %o, want 700", got)
	}
	fi, err = os.Stat(sock)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode(); got != os.ModeSocket|0o600 {
		t.Errorf("socket mode %v, want %v", got, os.ModeSocket|0o600)
	}
}
