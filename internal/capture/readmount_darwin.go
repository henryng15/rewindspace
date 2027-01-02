// macOS has no mount id: a mount is told by its filesystem id, whose first
// word is the device number of its files and the ID of a mount of
// mounts.Table, which the daemon puts in Mounts.IDs.

package capture

// mountAt reports whether rel below rootFD is on an unknown mount, from a
// stat that opens nothing of rel; there is false when there is no stat.
func (s *Scope) mountAt(rootFD int, rel string) (unknown, there bool) {
	return false, false // not implemented
}

// unknownMount reports whether the filesystem of fd, open at rel, is not
// one of Mounts.IDs at "." or at a mount point on the way to rel. Any mount
// on the way counts, not only the deepest, since a later mount above may
// cover it.
func (s *Scope) unknownMount(fd int, rel string) bool {
	return false // not implemented
}

// mountRoot reports whether the open directory fd, in parent, is the root
// of a mount: it is on another filesystem than parent. The scan must not
// enter a mount made since the scope's mount table was read (spec 6.3).
func mountRoot(parent, fd int) (bool, error) {
	return false, nil // not implemented
}
