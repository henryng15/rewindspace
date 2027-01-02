package osfs

import (
	"errors"
	"path"

	"golang.org/x/sys/unix"
)

// Not in x/sys/unix (sys/fcntl.h, sys/errno.h).
const (
	oResolveBeneath = 0x1000
	errNotCapable   = unix.Errno(107)
)

// DirFlags opens a folder to resolve names below it. It needs search
// permission only, and such a descriptor cannot be read.
const DirFlags = unix.O_SEARCH | unix.O_DIRECTORY | unix.O_CLOEXEC

// OpenBeneath opens rel below the folder dir. It follows no symlink, a
// final one neither, and never leaves dir. Mounts below dir are crossed.
func OpenBeneath(dir int, rel string, flags int) (int, error) {
	if err := checkName(rel); err != nil {
		return -1, err
	}
	return openBeneath(dir, rel, flags)
}

// openBeneath is OpenBeneath without the check of the name, so that a test
// can show that the kernel refuses to leave dir by itself.
func openBeneath(dir int, rel string, flags int) (int, error) {
	// O_NOFOLLOW together with O_NOFOLLOW_ANY is EINVAL.
	fd, err := unix.Openat(dir, rel, flags&^unix.O_NOFOLLOW|unix.O_NOFOLLOW_ANY|oResolveBeneath, 0)
	// macOS 15 says EACCES for a resolution that left the folder, which a
	// denied open says too, so it stays as it is. The checked name and
	// O_NOFOLLOW_ANY leave no such way out but a folder moved meanwhile.
	if err == errNotCapable {
		return -1, ErrEscape
	}
	return fd, err
}

// OpenNoSymlinks opens path with no symlink followed anywhere in it.
func OpenNoSymlinks(path string, flags int) (int, error) {
	return unix.Open(path, flags&^unix.O_NOFOLLOW|unix.O_NOFOLLOW_ANY, 0)
}

// StatBeneath is the lstat of rel below the folder dir, with no symlink
// followed above it and dir never left.
func StatBeneath(dir int, rel string) (unix.Stat_t, error) {
	var st unix.Stat_t
	if err := checkName(rel); err != nil {
		return st, err
	}
	// The folder of rel is opened; rel itself is not.
	parent, err := OpenBeneath(dir, path.Dir(rel), DirFlags)
	if err != nil {
		return st, err
	}
	defer unix.Close(parent)
	return st, unix.Fstatat(parent, path.Base(rel), &st, unix.AT_SYMLINK_NOFOLLOW)
}

// Link makes dstName in dstDir a hard link of the open file fd, which was
// opened as srcName in srcDir. macOS cannot link a descriptor: it links the
// name, then compares device and inode with fd, and on a mismatch removes
// the new link and returns ErrLinkMismatch.
func Link(fd, srcDir int, srcName string, dstDir int, dstName string) error {
	if err := checkComponents(srcName, dstName); err != nil {
		return err
	}
	// Without AT_SYMLINK_FOLLOW a symlink at srcName is linked itself, and
	// fails the check.
	if err := unix.Linkat(srcDir, srcName, dstDir, dstName, 0); err != nil {
		return err
	}
	var want, got unix.Stat_t
	err := unix.Fstat(fd, &want)
	if err == nil {
		err = unix.Fstatat(dstDir, dstName, &got, unix.AT_SYMLINK_NOFOLLOW)
	}
	if err == nil && (got.Dev != want.Dev || got.Ino != want.Ino) {
		err = ErrLinkMismatch
	}
	if err != nil {
		return errors.Join(err, unix.Unlinkat(dstDir, dstName, 0))
	}
	return nil
}

// RenameNoReplace renames from to to in dir and fails with EEXIST when to
// is there. On a case-insensitive volume a rename that only changes the case
// of a name passes.
func RenameNoReplace(dir int, from, to string) error {
	if err := checkComponents(from, to); err != nil {
		return err
	}
	return unix.RenameatxNp(dir, from, dir, to, unix.RENAME_EXCL)
}

// Exchange atomically swaps a in dirA with b in dirB.
func Exchange(dirA int, a string, dirB int, b string) error {
	if err := checkComponents(a, b); err != nil {
		return err
	}
	return unix.RenameatxNp(dirA, a, dirB, b, unix.RENAME_SWAP)
}

// Sync makes the data of the file or folder fd durable, with F_FULLFSYNC: a
// plain fsync only reaches the drive cache. There is no fallback where the
// filesystem refuses it. fd must not be opened with DirFlags.
func Sync(fd int) error {
	for {
		_, err := unix.FcntlInt(uintptr(fd), unix.F_FULLFSYNC, 0)
		if err != unix.EINTR {
			return err
		}
	}
}

// SyncFS is Sync: macOS has no syncfs. It does not cover other files, so a
// caller that needs the guarantee of syncfs must Sync each file and folder
// it wrote (spec 4.3 step 3, the fallback).
func SyncFS(fd int) error {
	return Sync(fd)
}

// ExactName is not written yet.
func ExactName(dir int, rel string) error { panic("not implemented") }
