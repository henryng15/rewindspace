package capture

import (
	"errors"

	"golang.org/x/sys/unix"
)

// GitObjectsUnprotected is the status cause of Git objects that cannot be
// hard-linked because the store is on another filesystem than the
// workspace (spec 1.5, EXPERIENCE status reasons). They are L0.
const GitObjectsUnprotected = "git_objects_unprotected"

// LinkStatus is how LinkGitObject ended when it returned no error.
type LinkStatus int

const (
	// LinkDone: gitlinks holds a hard link to the file.
	LinkDone LinkStatus = iota
	// LinkVanished: the file is gone, or is not a regular file, or a
	// link is on its path: nothing was linked.
	LinkVanished
	// LinkUnprotected: the store is on another filesystem than the file,
	// so it cannot be hard-linked (cause GitObjectsUnprotected).
	LinkUnprotected
)

// Cause returns the status cause of s: GitObjectsUnprotected for
// LinkUnprotected, "" otherwise.
func (s LinkStatus) Cause() string {
	return ""
}

// LinkGitObject hard-links the immutable Git object file rel, relative to
// the workspace root, into gitlinks (spec 1.5).
func LinkGitObject(root, rel, gitlinks string) (LinkStatus, error) {
	return 0, errors.New("not implemented")
}

// linkat is unix.Linkat; a test replaces it to simulate another
// filesystem.
var linkat = unix.Linkat
