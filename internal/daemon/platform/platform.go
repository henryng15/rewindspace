// Package platform holds the parts of the daemon that differ between Linux
// and macOS (T1.9.6, docs/spikes/S8.md), all without cgo: the directory swap
// of a purge, the boot clock of the quota policy, the resident set size, the
// background priority of a thread and the stat tuple of the Protection
// Report. It is a package of its own so that it builds and is tested on
// darwin while the daemon does not.
package platform

import (
	"errors"
	"fmt"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/osfs"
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

// exchange is osfs.Exchange, a seam for tests.
var exchange = osfs.Exchange

// SwapDirs atomically swaps the directories a and b.
func SwapDirs(a, b string) error {
	dirA, err := unix.Open(filepath.Dir(a), osfs.DirFlags, 0)
	if err != nil {
		return err
	}
	defer unix.Close(dirA)
	dirB, err := unix.Open(filepath.Dir(b), osfs.DirFlags, 0)
	if err != nil {
		return err
	}
	defer unix.Close(dirB)
	err = exchange(dirA, filepath.Base(a), dirB, filepath.Base(b))
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.ENOTSUP) {
		err = fmt.Errorf("the filesystem of the data directory cannot swap two directories (%s): %w", swapCall, err)
	}
	return err
}
