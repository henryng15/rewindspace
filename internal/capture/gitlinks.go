//go:build linux

package capture

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

// GitObjectsUnprotected is the status cause of Git objects that cannot be
// hard-linked because the store is on another filesystem than the
// workspace (spec 1.5, EXPERIENCE status reasons). They are L0.
const GitObjectsUnprotected = "git_objects_unprotected"

// LinkStatus is how LinkGitObject ended when it returned no error.
type LinkStatus int

const (
	// LinkUnknown is the zero value, returned with every error.
	LinkUnknown LinkStatus = iota
	// LinkDone: gitlinks holds a durable hard link to the file.
	LinkDone
	// LinkVanished: the file is gone, or is not a regular file, or a
	// link is on its path: nothing was linked.
	LinkVanished
	// LinkUnprotected: the store is on another filesystem than the file,
	// so it cannot be hard-linked (cause GitObjectsUnprotected).
	LinkUnprotected
)

// String returns a stable id for the status.
func (s LinkStatus) String() string {
	switch s {
	case LinkUnknown:
		return "unknown"
	case LinkDone:
		return "done"
	case LinkVanished:
		return "vanished"
	case LinkUnprotected:
		return "unprotected"
	}
	return fmt.Sprintf("link_status(%d)", int(s))
}

// Cause returns the status cause of s: GitObjectsUnprotected for
// LinkUnprotected, "" otherwise.
func (s LinkStatus) Cause() string {
	if s == LinkUnprotected {
		return GitObjectsUnprotected
	}
	return ""
}

// LinkGitObject hard-links the immutable Git object file rel, relative to
// the workspace root, to gitlinks/rel (spec 1.5, architecture section 4,
// Git links), so the object outlives its deletion by git gc or git prune
// and costs no space while the original exists. rel is a slash-separated
// path that the scope sends to Git protection (GitObjects).
//
// No link is followed at rel or above it, and rel never resolves outside
// root (openat2 with RESOLVE_BENEATH and RESOLVE_NO_SYMLINKS): the file
// is linked from that descriptor, so only a regular file of the
// workspace is linked (LinkVanished otherwise). A link that already
// points to the file is kept; a link to an older file at the same path
// (Git rewrote the commit-graph through a rename) is replaced. The link's
// directory is synced before LinkDone, also when the link was already in
// place, since the call that made it may have died before its sync. When
// the store is on another filesystem (another device, or EXDEV) nothing
// is linked or copied, and no directory is made: LinkUnprotected. Every
// error comes with LinkUnknown.
func LinkGitObject(root, rel, gitlinks string) (LinkStatus, error) {
	if rel == "." || !fs.ValidPath(rel) {
		return LinkUnknown, fmt.Errorf("capture: Git object path %q is not valid", rel)
	}
	rootFD, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return LinkUnknown, fmt.Errorf("open root %s: %w", root, err)
	}
	defer unix.Close(rootFD)
	fd, err := unix.Openat2(rootFD, rel, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	if gone(err) {
		return LinkVanished, nil
	}
	if err != nil {
		return LinkUnknown, fmt.Errorf("open %s: %w", rel, err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return LinkUnknown, fmt.Errorf("stat %s: %w", rel, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return LinkVanished, nil
	}

	dst := filepath.Join(gitlinks, filepath.FromSlash(rel))
	dir := filepath.Dir(dst)
	var cur unix.Stat_t
	if unix.Lstat(dst, &cur) == nil && cur.Dev == st.Dev && cur.Ino == st.Ino {
		if err := dirSync(dir); err != nil {
			return LinkUnknown, err
		}
		return LinkDone, nil
	}
	if dev, ok := deviceOf(dir); ok && dev != st.Dev {
		return LinkUnprotected, nil
	}
	if err := mkdirAllSync(dir); err != nil {
		return LinkUnknown, err
	}
	// The descriptor is linked through /proc, which needs no capability,
	// unlike AT_EMPTY_PATH.
	src := "/proc/self/fd/" + strconv.Itoa(fd)
	err = linkat(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.AT_SYMLINK_FOLLOW)
	if errors.Is(err, unix.EEXIST) {
		err = replaceLink(src, dst)
	}
	switch {
	case errors.Is(err, unix.EXDEV):
		return LinkUnprotected, nil
	case errors.Is(err, unix.ENOENT) && unix.Fstat(fd, &st) == nil && st.Nlink == 0:
		return LinkVanished, nil // deleted after it was opened
	case err != nil:
		return LinkUnknown, fmt.Errorf("link %s: %w", rel, err)
	}
	if err := dirSync(dir); err != nil {
		// Without the sync the link may not survive a crash. Removing it
		// makes the next call link and sync again, rather than keep it.
		_ = os.Remove(dst)
		return LinkUnknown, err
	}
	return LinkDone, nil
}

// deviceOf returns the device of dir, or of its nearest ancestor that
// exists. Another device than the file's is another filesystem, where a
// hard link fails with EXDEV.
func deviceOf(dir string) (uint64, bool) {
	for {
		var st unix.Stat_t
		if err := unix.Stat(dir, &st); err == nil {
			return st.Dev, true
		} else if !errors.Is(err, unix.ENOENT) {
			return 0, false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return 0, false
		}
		dir = parent
	}
}

// replaceLink links src to a temporary name next to dst and renames it
// over dst.
func replaceLink(src, dst string) error {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return err
	}
	tmp := dst + ".tmp-" + hex.EncodeToString(b[:])
	if err := linkat(unix.AT_FDCWD, src, unix.AT_FDCWD, tmp, unix.AT_SYMLINK_FOLLOW); err != nil {
		return err
	}
	err := os.Rename(tmp, dst)
	// rename(2) does nothing when both names already link the same file
	// (a concurrent call linked it), so tmp may still be there.
	if rerr := os.Remove(tmp); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) && err == nil {
		err = rerr
	}
	return err
}

// mkdirAllSync creates dir and its missing parents with mode 0700 and
// syncs the parent of every directory it creates. It syncs the parent of
// dir even when dir exists: dir may come from an earlier call whose sync
// failed (issue #42).
func mkdirAllSync(dir string) error {
	parent := filepath.Dir(dir)
	fi, err := os.Stat(dir)
	switch {
	case err == nil && !fi.IsDir():
		return fmt.Errorf("capture: %s is not a directory", dir)
	case err == nil:
	case !errors.Is(err, fs.ErrNotExist):
		return err
	default:
		if parent != dir {
			if err := mkdirAllSync(parent); err != nil {
				return err
			}
		}
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	if parent == dir {
		return nil
	}
	return syncDir(parent)
}

// syncDir syncs a directory, so the entries made in it are durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("sync directory %s: %w", dir, err)
	}
	return nil
}

// linkat is unix.Linkat and dirSync is syncDir, the calls of
// LinkGitObject that tests replace to simulate another filesystem, a race
// or a failed sync.
var (
	linkat  = unix.Linkat
	dirSync = syncDir
)
