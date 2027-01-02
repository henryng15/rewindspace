package capture

import "golang.org/x/sys/unix"

var refusedErrno error

func isDataless(*unix.Stat_t) bool { return false }
