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

// WatchOf returns the device and inode a watch on the file of info would
// have, false when info has no stat data.
func WatchOf(info fs.FileInfo) (Watch, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return Watch{}, false
	}
	return Watch{Major: unix.Major(uint64(st.Dev)), Minor: unix.Minor(uint64(st.Dev)), Ino: st.Ino}, true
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
