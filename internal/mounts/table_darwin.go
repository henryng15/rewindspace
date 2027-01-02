package mounts

import (
	"fmt"
	"strings"

	"golang.org/x/sys/unix"
)

// pcCaseSensitive is _PC_CASE_SENSITIVE of <unistd.h>.
const pcCaseSensitive = 11

// Table returns the mounted filesystems from getfsstat, without waiting
// for a server that does not answer. Options holds "ro" or "rw", "local"
// for MNT_LOCAL, and "caseinsensitive" for a local APFS volume that is.
func Table() ([]Mount, error) {
	n, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil {
		return nil, fmt.Errorf("getfsstat: %w", err)
	}
	var buf []unix.Statfs_t
	// A full buffer may have cut the list short: a mount came in between.
	for size := n + 1; ; size *= 2 {
		buf = make([]unix.Statfs_t, size)
		if n, err = unix.Getfsstat(buf, unix.MNT_NOWAIT); err != nil {
			return nil, fmt.Errorf("getfsstat: %w", err)
		}
		if n < size {
			break
		}
	}
	list := make([]Mount, n)
	for i, st := range buf[:n] {
		opts := []string{"rw"}
		if st.Flags&unix.MNT_RDONLY != 0 {
			opts[0] = "ro"
		}
		if st.Flags&unix.MNT_LOCAL != 0 {
			opts = append(opts, "local")
		}
		// Only a local volume is asked: pathconf could hang on a server.
		// A volume that gives no answer is not accepted.
		if st.Flags&unix.MNT_LOCAL != 0 && unix.ByteSliceToString(st.Fstypename[:]) == "apfs" {
			if v, err := unix.Pathconf(unix.ByteSliceToString(st.Mntonname[:]), pcCaseSensitive); err == nil && v == 0 {
				opts = append(opts, "caseinsensitive")
			}
		}
		dev := uint64(st.Fsid.Val[0]) // the st_dev of the files on it
		list[i] = Mount{
			ID:         int(st.Fsid.Val[0]),
			MajorMinor: fmt.Sprintf("%d:%d", unix.Major(dev), unix.Minor(dev)),
			Root:       "/",
			Device:     unix.ByteSliceToString(st.Mntfromname[:]),
			Dir:        unix.ByteSliceToString(st.Mntonname[:]),
			Type:       unix.ByteSliceToString(st.Fstypename[:]),
			Options:    strings.Join(opts, ","),
			fsid:       st.Fsid.Val,
		}
	}
	return list, nil
}

// statfsID returns the filesystem id of the filesystem p is on, false when p
// cannot be read. No filesystem of Table has a zero id.
func statfsID(p string) ([2]int32, bool) {
	var st unix.Statfs_t
	if unix.Statfs(p, &st) != nil || st.Fsid.Val == [2]int32{} {
		return [2]int32{}, false
	}
	return st.Fsid.Val, true
}
