//go:build failpoint

package fault

// Crash and error tests of registration (T1.2.13): the real daemon, built
// with the failpoint tag, is killed or fails at the steps of store
// initialisation and workspace creation (docs/02-architecture.md section
// 4, "Identifiers and initialisation"), then a daemon started without a
// failpoint registers again.

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/failpoint"
	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
	"github.com/henryng15/rewindspace/tests/internal/host"
)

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

// daemonBinary builds rewindspaced with the failpoint tag, once.
func daemonBinary(t *testing.T) string {
	t.Helper()
	daemonOnce.Do(func() {
		dir, err := os.MkdirTemp("", "rwsfault")
		if err != nil {
			daemonErr = err
			return
		}
		daemonBin = filepath.Join(dir, "rewindspaced")
		out, err := exec.Command("go", "build", "-tags", "failpoint", "-o", daemonBin, "../../cmd/rewindspaced").CombinedOutput()
		if err != nil {
			daemonErr = fmt.Errorf("go build: %v\n%s", err, out)
		}
	})
	if daemonErr != nil {
		t.Fatal(daemonErr)
	}
	return daemonBin
}

// regEnv is one daemon's XDG directories.
type regEnv struct{ root string }

func newRegEnv(t *testing.T) regEnv {
	t.Helper()
	// Short: the socket path must stay below 108 bytes.
	root, err := os.MkdirTemp("", "rwsf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	return regEnv{root: root}
}

func (e regEnv) dataDir() string { return filepath.Join(e.root, "data", "rewindspace") }
func (e regEnv) sock() string    { return filepath.Join(e.root, "run", "rewindspace", "daemon.sock") }

// replyWithin bounds the wait for a registration and for the crash it
// leads to. A first registration on a macOS runner takes over 30 s: the
// keychain of a temporary HOME does not answer, and the daemon gives up
// on it after 30 s.
const replyWithin = time.Minute

// daemonProc is a running daemon.
type daemonProc struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

// startDaemon runs the daemon, armed with fp (name:action:hit) unless fp
// is empty, and waits for its socket.
func startDaemon(t *testing.T, e regEnv, fp string) *daemonProc {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(e.root, "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(daemonBinary(t))
	cmd.Env = append(os.Environ(),
		"HOME="+filepath.Join(e.root, "home"),
		"XDG_RUNTIME_DIR="+filepath.Join(e.root, "run"),
		"XDG_STATE_HOME="+filepath.Join(e.root, "state"),
		"XDG_DATA_HOME="+filepath.Join(e.root, "data"),
		// The keychain fails, so the key goes to keys/master.key and
		// the user's real keychain is never used.
		"DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(e.root, "no-bus"),
		failpoint.EnvVar+"="+fp,
	)
	p := &daemonProc{cmd: cmd, done: make(chan struct{})}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.err = cmd.Wait(); close(p.done) }()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			cmd.Process.Kill()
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
			t.Fatalf("daemon exited before it was ready: %v", p.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon not ready after 5 s: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// killed waits for the daemon to die of SIGKILL.
func (p *daemonProc) killed(t *testing.T) {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(replyWithin):
		t.Fatal("daemon still running 1 min after its failpoint")
	}
	var ee *exec.ExitError
	if !errors.As(p.err, &ee) {
		t.Fatalf("daemon exited with %v, want killed by SIGKILL", p.err)
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("daemon exited with %v, want killed by SIGKILL", p.err)
	}
}

type regReply struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
}

// registerCall sends workspace.register for root on a new connection. It
// returns an error when the connection ends without a reply.
func registerCall(t *testing.T, e regEnv, root string) (regReply, error) {
	t.Helper()
	c, err := net.Dial("unix", e.sock())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": proto.MethodWorkspaceRegister,
		"params": proto.WorkspaceRegisterParams{Root: root}})
	c.SetDeadline(time.Now().Add(replyWithin))
	if _, err := c.Write(append(b, '\n')); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		return regReply{}, err
	}
	var r regReply
	if err := json.Unmarshal(line, &r); err != nil {
		t.Fatalf("reply %q: %v", line, err)
	}
	return r, nil
}

// registerOK registers root and returns its workspace id.
func registerOK(t *testing.T, e regEnv, root string) string {
	t.Helper()
	r, err := registerCall(t, e, root)
	if err != nil || r.Error != nil {
		t.Fatalf("register %s: %v %+v", root, err, r.Error)
	}
	var res proto.WorkspaceRegisterResult
	if err := json.Unmarshal(r.Result, &res); err != nil || res.WorkspaceID == "" {
		t.Fatalf("register result %s: %v", r.Result, err)
	}
	return res.WorkspaceID
}

// regWorkspace makes a workspace directory, skipping the test when the
// temp directory is on a filesystem registration refuses (issue #48).
func regWorkspace(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "rwsws")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		t.Fatal(err)
	}
	list, err := host.Mounts()
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := mounts.For(list, dir); !ok || m.Class().Refused() {
		t.Skipf("registration test skipped: the temp directory %s is on %q, which registration refuses; set TMPDIR to a folder on a supported filesystem", dir, m.Type)
	}
	return dir
}

