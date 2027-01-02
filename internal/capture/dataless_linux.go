package capture

import "golang.org/x/sys/unix"

// Linux has no such files.
var RefusedErrno error

func isDataless(*unix.Stat_t) bool { return false }
