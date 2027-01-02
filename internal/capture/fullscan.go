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
// every path counts as exposed (Scheduler.SetSilentWrites) and the
// workspace is scanned periodically.
const SilentWrites = runtime.GOOS == "darwin"

const (
	// fullScanMin and fullScanMax bound the time from the start of one
	// periodic scan to the start of the next, and fullScanFactor is that
	// time in durations of the scan, so that scans take about 1% of it.
	fullScanMin    = 30 * time.Second
	fullScanMax    = 5 * time.Minute
	fullScanFactor = 100
)

// FullScanDelay is how long after the start of a periodic scan that took
// last the next one starts.
func FullScanDelay(last time.Duration) time.Duration {
	return min(max(fullScanMin, fullScanFactor*min(last, fullScanMax)), fullScanMax)
}

// FullScanLoop runs the periodic full scan of one workspace.
type FullScanLoop struct {
	scan func()
	now  func() time.Time
	// After is time.After. Tests replace it so they do not wait.
	After func(time.Duration) <-chan time.Time
}

// NewFullScanLoop returns the loop that runs scan.
func NewFullScanLoop(scan func()) *FullScanLoop {
	return &FullScanLoop{scan: scan, now: time.Now, After: time.After}
}

// Run runs the scan periodically until ctx is done, the first time after
// fullScanMin. Scans never overlap: one that takes longer than its delay
// is followed by the next at once.
func (l *FullScanLoop) Run(ctx context.Context) {
	wait := fullScanMin
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.After(wait):
		}
		if ctx.Err() != nil { // both were ready
			return
		}
		start := l.now()
		l.scan()
		took := l.now().Sub(start)
		wait = max(FullScanDelay(took)-took, 0)
	}
}