var storeIDLine = regexp.MustCompile(`(?m)^store_id = "([0-9a-f]{32})"$`)

// fileStoreID reads the store id of a store.toml or store.toml.new.
func fileStoreID(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	m := storeIDLine.FindSubmatch(b)
	if m == nil {
		t.Fatalf("%s holds %q, want a store_id", p, b)
	}
	return string(m[1])
}

type failingKeychain struct{}

func (failingKeychain) Get(string, string) (string, error) { return "", errors.New("no keychain") }
func (failingKeychain) Set(string, string, string) error   { return errors.New("no keychain") }

// T1.2.13 Done when: a crash after step 2 of store initialisation, and
// one after CreateMasterKey and before the rename: in both, the next
// registration reuses the id in store.toml.new and the key opens with
// OpenMasterKey.
func TestRegisterCrashDuringStoreInit(t *testing.T) {
	for _, tc := range []struct {
		failpoint string
		key       bool // the crash comes after the key was stored
	}{
		{"register-store-id", false},
		{"register-store-key", true},
	} {
		t.Run(tc.failpoint, func(t *testing.T) {
			root := regWorkspace(t)
			e := newRegEnv(t)
			p := startDaemon(t, e, tc.failpoint+":"+failpoint.Crash+":1")
			if r, err := registerCall(t, e, root); err == nil {
				t.Fatalf("registration answered %s %+v before the crash", r.Result, r.Error)
			}
			p.killed(t)

			newPath := filepath.Join(e.dataDir(), "store.toml.new")
			id := fileStoreID(t, newPath)
			if _, err := os.Lstat(filepath.Join(e.dataDir(), "store.toml")); !os.IsNotExist(err) {
				t.Fatalf("store.toml exists after the crash: %v", err)
			}
			var key [store.MasterKeySize]byte
			_, err := os.Lstat(filepath.Join(e.dataDir(), store.KeysDirName))
			if tc.key {
				if key, _, err = store.OpenMasterKey(e.dataDir(), id, failingKeychain{}); err != nil {
					t.Fatalf("key after a crash at %s: %v", tc.failpoint, err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("keys/ exists after a crash before CreateMasterKey: %v", err)
			}

			startDaemon(t, e, "")
			registerOK(t, e, root)
			if got := fileStoreID(t, filepath.Join(e.dataDir(), "store.toml")); got != id {
				t.Errorf("store id %s, want %s from store.toml.new", got, id)
			}
			if _, err := os.Lstat(newPath); !os.IsNotExist(err) {
				t.Errorf("store.toml.new left behind: %v", err)
			}
			got, _, err := store.OpenMasterKey(e.dataDir(), id, failingKeychain{})
			if err != nil {
				t.Fatalf("OpenMasterKey after the retry: %v", err)
			}
			if tc.key && got != key {
				t.Error("the retry replaced the key stored before the crash")
			}
		})
	}
}

// T1.2.13 Done when: a registration that fails after creating .new-<id>
// removes it, and the next registration succeeds.
func TestRegisterErrorBeforeRenameRemovesNewDir(t *testing.T) {
	root := regWorkspace(t)
	e := newRegEnv(t)
	startDaemon(t, e, "register-workspace-rename:"+failpoint.Error+":1")
	r, err := registerCall(t, e, root)
	if err != nil || r.Error == nil || r.Error.Code != proto.CodeInternalError {
		t.Fatalf("register with a failing rename: %v %s %+v, want error %d", err, r.Result, r.Error, proto.CodeInternalError)
	}
	entries, err := os.ReadDir(filepath.Join(e.dataDir(), "workspaces"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("workspaces after the failed registration: %v, want none", entries)
	}
	id := registerOK(t, e, root)
	entries, err = os.ReadDir(filepath.Join(e.dataDir(), "workspaces"))
	if err != nil || len(entries) != 1 || entries[0].Name() != id {
		t.Errorf("workspaces after the retry: %v, %v; want only %s", entries, err, id)
	}
}

// T1.2.13 Done when: a crash before the rename leaves a .new-<id>
// directory; the next daemon start removes it and its root is not
// registered under that id.
func TestRegisterCrashBeforeRename(t *testing.T) {
	root := regWorkspace(t)
	e := newRegEnv(t)
	p := startDaemon(t, e, "register-workspace-rename:"+failpoint.Crash+":1")
	if r, err := registerCall(t, e, root); err == nil {
		t.Fatalf("registration answered %s %+v before the crash", r.Result, r.Error)
	}
	p.killed(t)
	entries, err := os.ReadDir(filepath.Join(e.dataDir(), "workspaces"))
	if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), ".new-") {
		t.Fatalf("workspaces after the crash: %v, %v; want one .new-<id>", entries, err)
	}
	lost := strings.TrimPrefix(entries[0].Name(), ".new-")

	startDaemon(t, e, "")
	if _, err := os.Lstat(filepath.Join(e.dataDir(), "workspaces", ".new-"+lost)); !os.IsNotExist(err) {
		t.Fatalf(".new-%s not removed at start: %v", lost, err)
	}
	if id := registerOK(t, e, root); id == lost {
		t.Error("the retry reused the id of the crashed registration's .new directory")
	}
}
