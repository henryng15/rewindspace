package daemon

import (
	"context"
	"errors"

	"github.com/henryng15/rewindspace/internal/proto"
)

// pause is workspace.pause (P1-FR-93).
func (r *registry) pause(ctx context.Context, p proto.WorkspacePauseParams) (proto.WorkspacePauseResult, *rpcError) {
	return proto.WorkspacePauseResult{}, internalError(errors.New("not implemented"))
}

// resume is workspace.resume (P1-FR-93).
func (r *registry) resume(ctx context.Context, p proto.WorkspaceResumeParams) (proto.WorkspaceResumeResult, *rpcError) {
	return proto.WorkspaceResumeResult{}, internalError(errors.New("not implemented"))
}
