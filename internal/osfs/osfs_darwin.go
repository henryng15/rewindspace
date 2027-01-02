package osfs

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"unsafe"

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
// followed above it and dir never left. A rel that is not the stored name is
// ENOENT (ExactName).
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
	if err := unix.Fstatat(parent, path.Base(rel), &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return st, err
	}
	// After the stat: a rename meanwhile then gives ENOENT.
	return st, ExactName(dir, rel)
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

// ExactName returns ENOENT when a part of rel below dir is stored under
// another name than the one asked for, as a case-insensitive or
// normalization-insensitive volume lets a lookup find it. No symlink above
// the last part is followed. The names of the capture are those the folders
// store, so such a path is not there.
func ExactName(dir int, rel string) error {
	if err := checkName(rel); err != nil || rel == "." {
		return err
	}
	parts := strings.Split(rel, "/")
	for i, name := range parts {
		if err := exactEntry(dir, name); err != nil {
			return err
		}
		if i == len(parts)-1 {
			break
		}
		next, err := openBeneath(dir, name, DirFlags)
		if err != nil {
			return err
		}
		defer unix.Close(next)
		dir = next
	}
	return nil
}

// exactEntry is ExactName for one name in dir. getattrlistat gives the
// stored name at the cost of a stat. For a file with several hard links it
// may give the name of another link, so such a file, and any other answer
// than name, is checked against the list of dir, which needs dir to be
// readable.
func exactEntry(dir int, name string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT == unix.S_IFDIR || st.Nlink == 1 {
		stored, err := storedName(dir, name)
		if err == nil && stored == name {
			return nil
		}
	}
	fd, err := unix.Openat(dir, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), ".")
	defer f.Close()
	// In batches, to stop at the name.
	for {
		names, err := f.Readdirnames(256)
		switch {
		case slices.Contains(names, name):
			return nil
		case err == io.EOF:
			return unix.ENOENT
		case err != nil:
			return err
		}
	}
}

// storedName is ATTR_CMN_NAME of the entry name of dir, a symlink
// unfollowed. x/sys/unix has no wrapper for getattrlistat.
func storedName(dir int, name string) (string, error) {
	path, err := unix.BytePtrFromString(name)
	if err != nil {
		return "", err
	}
	// struct attrlist of sys/attr.h.
	list := struct {
		bitmapcount, reserved                            uint16
		commonattr, volattr, dirattr, fileattr, forkattr uint32
	}{bitmapcount: 5, commonattr: unix.ATTR_CMN_NAME}
	// The length of the reply, then an attrreference_t: the offset of the
	// name from the reference itself, and its length with the NUL.
	var buf [1100]byte
	const fsoptNoFollow = 1
	//lint:ignore SA1019 the libSystem wrapper would need cgo, which osfs does without
	_, _, errno := unix.Syscall6(unix.SYS_GETATTRLISTAT, uintptr(dir),
		uintptr(unsafe.Pointer(path)), uintptr(unsafe.Pointer(&list)),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), fsoptNoFollow)
	if errno != 0 {
		return "", errno
	}
	start := 4 + int(int32(binary.NativeEndian.Uint32(buf[4:])))
	end := start + int(binary.NativeEndian.Uint32(buf[8:])) - 1
	if start < 12 || end < start || end > len(buf) {
		return "", unix.EINVAL
	}
	return string(buf[start:end]), nil
}
