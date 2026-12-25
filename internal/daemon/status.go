package daemon

// This file is the status engine (T1.2.12 part 2): the states and gap
// records of spec section 7, workspace.status, status.changed and the
// drain of the capture at shutdown.

import (
	"context"
	"errors"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
)

var (
	// statusTick is how often the status of a capture is evaluated, and
	// statusSlow how long the inputs that walk the workspace or scan the
	// database are reused. Vars so tests can shorten them.
	statusTick = time.Second
	statusSlow = 30 * time.Second
	// drainBound is how long the daemon waits at shutdown for the work the
	// scheduler's notes need (provisional 5 s, the owner can override it).
	drainBound = 5 * time.Second
)

// statusInput is what the state and the reasons of a workspace are
// computed from.
type statusInput struct {
	pausedAt   int64 // 0 unless paused (T1.2.11)
	catchingUp bool  // a reconcile scan is in progress

	unwatched, scanMode []string // folders without a watch, and in scan mode
	excludedFolders     int64    // folders excluded by a user rule

	storeBytes, quotaBytes int64
	corrupt                int64 // stored copies that failed verification
	memoryCeiling          bool  // P1-FR-73
	quotaReached           int64 // files not captured for the quota (T1.5.3)
	retentionDays          int64 // days retention was shortened to (T1.5.3)

	keyFile, gitObjects, storePermissions, diskFull bool
	storeDeleted, storeDamaged, unreadableDB        bool
	rootGone, notCapturing                          bool
	unsupported                                     []proto.StatusItem // T1.2.16
	unsupportedFS                                   bool
}

// evaluate returns the state, the reasons, worst state first, and the
// unprotected counts of in.
func evaluate(in statusInput) (string, []proto.StatusReason, proto.UnprotectedCounts) {
	return "", nil, proto.UnprotectedCounts{}
}

// status is workspace.status.
func (r *registry) status(ctx context.Context, p proto.WorkspaceStatusParams) (proto.WorkspaceStatusResult, *rpcError) {
	return proto.WorkspaceStatusResult{}, internalError(errors.New("not implemented"))
}
