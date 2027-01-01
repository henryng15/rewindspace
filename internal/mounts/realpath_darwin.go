package mounts

import (
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// RealPath returns the path of the directory at p with the names as they
// are on disk (F_GETPATH): the default APFS opens ~/proj as ~/Proj, and
// the two must be one workspace. Symlinks are resolved, and a firmlinked
// path keeps its short form, /Users/... (S8 sections 6 and 7).
func RealPath(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var buf [1024]byte // MAXPATHLEN, the size F_GETPATH writes at most
	_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), unix.F_GETPATH, uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return "", &os.PathError{Op: "fcntl F_GETPATH", Path: p, Err: errno}
	}
	return unix.ByteSliceToString(buf[:]), nil
}
