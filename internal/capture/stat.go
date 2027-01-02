package capture

import (
	"errors"

	"golang.org/x/sys/unix"
)

// Stat is the stat tuple the scanner compares for a file or symlink:
// architecture section 3.1 names (size, mtime_ns, ctime_ns, inode), and
// Mode adds the file type and permission bits, which versions store.
// Two tuples are the same state only when every field is equal.
type Stat struct {
	// Mode is st_mode as lstat returns it: file type and permission bits.
	Mode    uint32
	Size    int64
	MtimeNs int64
	CtimeNs int64
	Inode   uint64
}

// gone reports whether err says that an entry vanished or was replaced
// (by a file or a link) between two steps of the scan.
func gone(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP)
}

// denied reports whether err is a permission error.
func denied(err error) bool {
	return errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM)
}

// statOf converts an lstat result to the tuple.
func statOf(st *unix.Stat_t) Stat {
	return Stat{
		Mode:    uint32(st.Mode), // uint16 on macOS
		Size:    st.Size,
		MtimeNs: st.Mtim.Nano(),
		CtimeNs: st.Ctim.Nano(),
		Inode:   st.Ino,
	}
}
