// macOS marks a file that a cloud service has not downloaded with
// SF_DATALESS. The daemon also turns materialization off (platform.
// MaterializeOff), so a read that gets to such a file fails instead of
// downloading it.

package capture

import "golang.org/x/sys/unix"

// sfDataless is SF_DATALESS of sys/stat.h, which x/sys/unix does not define.
const sfDataless = 0x40000000

// RefusedErrno is what a read refused by the materialization policy fails
// with, EDEADLK in xnu. No Mac with a cloud account has shown it.
var RefusedErrno error = unix.EDEADLK

func isDataless(st *unix.Stat_t) bool { return st.Flags&sfDataless != 0 }
