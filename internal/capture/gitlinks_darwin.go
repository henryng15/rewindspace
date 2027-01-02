package capture

import (
	"errors"

	"golang.org/x/sys/unix"
)

// objectSource is a Git object file held open to be linked, with the name
// that macOS links it by.
type objectSource struct {
	fd, dir int
	name    string
}

// openObject opens the file rel below rootFD, no link followed. macOS has
// no open free of side effects, so the type is checked first: what is not
// a regular file is errVanished and is not opened.
func openObject(rootFD int, rel string) (objectSource, error) {
	return objectSource{-1, -1, ""}, errors.New("not implemented") // not implemented
}

func (s objectSource) close() {
	unix.Close(s.fd)
	unix.Close(s.dir)
}

// linkObject makes dst a hard link of the open file of src. A name that is
// gone or is another file by now is osfs.ErrLinkMismatch.
func linkObject(src objectSource, dst string) error {
	return errors.New("not implemented") // not implemented
}
