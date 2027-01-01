//go:build !darwin

package doctor

import (
	"fmt"
	"io/fs"
	"strings"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/mounts"
)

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
