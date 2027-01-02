package capture

import (
	"strconv"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/osfs"
)

// objectSource is a Git object file held open to be linked.
type objectSource struct{ fd int }

// openObject opens the file rel below rootFD, no link followed.
func openObject(rootFD int, rel string) (objectSource, error) {
	fd, err := osfs.OpenBeneath(rootFD, rel, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC)
	return objectSource{fd}, err
}

func (s objectSource) close() { unix.Close(s.fd) }

// linkObject makes dst a hard link of the open file of src.
func linkObject(src objectSource, dst string) error {
	// The descriptor is linked through /proc, which needs no capability,
	// unlike AT_EMPTY_PATH.
	return linkat(unix.AT_FDCWD, "/proc/self/fd/"+strconv.Itoa(src.fd), unix.AT_FDCWD, dst, unix.AT_SYMLINK_FOLLOW)
}

// linkat is unix.Linkat, which tests replace to simulate another
// filesystem or a race.
var linkat = unix.Linkat
