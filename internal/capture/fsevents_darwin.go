package capture

// Watcher watches one workspace through FSEvents (T1.10.1).
type Watcher struct{}

// NewWatcher watches the workspace at root.
func NewWatcher(root string, scope *Scope) (*Watcher, error) { panic("not implemented") }

func newWatcher(root string, scope *Scope, queueLen int) (*Watcher, error) {
	panic("not implemented")
}

// Events returns the event stream.
func (w *Watcher) Events() <-chan Event { panic("not implemented") }

// Sync asks for an OpSync event with id.
func (w *Watcher) Sync(id uint32) { panic("not implemented") }

// Watched reports whether the directory rel is watched.
func (w *Watcher) Watched(rel string) bool { panic("not implemented") }

// UnwatchedDirs lists the directories that are not watched.
func (w *Watcher) UnwatchedDirs() []string { panic("not implemented") }

// RetryWatches tries again to watch the unwatched directories.
func (w *Watcher) RetryWatches() { panic("not implemented") }

// SetScope replaces the scope.
func (w *Watcher) SetScope(scope *Scope) { panic("not implemented") }

// Err returns the error that ended the event stream.
func (w *Watcher) Err() error { panic("not implemented") }

// Close stops the watcher.
func (w *Watcher) Close() error { panic("not implemented") }
