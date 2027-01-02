//go:build !darwin

package mounts

// RealPath returns p: Linux filesystems Rewindspace accepts are
// case-sensitive, so a resolved path has the names on disk already.
func RealPath(p string) (string, error) { return p, nil }
