// Package doctor checks the machine Rewindspace runs on: OS, kernel, WSL,
// the filesystem of a workspace path and the inotify limits (P0-FR-09).
//
// The parsers are pure functions over readers, so tests run them on fixture
// files in testdata/. Collect reads the real files through an fs.FS rooted
// at "/".
package doctor

import (
	"errors"
	"io"
	"io/fs"
)

// Kernel is what /proc/version says about the running kernel.
type Kernel struct {
	Release string // for example 6.18.58.1-microsoft-standard-WSL2
	WSL     bool   // the kernel was built by Microsoft for WSL 1 or WSL 2
}

// ParseProcVersion parses the content of /proc/version.
func ParseProcVersion(r io.Reader) (Kernel, error) {
	return Kernel{}, errors.New("not implemented")
}

// ParseOSRelease returns PRETTY_NAME from an os-release file, or NAME when
// there is no PRETTY_NAME, or "" when there is neither.
func ParseOSRelease(r io.Reader) (string, error) {
	return "", errors.New("not implemented")
}

// Mount is one line of /proc/self/mounts, with octal escapes decoded.
type Mount struct {
	Device  string
	Dir     string // mount point
	Type    string
	Options string
}

// ParseMounts parses the content of /proc/self/mounts.
func ParseMounts(r io.Reader) ([]Mount, error) {
	return nil, errors.New("not implemented")
}

// MountFor returns the mount that holds path, an absolute path with
// symlinks already resolved.
func MountFor(mounts []Mount, path string) (Mount, bool) {
	return Mount{}, false
}

// Drvfs reports whether m is a WSL mount of a Windows drive.
func (m Mount) Drvfs() bool {
	return false
}

// ParseLimit parses a /proc/sys file that holds one integer.
func ParseLimit(r io.Reader) (int64, error) {
	return 0, errors.New("not implemented")
}

// Item is one line of the report.
type Item struct {
	Name  string
	Value string
	// Problem is set when the check could not run or found something
	// Rewindspace cannot work with.
	Problem bool
}

// Collect runs every check for path, an absolute path with symlinks
// already resolved. fsys is rooted at "/".
func Collect(fsys fs.FS, path string) []Item {
	return nil
}

// Write prints the report, one "name: value" line per item.
func Write(w io.Writer, items []Item) error {
	return nil
}
