// Package platform holds the parts of the daemon that differ between Linux
// and macOS (T1.9.6, docs/spikes/S8.md), all without cgo: the directory swap
// of a purge, the boot clock of the quota policy, the resident set size, the
// background priority of a thread and the stat tuple of the Protection
// Report. It is a package of its own so that it builds and is tested on
// darwin while the daemon does not.
package platform

import (
	"io/fs"
	"time"
)

// FileStat is the stat tuple of a file, with the fields of capture.Stat.
type FileStat struct {
	// Mode is st_mode as lstat returns it: file type and permission bits.
	Mode    uint32
	Size    int64
	MtimeNs int64
	CtimeNs int64
	Inode   uint64
}

// SwapDirs atomically swaps the directories a and b.
func SwapDirs(a, b string) error {
	panic("not implemented")
}

// Stat is the stat tuple of an lstat result, or zero when info has none.
func Stat(info fs.FileInfo) FileStat {
	panic("not implemented")
}

// BootClock is the time since boot, suspend included, or a negative value
// when it cannot be read.
func BootClock() time.Duration {
	panic("not implemented")
}

// RSS is the resident set size of the process in bytes.
func RSS() (int64, error) {
	panic("not implemented")
}

// LowerPriority gives the calling thread, which the caller has locked, the
// background priority: on Linux nice (unless it is nicer already) and the
// idle IO class, on macOS the background and IO throttle policies.
func LowerPriority(nice int) error {
	panic("not implemented")
}
