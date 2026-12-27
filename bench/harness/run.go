package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
)

const (
	mib = 1 << 20
	// memFloor is the MemAvailable under which a run stops (engineering
	// standards section 3, REF-WSL memory rule).
	memFloor = 400 * mib
	// youngWait is how long the run waits after copying the corpus before
	// it registers the workspace. The copy gives every file a fresh ctime,
	// and the daemon reads a file again when it was changed less than
	// N = 2 s before its read (spec section 8, the young rule); a real
	// project's files are older than that.
	youngWait = 3 * time.Second
)

// runOptions are the flags of the run command.
type runOptions struct {
	repo     string // repository root: the daemon is built from it
	machine  string
	barriers int
	timeout  time.Duration // for the ingest
}

// runIngest builds the daemon of opts.repo, copies the corpus in dir to a
// temp workspace and measures its initial ingest, then barriers on the
// idle workspace, while the watchdog samples the daemon's RSS. The daemon
// runs with a temp HOME and XDG folders and a session bus that does not
// answer, so it never touches the user's store or keychain. When ctx
// ends (SIGINT or SIGTERM) the daemon is killed and the temp folder
// removed.
func runIngest(ctx context.Context, c Corpus, dir string, opts runOptions) (Result, error) {
	// os.MkdirTemp keeps the socket path well under the 108 byte limit.
	root, err := os.MkdirTemp("", "rwsb")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(root)

	bin := filepath.Join(root, "rewindspaced")
	build := exec.CommandContext(ctx, "go", "build", "-o", bin, "./cmd/rewindspaced")
	build.Dir = opts.repo
	// GOFLAGS such as -race must not reach the benchmark's daemon.
	build.Env = append(os.Environ(), "GOFLAGS=")
	if out, err := build.CombinedOutput(); err != nil {
		return Result{}, fmt.Errorf("go build: %w\n%s", err, out)
	}
	ws := filepath.Join(root, "ws")
	if err := os.Mkdir(ws, 0o755); err != nil {
		return Result{}, err
	}
	if out, err := exec.CommandContext(ctx, "cp", "-a", dir+"/.", ws).CombinedOutput(); err != nil {
		return Result{}, fmt.Errorf("copy the corpus: %w\n%s", err, out)
	}
	copied := time.Now()
	files, size, err := countTree(ws)
	if err != nil {
		return Result{}, err
	}
	if err := os.Mkdir(filepath.Join(root, "run"), 0o700); err != nil {
		return Result{}, err
	}
	if avail, err := memAvailable(); err != nil {
		return Result{}, err
	} else if avail < memFloor {
		return Result{}, fmt.Errorf("MemAvailable %d MiB, under %d MiB: not starting", avail/mib, memFloor/mib)
	}

	r := Result{
		Schema:    resultSchema,
		Benchmark: "ingest",
		Date:      time.Now(),
		Machine:   machine(opts.machine),
		Corpus:    CorpusInfo{ID: c.ID, Source: source(c), Files: files, Bytes: size},
	}
	if r.Git, err = gitInfo(opts.repo); err != nil {
		return Result{}, err
	}

	daemon := exec.Command(bin)
	daemon.Env = append(os.Environ(),
		"HOME="+filepath.Join(root, "home"),
		"XDG_RUNTIME_DIR="+filepath.Join(root, "run"),
		"XDG_STATE_HOME="+filepath.Join(root, "state"),
		"XDG_DATA_HOME="+filepath.Join(root, "data"),
		"XDG_CONFIG_HOME="+filepath.Join(root, "config"),
		"XDG_CACHE_HOME="+filepath.Join(root, "cache"),
		// A session bus that does not answer: the keychain fails and the
		// store keeps its key in a file under the temp data folder.
		"DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(root, "no-bus"),
	)
	var stderr strings.Builder
	daemon.Stderr = &stderr
	if err := daemon.Start(); err != nil {
		return Result{}, err
	}
	exited := make(chan struct{})
	go func() { daemon.Wait(); close(exited) }()
	go func() {
		select {
		case <-ctx.Done():
			daemon.Process.Kill()
		case <-exited:
		}
	}()
	defer func() {
		select {
		case <-exited:
		default:
			daemon.Process.Kill()
			<-exited
		}
	}()
	wd := &watchdog{Proc: "/proc", PID: daemon.Process.Pid, Floor: memFloor, Interval: 100 * time.Millisecond,
		Kill: func() { daemon.Process.Kill() }}
	stopWatch := wd.start()

	err = measure(ctx, &r, filepath.Join(root, "run", "rewindspace", "daemon.sock"), ws, exited, copied.Add(youngWait), opts)
	r.Machine.LoadAfter = loadAvg()
	w := stopWatch()
	if w.Tripped {
		return Result{}, fmt.Errorf("MemAvailable %d MiB, under %d MiB: daemon stopped", w.LowMem/mib, memFloor/mib)
	}
	if ctx.Err() != nil {
		return Result{}, fmt.Errorf("interrupted: %w", context.Cause(ctx))
	}
	if err != nil {
		return Result{}, fmt.Errorf("%w\ndaemon stderr:\n%s", err, stderr.String())
	}
	if _, r.Metrics.StoreBytes, err = countTree(filepath.Join(root, "data")); err != nil {
		return Result{}, err
	}
	r.Metrics.setRates(r.Scope.Bytes)
	r.Metrics.PeakRSSMiB = float64(w.PeakRSS) / mib
	r.Metrics.VmHWMMiB = float64(w.HWM) / mib
	r.Metrics.RSSSamples = w.Samples
	return r, nil
}

