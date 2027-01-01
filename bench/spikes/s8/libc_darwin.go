//go:build darwin

package main

import (
	"syscall"
	_ "unsafe" // for go:linkname
)

//go:linkname libcCall syscall.syscall
func libcCall(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, err syscall.Errno)

var confstrAddr, setiopolicyAddr, getiopolicyAddr, fsyncVolumeAddr, procRusageAddr, getpeereidAddr, freadlinkAddr uintptr

//go:cgo_import_dynamic libc_confstr confstr "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_setiopolicy_np setiopolicy_np "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_getiopolicy_np getiopolicy_np "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_fsync_volume_np fsync_volume_np "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_proc_pid_rusage proc_pid_rusage "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_freadlink freadlink "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_getpeereid getpeereid "/usr/lib/libSystem.B.dylib"

// call runs a libc function and returns its int result, or errno on -1.
func call(fn, a1, a2, a3 uintptr) (int, error) {
	r, _, errno := libcCall(fn, a1, a2, a3)
	if int32(r) == -1 {
		return -1, errno
	}
	return int(int32(r)), nil
}
