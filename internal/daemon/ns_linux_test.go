package daemon

// The tests and test helpers that need Linux user and mount namespaces.

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/mounts"
)

// runInUserNS runs the test named test again in a child process in a new
// user namespace, where the child is root and may set the namespace's own
// inotify limits. The child finds root in the environment variable env.
// It skips where unprivileged user namespaces are refused, and fails if
// the child fails.
func runInUserNS(t *testing.T, test, env, root string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+test+"$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), env+"="+root)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err != nil && !errors.As(err, &exit):
		t.Skipf("cannot start a process in a new user namespace: %v", err)
	case err != nil:
		t.Fatalf("child: %v\n%s", err, out)
	case strings.Contains(string(out), "--- SKIP"):
		t.Skipf("child skipped:\n%s", out)
	case !strings.Contains(string(out), "--- PASS: "+test):
		t.Fatalf("child did not run the test:\n%s", out)
	}
	t.Logf("child:\n%s", out)
}

// runInMountNS runs the test named test again in a child process in a new
// user and mount namespace (unshare -rm), where the child is root and may
// mount a tmpfs or bind mount a folder. The child finds value in the
// environment variable env. Where such namespaces are refused it skips,
// except under CI (CI=true), where it fails, so CI always runs the test.
func runInMountNS(t *testing.T, test, env, value string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+test+"$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), env+"="+value)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	skip := t.Skipf
	if os.Getenv("CI") == "true" {
		skip = t.Fatalf
	}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err != nil && !errors.As(err, &exit):
		skip("cannot start a process in a new user and mount namespace: %v", err)
	case err != nil:
		t.Fatalf("child: %v\n%s", err, out)
	case strings.Contains(string(out), "--- SKIP"):
		skip("child skipped:\n%s", out)
	case !strings.Contains(string(out), "--- PASS: "+test):
		t.Fatalf("child did not run the test:\n%s", out)
	}
}

func mountTmpfs(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount("none", dir, "tmpfs", 0, ""); err != nil {
		mountRefused(t, err)
		t.Fatalf("mount a tmpfs on %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = unix.Unmount(dir, unix.MNT_DETACH) }) // before TempDir removes it
}

func bindMount(t *testing.T, from, to string) {
	t.Helper()
	if err := os.MkdirAll(to, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount(from, to, "", unix.MS_BIND, ""); err != nil {
		mountRefused(t, err)
		t.Fatalf("bind mount %s on %s: %v", from, to, err)
	}
	t.Cleanup(func() { _ = unix.Unmount(to, unix.MNT_DETACH) })
}

// mountRefused skips the test, in the child of runInMountNS, when the
// namespace may not mount (EPERM or EACCES), as on Ubuntu 23.10 and later,
// where AppArmor gives an unprivileged user namespace no capabilities.
// Under CI (CI=true) it does not skip: the caller fails.
func mountRefused(t *testing.T, err error) {
	t.Helper()
	if (errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES)) && os.Getenv("CI") != "true" {
		t.Skipf("the user and mount namespace may not mount (AppArmor restricts unprivileged user namespaces?): %v", err)
	}
}

func umount(t *testing.T, dir string) {
	t.Helper()
	if err := unix.Unmount(dir, 0); err != nil {
		t.Fatalf("unmount %s: %v", dir, err)
	}
}

// T1.2.16 review (4): a mount with an empty source does not break the
// mount table.
func TestEmptySourceMountTable(t *testing.T) {
	if !inMountNS(t) {
		return
	}
	_, root := nsRegistry(t)
	d := filepath.Join(root, "e")
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount("", d, "tmpfs", 0, ""); err != nil {
		mountRefused(t, err)
		t.Fatalf("mount: %v", err)
	}
	t.Cleanup(func() { _ = unix.Unmount(d, unix.MNT_DETACH) })
	list, err := readMountTable()
	if err != nil {
		t.Fatalf("readMountTable: %v", err)
	}
	if m, ok := mounts.For(list, d); !ok || m.Dir != d || m.Type != "tmpfs" || m.Device != "" {
		t.Errorf("mount on %s = %+v, want a tmpfs with an empty source", d, m)
	}
}
