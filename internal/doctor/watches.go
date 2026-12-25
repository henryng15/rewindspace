package doctor

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/mounts"
)

// Watch is one inotify watch from a /proc/<pid>/fdinfo file: the device
// and inode it is on.
type Watch struct {
	Major, Minor uint32
	Ino          uint64
}

// ParseFdinfo returns the inotify watches of one /proc/<pid>/fdinfo/<fd>
// file, one per "inotify wd:" line. The kernel prints the device as its
// internal dev_t, major << 20 | minor. The fdinfo of any other kind of
// file has no watches.
func ParseFdinfo(r io.Reader) ([]Watch, error) {
	var out []Watch
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "inotify ") {
			continue
		}
		var ino, sdev uint64
		var haveIno, haveDev bool
		for _, f := range strings.Fields(line)[1:] {
			k, v, _ := strings.Cut(f, ":")
			var err error
			switch k {
			case "ino":
				ino, err = strconv.ParseUint(v, 16, 64)
				haveIno = err == nil
			case "sdev":
				sdev, err = strconv.ParseUint(v, 16, 32)
				haveDev = err == nil
			}
			if err != nil {
				break
			}
		}
		if !haveIno || !haveDev {
			return nil, fmt.Errorf("malformed inotify line %q", line)
		}
		out = append(out, Watch{Major: uint32(sdev >> 20), Minor: uint32(sdev & (1<<20 - 1)), Ino: ino})
	}
	return out, sc.Err()
}

// maxWorkspaceDirs bounds the walk of the workspace, so rws doctor stays
// quick on a huge tree (C-LARGE has about 6.3k directories). A var so tests
// can lower it.
var maxWorkspaceDirs = 50000

// dirIdentity returns the device and inode of a directory, false when the
// entry has no stat data. A var so tests can place a mount boundary.
var dirIdentity = func(d fs.DirEntry) (Watch, bool) {
	info, err := d.Info()
	if err != nil {
		return Watch{}, false
	}
	return WatchOf(info)
}

// WatchOf returns the device and inode a watch on the file of info would
// have, false when info has no stat data.
func WatchOf(info fs.FileInfo) (Watch, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return Watch{}, false
	}
	return Watch{Major: unix.Major(st.Dev), Minor: unix.Minor(st.Dev), Ino: st.Ino}, true
}

// Budget is the in-use side of the watch budget check (phase 1 section
// 5.4), shared by rws doctor and the registration probe.
type Budget struct {
	InUse int64 // watches of the user, each counted once
	Max   int64 // fs.inotify.max_user_watches
	// Daemon holds the watches of the daemon's own instances: a
	// workspace directory among them is part of InUse already.
	Daemon map[Watch]bool
	// Partial is set when a process of the user could not be read, so
	// InUse is a lower bound.
	Partial bool
}

// UserBudget counts the watches user uid has in use from fsys's /proc,
// with the daemon's own in Daemon, and reads the limit.
func UserBudget(fsys fs.FS, uid, daemonPID int) (Budget, error) {
	limit, err := parseFile(fsys, ParseLimit, "proc/sys/fs/inotify/max_user_watches")
	if err != nil {
		return Budget{}, err
	}
	n, daemon, partial, err := userWatches(fsys, uid, daemonPID)
	if err != nil {
		return Budget{}, err
	}
	return Budget{InUse: int64(n), Max: limit, Daemon: daemon, Partial: partial}, nil
}

// OverBudget reports whether total watches exceed 80% of limit, where
// rws doctor flags a problem and the probe warns.
func OverBudget(total, limit int64) bool { return 10*total > 8*limit }

