package osfs

import (
	"strconv"

	"golang.org/x/sys/unix"
)

// DirFlags opens a folder to resolve names below it. Such a descriptor
// cannot be read or synced.
const DirFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC

// OpenBeneath opens rel below the folder dir. It follows no symlink and
// never leaves dir. With O_PATH|O_NOFOLLOW, on Linux only, a final symlink
// is opened itself; portable callers use StatBeneath.
func OpenBeneath(dir int, rel string, flags int) (int, error) {
	if err := checkName(rel); err != nil {
		return -1, err
	}
	return openBeneath(dir, rel, flags)
}

// openBeneath is OpenBeneath without the check of the name, so that a test
// can show that the kernel refuses to leave dir by itself.
func openBeneath(dir int, rel string, flags int) (int, error) {
	fd, err := unix.Openat2(dir, rel, &unix.OpenHow{
		Flags:   uint64(flags),
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	if err == unix.EXDEV {
		return -1, ErrEscape
	}
	return fd, err
}

// OpenNoSymlinks opens path with no symlink followed anywhere in it.
func OpenNoSymlinks(path string, flags int) (int, error) {
	return unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags:   uint64(flags),
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
}

// StatBeneath is the lstat of rel below the folder dir, with no symlink
// followed above it and dir never left.
func StatBeneath(dir int, rel string) (unix.Stat_t, error) {
	var st unix.Stat_t
	fd, err := OpenBeneath(dir, rel, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC)
	if err != nil {
		return st, err
	}
	defer unix.Close(fd)
	return st, unix.Fstat(fd, &st)
}

// Link makes dstName in dstDir a hard link of the open file fd, which was
// opened as srcName in srcDir. Linux links the descriptor itself and does
// not use the source name.
func Link(fd, srcDir int, srcName string, dstDir int, dstName string) error {
	if err := checkComponents(srcName, dstName); err != nil {
		return err
	}
	// Through /proc, which needs no capability, unlike AT_EMPTY_PATH.
	return unix.Linkat(unix.AT_FDCWD, "/proc/self/fd/"+strconv.Itoa(fd), dstDir, dstName, unix.AT_SYMLINK_FOLLOW)
}

// RenameNoReplace renames from to to in dir and fails with EEXIST when to
// is there.
func RenameNoReplace(dir int, from, to string) error {
	if err := checkComponents(from, to); err != nil {
		return err
	}
	return unix.Renameat2(dir, from, dir, to, unix.RENAME_NOREPLACE)
}

// Exchange atomically swaps a in dirA with b in dirB.
func Exchange(dirA int, a string, dirB int, b string) error {
	if err := checkComponents(a, b); err != nil {
		return err
	}
	return unix.Renameat2(dirA, a, dirB, b, unix.RENAME_EXCHANGE)
}

// Sync makes the data of the file or folder fd durable.
func Sync(fd int) error {
	return unix.Fsync(fd)
}

// SyncFS makes every write to the filesystem of fd durable.
func SyncFS(fd int) error {
	return unix.Syncfs(fd)
}

// ExactName does nothing on Linux, where a lookup takes only the name as the
// folder stores it, except in a folder that folds case (ext4 or f2fs,
// chattr +F): such a folder is not checked.
func ExactName(dir int, rel string) error { return nil }
