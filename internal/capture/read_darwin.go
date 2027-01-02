package capture

import (
	"path"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/osfs"
)

// coarseNow is CLOCK_REALTIME in nanoseconds for the racy rule of spec
// section 8. APFS stamps files in nanoseconds, and no ctime was earlier
// than a read of this clock before the write (S8). A variable so a test can
// replace it.
var coarseNow = func() int64 { return time.Now().UnixNano() }

// openLink is the stat of rel below dir, a symlink unfollowed, with the
// descriptor of its folder and its name there, which readlinkat takes:
// macOS opens no symlink.
func openLink(dir int, rel string) (fd int, name string, st unix.Stat_t, err error) {
	// StatBeneath checks rel before path.Dir cleans it.
	if st, err = osfs.StatBeneath(dir, rel); err != nil {
		return -1, "", st, err
	}
	fd, err = osfs.OpenBeneath(dir, path.Dir(rel), osfs.DirFlags)
	return fd, path.Base(rel), st, err
}