// Watches reports the inotify watches that user uid has in use, from the
// fdinfo of every process in /proc, against fs.inotify.max_user_watches,
// plus what watching the workspace at p adds (phase 1 section 5.4). The
// kernel charges a watch to the effective uid of the process that created
// its instance.
//
// Each watch is counted once: /proc/self, /proc/thread-self and the task
// directories repeat a process and are skipped. daemonPID is the pid of
// the running daemon (from daemon.status), 0 when none runs: the
// directories of the workspace its instances already watch are part of
// the in-use count and are not added again. A directory another program
// watches (VS Code) still counts for the workspace, since the daemon
// needs its own watch.
//
// The workspace's directories are the ones the watcher would watch with
// the default excludes (capture.WalkDirs). The walk runs only when the
// shared classifier (internal/mounts) says the path's filesystem is
// supported, since registration refuses the others and a walk over drvfs
// can take minutes. It stays on the device of p, so a walk from / does not
// enter /proc, /sys or /mnt/c, and it stops after maxWorkspaceDirs
// directories, which makes the count "at least".
//
// Where the count is not exact, it errs high, which only warns earlier:
//   - user excludes live in the editor settings, so they are not applied;
//   - an inotify descriptor that was dup'ed or inherited across fork is
//     counted once per descriptor;
//   - on a btrfs subvolume stat reports the subvolume's anonymous device
//     while fdinfo reports the filesystem's, so the daemon's own watches
//     there do not match and its directories count again;
//   - without the daemon's pid every directory counts as new.
//
// It errs low on directories below a nested mount inside the workspace,
// which the watcher watches and this walk does not reach, and when the
// walk stops at the cap or a process of the user cannot be read; the
// last two say "at least". The item is a problem above 80% of the limit,
// with the command to raise it.
func Watches(fsys fs.FS, p string, uid, daemonPID int) Item {
	item := func(v string, problem bool) Item { return Item{Name: "inotify_watches", Value: v, Problem: problem} }
	b, err := UserBudget(fsys, uid, daemonPID)
	if err != nil {
		return item(unknown(err), true)
	}
	limit, inUse, daemon, partial := b.Max, b.InUse, b.Daemon, b.Partial
	pct := func(n int64) int64 { return n * 100 / max(limit, 1) }

	var v string
	total := inUse
	list, err := parseFile(fsys, mounts.Parse, "proc/self/mounts")
	m, found := mounts.For(list, p)
	switch {
	case err != nil || !found:
		v = fmt.Sprintf("%d in use of %d (%d%%); workspace not counted (filesystem unknown)", inUse, limit, pct(total))
	case m.Class().Refused():
		// Exactly when the filesystem or drvfs line of Collect is a problem.
		v = fmt.Sprintf("%d in use of %d (%d%%); workspace not counted (unsupported filesystem: %v)", inUse, limit, pct(total), m.Class())
	default:
		dirs, capped, err := workspaceDirs(fsys, p)
		if err != nil {
			return item(unknown(err), true)
		}
		add := 0
		for _, d := range dirs {
			if !daemon[d] {
				add++
			}
		}
		total += int64(add)
		v = fmt.Sprintf("%d in use + %d for this workspace = %d of %d (%d%%)", inUse, add, total, limit, pct(total))
		if capped {
			partial = true
			v += fmt.Sprintf("; the workspace walk stopped at %d directories", len(dirs))
		}
	}
	if partial {
		v = "at least " + v
	}
	if !OverBudget(total, limit) {
		return item(v, false)
	}
	n := max(1048576, 2*limit)
	for 10*total > 8*n {
		n *= 2
	}
	return item(fmt.Sprintf("%s. Over 80%%: raise the limit with `sudo sysctl -w fs.inotify.max_user_watches=%d`"+
		" and keep it across restarts with `echo fs.inotify.max_user_watches=%d | sudo tee /etc/sysctl.d/60-rewindspace.conf`",
		v, n, n), true)
}

// userWatches counts the watches of the processes of uid in fsys's /proc
// and collects those of daemonPID. partial is set when a process of uid
// could not be read.
func userWatches(fsys fs.FS, uid, daemonPID int) (n int, daemon map[Watch]bool, partial bool, err error) {
	entries, err := fs.ReadDir(fsys, "proc")
	if err != nil {
		return 0, nil, false, fmt.Errorf("/proc: %w", err)
	}
	daemon = map[Watch]bool{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 || !e.IsDir() {
			continue // self, thread-self and the files of /proc
		}
		dir := "proc/" + e.Name()
		euid, err := parseFile(fsys, parseEUID, dir+"/status")
		if err != nil || euid != uid {
			continue // exited meanwhile, or another user's
		}
		fds, err := fs.ReadDir(fsys, dir+"/fdinfo")
		if err != nil {
			partial = partial || !errors.Is(err, fs.ErrNotExist)
			continue
		}
		for _, fd := range fds {
			ws, err := parseFile(fsys, ParseFdinfo, dir+"/fdinfo/"+fd.Name())
			if err != nil {
				partial = partial || !errors.Is(err, fs.ErrNotExist)
				continue
			}
			n += len(ws)
			if pid == daemonPID {
				for _, w := range ws {
					daemon[w] = true
				}
			}
		}
	}
	return n, daemon, partial, nil
}

// parseEUID returns the effective uid from /proc/<pid>/status.
func parseEUID(r io.Reader) (int, error) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) >= 3 && f[0] == "Uid:" {
			return strconv.Atoi(f[2])
		}
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	return 0, errors.New("no Uid line")
}

// workspaceDirs returns the device and inode of every directory the
// watcher would watch in the workspace at p, an absolute path, on the
// device of p. capped is set when the walk stopped at maxWorkspaceDirs.
func workspaceDirs(fsys fs.FS, p string) (dirs []Watch, capped bool, err error) {
	sub := strings.TrimPrefix(p, "/")
	if sub == "" {
		sub = "."
	}
	ws, err := fs.Sub(fsys, sub)
	if err != nil {
		return nil, false, err
	}
	scope, err := capture.NewScope(ws, nil, false, true)
	if err != nil {
		return nil, false, err
	}
	var root Watch
	var rootKnown bool
	err = capture.WalkDirs(ws, scope, ".", func(rel string, d fs.DirEntry) error {
		id, ok := dirIdentity(d)
		if rel == "." {
			root, rootKnown = id, ok
		} else if ok && rootKnown && (id.Major != root.Major || id.Minor != root.Minor) {
			return fs.SkipDir // another filesystem is mounted here
		}
		if len(dirs) >= maxWorkspaceDirs {
			capped = true
			return fs.SkipAll
		}
		dirs = append(dirs, id)
		return nil
	})
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", p, err)
	}
	return dirs, capped, nil
}
