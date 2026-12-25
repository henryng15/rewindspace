package main

// Integration tests: they build rws and the real rewindspaced, run each
// daemon in its own temp XDG_RUNTIME_DIR and XDG_STATE_HOME, and run rws
// against it.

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
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

const testVersion = "1.2.3-test"

// The binaries built once by TestMain.
var rwsBin, daemonBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "rwsbin")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	rwsBin = filepath.Join(dir, "rws")
	daemonBin = filepath.Join(dir, "rewindspaced")
	for bin, pkg := range map[string]string{rwsBin: ".", daemonBin: "../rewindspaced"} {
		args := []string{"build", "-o", bin, "-ldflags", "-X main.version=" + testVersion}
		if raceEnabled {
			args = append(args, "-race")
		}
		if out, err := exec.Command("go", append(args, pkg)...).CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "go build %s: %v\n%s", pkg, err, out)
			os.Exit(1)
		}
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// env is one isolated set of XDG directories.
type env struct {
	root string
	// noData drops HOME and XDG_DATA_HOME, so no data directory resolves.
	noData bool
}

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
func (e env) dataDir() string  { return filepath.Join(e.root, "data", "rewindspace") }

func (e env) environ() []string {
	if e.noData {
		var out []string
		for _, kv := range e.withData() {
			if !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "XDG_DATA_HOME=") {
				out = append(out, kv)
			}
		}
		return out
	}
	return e.withData()
}

func (e env) withData() []string {
	return append(os.Environ(),
		"HOME="+filepath.Join(e.root, "home"),
		"XDG_RUNTIME_DIR="+filepath.Join(e.root, "run"),
		"XDG_STATE_HOME="+filepath.Join(e.root, "state"),
		"XDG_DATA_HOME="+filepath.Join(e.root, "data"),
		// A bus address with nothing behind it: rws doctor probes the
		// keychain, and tests never reach the real one.
		"DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(e.root, "no-bus"),
		// A -race build sleeps 1 s at exit by default; a race exits 66.
		"GORACE=atexit_sleep_ms=0 halt_on_error=1",
	)
}

type result struct {
	stdout, stderr string
	code           int
}

// rws runs the CLI in dir (the test's working directory if empty).
func rws(t *testing.T, e env, dir string, args ...string) result {
	t.Helper()
	c := exec.Command(rwsBin, args...)
	c.Env = e.environ()
	c.Dir = dir
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	err := c.Run()
	r := result{stdout: stdout.String(), stderr: stderr.String()}
	var ee *exec.ExitError
	switch {
	case errors.As(err, &ee):
		r.code = ee.ExitCode()
	case err != nil:
		t.Fatalf("rws %v: %v", args, err)
	}
	return r
}

// daemonProc is a running rewindspaced.
type daemonProc struct {
	cmd  *exec.Cmd
	done chan struct{} // closed when the process has exited
}

// kill stops the daemon with SIGKILL and waits for it.
func (d daemonProc) kill() {
	d.cmd.Process.Kill()
	<-d.done
}

