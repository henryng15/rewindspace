package daemon

// This file is the per-file size limit of capture (T1.2.23, P1-FR-05,
// spec 1.1). A regular file over maxFileSizeMiB is out of scope: the
// reader does not read it, its versions stay, and the status counts it
// under unprotected.oversize.

import (
	"errors"
	"io"
	"maps"
	"sync"
	"syscall"

	"github.com/henryng15/rewindspace/internal/capture"
)

// errOverSize ends a read whose content passed the limit.
var errOverSize = errors.New("the file grew over the per-file limit")

// limitReader reads r until more than left bytes came, then fails with
// errOverSize.
type limitReader struct {
	r    io.Reader
	left int64
}

func (l *limitReader) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	l.left -= int64(n)
	if l.left < 0 {
		return n, errOverSize
	}
	return n, err
}

// overSize is the set of the in-scope files that capture found over the
// limit, which unprotected.oversize counts.
type overSize struct {
	mu    sync.Mutex
	paths map[string]struct{}
}

// over reports whether fi, the lstat of rel, is a regular file over the
// limit, and records the answer for the status.
func (c *wsCapture) over(rel string, st capture.Stat) bool {
	over := st.Mode&syscall.S_IFMT == syscall.S_IFREG && st.Size > c.maxBytes.Load()
	c.noteOverSize(rel, over)
	return over
}

// noteOverSize records whether rel is over the limit.
func (c *wsCapture) noteOverSize(rel string, over bool) {
	c.oversize.mu.Lock()
	defer c.oversize.mu.Unlock()
	if !over {
		delete(c.oversize.paths, rel)
		return
	}
	if c.oversize.paths == nil {
		c.oversize.paths = map[string]struct{}{}
	}
	c.oversize.paths[rel] = struct{}{}
}

// overSizeCount is unprotected.oversize.
func (c *wsCapture) overSizeCount() int64 {
	c.oversize.mu.Lock()
	defer c.oversize.mu.Unlock()
	return int64(len(c.oversize.paths))
}

// checkOverSize checks the set against the disk, with the slow status
// inputs: a file deleted, moved, out of scope or under the limit since its
// last read leaves it. It also takes in the stored files whose last
// durable size is over the limit, which a lowered limit puts out of scope
// with no read: a change of such a file is not read.
func (c *wsCapture) checkOverSize(scope *capture.Scope) {
	limit := c.maxBytes.Load()
	c.oversize.mu.Lock()
	found := maps.Clone(c.oversize.paths)
	c.oversize.mu.Unlock()
	if found == nil {
		found = map[string]struct{}{}
	}
	for p, st := range c.table.SubtreeStats(".") {
		if st.Mode&syscall.S_IFMT == syscall.S_IFREG && st.Size > limit {
			found[p] = struct{}{}
		}
	}
	for p := range found {
		// The exact name: os.Lstat ignores case on APFS (issue #243).
		st, _, err := capture.LstatBorn(c.root, p)
		over := err == nil && st.Mode&syscall.S_IFMT == syscall.S_IFREG && st.Size > limit &&
			scope.Decide(p, false).Class == capture.InScope
		c.noteOverSize(p, over)
	}
}
