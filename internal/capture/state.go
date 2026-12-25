// This file holds the Path State Table (T1.2.5, phase 1 section 5.2,
// architecture section 3.1): the in-memory state of every known path,
// with the paths interned in a tree of components so shared directory
// prefixes are stored once.

package capture

import (
	"errors"
	"iter"
)

// PathState is the capture state of one path (phase 1 section 5.2).
type PathState uint8

const (
	// PathClean is a path whose last known stat is captured or that
	// needs nothing.
	PathClean PathState = iota + 1
	// PathDirty is a path with a change to read once its settle deadline
	// is reached.
	PathDirty
	// PathReading is a path being read.
	PathReading
	// PathUnstable is a path that changed during 3 reads; it is read
	// again once it has been quiet for 2 s.
	PathUnstable
	// PathMissed is a path that vanished or was replaced before it could
	// be read; it is clean again once its marker is recorded.
	PathMissed
	// PathDurable is a path whose read content is committed.
	PathDurable
)

// String returns a stable id for the state.
func (s PathState) String() string { return "" }

// Entry is what the table holds for one path.
type Entry struct {
	// Stat is the last known stat tuple.
	Stat Stat
	// Version is the id of the path's last durable versions row, 0 when
	// it has none.
	Version int64
	// State is the capture state. Zero means no entry.
	State PathState
	// Deadline is the settle deadline in nanoseconds on the caller's
	// clock, 0 when none. The table only stores it.
	Deadline int64
}

// ErrInvalidPath is returned for a path the table cannot hold.
var ErrInvalidPath = errors.New("capture: invalid path")

// Table is the Path State Table.
type Table struct{}

// NewTable returns an empty table.
func NewTable() *Table { return &Table{} }

// Lookup returns the entry of path.
func (t *Table) Lookup(path string) (Entry, bool) { return Entry{}, false }

// Upsert calls fn with the entry of path and stores what fn leaves.
func (t *Table) Upsert(path string, fn func(e *Entry)) error { return nil }

// Delete removes the entry of path and returns it.
func (t *Table) Delete(path string) (Entry, bool) { return Entry{}, false }

// Subtree yields every entry at or below dir.
func (t *Table) Subtree(dir string) iter.Seq2[string, Entry] {
	return func(yield func(string, Entry) bool) {}
}

// DeleteSubtree removes every entry at or below dir.
func (t *Table) DeleteSubtree(dir string, removed func(path string, e Entry)) int { return 0 }

// Len returns the number of entries.
func (t *Table) Len() int { return 0 }

// Bytes returns the memory the table holds.
func (t *Table) Bytes() int64 { return 0 }

// LookupStat returns the stat tuple of path, for Scan.
func (t *Table) LookupStat(path string) (Stat, bool) { return Stat{}, false }

// SubtreeStats yields the stat tuple of every entry at or below dir, for
// Scan.
func (t *Table) SubtreeStats(dir string) iter.Seq2[string, Stat] {
	return func(yield func(string, Stat) bool) {}
}

// nodesInUse returns the number of path nodes in use, the root included.
func (t *Table) nodesInUse() int { return 0 }
