// Names that the filesystem takes as one file (G7, spec section 4.3): the
// default APFS ignores case and Unicode form, and case-sensitive APFS the
// form. Nothing here changes the workspace.

package restore

import (
	"errors"
	"fmt"
	"os"
	"path"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/henryng15/rewindspace/internal/osfs"
)

// foldsNames: a filesystem of this system that Rewindspace accepts may take
// two names as one file. Those of Linux do not.
var foldsNames = runtime.GOOS == "darwin"

// collisions returns those of paths that are one file with another of them
// on the filesystem of root. The paths may not exist, so the filesystem
// cannot be asked about them: its volume says whether case counts.
func collisions(root string, paths []string) map[string]bool {
	if !foldsNames {
		return nil
	}
	ignoreCase := ignoresCase(root)
	first, out := map[string]string{}, map[string]bool{}
	for _, p := range paths {
		key := norm.NFD.String(p)
		if ignoreCase {
			key = norm.NFD.String(cases.Fold().String(key))
		}
		if q, seen := first[key]; !seen {
			first[key] = p
		} else if q != p {
			out[p], out[q] = true, true
		}
	}
	return out
}

// dirNames are the names in the folders read, as they are stored, so that a
// folder is read once for all the paths in it. A folder that changed since
// is read again.
type dirNames map[dirID]*listing

type listing struct {
	stamp [2]int64 // mtime and ctime when names were read
	names map[string]bool
}

func dirStamp(fd int) (dirID, [2]int64, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return dirID{}, [2]int64{}, err
	}
	return dirID{uint64(st.Dev), st.Ino}, [2]int64{st.Mtim.Nano(), st.Ctim.Nano()}, nil
}

// other reports whether name in the folder fd leads to an entry that is
// stored under another name.
func (d dirNames) other(fd int, name string) (bool, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, nil
		}
		return false, err
	}
	id, stamp, err := dirStamp(fd)
	if err != nil {
		return false, err
	}
	l := d[id]
	if l == nil || l.stamp != stamp {
		rfd, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return false, err
		}
		f := os.NewFile(uintptr(rfd), ".")
		defer f.Close()
		all, err := f.Readdirnames(-1)
		if err != nil {
			return false, err
		}
		l = &listing{stamp, make(map[string]bool, len(all))}
		for _, n := range all {
			l.names[n] = true
		}
		d[id] = l
	}
	return !l.names[name], nil
}

// wrote records a change of the apply itself, which made or removed name in
// the folder fd, so that the folder is not read again for it.
func (d dirNames) wrote(fd int, name string, present bool) {
	id, stamp, err := dirStamp(fd)
	if l := d[id]; err == nil && l != nil {
		l.stamp = stamp
		if present {
			l.names[name] = true
		} else {
			delete(l.names, name)
		}
	}
}

// writing is called before the apply makes or removes a name in the folder
// fd, and what it returns after that.
func (d dirNames) writing(fd int) func(name string, present bool) {
	return func(name string, present bool) { d.wrote(fd, name, present) }
}

// respelled reports whether rel is there on disk below root with the name of
// the file, or of a folder above it, stored otherwise.
func (d dirNames) respelled(root, rel string) (bool, error) {
	if !foldsNames {
		return false, nil
	}
	// Links in the root are followed, as by the checks of the planner; the
	// apply refuses them in openParent.
	fd, err := unix.Open(root, osfs.DirFlags, 0)
	if err != nil {
		// No fault of one path.
		return false, fmt.Errorf("%w %s: %v", errRoot, root, err)
	}
	defer func() { unix.Close(fd) }()
	// Only a path that is there has a file that a restore of it would change.
	var st unix.Stat_t
	if err := unix.Fstatat(fd, rel, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return false, ignoreAbsent(err)
	}
	dir := path.Dir(rel)
	if dir != "." {
		for _, seg := range strings.Split(dir, "/") {
			if other, err := d.other(fd, seg); err != nil || other {
				return other, err
			}
			next, err := unix.Openat(fd, seg, osfs.DirFlags|unix.O_NOFOLLOW, 0)
			if err != nil {
				return false, ignoreAbsent(err)
			}
			unix.Close(fd)
			fd = next
		}
	}
	return d.other(fd, path.Base(rel))
}

// ignoreAbsent drops the errors of a path that leads to no file of its own.
func ignoreAbsent(err error) error {
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return nil
	}
	return err
}
