package capture

import (
	"errors"
	"path"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/osfs"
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
	st, err := osfs.StatBeneath(rootFD, rel)
	if err != nil {
		return objectSource{}, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return objectSource{}, errVanished
	}
	dir, err := osfs.OpenBeneath(rootFD, path.Dir(rel), osfs.DirFlags)
	if err != nil {
		return objectSource{}, err
	}
	fd, err := osfs.OpenBeneath(dir, path.Base(rel), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC)
	if err != nil {
		unix.Close(dir)
		return objectSource{}, err
	}
	return objectSource{fd: fd, dir: dir, name: path.Base(rel)}, nil
}

func (s objectSource) close() {
	unix.Close(s.fd)
	unix.Close(s.dir)
}

// linkObject makes dst a hard link of the open file of src. A name that is
// gone or is another file by now is osfs.ErrLinkMismatch.
func linkObject(src objectSource, dst string) error {
	dir, err := unix.Open(filepath.Dir(dst), osfs.DirFlags, 0)
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	err = osfs.Link(src.fd, src.dir, src.name, dir, filepath.Base(dst))
	var st unix.Stat_t
	if errors.Is(err, unix.ENOENT) && errors.Is(unix.Fstatat(src.dir, src.name, &st, unix.AT_SYMLINK_NOFOLLOW), unix.ENOENT) {
		return osfs.ErrLinkMismatch
	}
	return err
}
