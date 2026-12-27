package daemon

// This file is checkpoint.create (T1.4.7, P1-FR-45): a manual checkpoint
// with a label. It runs the barrier of checkpoint.barrier (spec section
// 2.2) and stores its checkpoint with a manual_checkpoint action, which
// shows it on the Timeline.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// checkpointCreate is checkpoint.create. The label is trimmed; it may be
// empty, and must be at most proto.CheckpointMaxLabelBytes bytes with no
// control character. It is valid UTF-8: the JSON decoder replaces an
// invalid byte with U+FFFD. The barrier has the default timeout.
func (r *registry) checkpointCreate(ctx context.Context, p proto.CheckpointCreateParams) (proto.CheckpointCreateResult, *rpcError) {
	var none proto.CheckpointCreateResult
	if !ValidHexID(p.WorkspaceID) {
		return none, invalidParams(fmt.Errorf("workspace_id %q is not a workspace id", p.WorkspaceID))
	}
	label, err := checkpointLabel(p.Label)
	if err != nil {
		return none, invalidParams(err)
	}
	id, seq, gaps, rpcErr := r.barrierCheckpoint(ctx, p.WorkspaceID, defaultBarrierTimeout,
		func(c *wsCapture, seq, at int64, ok bool, rows []store.Gap) (int64, error) {
			return c.meta.AddManualCheckpoint(c.ctx, c.labels, seq, at, label, ok, rows)
		})
	if rpcErr != nil {
		return none, rpcErr
	}
	return proto.CheckpointCreateResult{CheckpointID: id, Seq: seq, BarrierOK: len(gaps) == 0, Gaps: gaps}, nil
}

// checkpointLabel returns the label s trimmed, or why it is refused.
func checkpointLabel(s string) (string, error) {
	s = strings.TrimSpace(s)
	if len(s) > proto.CheckpointMaxLabelBytes {
		return "", fmt.Errorf("label is %d bytes, more than %d", len(s), proto.CheckpointMaxLabelBytes)
	}
	if strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return "", errors.New("label holds a control character")
	}
	return s, nil
}
