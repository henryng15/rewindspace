package store

// Read queries of the restore planner (T1.4.1).

import (
	"context"
	"errors"
	"time"
)

// HistoryRow is one versions row of a path.
type HistoryRow struct {
	ID, Seq, Kind int64
	Object        [32]byte // zero for a tombstone or a missed marker
	// Readable says that the object of a content or symlink version is in
	// the index and not marked corrupt.
	Readable            bool
	Size, Mode, MtimeNS int64
	CapturedAtMS        int64
}

// PathHistory is the versions of one path, by seq.
type PathHistory struct {
	Path         string
	FirstSeenSeq int64
	Rows         []HistoryRow
}

// CheckpointRow is a checkpoints row.
type CheckpointRow struct {
	Seq, AtMS int64
	BarrierOK bool
}

var errTODO = errors.New("not implemented")

// History returns the versions of rel. ok is false when rel has no paths row.
func (m *Meta) History(ctx context.Context, rel string) (PathHistory, bool, error) {
	return PathHistory{}, false, errTODO
}

// Histories returns the versions of every path, by path.
func (m *Meta) Histories(ctx context.Context) ([]PathHistory, error) { return nil, errTODO }

// VersionPath returns the path of the versions row id. ok is false when there
// is none.
func (m *Meta) VersionPath(ctx context.Context, id int64) (string, bool, error) {
	return "", false, errTODO
}

// Checkpoint returns the checkpoints row id. ok is false when there is none.
func (m *Meta) Checkpoint(ctx context.Context, id int64) (CheckpointRow, bool, error) {
	return CheckpointRow{}, false, errTODO
}

// CheckpointKept reports whether GC still keeps the state of every path at a
// checkpoint taken at atMS.
func CheckpointKept(atMS int64, now time.Time) bool { return false }
