package osfs

import "golang.org/x/sys/unix"

// DirFlags opens a folder to resolve names below it. Such a descriptor
// cannot be read or synced.
const DirFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC

// OpenBeneath opens rel below the folder dir. It follows no symlink and
// never leaves dir. With O_PATH|O_NOFOLLOW, on Linux only, a final symlink
// is opened itself; portable callers use StatBeneath.
func OpenBeneath(dir int, rel string, flags int) (int, error) {
	panic("not implemented")
}

// OpenNoSymlinks opens path with no symlink followed anywhere in it.
func OpenNoSymlinks(path string, flags int) (int, error) {
	panic("not implemented")
}

// StatBeneath is the lstat of rel below the folder dir, with no symlink
// followed above it and dir never left.
func StatBeneath(dir int, rel string) (unix.Stat_t, error) {
	panic("not implemented")
}

// Link makes dstName in dstDir a hard link of the open file fd, which was
// opened as srcName in srcDir. Linux links the descriptor itself and does
// not use the source name.
func Link(fd, srcDir int, srcName string, dstDir int, dstName string) error {
	panic("not implemented")
}

// RenameNoReplace renames from to to in dir and fails with EEXIST when to
// is there.
func RenameNoReplace(dir int, from, to string) error {
	panic("not implemented")
}

// Exchange atomically swaps a in dirA with b in dirB.
func Exchange(dirA int, a string, dirB int, b string) error {
	panic("not implemented")
}

// Sync makes the data of the file or folder fd durable.
func Sync(fd int) error {
	panic("not implemented")
}

// SyncFS makes every write to the filesystem of fd durable.
func SyncFS(fd int) error {
	panic("not implemented")
}
