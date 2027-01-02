// macOS has no watch limit (G5): FSEvents watches the whole tree, so no
// folder is ever left to scan instead.

package capture

import "context"

// UnwatchedLoop is the Linux loop over the folders without a watch. On
// macOS there are none, so it does nothing.
type UnwatchedLoop struct{}

// NewUnwatchedLoop returns the loop of the workspace that w watches and s
// schedules.
func NewUnwatchedLoop(w *Watcher, s *Scheduler) *UnwatchedLoop { return &UnwatchedLoop{} }

// Run returns once ctx is done.
func (l *UnwatchedLoop) Run(ctx context.Context) { <-ctx.Done() }

// Tick does nothing.
func (l *UnwatchedLoop) Tick() {}
