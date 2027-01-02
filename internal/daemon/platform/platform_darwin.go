package platform

// macOS facts: docs/spikes/S8.md section 10. setiopolicy_np and
// proc_pid_rusage are in libSystem and not in x/sys/unix: they are called
// through the trampolines of libc_darwin.s, which keeps CGO_ENABLED=0.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// swapCall names the call of SwapDirs in its errors.
const swapCall = "renameatx_np RENAME_SWAP"

// Constants of sys/resource.h that x/sys/unix does not define.
const (
	prioDarwinThread             = 3
	iopolTypeDisk                = 0
	iopolTypeMaterializeDataless = 3
	iopolScopeProcess            = 0
	iopolScopeThread             = 1
	iopolMaterializeOff          = 1
	iopolThrottle                = 3
	rusageInfoV2                 = 2
	rusageResidentOff            = 64 // offsetof(struct rusage_info_v2, ri_resident_size)
)

//go:linkname syscallSyscall syscall.syscall
func syscallSyscall(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, err syscall.Errno)

var setiopolicyAddr, getiopolicyAddr, procPidRusageAddr uintptr

//go:cgo_import_dynamic libc_setiopolicy_np setiopolicy_np "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_getiopolicy_np getiopolicy_np "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_proc_pid_rusage proc_pid_rusage "/usr/lib/libSystem.B.dylib"

// call runs a libc function that returns an int, and errno on -1.
func call(fn, a1, a2, a3 uintptr) (int, error) {
	r, _, errno := syscallSyscall(fn, a1, a2, a3)
	if int32(r) == -1 {
		return -1, errno
	}
	return int(int32(r)), nil
}

// BootClock is the time since boot, sleep included, or a negative value
// when it cannot be read. It is CLOCK_MONOTONIC_RAW, which clock_gettime(3)
// says goes on while the machine sleeps and follows no change of the wall
// clock. Sleep is not verified: a runner cannot sleep.
func BootClock() time.Duration {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC_RAW, &ts); err != nil {
		return -1
	}
	return time.Duration(ts.Nano())
}

// RSS is the resident set size of the process in bytes.
func RSS() (int64, error) {
	// Larger than struct rusage_info_v2.
	var b [512]byte
	// The pointer is converted in the argument list of the system call, not
	// passed through call: only there does it stay valid when the stack
	// moves (unsafe.Pointer rule 4).
	r, _, errno := syscallSyscall(procPidRusageAddr, uintptr(os.Getpid()), rusageInfoV2, uintptr(unsafe.Pointer(&b[0])))
	if int32(r) == -1 {
		return 0, fmt.Errorf("proc_pid_rusage: %w", errno)
	}
	return int64(binary.NativeEndian.Uint64(b[rusageResidentOff:])), nil
}

// LowerPriority puts the calling thread, which the caller has locked, in the
// background state and throttles its disk IO (spec section 5). macOS has no
// nice value per thread, so nice is not used.
func LowerPriority(int) error {
	var errs []error
	if err := unix.Setpriority(prioDarwinThread, 0, unix.PRIO_DARWIN_BG); err != nil {
		errs = append(errs, fmt.Errorf("setpriority: %w", err))
	}
	if _, err := call(setiopolicyAddr, iopolTypeDisk, iopolScopeThread, iopolThrottle); err != nil {
		errs = append(errs, fmt.Errorf("setiopolicy_np: %w", err))
	}
	return errors.Join(errs...)
}

// ioPolicy is the disk IO policy of the calling thread.
func ioPolicy() (int, error) {
	return call(getiopolicyAddr, iopolTypeDisk, iopolScopeThread, 0)
}

// Stat is the stat tuple of an lstat result, or zero when info has none.
func Stat(info fs.FileInfo) FileStat {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return FileStat{}
	}
	return FileStat{
		Mode: uint32(st.Mode), Size: st.Size,
		MtimeNs: st.Mtimespec.Nano(), CtimeNs: st.Ctimespec.Nano(), Inode: st.Ino,
	}
}

// MaterializeOff makes a read of a file that a cloud service has not
// downloaded fail, for the whole process, instead of downloading it
// (macOS 10.15 and later).
func MaterializeOff() error {
	if _, err := call(setiopolicyAddr, iopolTypeMaterializeDataless, iopolScopeProcess, iopolMaterializeOff); err != nil {
		return fmt.Errorf("setiopolicy_np: %w", err)
	}
	return nil
}

// materializePolicy is the materialization policy of the process.
func materializePolicy() (int, error) {
	return call(getiopolicyAddr, iopolTypeMaterializeDataless, iopolScopeProcess, 0)
}
