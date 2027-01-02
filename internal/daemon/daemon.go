// Package daemon runs the Rewindspace daemon: one instance per OS user,
// serving newline-delimited JSON-RPC 2.0 on an owner-only Unix socket
// (docs/phases/phase-0-foundation.md section 4.1).
package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/daemon/platform"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// File names inside the state and log directories.
const (
	SocketName = "daemon.sock"
	LockName   = "daemon.lock"
	LogName    = "daemon.log"
	// objectTempDirName holds the temp files of object.read (T1.4.7).
	objectTempDirName = "tmp"
)

// Paths are the directories the daemon uses (docs/02-architecture.md
// section 2.2).
type Paths struct {
	StateDir string // lock and socket
	LogDir   string // daemon.log
	// DataDir is the store ($DATA_DIR). It is empty when neither HOME nor
	// XDG_DATA_HOME is set; only commands that use the store need it.
	DataDir string
}

// DefaultPaths resolves Paths from the environment. Relative XDG values are
// ignored, as the XDG Base Directory spec requires.
func DefaultPaths(getenv func(string) string) (Paths, error) {
	xdg := func(key string) string {
		if v := getenv(key); filepath.IsAbs(v) {
			return v
		}
		return ""
	}
	home := getenv("HOME")
	var p Paths
	p.StateDir = capture.StateDir(getenv)
	if d := xdg("XDG_STATE_HOME"); d != "" {
		p.LogDir = filepath.Join(d, "rewindspace", "logs")
	} else if home != "" {
		p.LogDir = filepath.Join(home, ".local", "state", "rewindspace", "logs")
	}
	if d := xdg("XDG_DATA_HOME"); d != "" {
		p.DataDir = filepath.Join(d, "rewindspace")
	} else if home != "" {
		p.DataDir = filepath.Join(home, ".local", "share", "rewindspace")
	}
	if p.StateDir == "" || p.LogDir == "" {
		return Paths{}, errors.New("cannot find the state directory: set HOME or XDG_RUNTIME_DIR and XDG_STATE_HOME")
	}
	return p, nil
}

// AlreadyRunningError is returned by Run when another daemon holds the lock.
type AlreadyRunningError struct {
	PID int // 0 if the running daemon has not written its pid yet
}

func (e *AlreadyRunningError) Error() string {
	if e.PID <= 0 {
		return "already running (pid unknown)"
	}
	return fmt.Sprintf("already running (pid %d)", e.PID)
}

// materializeOff is a variable so a test can replace it.
var materializeOff = platform.MaterializeOff

// Run starts the daemon and serves until ctx is done or a client sends
// daemon.shutdown. On return the socket is removed and the lock released.
func Run(ctx context.Context, p Paths, version string) error {
	lock, err := Lock(p.StateDir)
	if err != nil {
		return err
	}
	// Closing the file releases the flock. The lock file itself stays:
	// deleting it would let two daemons lock two different files.
	defer lock.Close()
	// Under the lock no other daemon of this state folder has a watcher.
	staleErr := removeStaleSync(p.StateDir)

	if err := privateDir(p.LogDir); err != nil {
		return err
	}
	logFile, err := openPrivate(filepath.Join(p.LogDir, LogName), os.O_WRONLY|os.O_CREATE|os.O_APPEND)
	if err != nil {
		return err
	}
	defer logFile.Close()
	log := slog.New(slog.NewJSONHandler(logFile, nil))
	// Before any file of a workspace is read (T1.10.7). On failure a file
	// marked as not downloaded is still not opened.
	if err := materializeOff(); err != nil {
		log.Error("cannot turn off the download of cloud files", "err", err)
	}
	if staleErr != nil {
		log.Warn("removing old sync folders failed", "err", staleErr)
	}

	reg := newRegistry(p.DataDir, store.OSKeychain{}, log)
	reg.tmpDir = filepath.Join(p.StateDir, objectTempDirName)
	// The runtime collects harder as the heap nears this soft limit, below
	// the RSS ceiling (engineering standards section 1, P1-FR-73). The
	// start line logs the limit the runtime reports back.
	ceiling := reg.res.ceiling.Load()
	debug.SetMemoryLimit(memoryLimit(ceiling))
	reg.start(ctx)
	defer reg.stop()

	sockPath := filepath.Join(p.StateDir, SocketName)
	ln, err := listen(sockPath)
	if err != nil {
		log.Error("listen failed", "socket", sockPath, "err", err)
		return err
	}
	log.Info("daemon started", "pid", os.Getpid(), "version", version,
		"protocol", proto.ProtocolVersion, "socket", sockPath,
		"rss_ceiling", ceiling, "memory_limit", debug.SetMemoryLimit(-1))
	reason := newServer(version, log, reg).serve(ctx, ln)
	log.Info("daemon stopped", "reason", reason)
	return nil
}

