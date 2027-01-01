// Package osfs holds the filesystem calls that differ between Linux and
// macOS (docs/phases/phase-1-macos.md section 2.3): opens, stats, links and
// renames below a folder that follow no symlink, atomic exchange and the
// sync calls. Errors are the errnos of the calls, unwrapped.
package osfs

import (
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sys/unix"
)

// ErrEscape is the error of a name that may lead out of its folder: an
// absolute one, or one with an empty, "." or ".." part ("." alone names the
// folder). It is also the error of macOS 26 for a resolution that left the
// folder. It matches unix.EXDEV, which openat2 gives on Linux.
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
