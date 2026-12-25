package doctor

import (
	"io"
	"io/fs"
)

// Watch is one inotify watch from a /proc/<pid>/fdinfo file: the device
// and inode it is on.
type Watch struct {
	Major, Minor uint32
	Ino          uint64
}

// ParseFdinfo returns the inotify watches of one fdinfo file.
func ParseFdinfo(r io.Reader) ([]Watch, error) { return nil, nil }

// Watches reports the inotify watch use of user uid.
func Watches(fsys fs.FS, p string, uid, daemonPID int) Item { return Item{Name: "inotify_watches"} }