// startDaemon runs rewindspaced and waits until its socket accepts
// connections.
func startDaemon(t *testing.T, e env) daemonProc {
	t.Helper()
	c := exec.Command(daemonBin)
	c.Env = e.environ()
	var stderr bytes.Buffer
	c.Stderr = &stderr
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	d := daemonProc{cmd: c, done: make(chan struct{})}
	go func() { c.Wait(); close(d.done) }()
	t.Cleanup(d.kill)
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.Dial("unix", e.sock())
		if err == nil {
			conn.Close()
			return d
		}
		select {
		case <-d.done:
			t.Fatalf("daemon exited before it was ready: %s", stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon not ready after 5 s: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// fields splits "name: value" lines and checks that the names come in
// order.
func fields(t *testing.T, out string, names ...string) map[string]string {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != len(names) {
		t.Fatalf("got %d lines, want %d (%v):\n%s", len(lines), len(names), names, out)
	}
	m := map[string]string{}
	for i, l := range lines {
		name, value, ok := strings.Cut(l, ":")
		if !ok || name != names[i] {
			t.Fatalf("line %d is %q, want name %q:\n%s", i+1, l, names[i], out)
		}
		m[name] = strings.TrimSpace(value)
	}
	return m
}

func TestVersionFlag(t *testing.T) {
	out, err := exec.Command(rwsBin, "--version").Output()
	if err != nil {
		t.Fatalf("rws --version: %v", err)
	}
	if got, want := string(out), "rws "+testVersion+"\n"; got != want {
		t.Errorf("rws --version printed %q, want %q", got, want)
	}
}

// Usage errors exit 2 and print the T0.6 commands.
func TestUsage(t *testing.T) {
	e := newEnv(t)
	for _, args := range [][]string{{}, {"nope"}, {"status", "extra"}, {"doctor", "a", "b"}, {"--nope"},
		{"fsck", "extra"}, {"fsck", "--nope"}} {
		r := rws(t, e, "", args...)
		if r.code != 2 || r.stdout != "" || !strings.Contains(r.stderr, "Usage:\n  rws status ") ||
			!strings.Contains(r.stderr, "\n  rws doctor [path] ") || !strings.Contains(r.stderr, "\n  rws fsck [--reindex]\n") {
			t.Errorf("rws %v: %+v, want exit 2 and the usage on stderr", args, r)
		}
	}
}

// P0-FR-08 against the real daemon.
func TestStatus(t *testing.T) {
	e := newEnv(t)
	d := startDaemon(t, e)
	r := rws(t, e, "", "status")
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("rws status: %+v", r)
	}
	f := fields(t, r.stdout, "daemon_version", "protocol", "uptime", "pid")
	if f["daemon_version"] != testVersion {
		t.Errorf("daemon_version %q, want %q", f["daemon_version"], testVersion)
	}
	if f["protocol"] != strconv.Itoa(proto.ProtocolVersion) {
		t.Errorf("protocol %q", f["protocol"])
	}
	if pid := d.cmd.Process.Pid; f["pid"] != strconv.Itoa(pid) {
		t.Errorf("pid %q, want %d", f["pid"], pid)
	}
	if !regexp.MustCompile(`^(\d+h)?(\d+m)?\d+s$`).MatchString(f["uptime"]) {
		t.Errorf("uptime %q, want a duration in whole seconds such as 1h2m3s", f["uptime"])
	}
}

// P0-FR-08: exit 1 and a clear message when no daemon answers.
// rws status needs no data directory: it worked without HOME and
// XDG_DATA_HOME before T1.1.7 and still does. rws doctor reports the store
// as unknown there.
func TestWithoutDataDir(t *testing.T) {
	e := newEnv(t)
	e.noData = true
	startDaemon(t, e)
	if r := rws(t, e, "", "status"); r.code != 0 || r.stderr != "" {
		t.Errorf("rws status without HOME and XDG_DATA_HOME: %+v", r)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := rws(t, e, "", "doctor", dir)
	f := fields(t, r.stdout, doctorNames...)
	if got := f["store"]; r.code != 1 ||
		!strings.HasPrefix(got, "unknown (") || !strings.Contains(got, "XDG_DATA_HOME") {
		t.Errorf("rws doctor without a data dir: %+v, want exit 1 and store unknown", r)
	}
	if got := f["integrity"]; !strings.HasPrefix(got, "unknown (") || !strings.Contains(got, "XDG_DATA_HOME") {
		t.Errorf("integrity without a data dir: %q, want unknown", got)
	}
	// The daemon line needs no data directory.
	if want := testVersion + " (same as rws)"; f["daemon"] != want {
		t.Errorf("daemon %q, want %q", f["daemon"], want)
	}
}

func TestStatusNotRunning(t *testing.T) {
	check := func(t *testing.T, e env) {
		t.Helper()
		r := rws(t, e, "", "status")
		if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr, "the daemon is not running") ||
			!strings.Contains(r.stderr, e.sock()) {
			t.Errorf("rws status: %+v, want exit 1 and a not running message naming %s", r, e.sock())
		}
	}
	t.Run("no state dir", func(t *testing.T) { check(t, newEnv(t)) })
	t.Run("stale socket", func(t *testing.T) {
		e := newEnv(t)
		startDaemon(t, e).kill()
		if _, err := os.Lstat(e.sock()); err != nil {
			t.Fatalf("expected a stale socket file after SIGKILL: %v", err)
		}
		check(t, e)
	})
}

// A daemon of another protocol major version: rws says so and exits 1.
func TestStatusProtocolMismatch(t *testing.T) {
	e := newEnv(t)
	if err := os.Mkdir(e.stateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", e.sock())
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	hello := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		line, _ := bufio.NewReader(c).ReadString('\n')
		hello <- line
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		json.Unmarshal([]byte(line), &req)
		fmt.Fprintf(c, `{"jsonrpc":"2.0","id":%s,"error":{"code":%d,"message":"protocol_mismatch","data":{"daemon_protocol":2,"client_protocol":1}}}`+"\n",
			req.ID, proto.CodeProtocolMismatch)
	}()

	r := rws(t, e, "", "status")
	if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr, "the daemon speaks protocol 2, rws speaks protocol 1") {
		t.Errorf("rws status: %+v, want exit 1 and a protocol mismatch message", r)
	}
	select {
	case line := <-hello:
		var req struct {
			Method string            `json:"method"`
			Params proto.HelloParams `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			t.Fatalf("first request %q: %v", line, err)
		}
		want := proto.HelloParams{Client: "rws", ClientVersion: testVersion, Protocol: proto.ProtocolVersion}
		if req.Method != proto.MethodHello || req.Params != want {
			t.Errorf("first request %q, want daemon.hello with %+v", line, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("rws sent no request")
	}
}

var doctorNames = []string{"os", "kernel", "wsl", "path", "filesystem", "drvfs", "max_user_watches", "max_queued_events", "inotify_watches", "keychain", "store", "integrity", "daemon"}

func readProc(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// P0-FR-09 on the machine that runs the tests. The parsers are tested on
// fixtures in internal/doctor; this checks the command end to end.
func TestDoctor(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t)
	r := rws(t, e, "", "doctor", dir)
	f := fields(t, r.stdout, doctorNames...)
	// Issue #48: a temp dir that is not on ext4, btrfs or xfs is a
	// filesystem problem, so doctor exits 1 there.
	kind, _, _ := strings.Cut(f["filesystem"], ",")
	supported := kind == "ext4" || kind == "btrfs" || kind == "xfs"
	if (r.code == 0) != supported || r.stderr != "" {
		t.Fatalf("rws doctor %s on %s: %+v", dir, kind, r)
	}
	// The test bus address has nothing behind it; a missing keychain is
	// not a problem (P1-FR-80 file fallback).
	if !strings.HasPrefix(f["keychain"], "not available (") || !strings.Contains(f["keychain"], "0600 file") {
		t.Errorf("keychain %q", f["keychain"])
	}
	if want := e.dataDir() + " (not created yet)"; f["store"] != want {
		t.Errorf("store %q, want %q", f["store"], want)
	}
	// T1.1.8: no store yet and a daemon that is not running are both fine.
	if f["integrity"] != "no store yet" {
		t.Errorf("integrity %q, want no store yet", f["integrity"])
	}
	if f["daemon"] != "not running" {
		t.Errorf("daemon %q, want not running", f["daemon"])
	}
	if f["path"] != dir {
		t.Errorf("path %q, want %q", f["path"], dir)
	}
	if f["drvfs"] != "no" {
		t.Errorf("drvfs %q for a temp dir", f["drvfs"])
	}
	wsl := "no"
	if strings.Contains(strings.ToLower(readProc(t, "/proc/version")), "microsoft") {
		wsl = "yes"
	}
	if f["wsl"] != wsl {
		t.Errorf("wsl %q, want %q", f["wsl"], wsl)
	}
	if got, want := f["kernel"], strings.Fields(readProc(t, "/proc/version"))[2]; got != want {
		t.Errorf("kernel %q, want %q", got, want)
	}
	for _, name := range []string{"max_user_watches", "max_queued_events"} {
		if got, want := f[name], readProc(t, "/proc/sys/fs/inotify/"+name); got != want {
			t.Errorf("%s %q, want %q", name, got, want)
		}
	}
	if !strings.Contains(f["filesystem"], ", mounted at /") {
		t.Errorf("filesystem %q", f["filesystem"])
	}
	// T1.2.3: the temp dir is one in-scope directory and no daemon runs;
	// a temp dir on a filesystem registration refuses (tmpfs) is not
	// counted.
	want := " in use + 1 for this workspace = "
	if !supported {
		want = "; workspace not counted (unsupported filesystem: "
	}
	if got := f["inotify_watches"]; !strings.Contains(got, want) {
		t.Errorf("inotify_watches %q, want it to contain %q", got, want)
	}
}

// P1-FR-81: a store directory open to other users fails doctor.
func TestDoctorStoreDir(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t)
	if err := os.MkdirAll(e.dataDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	r := rws(t, e, "", "doctor", dir)
	if want := e.dataDir() + ", mode 0700"; r.code != 0 || fields(t, r.stdout, doctorNames...)["store"] != want {
		t.Errorf("store 0700: %+v, want exit 0 and store %q", r, want)
	}
	if err := os.Chmod(e.dataDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	r = rws(t, e, "", "doctor", dir)
	if got := fields(t, r.stdout, doctorNames...)["store"]; r.code != 1 ||
		!strings.Contains(got, "wider permissions than 0700") {
		t.Errorf("store 0755: %+v, want exit 1 and a store problem", r)
	}
}

func TestDoctorPaths(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "real dir")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	e := newEnv(t)
	cases := []struct {
		name, dir string
		args      []string
	}{
		{"default is the working directory", target, []string{"doctor"}},
		{"relative path", root, []string{"doctor", "real dir"}},
		{"symlink is resolved", "", []string{"doctor", link}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := rws(t, e, tc.dir, tc.args...)
			if r.code != 0 {
				t.Fatalf("rws %v: %+v", tc.args, r)
			}
			if got := fields(t, r.stdout, doctorNames...)["path"]; got != target {
				t.Errorf("path %q, want %q", got, target)
			}
		})
	}

	missing := filepath.Join(root, "missing")
	r := rws(t, e, "", "doctor", missing)
	if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr, missing) {
		t.Errorf("rws doctor %s: %+v, want exit 1 and an error naming the path", missing, r)
	}
}

// T1.1.8: rws doctor compares its version with the running daemon's
// daemon.hello version.
func TestDoctorDaemonVersion(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Run("same release", func(t *testing.T) {
		e := newEnv(t)
		startDaemon(t, e)
		r := rws(t, e, "", "doctor", dir)
		if got, want := fields(t, r.stdout, doctorNames...)["daemon"], testVersion+" (same as rws)"; r.code != 0 || got != want {
			t.Errorf("rws doctor: %+v, want exit 0 and daemon %q", r, want)
		}
	})
	t.Run("other release", func(t *testing.T) {
		e := newEnv(t)
		helloDaemon(t, e, "0.9.0")
		r := rws(t, e, "", "doctor", dir)
		got := fields(t, r.stdout, doctorNames...)["daemon"]
		if r.code != 1 || !strings.HasPrefix(got, "0.9.0, but rws is "+testVersion+". ") {
			t.Errorf("rws doctor: %+v, want exit 1 and a version mismatch", r)
		}
	})
}

// helloDaemon answers every daemon.hello on e's socket with daemonVersion.
func helloDaemon(t *testing.T, e env, daemonVersion string) {
	t.Helper()
	if err := os.Mkdir(e.stateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", e.sock())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					var req struct {
						ID json.RawMessage `json:"id"`
					}
					json.Unmarshal([]byte(line), &req)
					fmt.Fprintf(c, `{"jsonrpc":"2.0","id":%s,"result":{"daemon_version":%q,"protocol":%d,"capabilities":[]}}`+"\n",
						req.ID, daemonVersion, proto.ProtocolVersion)
				}
			}()
		}
	}()
}

// T1.1.8: a corrupt object in a workspace store fails rws doctor.
func TestDoctorIntegrity(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t)
	ws := filepath.Join(e.dataDir(), "workspaces", "w1")
	m, err := store.OpenMeta(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
	db, err := sql.Open("sqlite", filepath.Join(ws, store.MetaFileName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO packs(id, path, size, live_bytes, sealed, scrubbed_at_ms) VALUES (1, '0000000001.pack', 1, 1, 1, 1766600000000)`); err != nil {
		t.Fatal(err)
	}
	r := rws(t, e, "", "doctor", dir)
	if got := fields(t, r.stdout, doctorNames...)["integrity"]; r.code != 0 || !strings.HasPrefix(got, "no stored copy failed verification; last check ") {
		t.Errorf("rws doctor on a clean store: %+v", r)
	}
	if _, err := db.Exec(`INSERT INTO objects(id, kind, plain_len, pack_id, offset, stored_len, corrupt) VALUES (x'01', 0, 1, 1, 29, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	r = rws(t, e, "", "doctor", dir)
	if got := fields(t, r.stdout, doctorNames...)["integrity"]; r.code != 1 || !strings.HasPrefix(got, "1 stored copy failed verification and cannot be restored") {
		t.Errorf("rws doctor with a corrupt object: %+v, want exit 1", r)
	}
}
