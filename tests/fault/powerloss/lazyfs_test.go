package powerloss

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// lazyfsEnv names the lazyfs binary. Without it every test here skips.
const lazyfsEnv = "RWS_LAZYFS"

// lazyfsBin returns the lazyfs binary, or skips the test when LazyFS
// cannot run here.
func lazyfsBin(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("no power-loss run on macOS (G1): LazyFS is Linux only")
	}
	bin := os.Getenv(lazyfsEnv)
	if bin == "" {
		t.Skipf("power-loss tests need LazyFS: set %s to the lazyfs binary (tests/fault/powerloss/build-lazyfs.sh builds one, docs/spikes/S6.md)", lazyfsEnv)
	}
	if _, err := os.Stat(bin); err != nil {
		t.Fatalf("%s=%s: %v", lazyfsEnv, bin, err)
	}
	if _, err := os.Stat("/dev/fuse"); err != nil {
		t.Fatalf("%s is set but FUSE is missing: %v", lazyfsEnv, err)
	}
	if _, err := exec.LookPath("fusermount3"); err != nil {
		t.Fatalf("%s is set but fusermount3 is missing: %v", lazyfsEnv, err)
	}
	return bin
}

// lazyfs is one LazyFS process and its mount. Files written under mnt
// reach root only when they are fsynced (or when a torn fault persists a
// part of them), so root is what a disk holds after a power loss. Name
// operations (create, rename, link, unlink) go to root at once: LazyFS
// does not lose them (docs/spikes/S6.md).
type lazyfs struct {
	mnt, root string
	fifo      string // the faults FIFO
	log       string // LazyFS's log: it acknowledges faults there
	cmd       *exec.Cmd
	exited    chan struct{} // closed when the LazyFS process has exited
}

// mountLazyFS starts LazyFS over the folder root in a new temporary
// folder, with the [[injection]] tables of injections in its config. The
// mount is always taken away when the test ends, also on failure.
func mountLazyFS(t *testing.T, root, injections string) *lazyfs {
	t.Helper()
	bin := lazyfsBin(t)
	// LazyFS takes a config path that holds "-o" (any case) for a FUSE
	// option and falls back to config/default.toml, and t.TempDir names
	// hold the test name, so the folder gets a name of its own.
	dir, err := os.MkdirTemp("", "rws-lazyfs")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(dir), "-o") {
		t.Fatalf("LazyFS cannot take a config path with -o in it: %s (set TMPDIR)", dir)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	l := &lazyfs{
		mnt:    filepath.Join(dir, "mnt"),
		root:   root,
		fifo:   filepath.Join(dir, "faults.fifo"),
		log:    filepath.Join(dir, "lazyfs.log"),
		exited: make(chan struct{}),
	}
	if err := os.Mkdir(l.mnt, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "lazyfs.toml")
	conf := fmt.Sprintf(`[faults]
fifo_path=%q
[cache]
apply_eviction=false
[cache.simple]
custom_size="256mb"
blocks_per_page=1
[filesystem]
log_all_operations=false
logfile=%q
%s`, l.fifo, l.log, injections)
	if err := os.WriteFile(cfg, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := os.Create(filepath.Join(dir, "lazyfs.out"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	// No allow_other: it needs user_allow_other in /etc/fuse.conf, and
	// only this user touches the mount.
	l.cmd = exec.Command(bin, l.mnt, "--config-path", cfg,
		"-o", "modules=subdir", "-o", "subdir="+root, "-f")
	l.cmd.Stdout, l.cmd.Stderr = out, out
	if err := l.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = l.cmd.Wait(); close(l.exited) }()
	t.Cleanup(func() { l.unmount(t) })
	for deadline := time.Now().Add(10 * time.Second); !l.mounted(t); {
		select {
		case <-l.exited:
			t.Fatalf("lazyfs exited before it mounted %s:\n%s", l.mnt, l.logs())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("lazyfs did not mount %s in 10 s:\n%s", l.mnt, l.logs())
		}
	}
	return l
}

// mounted reports whether a filesystem is mounted at l.mnt.
func (l *lazyfs) mounted(t *testing.T) bool {
	t.Helper()
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) > 4 && f[4] == l.mnt {
			return true
		}
	}
	return false
}

