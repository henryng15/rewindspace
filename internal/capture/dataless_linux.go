package capture

import "golang.org/x/sys/unix"

// Linux has no such files.
var refusedErrno error

func isDataless(*unix.Stat_t) bool { return false }
