package daemon

// This file is workspace.pause and workspace.resume (T1.2.11, P1-FR-93,
// spec section 7). A pause stops the capture of the workspace and starts
// one that only watches; a resume starts a full one again, whose start
// reconciles the disk with the store. So both behave as a daemon restart
// does, and the pause in the database decides what a start runs.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// pause is workspace.pause. A paused workspace stays as it is.
func (r *registry) pause(ctx context.Context, p proto.WorkspacePauseParams) (proto.WorkspacePauseResult, *rpcError) {
	var none proto.WorkspacePauseResult
	r.mu.Lock()
	defer r.mu.Unlock()
	meta, rerr := r.openRegistered(ctx, p.WorkspaceID)
	if rerr != nil {
		return none, rerr
	}
	defer meta.Close()
	at, err := meta.PausedAt(ctx)
	if err != nil {
		return none, r.pauseFailed(err)
	}
	if at == 0 {
		if rerr := r.restoreRefuses(ctx, meta, p.WorkspaceID); rerr != nil {
			return none, rerr
		}
		c := r.captures[p.WorkspaceID]
		if c != nil && !c.idle {
			c.settle() // an idle (disabled) capture reads nothing, and does not answer the sync
		}
		at = time.Now().UnixMilli()
		// Stored first: when it fails, the capture goes on.
		if err := meta.Pause(ctx, at); err != nil {
			return none, r.pauseFailed(err)
		}
		r.log.Info("protection paused", "workspace_id", p.WorkspaceID)
		if c != nil {
			c.pausedAt.Store(at) // no read starts, and a barrier fails
		}
		r.restartCapture(ctx, p.WorkspaceID)
	}
	return proto.WorkspacePauseResult{State: r.stateNow(p.WorkspaceID)}, nil
}

// resume is workspace.resume. A workspace that is not paused stays as it
// is.
func (r *registry) resume(ctx context.Context, p proto.WorkspaceResumeParams) (proto.WorkspaceResumeResult, *rpcError) {
	var none proto.WorkspaceResumeResult
	r.mu.Lock()
	defer r.mu.Unlock()
	meta, rerr := r.openRegistered(ctx, p.WorkspaceID)
	if rerr != nil {
		return none, rerr
	}
	defer meta.Close()
	at, err := meta.PausedAt(ctx)
	if err != nil {
		return none, r.pauseFailed(err)
	}
	if at > 0 {
		if err := meta.Resume(ctx); err != nil {
			return none, r.pauseFailed(err)
		}
		r.log.Info("protection resumed", "workspace_id", p.WorkspaceID)
		r.resuming = true
		r.restartCapture(ctx, p.WorkspaceID)
		r.resuming = false
	}
	return proto.WorkspaceResumeResult{State: r.stateNow(p.WorkspaceID)}, nil
}

// restoreRefuses refuses to stop the capture of workspace id while a
// restore of it applies: restore_applying for one the journal holds
// applying, restore_in_progress for one restore.apply claimed. A pause and
// settings.set enabled false ask it. r.mu must be held.
func (r *registry) restoreRefuses(ctx context.Context, meta *store.Meta, id string) *rpcError {
	restore, applying, err := meta.ApplyingRestore(ctx)
	if err != nil {
		return r.pauseFailed(err)
	}
	if applying {
		return &rpcError{Code: proto.CodeRestoreApplying, Message: "restore_applying",
			Data: proto.RestoreApplyingData{WorkspaceID: id, RestoreID: restore}}
	}
	return r.restoreRunning(id)
}

// restartCapture stops the capture of workspace id, if it runs, and starts
// the one its database calls for. r.mu must be held.
func (r *registry) restartCapture(ctx context.Context, id string) {
	r.swapping = r.captures[id] != nil
	defer func() { r.swapping = false }()
	r.stopCapture(id)
	r.captureRegistered(ctx, id)
}

// stateNow is the status state of workspace id; one whose capture did not
// start is Unprotected. r.mu must be held.
func (r *registry) stateNow(id string) string {
	if c := r.captures[id]; c != nil {
		return c.refresh().State
	}
	return proto.StateUnprotected
}

// openRegistered opens the database of the registered workspace id. One
// whose database is gone is not registered any more, as for settings.set.
// r.mu must be held.
func (r *registry) openRegistered(ctx context.Context, id string) (*store.Meta, *rpcError) {
	if !ValidHexID(id) {
		return nil, invalidParams(fmt.Errorf("workspace_id %q is not a workspace id", id))
	}
	if _, rerr := r.stateLocked(ctx, id); rerr != nil {
		return nil, rerr
	}
	meta, err := store.OpenExistingMeta(ctx, filepath.Join(r.dataDir, workspacesDir, id))
	if errors.Is(err, fs.ErrNotExist) {
		delete(r.states, id)
		r.stopCapture(id)
		return nil, invalidParams(fmt.Errorf("workspace_id %s is not registered: its database is gone", id))
	}
	if err != nil {
		r.log.Error("cannot open the workspace database", "workspace_id", id, "err", err)
		return nil, internalError(err)
	}
	return meta, nil
}

func (r *registry) pauseFailed(err error) *rpcError {
	r.log.Error("pause or resume failed", "err", err)
	return internalError(err)
}

// storedPause is when the workspace id, whose capture does not run, was
// paused; 0 when it is not or cannot be told. r.mu must be held.
func (r *registry) storedPause(ctx context.Context, id string) int64 {
	meta, rerr := r.openRegistered(ctx, id)
	if rerr != nil {
		return 0
	}
	defer meta.Close()
	at, err := meta.PausedAt(ctx)
	if err != nil {
		r.log.Warn("cannot read the pause", "workspace_id", id, "err", err)
		return 0
	}
	return at
}

// refusedAt is when protection stopped for a call that needs it: the
// pause, else the start of the disabled gap (T1.2.23), 0 when neither.
func (c *wsCapture) refusedAt() int64 {
	if at := c.pausedAt.Load(); at > 0 {
		return at
	}
	if c.disabled {
		return c.disabledAt
	}
	return 0
}

// pausedError is the error of a call that needs protection on a paused
// workspace.
func pausedError(id string, at int64) *rpcError {
	return &rpcError{Code: proto.CodeWorkspacePaused, Message: "workspace_paused",
		Data: proto.WorkspacePausedData{WorkspaceID: id, PausedAt: at}}
}