// clearCache drops every unsynced write, as a power loss does, and
// returns once LazyFS logged that it is done. (The acknowledgment FIFO
// of LazyFS is opened once at its start and blocks it until a reader
// comes, so the log is simpler to wait on.)
func (l *lazyfs) clearCache(t *testing.T) {
	t.Helper()
	const cleared = "cache is cleared"
	before := l.count(t, cleared)
	errc := make(chan error, 1)
	go func() {
		f, err := os.OpenFile(l.fifo, os.O_WRONLY, 0)
		if err != nil {
			errc <- err
			return
		}
		_, err = f.WriteString("lazyfs::clear-cache\n")
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		errc <- err
	}()
	deadline := time.After(10 * time.Second)
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("lazyfs clear-cache: %v\n%s", err, l.logs())
		}
	case <-deadline:
		t.Fatalf("lazyfs clear-cache: the faults FIFO took no command in 10 s\n%s", l.logs())
	}
	for l.count(t, cleared) == before {
		select {
		case <-deadline:
			t.Fatalf("lazyfs clear-cache: not done in 10 s\n%s", l.logs())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// count returns how often s occurs in the LazyFS log.
func (l *lazyfs) count(t *testing.T, s string) int {
	t.Helper()
	b, err := os.ReadFile(l.log)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return strings.Count(string(b), s)
}

// unmount takes the mount away and stops LazyFS. It may run more than
// once. A LazyFS that a fault killed leaves its mount point dead
// (ENOTCONN), so a lazy unmount follows a failed one.
func (l *lazyfs) unmount(t *testing.T) {
	t.Helper()
	if l.mounted(t) {
		if err := exec.Command("fusermount3", "-u", l.mnt).Run(); err != nil {
			if out, err := exec.Command("fusermount3", "-uz", l.mnt).CombinedOutput(); err != nil {
				t.Errorf("fusermount3 -uz %s: %v %s", l.mnt, err, out)
			}
		}
	}
	select {
	case <-l.exited:
	case <-time.After(10 * time.Second):
		_ = l.cmd.Process.Signal(syscall.SIGKILL)
		<-l.exited
	}
	if l.mounted(t) {
		t.Errorf("%s is still mounted", l.mnt)
	}
}

// logs returns what LazyFS wrote, for failure messages.
func (l *lazyfs) logs() string {
	var b strings.Builder
	for _, p := range []string{l.log, filepath.Join(filepath.Dir(l.log), "lazyfs.out")} {
		data, err := os.ReadFile(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		fmt.Fprintf(&b, "== %s\n%s", filepath.Base(p), tail(data, 40))
	}
	return b.String()
}

func tail(b []byte, n int) string {
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	return strings.Join(lines[max(len(lines)-n, 0):], "\n") + "\n"
}

// TestLazyFSLosesUnsyncedWrites checks the harness itself: after a
// clear-cache, root keeps the fsynced bytes of a file and loses the rest.
func TestLazyFSLosesUnsyncedWrites(t *testing.T) {
	root := t.TempDir()
	l := mountLazyFS(t, root, "")
	f, err := os.Create(filepath.Join(l.mnt, "f"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("synced\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("unsynced\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(l.mnt, "f")); err != nil || string(got) != "synced\nunsynced\n" {
		t.Fatalf("read through the mount before the fault: %q, %v", got, err)
	}
	l.clearCache(t)
	l.unmount(t)
	if got, err := os.ReadFile(filepath.Join(root, "f")); err != nil || string(got) != "synced\n" {
		t.Fatalf("root after clear-cache: %q, %v; want only the synced bytes", got, err)
	}
}
