// Apply engine (section 5.7.4; spec sections 4.1 to 4.3). It is the only
// code here that writes, renames or deletes a workspace file. Every path is
// resolved from the workspace root without following a link, and every
// change goes through the descriptor of the parent directory.

package restore

import (
	"context"
	"errors"
	"fmt"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/store"
)

// ConflictPolicy says what apply does with a path that changed since the
// plan (spec section 4.2). A caller that asks the user passes the answer
// as one of these.
type ConflictPolicy string

// The policies.
const (
	PolicySkip      ConflictPolicy = "skip"
	PolicyOverwrite ConflictPolicy = "overwrite"
)

// Reasons of an item that apply skipped, besides those of a plan.
const (
	Conflict     Reason = "conflict"
	QuotaReached Reason = "quota_reached"
	StoreFull    Reason = "store_disk_full"
	Unstable     Reason = "unstable"
)

// Outcome is what apply did with one item.
type Outcome string

// The outcomes.
const (
	Applied Outcome = "applied"
	Done    Outcome = "done" // it already held the target content
	Skipped Outcome = "skipped"
)

// Result is what happened to one item.
type Result struct {
	Path    string
	Outcome Outcome
	Reason  Reason // Skipped only
}

// Snapshot is the pre-restore copy of one path.
type Snapshot struct {
	State  State  // what was captured
	Reason Reason // why nothing was captured, "" when State was
}

// Snapshotter takes the pre-restore checkpoint (T1.4.4).
type Snapshotter interface {
	// Snapshot captures what is at each path now and returns one Snapshot
	// per path, in order. A captured state is durable when it returns. A
	// path that cannot be captured has a Reason; an error means that no
	// checkpoint was taken.
	Snapshot(ctx context.Context, paths []string) ([]Snapshot, error)
}

// Journal records a restore (T1.4.3).
type Journal interface {
	// Begin records the plan and the checkpoint as applying, before any
	// workspace file changes. The id, unique to the restore, names its
	// temporary files.
	Begin(ctx context.Context, p Plan, policy ConflictPolicy, pre []Snapshot) (id int64, err error)
	// BatchDone records that the first n items are done with.
	BatchDone(ctx context.Context, id int64, n int) error
	// Failed records that a batch failed.
	Failed(ctx context.Context, id int64, e *BatchError) error
	// Committed records that the last batch is done.
	Committed(ctx context.Context, id int64) error
}

// BatchError is a restore that stopped in the batch of the items
// [Start, End).
type BatchError struct {
	Start, End int
	// Redo: a sync failed, so written data may be lost and a resume has to
	// write the whole batch again (spec section 4.3 step 3).
	Redo bool
	Err  error
}

func (e *BatchError) Error() string {
	return fmt.Sprintf("restore apply: items %d to %d: %v", e.Start, e.End-1, e.Err)
}

func (e *BatchError) Unwrap() error { return e.Err }

// Applier applies the plans of one workspace.
type Applier struct {
	Root    string // the workspace root, with no link in it
	Objects *store.ObjectStore
	// Unsupported are the folders of the unsupported subtrees, as in
	// Planner; nothing in them is written.
	Unsupported []string
	Snapshots   Snapshotter
	Journal     Journal
}

// The limits of one batch (spike S4).
const (
	batchItems = 1000
	batchBytes = 256 << 20
)

// Variables so that a test can count the calls, fail them, or change the
// workspace between the two phases of a batch.
var (
	syncfs = unix.Syncfs
	fsync  = unix.Fsync
)

// Apply restores the items of plan and reports each one.
func (a *Applier) Apply(context.Context, Plan, ConflictPolicy) ([]Result, error) {
	return nil, errors.New("restore apply: not implemented")
}
