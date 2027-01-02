// This file holds the events of a watcher, the same on every system: the
// inotify watcher of Linux emits them and so does the FSEvents translator
// of macOS. The names of inotify in the comments are what each means.

package capture

import (
	"fmt"
	"time"
)

// Op is the kind of an Event.
type Op uint8

const (
	// OpCreate is IN_CREATE: a file, directory or link was created.
	OpCreate Op = iota + 1
	// OpModify is IN_MODIFY: a file was written to.
	OpModify
	// OpCloseWrite is IN_CLOSE_WRITE: a file open for writing was closed.
	OpCloseWrite
	// OpAttrib is IN_ATTRIB: metadata changed (mode, owner, times, links).
	OpAttrib
	// OpDelete is IN_DELETE: an entry was removed.
	OpDelete
	// OpMovedFrom is IN_MOVED_FROM: an entry was renamed away from Path.
	OpMovedFrom
	// OpMovedTo is IN_MOVED_TO: an entry was renamed to Path.
	OpMovedTo
	// OpOverflow means events of this workspace may have been lost: the
	// kernel queue overflowed (IN_Q_OVERFLOW), or a directory renamed
	// inside the workspace landed after a directory in its subtree was
	// renamed again or replaced, so its watches could not be moved
	// without dropping queued events. It is the gap signal of section
	// 5.4: the caller starts a gap and a full reconcile scan (T1.2.4) of
	// this workspace. Path is empty.
	OpOverflow
	// OpRootGone says the workspace root was deleted, moved or unmounted
	// (IN_DELETE_SELF, IN_MOVE_SELF or IN_UNMOUNT on the root). It comes
	// once; Path is empty.
	OpRootGone
	// OpSync answers Sync: every event that was queued when it was asked
	// for has been delivered before it. Cookie is the id given to Sync.
	OpSync
)

// String returns the name of the op.
func (o Op) String() string {
	switch o {
	case OpCreate:
		return "create"
	case OpModify:
		return "modify"
	case OpCloseWrite:
		return "close_write"
	case OpAttrib:
		return "attrib"
	case OpDelete:
		return "delete"
	case OpMovedFrom:
		return "moved_from"
	case OpMovedTo:
		return "moved_to"
	case OpOverflow:
		return "overflow"
	case OpRootGone:
		return "root_gone"
	case OpSync:
		return "sync"
	}
	return fmt.Sprintf("op(%d)", int(o))
}

// Event is one change the watcher saw.
//
// Path is slash-separated and relative to the workspace root. It may be
// an excluded path (a secret file, a node_modules directory created in a
// watched directory): the watcher only guarantees that no watch exists at
// or below an excluded directory, so the caller applies the scope to every
// event. A rename is an OpMovedFrom and an OpMovedTo with the same nonzero
// Cookie; the watcher does not pair them for the caller (T1.2.6 does), and
// a half without its pair moved out of or into the workspace. The two
// halves can come in either order: events from inside a directory that is
// being renamed are held until that directory's pair arrives, so a
// subdirectory moved out of it meanwhile can show its moved-to first.
//
// An OpCreate or OpMovedTo event of a directory comes only after the
// watcher has watched that directory and every in-scope directory below
// it, so a scan of the subtree that starts after the event misses no
// change: anything that changes later produces its own event.
type Event struct {
	Op     Op
	Path   string
	Dir    bool
	Cookie uint32
}

// movePairWindow is how long a directory's IN_MOVED_FROM waits for the
// IN_MOVED_TO with its cookie (section 5.4 pairs renames within 100 ms).
// Without it, the directory moved out of the workspace and its watches go.
const movePairWindow = 100 * time.Millisecond
