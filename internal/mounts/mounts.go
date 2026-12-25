// Package mounts parses /proc/self/mounts and classifies the filesystem
// that holds a path (T1.2.2). Registration (T1.2.13) and rws doctor both
// call it, so the two never disagree about a path.
package mounts

import "io"

// Mount is one line of /proc/self/mounts, with octal escapes decoded.
type Mount struct {
	Device  string
	Dir     string // mount point
	Type    string
	Options string
}

// Parse parses the content of /proc/self/mounts.
func Parse(r io.Reader) ([]Mount, error) { return nil, nil }

// For returns the mount that holds p.
func For(mounts []Mount, p string) (Mount, bool) { return Mount{}, false }

// Drvfs reports whether m is a WSL mount of a Windows drive.
func (m Mount) Drvfs() bool { return false }

// Class is what the protection guarantees say about a filesystem.
type Class int

const (
	Unlisted Class = iota
	Supported
	Drvfs
	NFS
	SMB
	SSHFS
	Network
	FUSE
)

// Class classifies m.
func (m Mount) Class() Class { return Unlisted }

// String returns the class id.
func (c Class) String() string { return "" }

// Refused reports whether registration refuses c.
func (c Class) Refused() bool { return false }

// Reason returns the refusal copy of c.
func (c Class) Reason() string { return "" }
