package platform

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// swapCall names the call of SwapDirs in its errors.
const swapCall = "renameat2 RENAME_EXCHANGE"

// BootClock is the time since boot, suspend included (CLOCK_BOOTTIME), or a
// negative value when it cannot be read.
func BootClock() time.Duration {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return -1
	}
	return time.Duration(ts.Nano())
}

// RSS is the resident set size of the process in bytes.
func RSS() (int64, error) {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0, err
	}
	f := strings.Fields(string(b))
	if len(f) < 2 {
		return 0, fmt.Errorf("/proc/self/statm: %q", b)
	}
	pages, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("/proc/self/statm: %w", err)
	}
	return pages * int64(os.Getpagesize()), nil
}

// ioprioIdle is ioprio_set's value for the idle class, IOPRIO_CLASS_IDLE
// shifted by IOPRIO_CLASS_SHIFT.
const ioprioIdle = 3 << 13

// LowerPriority sets the calling thread, which the caller has locked, to
// nice, unless it is lower already, and to the idle IO class.
func LowerPriority(nice int) error {
	tid := unix.Gettid()
	var errs []error
	// Raising the priority needs a privilege: a thread already nicer
	// than nice keeps its value.
	if err := unix.Setpriority(unix.PRIO_PROCESS, tid, nice); err != nil && !errors.Is(err, unix.EACCES) {
		errs = append(errs, fmt.Errorf("setpriority: %w", err))
	}
	// ioprio_set(IOPRIO_WHO_PROCESS, tid, idle): on Linux it sets the
	// thread, not the process.
	if _, _, errno := unix.Syscall(unix.SYS_IOPRIO_SET, 1, uintptr(tid), ioprioIdle); errno != 0 {
		errs = append(errs, fmt.Errorf("ioprio_set: %w", errno))
	}
	return errors.Join(errs...)
}

// Stat is the stat tuple of an lstat result, or zero when info has none.
func Stat(info fs.FileInfo) FileStat {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return FileStat{}
	}
	return FileStat{Mode: st.Mode, Size: st.Size, MtimeNs: st.Mtim.Nano(), CtimeNs: st.Ctim.Nano(), Inode: st.Ino}
}

// MaterializeOff does nothing: Linux has no dataless files.
func MaterializeOff() error { return nil }
