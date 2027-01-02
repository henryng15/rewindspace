// The scans of the directories that inotify could not watch. macOS has no
// watch limit, so this is Linux only.

package capture

import (
	"context"
	"path"
	"slices"
	"time"
)

// unwatchedPeriod is the period of the stat scan of the directories
// without a live watch (spec 6.2, scenario S-13).
const unwatchedPeriod = 30 * time.Second

// UnwatchedLoop protects the directories of one workspace that have no
// live watch (spec 6.2, scenario S-13, issue #52): every 30 s it retries
// their watches (Watcher.RetryWatches), then scans each of them with Scan
// and hands the result to the scheduler as a scan the caller ran
// (Scheduler.Scanned), whose candidates are read as reconcile changes.
// A change in an unwatched directory is so offered within 30 s plus the
// scan time. A scan that fails or cannot read its directory keeps its gap
// open in scan mode, as for any other scan.
//
// The owner of the workspace starts Run and stops it with its context
// before it closes the watcher and the scheduler.
type UnwatchedLoop struct {
	w *Watcher
	s *Scheduler
	// ticker returns the channel of a ticker with period d and its stop
	// function. Tests replace it so they do not wait 30 s.
	ticker func(d time.Duration) (<-chan time.Time, func())
}

// NewUnwatchedLoop returns the loop of the workspace that w watches and
// s schedules. The scans compare with the Path State Table of s.
func NewUnwatchedLoop(w *Watcher, s *Scheduler) *UnwatchedLoop {
	s.mu.Lock()
	s.watched = w.Watched
	s.mu.Unlock()
	return &UnwatchedLoop{w: w, s: s, ticker: newTicker}
}

func newTicker(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTicker(d)
	return t.C, t.Stop
}

// Run runs Tick every 30 s until ctx is done. A pass that takes longer
// than the period delays the next one; passes never overlap.
func (l *UnwatchedLoop) Run(ctx context.Context) {
	tick, stop := l.ticker(unwatchedPeriod)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			l.Tick()
		}
	}
}

// Tick runs one pass: it lists the directories without a watch, retries
// their watches, then scans every listed directory that has no listed
// ancestor. The scan comes after the retry, so a directory watched again
// misses nothing: a change from before its watch is found by the scan, a
// later one comes as an event. A pass with nothing unwatched does
// nothing.
func (l *UnwatchedLoop) Tick() {
	// The retry covers every folder without a watch, also those of .git/
	// that UnwatchedDirs leaves out while protectGitDir is false: they are
	// watched for git_op. Only the listed ones are scanned.
	dirs := l.w.UnwatchedDirs()
	if len(dirs) == 0 && !l.w.anyUnwatched() {
		return
	}
	listed := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		listed[d] = true
	}
	tops := slices.DeleteFunc(slices.Clone(dirs), func(d string) bool {
		return hasAncestorIn(d, listed) // the scan of the ancestor covers d
	})
	// Before the retry gives a folder its watch: a barrier still counts it
	// as unwatched until its scan has reported (spec 2.2).
	works := make(map[string]Work, len(tops))
	for _, d := range tops {
		l.s.Expose(d)
		works[d] = l.s.TrackScanAt(d, 1)
	}
	l.w.RetryWatches()
	for _, d := range tops {
		res, err := Scan(l.w.root, l.w.currentScope(), d, l.s.table)
		l.s.Scanned(works[d], res, err)
	}
}

// hasAncestorIn reports whether a directory strictly above rel is in set.
func hasAncestorIn(rel string, set map[string]bool) bool {
	for rel != "." {
		rel = path.Dir(rel)
		if set[rel] {
			return true
		}
	}
	return false
}
