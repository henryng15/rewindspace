package capture

import (
	"errors"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/osfs"
)

// mountAt opens rel below rootFD, nothing read and no link followed, and
// reports whether it is on an unknown mount; there is false when it cannot
// be opened.
func (s *Scope) mountAt(rootFD int, rel string) (unknown, there bool) {
	fd, err := osfs.OpenBeneath(rootFD, rel, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC)
	if err != nil {
		return false, false
	}
	defer unix.Close(fd)
	return s.unknownMount(fd, rel), true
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
	return s.unlisted(stx.Mnt_id, rel)
}

// mountRoot reports whether the open directory fd is the root of a mount:
// a mount made since the scope's mount table was read (spec 6.3), which
// the scan must not enter, since it may hide files that were not deleted
// or be of a refused type. A btrfs subvolume is on another device but is
// not a mount root, so it is entered. Where statx is refused (ENOSYS,
// EPERM from a seccomp filter) or does not report mount roots (Linux
// before 5.8), no folder counts as one: only the mount table shows the
// new mount, at its next poll.
func mountRoot(_, fd int) (bool, error) {
	var stx unix.Statx_t
	err := statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_TYPE, &stx)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return stx.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT != 0 && stx.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0, nil
}

// statx is unix.Statx; tests replace it to refuse the call.
var statx = unix.Statx
