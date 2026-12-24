package store

import (
	"context"
	"errors"
	"time"
)

// errNotImplemented marks the stubs of T1.1.8.
var errNotImplemented = errors.New("not implemented")

// PackProblem is damage Fsck or Reindex found in a pack: a packs row
// without its file, a pack that cannot be opened, a sealed pack that
// fails Verify, or bytes that hold no valid record.
type PackProblem struct {
	Seq uint64
	Err error
}

// ObjectProblem is an objects row whose content did not verify.
type ObjectProblem struct {
	ID  [32]byte
	Err error // matches ErrObjectCorrupt
}

// FsckReport is what Fsck found.
type FsckReport struct {
	Packs   int // pack files read
	Records int // structurally valid records in them
	Objects int // objects rows checked
	// Corrupt lists the objects rows whose content did not verify; Fsck
	// set their objects.corrupt to 1 and cleared it on every other row.
	Corrupt []ObjectProblem
	// PackProblems lists damaged packs. A torn tail of an open pack is
	// not damage: it is counted in TornTails, and the next open cuts it.
	PackProblems []PackProblem
	TornTails    int
	// Orphans are records that no objects row references, such as those
	// of a failed commit. They are harmless and reclaimed by compaction.
	Orphans     int
	OrphanBytes int64
}

// OK reports whether Fsck found no corruption. Orphans and torn tails
// are not corruption.
func (r FsckReport) OK() bool { return len(r.Corrupt) == 0 && len(r.PackProblems) == 0 }

// Fsck checks the object store of one workspace (P1-FR-36).
func Fsck(ctx context.Context, meta *Meta, dir string, storeID [16]byte, keys DerivedKeys, now time.Time) (FsckReport, error) {
	return FsckReport{}, errNotImplemented
}

// ReindexReport is what Reindex did.
type ReindexReport struct {
	Packs   int // pack files read
	Records int // records that authenticated and were indexed or already were
	Added   int // objects rows added
	// Skipped lists the bytes that hold no valid record and the records
	// that failed authentication or their id check.
	Skipped []PackProblem
}

// Reindex rebuilds the objects, chunks and packs rows from the packs.
func Reindex(ctx context.Context, meta *Meta, dir string, storeID [16]byte, keys DerivedKeys) (ReindexReport, error) {
	return ReindexReport{}, errNotImplemented
}

// Integrity is the store integrity summary of one workspace, for rws
// doctor.
type Integrity struct {
	Packs      int       // packs rows
	Unverified int       // packs never verified (scrubbed_at_ms NULL)
	Corrupt    int64     // objects rows with corrupt = 1
	LastCheck  time.Time // newest scrubbed_at_ms; zero if none
}

// ReadIntegrity reads the integrity summary of the workspace store in dir.
func ReadIntegrity(ctx context.Context, dir string) (Integrity, error) {
	return Integrity{}, errNotImplemented
}
