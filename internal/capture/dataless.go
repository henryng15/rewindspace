// A file that a cloud service has not downloaded (T1.10.7, spec section
// 1.2, macOS) is never opened: a read would download it. What says that a
// file is one differs by system (isDataless, RefusedErrno).

package capture

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/osfs"
)

// ErrDataless is in ReadResult.Err when a ReadDenied read is of a file
// that is not downloaded.
var ErrDataless = errors.New("capture: file not downloaded")

// Variables so a test can replace them.
var (
	// IsDataless says whether st is of a file or folder that is not
	// downloaded.
	IsDataless = isDataless

	readFD       = unix.Read
	openat       = unix.Openat
	openBeneath  = osfs.OpenBeneath
	readdirnames = (*os.File).Readdirnames
)

// DatalessFD is IsDataless of the open file fd.
func DatalessFD(fd int) bool {
	var st unix.Stat_t
	return unix.Fstat(fd, &st) == nil && IsDataless(&st)
}

// Refused reports whether err says that the materialization policy refused
// to download a file.
func Refused(err error) bool { return RefusedErrno != nil && errors.Is(err, RefusedErrno) }
