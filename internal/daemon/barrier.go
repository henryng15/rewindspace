package daemon

import (
	"context"
	"errors"

	"github.com/henryng15/rewindspace/internal/proto"
)

// barrier is checkpoint.barrier (T1.2.9).
func (r *registry) barrier(context.Context, proto.CheckpointBarrierParams) (proto.CheckpointBarrierResult, *rpcError) {
	return proto.CheckpointBarrierResult{}, internalError(errors.New("not implemented"))
}
