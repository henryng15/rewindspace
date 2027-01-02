// This file holds the reads of a Scope, which also refuse a file on a
// mount that the scope does not know (issue #71). It is Linux only: macOS
// has no mount id, and its check is not built yet.

package capture

import (
	"io"
	"path"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/osfs"
)

// ReadFile is the package's ReadFile, which also ends ReadHidden, with
// nothing handed to put, when rel is on a mount that is not one of
// Mounts.IDs on its path: a mount made since the mount table of s was
// read (issue #71). So does a path that is not read and whose deepest
// part that is there is on such a mount: the file is hidden, not gone.
func (s *Scope) ReadFile(root, rel string, put func(io.Reader) ([32]byte, error)) (ReadResult, error) {
	res, err := s.readFile(root, rel, put)
	if err == nil && res.Status != ReadDone && res.Status != ReadHidden && s.OnUnknownMount(root, rel) {
		return ReadResult{Status: ReadHidden}, nil
	}
	return res, err
}

func (s *Scope) readFile(root, rel string, put func(io.Reader) ([32]byte, error)) (ReadResult, error) {
	dir, err := openRoot(root)
	if err != nil {
		return ReadResult{}, err
	}
	defer unix.Close(dir)
	return readFileAt(dir, rel, put, s.unknownMount)
}

// ReadLink is the package's ReadLink with the check of Scope.ReadFile.
func (s *Scope) ReadLink(root, rel string) (string, ReadResult, error) {
	target, res, err := s.readLink(root, rel)
	if err == nil && res.Status != ReadDone && res.Status != ReadHidden && s.OnUnknownMount(root, rel) {
		return "", ReadResult{Status: ReadHidden}, nil
	}
	return target, res, err
}

func (s *Scope) readLink(root, rel string) (string, ReadResult, error) {
	dir, err := openRoot(root)
	if err != nil {
		return "", ReadResult{}, err
	}
	defer unix.Close(dir)
	return readLinkAt(dir, rel, s.unknownMount)
}

// OnUnknownMount reports whether rel, or where it is not there the deepest folder
// above it that is, is on a mount made since the mount table of s was read
// (Mounts.IDs). Links are not followed. A path that cannot be checked is
// not hidden.
func (s *Scope) OnUnknownMount(root, rel string) bool {
	if s == nil || s.mounts.IDs["."] == 0 {
		return false
	}
	rootFD, err := openRoot(root)
	if err != nil {
		return false
	}
	defer unix.Close(rootFD)
	for ; rel != "."; rel = path.Dir(rel) {
		fd, err := osfs.OpenBeneath(rootFD, rel, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC)
		if err == nil {
			defer unix.Close(fd)
			return s.unknownMount(fd, rel)
		}
	}
	return s.unknownMount(rootFD, ".")
}

// unknownMount reports whether the mount of fd, open at rel, is not one of
// Mounts.IDs at "." or at a mount point on the way to rel. Any mount on the
// way counts, not only the deepest, since a later mount above may cover
// it. Where statx is refused (ENOSYS, EPERM from a seccomp filter) or
// reports no mount id (Linux before 5.8), nothing is unknown, as for
// mountRoot. st_dev is no substitute: a btrfs subvolume has its own on the
// same mount.
func (s *Scope) unknownMount(fd int, rel string) bool {
	if s == nil || s.mounts.IDs["."] == 0 {
		return false
	}
	var stx unix.Statx_t
	err := statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &stx)
	if err != nil || stx.Mask&unix.STATX_MNT_ID == 0 {
		return false
	}
	for ; ; rel = path.Dir(rel) {
		if id, ok := s.mounts.IDs[rel]; ok && uint64(id) == stx.Mnt_id {
			return false
		}
		if rel == "." {
			return true
		}
	}
}