// removeStaleSync removes the sync folders that the watchers of macOS
// (capture.NewWatcher) left in stateDir, or in the temporary folder they
// fall back to, when a daemon crashed. A watcher of another daemon that
// loses its folder in the temporary one makes it again.
func removeStaleSync(stateDir string) error {
	var errs []error
	for _, dir := range []string{stateDir, os.TempDir()} {
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
		for _, e := range entries {
			if e.IsDir() && strings.HasPrefix(e.Name(), capture.SyncDirPrefix) {
				errs = append(errs, os.RemoveAll(filepath.Join(dir, e.Name())))
			}
		}
	}
	return errors.Join(errs...)
}

// Lock takes the daemon lock, $STATE_DIR/daemon.lock in stateDir, as the
// daemon does at start, creating stateDir (0700) when it is missing. A lock
// that another process holds is an *AlreadyRunningError. Closing the file
// releases the lock. rws fsck holds it, so no daemon writes the store
// while it runs.
func Lock(stateDir string) (*os.File, error) {
	if err := privateDir(stateDir); err != nil {
		return nil, err
	}
	return acquireLock(filepath.Join(stateDir, LockName))
}

// privateDir creates dir with mode 0700, or tightens an existing one to
// 0700. It refuses a symlink or a directory owned by another user, so the
// socket never lands where someone else controls it.
func privateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s is owned by uid %d, not by this user", dir, st.Uid)
	}
	if fi.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// openPrivate opens a file with mode 0600, also tightening an existing one.
func openPrivate(path string, flag int) (*os.File, error) {
	f, err := os.OpenFile(path, flag, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// acquireLock takes flock(LOCK_EX|LOCK_NB) on path and writes the pid into
// the file. If another process holds the lock it returns an
// AlreadyRunningError with that process's pid.
func acquireLock(path string) (*os.File, error) {
	f, err := openPrivate(path, os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		defer f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, &AlreadyRunningError{PID: lockHolder(f)}
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	// Write first, then truncate: a reader never sees an empty file, only
	// the new pid on the first line.
	pid := []byte(strconv.Itoa(os.Getpid()) + "\n")
	if _, err := f.WriteAt(pid, 0); err != nil {
		f.Close()
		return nil, err
	}
	if err := f.Truncate(int64(len(pid))); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// lockHolder reads the pid of the daemon that holds the lock. The holder
// writes it right after it takes the lock, so a short wait covers a file
// that is still empty.
func lockHolder(f *os.File) int {
	buf := make([]byte, 32)
	for range 20 {
		n, _ := f.ReadAt(buf, 0)
		line, _, _ := strings.Cut(string(buf[:n]), "\n")
		if pid, err := strconv.Atoi(line); err == nil && pid > 0 {
			return pid
		}
		time.Sleep(5 * time.Millisecond)
	}
	return 0
}

// bindHook, when set by a test, runs in listen right before the socket is
// bound, so a test can do what another goroutine might do at that moment.
var bindHook func()

// listen binds the Unix socket with mode 0600. The caller holds the lock,
// so a socket file left at path has no daemon behind it and is removed.
// The directory of path must be private (privateDir).
func listen(path string) (*net.UnixListener, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("remove stale socket: %w", err)
	}
	// bind creates the socket file with 0777 &^ umask; chmod narrows it
	// right after. Nobody else can reach the file in between: its directory
	// is 0700 and owned by this user. Narrowing the umask instead would
	// change it for every goroutine, and capture goroutines that create
	// 0700 folders run by now.
	if bindHook != nil {
		bindHook()
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, fmt.Errorf("chmod socket: %w", err)
	}
	// Close unlinks the socket file; shutdown relies on that.
	ln.SetUnlinkOnClose(true)
	return ln, nil
}
