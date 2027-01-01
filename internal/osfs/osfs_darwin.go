package osfs

import "golang.org/x/sys/unix"

// DirFlags opens a folder to resolve names below it. It needs search
// permission only, and such a descriptor cannot be read.
const DirFlags = unix.O_SEARCH | unix.O_DIRECTORY | unix.O_CLOEXEC

// OpenBeneath opens rel below the folder dir. It follows no symlink, a
// final one neither, and never leaves dir. Mounts below dir are crossed.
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
// opened as srcName in srcDir. macOS cannot link a descriptor: it links the
// name, then compares device and inode with fd, and on a mismatch removes
// the new link and returns ErrLinkMismatch.
func Link(fd, srcDir int, srcName string, dstDir int, dstName string) error {
	panic("not implemented")
}

// RenameNoReplace renames from to to in dir and fails with EEXIST when to
// is there. On a case-insensitive volume a rename that only changes the case
// of a name passes.
func RenameNoReplace(dir int, from, to string) error {
	panic("not implemented")
}

// Exchange atomically swaps a in dirA with b in dirB.
func Exchange(dirA int, a string, dirB int, b string) error {
	panic("not implemented")
}

// Sync makes the data of the file or folder fd durable, with F_FULLFSYNC: a
// plain fsync only reaches the drive cache. There is no fallback where the
// filesystem refuses it. fd must not be opened with DirFlags.
func Sync(fd int) error {
	panic("not implemented")
}

// SyncFS is Sync: macOS has no syncfs. It does not cover other files, so a
// caller that needs the guarantee of syncfs must Sync each file and folder
// it wrote (spec 4.3 step 3, the fallback).
func SyncFS(fd int) error {
	panic("not implemented")
}
