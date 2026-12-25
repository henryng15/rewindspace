// This file holds the reconcile scanner (T1.2.4, phase 1 sections 5.3 and
// 5.4, architecture section 3.1): a stat scan of the whole workspace or of
// one subtree that compares what is on disk with the last known state and
// returns typed change candidates for the scheduler (T1.2.6).

package capture

import "fmt"

// Stat is the stat tuple the scanner compares for a file or symlink:
// architecture section 3.1 names (size, mtime_ns, ctime_ns, inode), and
// Mode adds the file type and permission bits, which versions store.
// Two tuples are the same state only when every field is equal.
type Stat struct {
	// Mode is st_mode as lstat returns it: file type and permission bits.
	Mode    uint32
	Size    int64
	MtimeNs int64
	CtimeNs int64
	Inode   uint64
}

// ChangeKind is the kind of a Change.
type ChangeKind uint8

const (
	// ChangeCreated is an in-scope path on disk that the known state
	// does not have.
	ChangeCreated ChangeKind = iota + 1
	// ChangeModified is a known path whose stat tuple differs on disk.
	ChangeModified
	// ChangeDeleted is a known in-scope path that is no longer on disk.
	ChangeDeleted
)

// String returns a stable id for the kind.
func (k ChangeKind) String() string {
	switch k {
	case ChangeCreated:
		return "created"
	case ChangeModified:
		return "modified"
	case ChangeDeleted:
		return "deleted"
	}
	return fmt.Sprintf("change(%d)", int(k))
}

// Change is one change candidate.
type Change struct {
	Kind ChangeKind
	Path string
	// Stat is the tuple on disk; zero for ChangeDeleted.
	Stat Stat
}

// ScanResult is what one scan found.
type ScanResult struct {
	Changes    []Change
	State      map[string]Stat
	Unreadable []string
}

// Scan is not implemented yet.
func Scan(root string, scope *Scope, dir string, known map[string]Stat) (ScanResult, error) {
	return ScanResult{}, nil
}

// ScanDir is not implemented yet.
func (e Event) ScanDir() (string, bool) {
	return "", false
}
