// Package osfs holds the filesystem calls that differ between Linux and
// macOS (docs/phases/phase-1-macos.md section 2.3). OpenBeneath, StatBeneath
// and OpenNoSymlinks follow no symlink on the way. Link, RenameNoReplace and
// Exchange take names of one component in a folder the caller has opened,
// and resolve no path. Besides those, the package holds the sync calls.
// Errors other than ErrEscape and ErrLinkMismatch are the errnos of the
// calls, unwrapped.
package osfs

import (
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sys/unix"
)

// ErrEscape is the error of a name that may lead out of its folder: for
// OpenBeneath and StatBeneath an absolute one, or one with an empty, "." or
// ".." part ("." alone names the folder); for Link and the renames also one
// with a "/", and ".". It is also the error of a resolution that the kernel
// saw leave the folder, except on macOS 15, which says EACCES. It matches
// unix.EXDEV.
var ErrEscape = fmt.Errorf("osfs: path may leave the folder: %w", unix.EXDEV)

// ErrLinkMismatch is the error of Link when the new name was not the open
// file. Only macOS, which links by name, gives it.
var ErrLinkMismatch = errors.New("osfs: the name to link is no longer the open file")

// checkName returns ErrEscape for a rel that OpenBeneath and StatBeneath do
// not take. Unlike fs.ValidPath it allows names that are not UTF-8.
func checkName(rel string) error {
	if rel == "." {
		return nil
	}
	for part := range strings.SplitSeq(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return ErrEscape
		}
	}
	return nil
}

// checkComponents returns ErrEscape unless each name is one entry of a
// folder, which the calls that resolve no path take.
func checkComponents(names ...string) error {
	for _, name := range names {
		if name == "." || strings.Contains(name, "/") || checkName(name) != nil {
			return ErrEscape
		}
	}
	return nil
}
