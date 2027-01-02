// This file holds the reads of a Scope, which also refuse a file on a
// mount that the scope does not know (issue #71). What says which mount a
// file is on differs by system (mountAt, unknownMount).

package capture

import (
	"io"
	"path"

	"golang.org/x/sys/unix"
)

// ReadFile is the package's ReadFile, which also ends ReadHidden, with
// nothing handed to put, when rel is on a mount that is not one of
// Mounts.IDs on its path: a mount made since the mount table of s was
// read (issue #71). So does a path that is not read and whose deepest
// part that is there is on such a mount: the file is hidden, not gone.
func (s *Scope) ReadFile(root, rel string, put func(io.Reader) ([32]byte, error)) (ReadResult, error) {
	res, err := s.readFile(root, rel, put)
	if err == nil && res.Status != ReadDone && res.Status != ReadHidden && s.OnUnknownMount(root, rel) {
		return ReadResult{Status: ReadHidden}, nil
	}
	return res, err
}

func (s *Scope) readFile(root, rel string, put func(io.Reader) ([32]byte, error)) (ReadResult, error) {
	dir, err := openRoot(root)
	if err != nil {
		return ReadResult{}, err
	}
	defer unix.Close(dir)
	return readFileAt(dir, rel, put, s.unknownMount)
}

// ReadLink is the package's ReadLink with the check of Scope.ReadFile.
func (s *Scope) ReadLink(root, rel string) (string, ReadResult, error) {
	target, res, err := s.readLink(root, rel)
	if err == nil && res.Status != ReadDone && res.Status != ReadHidden && s.OnUnknownMount(root, rel) {
		return "", ReadResult{Status: ReadHidden}, nil
	}
	return target, res, err
}

func (s *Scope) readLink(root, rel string) (string, ReadResult, error) {
	dir, err := openRoot(root)
	if err != nil {
		return "", ReadResult{}, err
	}
	defer unix.Close(dir)
	return readLinkAt(dir, rel, s.unknownMount)
}

// OnUnknownMount reports whether rel, or where it is not there the deepest folder
// above it that is, is on a mount made since the mount table of s was read
// (Mounts.IDs). Links are not followed. A path that cannot be checked is
// not hidden.
func (s *Scope) OnUnknownMount(root, rel string) bool {
	if s == nil || s.mounts.IDs["."] == 0 {
		return false
	}
	rootFD, err := openRoot(root)
	if err != nil {
		return false
	}
	defer unix.Close(rootFD)
	for ; rel != "."; rel = path.Dir(rel) {
		if unknown, there := s.mountAt(rootFD, rel); there {
			return unknown
		}
	}
	return s.unknownMount(rootFD, ".")
}

// unlisted reports whether the mount id is not one of Mounts.IDs at "." or
// at a mount point on the way to rel.
func (s *Scope) unlisted(id uint64, rel string) bool {
	for ; ; rel = path.Dir(rel) {
		if known, ok := s.mounts.IDs[rel]; ok && uint64(known) == id {
			return false
		}
		if rel == "." {
			return true
		}
	}
}
