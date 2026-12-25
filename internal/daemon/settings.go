package daemon

import (
	"context"
	"errors"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// wsState is the in-memory state of one registered workspace that the
// settings feed (T1.2.15): the current settings, the protect_secrets
// answer and the scope built from them. Capture reads it once T1.2.12
// wires capture into the daemon.
type wsState struct {
	root           string
	settings       store.Settings
	protectSecrets bool
	scope          *capture.Scope
}

// setSetting is settings.set (T1.2.15).
func (r *registry) setSetting(ctx context.Context, p proto.SettingsSetParams) (proto.SettingsSetResult, *rpcError) {
	return proto.SettingsSetResult{}, internalError(errors.New("not implemented"))
}

// workspaceState returns the state of workspace id.
func (r *registry) workspaceState(ctx context.Context, id string) (wsState, error) {
	return wsState{}, errors.New("not implemented")
}