// measure counts the scope of ws with workspace.probe, registers it with
// the daemon at sock once the time is after registerAt, waits for
// Protected, runs the barriers and shuts the daemon down.
func measure(ctx context.Context, r *Result, sock, ws string, exited <-chan struct{}, registerAt time.Time, opts runOptions) error {
	var cl *rpcClient
	for deadline := time.Now().Add(10 * time.Second); ; {
		conn, err := net.Dial("unix", sock)
		if err == nil {
			cl = &rpcClient{conn: conn, r: bufio.NewReader(conn)}
			defer conn.Close()
			break
		}
		select {
		case <-exited:
			return errors.New("daemon exited before it was ready")
		default:
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("daemon not ready after 10 s: %w", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cl.call(proto.MethodHello, proto.HelloParams{Client: "bench-harness", ClientVersion: "0", Protocol: proto.ProtocolVersion}, nil); err != nil {
		return err
	}

	var probe proto.WorkspaceProbeResult
	if err := cl.call(proto.MethodWorkspaceProbe, proto.WorkspaceProbeParams{Root: ws}, &probe); err != nil {
		return err
	}
	switch {
	case !probe.Supported:
		return fmt.Errorf("the daemon refuses %s (%s): %s; set TMPDIR to an ext4, btrfs or xfs folder", ws, probe.FSType, probe.Reason)
	case probe.Estimate == nil || probe.Estimate.Partial || probe.Estimate.Bytes == 0:
		return fmt.Errorf("workspace.probe gave no full scope count: %+v", probe.Estimate)
	}
	r.Scope = ScopeInfo{Files: probe.Estimate.Files, Bytes: probe.Estimate.Bytes}
	if err := sleepCtx(ctx, time.Until(registerAt)); err != nil {
		return err
	}

	start := time.Now()
	var reg proto.WorkspaceRegisterResult
	if err := cl.call(proto.MethodWorkspaceRegister, proto.WorkspaceRegisterParams{Root: ws}, &reg); err != nil {
		return err
	}
	var st proto.WorkspaceStatusResult
	for {
		if err := cl.call(proto.MethodWorkspaceStatus, proto.WorkspaceStatusParams(reg), &st); err != nil {
			return err
		}
		if st.Ingest != nil {
			r.Metrics.IngestFiles = st.Ingest.FilesTotal
		}
		if st.State == proto.StateProtected {
			break
		}
		if err := stateError(st); err != nil {
			return err
		}
		if time.Since(start) > opts.timeout {
			return fmt.Errorf("not Protected after %s: %+v", opts.timeout, st)
		}
		if err := sleepCtx(ctx, 50*time.Millisecond); err != nil {
			return err
		}
	}
	r.Metrics.IngestTimeS = time.Since(start).Seconds()

	var ms []float64
	for range opts.barriers {
		var b proto.CheckpointBarrierResult
		t := time.Now()
		if err := cl.call(proto.MethodCheckpointBarrier, proto.CheckpointBarrierParams{WorkspaceID: reg.WorkspaceID}, &b); err != nil {
			return err
		}
		ms = append(ms, float64(time.Since(t).Microseconds())/1000)
		if !b.BarrierOK {
			return fmt.Errorf("barrier on the idle workspace not ok: %+v", b)
		}
	}
	r.Metrics.BarrierLatencyMS = percentiles(ms)

	if err := cl.call(proto.MethodShutdown, nil, nil); err != nil {
		return err
	}
	select {
	case <-exited:
		return nil
	case <-time.After(30 * time.Second):
		return errors.New("daemon did not exit within 30 s of daemon.shutdown")
	}
}

// sleepCtx sleeps for d, or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// stateError fails a workspace whose state waiting does not resolve:
// Unprotected, with its causes.
func stateError(st proto.WorkspaceStatusResult) error {
	if st.State != proto.StateUnprotected {
		return nil
	}
	var causes []string
	for _, r := range st.Reasons {
		causes = append(causes, r.Cause)
	}
	return fmt.Errorf("workspace unprotected: %s", strings.Join(causes, ", "))
}

// dirtyFromStatus reads git status --porcelain --untracked-files=all: a
// change to a tracked file, or an untracked .go file, which go build
// compiles in, makes the tree dirty.
func dirtyFromStatus(porcelain string) bool {
	for line := range strings.Lines(porcelain) {
		line = strings.TrimRight(line, "\n")
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "?? ") || strings.HasSuffix(line, ".go") {
			return true
		}
	}
	return false
}

// rpcClient is a JSON-RPC 2.0 client over the daemon's socket, one line
// per message.
type rpcClient struct {
	conn net.Conn
	r    *bufio.Reader
	id   int
}

// call sends method with params and decodes the result into out, unless
// out is nil.
func (c *rpcClient) call(method string, params, out any) error {
	c.id++
	req := map[string]any{"jsonrpc": "2.0", "id": c.id, "method": method}
	if params != nil {
		req["params"] = params
	}
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	c.conn.SetDeadline(time.Now().Add(time.Minute))
	if _, err := c.conn.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	type message struct {
		ID     int             `json:"id"`
		Method string          `json:"method"` // set in a notification
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	var reply message
	// Notifications the daemon sends after the hello come between the
	// replies; skip them.
	for {
		line, err := c.r.ReadBytes('\n')
		if err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
		reply = message{}
		if err := json.Unmarshal(line, &reply); err != nil {
			return fmt.Errorf("%s: reply %q: %w", method, line, err)
		}
		if reply.Method == "" {
			break
		}
	}
	if reply.ID != c.id {
		return fmt.Errorf("%s: reply id %d, want %d", method, reply.ID, c.id)
	}
	if reply.Error != nil {
		return fmt.Errorf("%s: error %d: %s", method, reply.Error.Code, reply.Error.Message)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(reply.Result, out)
}

// source names where the corpus came from.
func source(c Corpus) string {
	s := c.GitURL + "@" + c.GitCommit
	if c.GitPath != "" {
		s += ":" + c.GitPath
	}
	if c.GenerateFiles > 0 {
		s += fmt.Sprintf(" + %d generated files", c.GenerateFiles)
	}
	return s
}

// gitInfo is the HEAD commit of repo and whether the tree differs from
// it (dirtyFromStatus).
func gitInfo(repo string) (GitInfo, error) {
	head, err := git(repo, "rev-parse", "HEAD")
	if err != nil {
		return GitInfo{}, err
	}
	status, err := git(repo, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return GitInfo{}, err
	}
	return GitInfo{Commit: strings.TrimSpace(head), Dirty: dirtyFromStatus(status)}, nil
}

// machine describes this machine, under the given name.
func machine(name string) Machine {
	m := Machine{Name: name, CPUs: runtime.NumCPU(), Go: runtime.Version(), GOMAXPROCS: runtime.GOMAXPROCS(0), LoadBefore: loadAvg()}
	if b, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for line := range strings.Lines(string(b)) {
			if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "model name" {
				m.CPU = strings.TrimSpace(v)
				break
			}
		}
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		if n, err := kbField(string(b), "MemTotal"); err == nil {
			m.MemTotalMiB = n / mib
		}
	}
	if b, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		m.Kernel = strings.TrimSpace(string(b))
	}
	return m
}

func memAvailable() (int64, error) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	return kbField(string(b), "MemAvailable")
}

// loadAvg is the 1, 5 and 15 minute load average.
func loadAvg() string {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return ""
	}
	f := strings.Fields(string(b))
	return strings.Join(f[:min(3, len(f))], " ")
}
