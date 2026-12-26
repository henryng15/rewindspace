package main

// T1.6.4, P1-FR-84: the daemon makes no network calls. It runs in a new
// network namespace, which holds only a loopback interface that is down,
// under a seccomp filter that kills it on the first socket that is not a
// Unix socket. The namespace shows that nothing needs the network; the
// filter also catches a call whose error the daemon ignores.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/proto"
)

const (
	// noNetworkExec names the program a child of the test binary runs
	// under the filter.
	noNetworkExec = "RWS_NONET_EXEC"
	// noNetworkDial makes a child of the test binary open a network
	// socket, to prove the filter is in force.
	noNetworkDial = "RWS_NONET_DIAL"
)

// noNetworkChild is the child side of these tests; TestMain calls it.
func noNetworkChild() {
	if bin := os.Getenv(noNetworkExec); bin != "" {
		os.Unsetenv(noNetworkExec)
		// The filter belongs to the thread, and the exec keeps the filter
		// of the thread that calls it.
		runtime.LockOSThread()
		err := denyNetworkSockets()
		if err == nil {
			err = syscall.Exec(bin, []string{bin}, os.Environ())
		}
		fmt.Fprintln(os.Stderr, "no-network child:", err)
		os.Exit(1)
	}
	if os.Getenv(noNetworkDial) != "" {
		_, err := net.Dial("udp", "127.0.0.1:9")
		fmt.Fprintln(os.Stderr, "network socket not stopped:", err)
		os.Exit(1)
	}
}

// denyNetworkSockets installs a seccomp filter that kills the process when
// it makes a socket of a family other than AF_UNIX.
func denyNetworkSockets() error {
	arch, ok := map[string]uint32{"amd64": unix.AUDIT_ARCH_X86_64, "arm64": unix.AUDIT_ARCH_AARCH64}[runtime.GOARCH]
	if !ok {
		return fmt.Errorf("no seccomp filter for %s", runtime.GOARCH)
	}
	const (
		load  = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		equal = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		ret   = unix.BPF_RET | unix.BPF_K
	)
	// The offsets are those of struct seccomp_data: nr, arch, args[0].
	filter := []unix.SockFilter{
		{Code: load, K: 4},
		{Code: equal, K: arch, Jf: 4}, // another ABI: kill
		{Code: load, K: 0},
		{Code: equal, K: unix.SYS_SOCKET, Jf: 3}, // another call: allow
		{Code: load, K: 16},
		{Code: equal, K: unix.AF_UNIX, Jt: 1},
		{Code: ret, K: unix.SECCOMP_RET_KILL_PROCESS},
		{Code: ret, K: unix.SECCOMP_RET_ALLOW},
	}
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("no_new_privs: %w", err)
	}
	if err := unix.Prctl(unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&prog)), 0, 0); err != nil {
		return fmt.Errorf("seccomp: %w", err)
	}
	return nil
}

// noNetworkNS puts cmd in new user and network namespaces, as the same
// user.
func noNetworkNS(cmd *exec.Cmd) {
	uid, gid := os.Getuid(), os.Getgid()
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: uid, HostID: uid, Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: gid, HostID: gid, Size: 1}},
	}
}

// needNoNetwork skips the test where the namespaces are refused, and fails
// it on CI, where it must run. A skip for another reason fails on CI too.
func needNoNetwork(t *testing.T) {
	t.Helper()
	ci := os.Getenv("CI") != ""
	t.Cleanup(func() {
		if ci && t.Skipped() {
			t.Error("this test must not be skipped on CI")
		}
	})
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	noNetworkNS(cmd)
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			t.Fatalf("child in new namespaces: %v", err)
		}
		t.Skipf("cannot start a process in new user and network namespaces: %v", err)
	}
}

// The filter stops a process that opens a network socket, so a passing
// TestNoNetwork means the daemon opened none.
func TestNoNetworkFilter(t *testing.T) {
	needNoNetwork(t)
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), noNetworkExec+"="+os.Args[0], noNetworkDial+"=1")
	noNetworkNS(cmd)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("child: %v, want death by SIGSYS\n%s", err, out)
	}
	if ws := exit.Sys().(syscall.WaitStatus); !ws.Signaled() || ws.Signal() != syscall.SIGSYS {
		t.Fatalf("child: %v, want death by SIGSYS\n%s", err, out)
	}
}

