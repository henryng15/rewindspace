//go:build !darwin

package mounts

// statfsID finds nothing: on Linux the mount points of the table decide.
func statfsID(string) ([2]int32, bool) { return [2]int32{}, false }
