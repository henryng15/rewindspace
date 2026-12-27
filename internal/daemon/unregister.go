package daemon

// This file is workspace.unregister (T1.2.17, P1-FR-08). It stops the
// capture of a workspace and takes its root out of the map from root to
// id for good. With keep_history the store stays, readable by id, with
// workspace.unregistered_at_ms set and an unregistered gap that stays
// open; without it the store is removed as a purge removes the store of
// no protected folder (removeStore, T1.6.3).

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// unregister is workspace.unregister. A refused call changes nothing.
func (r *registry) unregister(ctx context.Context, p proto.WorkspaceUnregisterParams) (proto.WorkspaceUnregisterResult, *rpcError) {
	var none proto.WorkspaceUnregisterResult
	if !ValidHexID(p.WorkspaceID) {
		return none, invalidParams(fmt.Errorf("workspace_id %q is not a workspace id", p.WorkspaceID))
	}
	if p.KeepHistory == nil {
		return none, invalidParams(errors.New("keep_history is required: true keeps the history, false deletes it"))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	present, rerr := r.openStore(ctx)
	if rerr != nil {
		return none, rerr
	}
	root := ""
	for rt, id := range r.roots {
		if id == p.WorkspaceID {
			root = rt
		}
	}
	_, unregistered := r.unregistered[p.WorkspaceID]
	switch {
	case !present || root == "" && !slices.Contains(r.unreadable, p.WorkspaceID):
		if unregistered {
			return none, invalidParams(fmt.Errorf("workspace_id %s is not registered: it was unregistered", p.WorkspaceID))
		}
		return none, invalidParams(fmt.Errorf("workspace_id %s is not registered", p.WorkspaceID))
	case root == "":
		return none, &rpcError{Code: proto.CodeStoreDamaged, Message: "store_damaged", Data: proto.StoreDamagedData{Reason: proto.WorkspaceUnreadable}}
	}

	meta, rerr := r.openRegistered(ctx, p.WorkspaceID)
	if rerr != nil {
		return none, rerr
	}
	defer func() {
		if meta != nil {
			meta.Close()
		}
	}()
	restore, applying, err := meta.ApplyingRestore(ctx)
	if err != nil {
		return none, r.unregisterFailed(err)
	}
	if applying {
		return none, &rpcError{Code: proto.CodeRestoreApplying, Message: "restore_applying",
			Data: proto.RestoreApplyingData{WorkspaceID: p.WorkspaceID, RestoreID: restore}}
	}
	if rerr := r.restoreRunning(p.WorkspaceID); rerr != nil {
		return none, rerr
	}

	if !*p.KeepHistory {
		// Closed first: nothing of ours writes into the store as it goes.
		meta.Close()
		meta = nil
		moved, err := r.removeStore(p.WorkspaceID)
		r.summaries.drop(p.WorkspaceID)
		if !moved {
			// Nothing was deleted: the workspace stays protected.
			r.captureRegistered(ctx, p.WorkspaceID)
		}
		if err != nil {
			return none, r.unregisterFailed(err)
		}
		r.log.Info("workspace unregistered, history deleted", "workspace_id", p.WorkspaceID, "root", root)
		return none, nil
	}

	// The capture stops as at a pause, with no daemon_stopped gap: the
	// unregistered gap takes its place.
	r.swapping = true
	defer func() { r.swapping = false }()
	r.stopCapture(p.WorkspaceID)
	if err := meta.Unregister(ctx, time.Now().UnixMilli()); err != nil {
		r.captureRegistered(ctx, p.WorkspaceID)
		return none, r.unregisterFailed(err)
	}
	delete(r.roots, root)
	delete(r.states, p.WorkspaceID)
	delete(r.captureErrs, p.WorkspaceID)
	if r.unregistered == nil {
		r.unregistered = map[string]string{}
	}
	r.unregistered[p.WorkspaceID] = root
	r.log.Info("workspace unregistered, history kept", "workspace_id", p.WorkspaceID, "root", root)
	return none, nil
}

func (r *registry) unregisterFailed(err error) *rpcError {
	r.log.Error("unregister failed", "err", err)
	return internalError(err)
}

// openReadable opens the database of workspace id for a call that only
// reads (group A of T1.2.17): a registered workspace, or one unregistered
// with its history kept. r.mu must be held.
func (r *registry) openReadable(ctx context.Context, id string) (*store.Meta, *rpcError) {
	if _, ok := r.unregistered[id]; !ok || !ValidHexID(id) {
		return r.openRegistered(ctx, id)
	}
	if _, rerr := r.openStore(ctx); rerr != nil {
		return nil, rerr
	}
	meta, err := store.OpenExistingMeta(ctx, filepath.Join(r.dataDir, workspacesDir, id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, invalidParams(fmt.Errorf("workspace_id %s is not registered: its database is gone", id))
	}
	if err != nil {
		return nil, internalError(err)
	}
	return meta, nil
}