// P1-FR-84: the daemon starts, registers a Git repository, captures it,
// answers and stops without a network, and logs no error.
func TestNoNetwork(t *testing.T) {
	needNoNetwork(t)
	root := workspace(t)
	if out, err := exec.Command("git", "init", "--quiet", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("a.txt", "before the daemon")

	e := newEnv(t)
	cmd := e.command()
	cmd.Env = append(cmd.Env, noNetworkExec+"="+bin)
	cmd.Path, cmd.Args = os.Args[0], []string{os.Args[0]}
	noNetworkNS(cmd)
	// Registered before startCmd, so it runs after the daemon has ended.
	var p *proc
	t.Cleanup(func() {
		if p == nil || p.cmd.ProcessState == nil {
			return
		}
		if ws := p.cmd.ProcessState.Sys().(syscall.WaitStatus); ws.Signaled() && ws.Signal() == syscall.SIGSYS {
			t.Error("the daemon was killed for opening a network socket (P1-FR-84)")
		}
	})
	p = startCmd(t, e, cmd)
	checkIsolated(t, p.cmd.Process.Pid)

	c := dial(t, e)
	call := func(method string, params, result any) {
		t.Helper()
		r := mustCall(t, c, method, params)
		if r.Error != nil {
			t.Fatalf("%s: %+v", method, r.Error)
		}
		if result != nil {
			if err := json.Unmarshal(r.Result, result); err != nil {
				t.Fatalf("%s: %v", method, err)
			}
		}
	}
	barrier := func(id string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			var res proto.CheckpointBarrierResult
			call(proto.MethodCheckpointBarrier, proto.CheckpointBarrierParams{WorkspaceID: id, TimeoutMS: 3000}, &res)
			if res.BarrierOK {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("barrier not ok: %+v", res.Gaps)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	// On its own connection: after a hello the daemon also sends
	// notifications, which this test client does not read.
	checkHello(t, e)
	call(proto.MethodWorkspaceProbe, proto.WorkspaceProbeParams{Root: root}, nil)
	id := registerID(t, c, root, false)
	barrier(id)
	write("a.txt", "changed under the daemon")
	write("b.txt", "new")
	barrier(id)
	call(proto.MethodSettingsSet, proto.SettingsSetParams{WorkspaceID: id, Key: "exclude", Value: json.RawMessage(`["dist/"]`)}, nil)
	barrier(id)
	call(proto.MethodWorkspaceStatus, proto.WorkspaceStatusParams{WorkspaceID: id}, nil)
	call(proto.MethodStatus, nil, nil)
	stop(t, e, p)

	// The log line of a clean stop is there, so the whole run was read.
	for _, l := range waitLog(t, e, "daemon stopped", "", nil) {
		msg, _ := l["msg"].(string)
		if l["level"] == "ERROR" || strings.HasPrefix(msg, "cannot ask Git") {
			t.Errorf("daemon log: %v", l)
		}
	}
}

// checkIsolated fails unless the process has its own network namespace with
// only a loopback interface, and runs under a seccomp filter.
func checkIsolated(t *testing.T, pid int) {
	t.Helper()
	proc := fmt.Sprintf("/proc/%d/", pid)
	own, err := os.Readlink("/proc/self/ns/net")
	if err != nil {
		t.Fatal(err)
	}
	if ns, err := os.Readlink(proc + "ns/net"); err != nil || ns == own {
		t.Fatalf("daemon network namespace %q (%v), want one other than %q", ns, err, own)
	}
	dev, err := os.ReadFile(proc + "net/dev")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, line := range strings.Split(string(dev), "\n") {
		if name, _, ok := strings.Cut(line, ":"); ok {
			names = append(names, strings.TrimSpace(name))
		}
	}
	if len(names) != 1 || names[0] != "lo" {
		t.Fatalf("daemon network interfaces %v, want only lo", names)
	}
	status, err := os.ReadFile(proc + "status")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(status), "\nSeccomp:\t2\n") {
		t.Fatal("the daemon does not run under a seccomp filter")
	}
}
