package daemon

// This file is timeline.list (T1.3.6): the actions of a workspace, newest
// first, one page at a time (docs/phases/phase-1-workspace-protection.md
// section 6). It only reads, so it works on a paused workspace too. The
// labels are stored encrypted (T1.3.7): it decrypts each one, then masks it.

import (
	"context"
	"encoding/hex"
	"errors"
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
	var labels *store.LabelCipher
	var since int64
	if rerr == nil {
		var err error
		if labels, err = r.labelCipher(p.WorkspaceID); err != nil {
			meta.Close()
			r.log.Error("timeline.list: cannot open the label key", "workspace_id", p.WorkspaceID, "err", err)
			rerr = internalError(err)
		}
		if c := r.captures[p.WorkspaceID]; c != nil {
			since = c.completeSince()
		}
	}
	r.mu.Unlock()
	if rerr != nil {
		return none, rerr
	}
	defer meta.Close()
	page, next, err := meta.Timeline(ctx, labels, q)
	if err != nil {
		r.log.Error("timeline.list failed", "workspace_id", p.WorkspaceID, "err", err)
		return none, internalError(err)
	}
	st, err := stampOf(ctx, meta, since)
	if err != nil {
		r.log.Error("timeline.list failed", "workspace_id", p.WorkspaceID, "err", err)
		return none, internalError(err)
	}
	counts, missing, gen, err := r.summaries.page(ctx, meta, p.WorkspaceID, st, page)
	if err != nil {
		r.log.Error("timeline.list failed", "workspace_id", p.WorkspaceID, "err", err)
		return none, internalError(err)
	}
	r.fillSummaries(p.WorkspaceID, st, gen, missing)
	res := proto.TimelineListResult{Actions: make([]proto.TimelineAction, 0, len(page))}
	for i, a := range page {
		if a.LabelErr != nil {
			r.log.Warn("an action label cannot be decrypted", "workspace_id", p.WorkspaceID, "action_id", a.ID, "err", a.LabelErr)
		}
		ta := timelineAction(a)
		ta.Restorable = counts[i]
		res.Actions = append(res.Actions, ta)
	}
	if next != 0 {
		res.NextBeforeSeq = &next
	}
	return res, nil
}

// timelineGaps is timeline.gaps: the gaps of the Timeline's time range
// (P1-FR-42). It only reads, as timeline.list.
func (r *registry) timelineGaps(ctx context.Context, p proto.TimelineGapsParams) (proto.TimelineGapsResult, *rpcError) {
	var none proto.TimelineGapsResult
	if p.Limit < 1 || p.Limit > proto.TimelineMaxGaps {
		return none, invalidParams(fmt.Errorf("limit %d is not between 1 and %d", p.Limit, proto.TimelineMaxGaps))
	}
	r.mu.Lock()
	meta, rerr := r.openReadable(ctx, p.WorkspaceID)
	r.mu.Unlock()
	if rerr != nil {
		return none, rerr
	}
	defer meta.Close()
	gaps, total, err := meta.GapsSince(ctx, p.SinceMS, p.Limit)
	if err != nil {
		r.log.Error("timeline.gaps failed", "workspace_id", p.WorkspaceID, "err", err)
		return none, internalError(err)
	}
	res := proto.TimelineGapsResult{Gaps: make([]proto.ReportGap, 0, len(gaps)), More: total > int64(len(gaps))}
	for _, g := range gaps {
		res.Gaps = append(res.Gaps, proto.ReportGap{FromMS: g.FromMS, ToMS: g.ToMS, Scope: g.Scope, Reason: g.Reason})
	}
	return res, nil
}

// timelineAction is the protocol form of a, its label masked, without its
// protection summary.
func timelineAction(a store.TimelineAction) proto.TimelineAction {
	ta := proto.TimelineAction{
		ActionID: a.ID, Kind: a.Kind.String(), Label: store.MaskCommand(a.Label),
		StartedSeq: a.StartedSeq, EndedSeq: a.EndedSeq, StartedAtMS: a.StartedAtMS, EndedAtMS: a.EndedAtMS,
		Files: a.Files, Path: a.Path, Created: a.Created, Modified: a.Modified, Deleted: a.Deleted,
		BytesChanged: a.BytesChanged, Paused: a.Paused, Risky: a.Risky, BarrierOK: a.BarrierOK,
		WhileNotRunning: a.WhileNotRunning,
	}
	return ta
}

// labelCipher returns the cipher of the action labels of the registered
// workspace id: its capture's, or one made from the store key when no
// capture runs. r.mu must be held.
func (r *registry) labelCipher(id string) (*store.LabelCipher, error) {
	if c := r.captures[id]; c != nil {
		return c.labels, nil
	}
	storeID, reason, err := CheckStore(r.dataDir)
	switch {
	case err != nil:
		return nil, err
	case reason != "":
		return nil, fmt.Errorf("store damaged: %s", reason)
	case storeID == "":
		return nil, errors.New("no store")
	}
	master, _, err := store.OpenMasterKey(r.dataDir, storeID, r.kc)
	if err != nil {
		return nil, err
	}
	return newLabelCipher(store.DeriveKeys(master), id)
}

// newLabelCipher returns the cipher of the action labels of workspace id.
func newLabelCipher(keys store.DerivedKeys, id string) (*store.LabelCipher, error) {
	var wsid [16]byte
	if _, err := hex.Decode(wsid[:], []byte(id)); err != nil || len(id) != 2*len(wsid) {
		return nil, fmt.Errorf("workspace id %q is not 32 hex digits", id)
	}
	return store.NewLabelCipher(keys.Label, wsid)
}
