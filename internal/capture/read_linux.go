package capture

import (
	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/osfs"
)

// coarseNow is CLOCK_REALTIME_COARSE in nanoseconds, the clock that
// file timestamps come from before Linux 6.13. A variable so a test can
// simulate a coarse kernel.
var coarseNow = func() int64 {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_REALTIME_COARSE, &ts)
	return ts.Nano()
}

// openLink opens rel itself below dir, a symlink unfollowed, and returns
// its stat and the descriptor and name that readlinkat takes for it.
func openLink(dir int, rel string) (fd int, name string, st unix.Stat_t, err error) {
	fd, err = osfs.OpenBeneath(dir, rel, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC)
	if err != nil {
		return -1, "", st, err
	}
	if err = unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return -1, "", st, err
	}
	return fd, "", st, nil
}
