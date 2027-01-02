package restore

import (
	"errors"

	"golang.org/x/sys/unix"
)

// utimeOmit leaves a time of a file as it is.
const utimeOmit = unix.UTIME_OMIT

// statx is unix.Statx; tests replace it.
var statx = unix.Statx

// openSymlink opens nothing: Linux has no descriptor of a symlink that can
// be synced, and syncfs or the sync of its folder covers it.
func openSymlink(int, string) (fd int, ok bool, err error) {
	return -1, false, nil
}

// mountID returns the id of the mount that holds fd. ok is false where
// statx is refused (ENOSYS, EPERM from a seccomp filter) or does not
// report it (Linux before 5.8): then there is no check. The device number
// would not do: a btrfs subvolume has its own on the same mount.
func mountID(fd int) (id uint64, ok bool, err error) {
	var stx unix.Statx_t
	err = statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_MNT_ID, &stx)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return stx.Mnt_id, stx.Mask&unix.STATX_MNT_ID != 0, nil
}

// ignoresCase is never asked on Linux (foldsNames).
func ignoresCase(string) bool { return false }
