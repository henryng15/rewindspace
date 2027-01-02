package capture

import "golang.org/x/sys/unix"

// LstatBorn is the lstat of rel beneath root, with no link followed, and
// its birth time in ns, 0 when the filesystem does not give one. The
// worker asks it for a second read that found another content, to tell
// another file from the same one written (T1.2.26).
func LstatBorn(root, rel string) (Stat, int64, error) {
	var st Stat
	var birth int64
	err := beneath(root, rel, func(dirFD int, name string) error {
		var x unix.Statx_t
		if err := unix.Statx(dirFD, name, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &x); err != nil {
			return err
		}
		st = Stat{
			Mode:    uint32(x.Mode),
			Size:    int64(x.Size),
			MtimeNs: x.Mtime.Sec*1e9 + int64(x.Mtime.Nsec),
			CtimeNs: x.Ctime.Sec*1e9 + int64(x.Ctime.Nsec),
			Inode:   x.Ino,
		}
		if x.Mask&unix.STATX_BTIME != 0 {
			birth = x.Btime.Sec*1e9 + int64(x.Btime.Nsec)
		}
		return nil
	})
	return st, birth, err
}
