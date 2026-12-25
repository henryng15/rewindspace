// This file holds the capture scheduler (T1.2.6, phase 1 sections 5.2,
// 5.4 and 5.5, spec sections 2.1 and 5): it turns watcher events, scan
// candidates and ingest paths into work items for the reader and the
// write path, drives the Path State Table through the states of section
// 5.2, pairs renames and applies back-pressure.

package capture

import (
	"fmt"
	"time"
)

// WorkKind is the kind of a Work item.
type WorkKind uint8

const (
	// WorkRead asks for the content of Path to be read and stored as a
	// new version (T1.2.7). It is reported back with Complete.
	WorkRead WorkKind = iota + 1
	// WorkTombstone records that Path was deleted: a tombstone version
	// that points back to Version, the last durable version (P1-FR-14).
	WorkTombstone
	// WorkRename records the rename of From to Path (P1-FR-16): Path
	// gets a content version with the object of Version, the last
	// durable version of From, and From gets a tombstone with
	// renamed_to Path. Nothing is read. It is reported back with
	// Complete, with the id of the new version of Path.
	WorkRename
	// WorkMissed records a missed-version marker for Path (P1-FR-15): a
	// change seen at LastEvent was not captured.
	WorkMissed
	// WorkScan asks for a reconcile scan of the subtree Path ("." for
	// the whole workspace), whose result comes back with Scanned.
	WorkScan
)

// String returns a stable id for the kind.
func (k WorkKind) String() string {
	switch k {
	case WorkRead:
		return "read"
	case WorkTombstone:
		return "tombstone"
	case WorkRename:
		return "rename"
	case WorkMissed:
		return "missed"
	case WorkScan:
		return "scan"
	}
	return fmt.Sprintf("work(%d)", int(k))
}

// Work is one item of work for the reader, the write path or the
// scanner.
type Work struct {
	Kind WorkKind
	// Path is the path to read, the deleted path, the new path of a
	// rename, the path of a missed marker or the directory to scan.
	Path string
	// From is the old path of a WorkRename.
	From string
	// Version is the last durable version a WorkTombstone points back
	// to, or whose object a WorkRename reuses.
	Version int64
	// LastEvent is the wall time of the last event seen on the path of
	// a WorkMissed.
	LastEvent time.Time
	// Reconcile says that a scan found the change, not an event: the
	// version's source is reconcile (P1-FR-19).
	Reconcile bool
}

// Worker carries out work items.
type Worker interface {
	// Offer hands w over. It returns false when the worker cannot take
	// more work now: the scheduler keeps w and offers it again on a
	// later call. Offer runs with the scheduler locked, so it must not
	// block or call the scheduler.
	Offer(w Work) bool
}

// IngestClass is the priority class of a path of the initial ingest
// (phase 1 section 5.3).
type IngestClass uint8

const (
	// IngestUntracked is an untracked or ignored in-scope file.
	IngestUntracked IngestClass = iota + 1
	// IngestModified is a modified tracked file.
	IngestModified
	// IngestClean is a clean tracked file.
	IngestClean
)

// Outcome says how a WorkRead or WorkRename ended.
type Outcome uint8

const (
	// OutcomeDurable is content committed: Result.Version is the new
	// versions row and, for a read, Result.Stat the stat it was read
	// with.
	OutcomeDurable Outcome = iota + 1
	// OutcomeChanged is a read during which the stat changed (a torn
	// read, spec section 8).
	OutcomeChanged
	// OutcomeVanished is a read that found the file gone or replaced.
	OutcomeVanished
)

// Result is what Complete reports.
type Result struct {
	Outcome Outcome
	Stat    Stat
	Version int64
}

// Scheduler schedules the capture of one workspace.
type Scheduler struct {
	lowPaths, highPaths int
	maxBytes            int64
}

// NewScheduler returns the scheduler of the workspace at root.
func NewScheduler(root string, scope *Scope, table *Table, worker Worker) *Scheduler {
	return newScheduler(root, scope, table, worker, time.Now)
}

func newScheduler(root string, scope *Scope, table *Table, worker Worker, now func() time.Time) *Scheduler {
	return &Scheduler{}
}

// Event handles one watcher event.
func (s *Scheduler) Event(e Event) {}

// Scanned handles the result of a reconcile scan.
func (s *Scheduler) Scanned(res ScanResult) {}

// Ingest queues path for the initial ingest.
func (s *Scheduler) Ingest(path string, class IngestClass, st Stat) {}

// Complete reports how w, a WorkRead or WorkRename, ended.
func (s *Scheduler) Complete(w Work, r Result) {}

// Advance handles the deadlines that passed and offers due work.
func (s *Scheduler) Advance() {}

// NextDeadline returns when Advance has work to do next.
func (s *Scheduler) NextDeadline() (time.Time, bool) { return time.Time{}, false }

// BackpressureDirs returns the directories in scan mode.
func (s *Scheduler) BackpressureDirs() []string { return nil }
