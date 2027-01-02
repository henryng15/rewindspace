// The periodic full scan of the workspaces whose watcher reports nothing
// for a file that stays open (T1.10.2, macOS plan section 2.2).

package capture

import (
	"context"
	"runtime"
	"time"
)

// SilentWrites says that a file that stays open sends no event until it
// is closed, so a write to it can end unseen: macOS (spike S7). There
// every path counts as exposed (SetSilentWrites) and the workspace is
// scanned periodically.
const SilentWrites = runtime.GOOS == "darwin"

// FullScanDelay is how long after the start of a periodic scan that took
// last the next one starts.
func FullScanDelay(last time.Duration) time.Duration { return 0 }

// FullScanLoop runs the periodic full scan of one workspace.
type FullScanLoop struct {
	scan func()
	now  func() time.Time
	// after is time.After. Tests replace it so they do not wait.
	after func(time.Duration) <-chan time.Time
}

// NewFullScanLoop returns the loop that runs scan.
func NewFullScanLoop(scan func()) *FullScanLoop {
	return &FullScanLoop{scan: scan, now: time.Now, after: time.After}
}

// Run runs the scan periodically until ctx is done.
func (l *FullScanLoop) Run(ctx context.Context) { panic("not implemented") }

// SetSilentWrites sets whether a write of any path may end with no event.
// NewScheduler sets SilentWrites; tests set it to run the rule of the
// other system.
func (s *Scheduler) SetSilentWrites(silent bool) {}
