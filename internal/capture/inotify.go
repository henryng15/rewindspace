// This file holds the inotify watcher (T1.2.3, phase 1 section 5.4).

package capture

import (
	"errors"
	"io/fs"
	"os"
	"sync"
	"time"
)

// Op is the kind of an Event.
type Op uint8

const (
	// OpCreate is IN_CREATE.
	OpCreate Op = iota + 1
	// OpModify is IN_MODIFY.
	OpModify
	// OpCloseWrite is IN_CLOSE_WRITE.
	OpCloseWrite
	// OpAttrib is IN_ATTRIB.
	OpAttrib
	// OpDelete is IN_DELETE.
	OpDelete
	// OpMovedFrom is IN_MOVED_FROM.
	OpMovedFrom
	// OpMovedTo is IN_MOVED_TO.
	OpMovedTo
	// OpOverflow is IN_Q_OVERFLOW.
	OpOverflow
	// OpRootGone says the workspace root was deleted, moved or unmounted.
	OpRootGone
)

// Event is one change the watcher saw.
type Event struct {
	Op     Op
	Path   string
	Dir    bool
	Cookie uint32
}

// eventBuffer is the capacity of the event channel.
const eventBuffer = 4096

// movePairWindow is how long a directory's IN_MOVED_FROM waits for its
// IN_MOVED_TO.
const movePairWindow = 100 * time.Millisecond

type addWatchFunc func(fd int, path string, mask uint32) (int, error)

// Watcher watches the in-scope directories of one workspace.
type Watcher struct {
	fd     int
	events chan Event
	mu     sync.Mutex
}

// NewWatcher starts watching root.
func NewWatcher(root string, scope *Scope) (*Watcher, error) {
	return newWatcher(root, scope, nil)
}

func newWatcher(root string, scope *Scope, add addWatchFunc) (*Watcher, error) {
	return nil, errors.New("not implemented")
}

// Events returns the event stream.
func (w *Watcher) Events() <-chan Event { return w.events }

// UnwatchedDirs lists the directories without a live watch.
func (w *Watcher) UnwatchedDirs() []string { return nil }

// Err returns the error that ended the event stream.
func (w *Watcher) Err() error { return nil }

// Close stops the watcher.
func (w *Watcher) Close() error { return nil }

// watchedDirs lists the directories with a live watch.
func (w *Watcher) watchedDirs() []string { return nil }

// WalkDirs calls fn for the directories the watcher watches.
func WalkDirs(fsys fs.FS, scope *Scope, start string, fn func(rel string, d fs.DirEntry) error) error {
	return errors.New("not implemented")
}

var _ = os.NewFile
