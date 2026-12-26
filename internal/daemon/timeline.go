package daemon

// This file is timeline.list (T1.3.6): the actions of a workspace, newest
// first, one page at a time (docs/phases/phase-1-workspace-protection.md
// section 6). It only reads, so it works on a paused workspace too.

import (
	"context"
	"fmt"
	"math"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// timeline is timeline.list.
func (r *registry) timeline(ctx context.Context, p proto.TimelineListParams) (proto.TimelineListResult, *rpcError) {
	var none proto.TimelineListResult
	if p.Limit < 1 || p.Limit > proto.TimelineMaxLimit {
		return none, invalidParams(fmt.Errorf("limit %d is not between 1 and %d", p.Limit, proto.TimelineMaxLimit))
	}
	q := store.TimelineQuery{Before: math.MaxInt64, Limit: p.Limit}
	if p.BeforeSeq != nil {
		q.Before = *p.BeforeSeq
	}
	if f := p.Filter; f != nil {
		q.Path, q.SinceMS, q.UntilMS = f.Path, f.SinceMS, f.UntilMS
		for _, name := range f.Kinds {
			k, ok := store.ParseActionKind(name)
			if !ok {
				return none, invalidParams(fmt.Errorf("unknown action kind %q", name))
			}
			q.Kinds = append(q.Kinds, k)
		}
	}

	// The registry lock covers the check that the workspace is registered,
	// or unregistered with its history kept (T1.2.17), not the read, so a
	// long read holds up no other call.
	r.mu.Lock()
	meta, rerr := r.openReadable(ctx, p.WorkspaceID)
	r.mu.Unlock()
	if rerr != nil {
		return none, rerr
	}
	defer meta.Close()
	page, next, err := meta.Timeline(ctx, q)
	if err != nil {
		r.log.Error("timeline.list failed", "workspace_id", p.WorkspaceID, "err", err)
		return none, internalError(err)
	}
	res := proto.TimelineListResult{Actions: make([]proto.TimelineAction, 0, len(page))}
	for _, a := range page {
		res.Actions = append(res.Actions, proto.TimelineAction{
			ActionID: a.ID, Kind: a.Kind.String(), Label: store.MaskCommand(a.Label),
			StartedSeq: a.StartedSeq, EndedSeq: a.EndedSeq, StartedAtMS: a.StartedAtMS, EndedAtMS: a.EndedAtMS,
			Files: a.Files, Path: a.Path, Created: a.Created, Modified: a.Modified, Deleted: a.Deleted,
			BytesChanged: a.BytesChanged, Paused: a.Paused,
		})
	}
	if next != 0 {
		res.NextBeforeSeq = &next
	}
	return res, nil
}
