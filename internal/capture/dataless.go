// A file that a cloud service has not downloaded (T1.10.7, spec section
// 1.2, macOS) is never opened: a read would download it. What says that a
// file is one differs by system (isDataless, refusedErrno).

package capture

import (
	"errors"

	"golang.org/x/sys/unix"
)

// ErrDataless is in ReadResult.Err when a ReadDenied read is of a file
// that is not downloaded.
var ErrDataless = errors.New("capture: file not downloaded")

// Variables so a test can replace them.
var (
	dataless = isDataless
	readFD   = unix.Read
)

// refused reports whether err says that the materialization policy refused
// to download a file.
func refused(err error) bool { return refusedErrno != nil && errors.Is(err, refusedErrno) }
