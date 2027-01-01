//go:build !darwin

package mounts

// fsidOf finds nothing: on Linux the mount points of the table decide.
func fsidOf(string) ([2]int32, bool) { return [2]int32{}, false }
