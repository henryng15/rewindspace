package restore

import (
	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/mounts"
)

// utimeOmit leaves a time of a file as it is: UTIME_OMIT of <sys/stat.h>,
// which is not in x/sys/unix.
const utimeOmit = -2

// openSymlink opens the symlink name in dir itself, not what it points to.
func openSymlink(dir int, name string) (fd int, ok bool, err error) {
	fd, err = unix.Openat(dir, name, unix.O_RDONLY|unix.O_SYMLINK|unix.O_CLOEXEC, 0)
	return fd, err == nil, err
}

// mountID returns the id of the mount that holds fd: its st_dev, which is
// the id that the mount table of macOS gives (mounts.Table). ok is false
// only with an error.
func mountID(fd int) (id uint64, ok bool, err error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return 0, false, err
	}
	// Sign-extended, as mounts.Mount.ID is.
	return uint64(st.Dev), true, nil
}

// ignoresCase reports whether the volume of root takes two cases of a name
// as one. A volume that cannot be read counts as one that does.
func ignoresCase(root string) bool {
	list, err := mounts.Table()
	m, ok := mounts.For(list, root)
	return err != nil || !ok || m.CaseInsensitive()
}
