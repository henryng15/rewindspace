package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"

	"github.com/henryng15/rewindspace/internal/proto"
)

// burstQuiet is how long after the ingest the restore waits before it
// deletes: the ingest's versions form an external_burst that closes 2 s
// after its last change (section 5.6), and the delete must be an action
// of its own.
const burstQuiet = 3 * time.Second

// measureIdle leaves the daemon alone for idle and records its CPU time
// and RSS in that window (P1-NFR-06, P1-NFR-07). It makes no call to the
// daemon.
func measureIdle(ctx context.Context, r *Result, d daemonProc, idle time.Duration) error {
	d.wd.window()
	c0, err := cpuTicks(d.wd.Proc, d.pid)
	if err != nil {
		return err
	}
	t0 := time.Now()
	if err := sleepCtx(ctx, idle); err != nil {
		return err
	}
	c1, err := cpuTicks(d.wd.Proc, d.pid)
	if err != nil {
		return err
	}
	took := time.Since(t0)
	peak, last := d.wd.window()
	m := &r.Metrics
	m.IdleS = took.Seconds()
	pct := cpuPct(c1-c0, took)
	m.IdleCPUPct = &pct
	m.IdleRSSMiB, m.IdleRSSEndMiB = float64(peak)/mib, float64(last)/mib
	return nil
}

// measureRestore deletes every file and folder of the workspace ws, as
// rm -rf would, waits for the delete action, and times the undo of it
// from its restore.plan to the end of the restore (P1-NFR-09, as the
// S-18 scenario of T1.8.1 times it). The undo must put back every file
// in scope.
func measureRestore(ctx context.Context, r *Result, cl *rpcClient, id, ws string, protected time.Time) error {
	if err := sleepCtx(ctx, time.Until(protected.Add(burstQuiet))); err != nil {
		return err
	}
	var tl proto.TimelineListResult
	if err := cl.call(proto.MethodTimelineList, proto.TimelineListParams{WorkspaceID: id, Limit: 1}, &tl); err != nil {
		return err
	}
	var before int64
	if len(tl.Actions) > 0 {
		before = tl.Actions[0].ActionID
	}
	// The probe counts no links, but the daemon captures and restores
	// those in scope (spec section 1).
	links, err := scopeLinks(ws)
	if err != nil {
		return err
	}
	want := r.Scope.Files + links
	entries, err := os.ReadDir(ws)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(ws, e.Name())); err != nil {
			return err
		}
	}
	if err := barrier(cl, id); err != nil {
		return fmt.Errorf("after the delete: %w", err)
	}

	var del proto.TimelineAction
	for deadline := time.Now().Add(2 * time.Minute); del.ActionID == 0; {
		if err := cl.call(proto.MethodTimelineList, proto.TimelineListParams{WorkspaceID: id, Limit: 50}, &tl); err != nil {
			return err
		}
		for _, a := range tl.Actions {
			if a.ActionID > before && a.Deleted > 0 && a.EndedSeq != 0 {
				del = a
				break
			}
		}
		if del.ActionID != 0 {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no closed delete action within 2 min: %+v", tl.Actions)
		}
		if err := sleepCtx(ctx, 200*time.Millisecond); err != nil {
			return err
		}
	}
	if del.Deleted != want {
		return fmt.Errorf("the delete action deleted %d files, the scope holds %d (%d links): %+v", del.Deleted, want, links, del)
	}

	cl.keep = map[string]bool{proto.NotifyRestoreProgress: true}
	began := time.Now()
	var plan proto.RestorePlanResult
	if err := cl.call(proto.MethodRestorePlan, proto.RestorePlanParams{WorkspaceID: id, Kind: proto.RestoreKindActionUndo, ActionID: del.ActionID}, &plan); err != nil {
		return err
	}
	var applied proto.RestoreApplyResult
	if err := cl.call(proto.MethodRestoreApply, proto.RestoreApplyParams{PlanID: plan.PlanID, ConflictPolicy: "skip"}, &applied); err != nil {
		return err
	}
	var end proto.RestoreProgressParams
	err = cl.waitNote(proto.NotifyRestoreProgress, 30*time.Minute, func(b json.RawMessage) bool {
		var p proto.RestoreProgressParams
		if json.Unmarshal(b, &p) != nil || p.RestoreID != applied.RestoreID || p.State == proto.RestoreApplying {
			return false
		}
		end = p
		return true
	})
	took := time.Since(began)
	if err != nil {
		return err
	}
	if end.State != proto.RestoreCommitted || len(end.Skipped) != 0 {
		return fmt.Errorf("the undo of the delete ended %+v", end)
	}
	if files, _, err := countTree(ws); err != nil || files != want {
		return fmt.Errorf("after the undo the workspace holds %d files, the scope %d (%v)", files, want, err)
	}
	m := &r.Metrics
	m.RestoreTimeS = took.Seconds()
	m.RestoreFiles, m.RestoreBytes = plan.Summary.Files, plan.Summary.Bytes
	return nil
}

// scopeLinks counts the symlinks of the workspace ws that the default
// scope keeps, as the probe walks it.
func scopeLinks(ws string) (int64, error) {
	scope, err := capture.NewScope(os.DirFS(ws), nil, false, true)
	if err != nil {
		return 0, err
	}
	var n int64
	err = filepath.WalkDir(ws, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == ws {
			return err
		}
		rel, err := filepath.Rel(ws, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case d.IsDir():
			if scope.Decide(rel, true).Class != capture.InScope {
				return filepath.SkipDir
			}
		case d.Type()&fs.ModeSymlink != 0 && scope.Decide(rel, false).Class == capture.InScope:
			n++
		}
		return nil
	})
	return n, err
}

// measureChurn runs the churn workload s on the workspace ws, waits for
// a barrier, and matches each write with its version in the history
// (P1-NFR-03, P1-NFR-04, P1-NFR-08).
func measureChurn(ctx context.Context, r *Result, cl *rpcClient, id, ws string, d daemonProc, s churnSpec) error {
	ops, err := s.plan()
	if err != nil {
		return err
	}
	d.wd.window()
	c0, err := cpuTicks(d.wd.Proc, d.pid)
	if err != nil {
		return err
	}
	t0 := time.Now()
	writes, err := runChurn(ctx, ws, s, ops)
	if err != nil {
		return err
	}
	if err := barrier(cl, id); err != nil {
		return fmt.Errorf("after the churn: %w", err)
	}
	c1, err := cpuTicks(d.wd.Proc, d.pid)
	if err != nil {
		return err
	}
	busy := time.Since(t0)
	peak, _ := d.wd.window()
	var st proto.WorkspaceStatusResult
	if err := cl.call(proto.MethodWorkspaceStatus, proto.WorkspaceStatusParams{WorkspaceID: id}, &st); err != nil {
		return err
	}

	hist := map[string][]proto.FileVersion{}
	for i := range s.Files {
		paths := []string{churnPath(i)}
		if i%2 == 1 {
			paths = append(paths, churnPath(i)+".tmp")
		}
		for _, p := range paths {
			if hist[p], err = history(cl, id, p); err != nil {
				return err
			}
		}
	}
	match := matchVersions(writes, hist)
	if err := match.check(); err != nil {
		return fmt.Errorf("the churn workload: %w", err)
	}
	lat := percentiles(match.Latencies)
	m := &r.Metrics
	m.ChurnWrites = len(writes)
	m.ChurnRate = churnRate(writes, t0.UnixMilli())
	m.CaptureLatencyMS, m.UnstoredWrites, m.MissedVersions = &lat, &match.Unstored, &match.Missed
	m.DaemonLagMSP99 = &st.LagMSP99
	m.BusyRSSMiB, m.BusyCPUPct = float64(peak)/mib, cpuPct(c1-c0, busy)
	return nil
}

// barrier runs checkpoint.barrier on workspace id and wants it ok.
func barrier(cl *rpcClient, id string) error {
	var b proto.CheckpointBarrierResult
	if err := cl.call(proto.MethodCheckpointBarrier, proto.CheckpointBarrierParams{WorkspaceID: id}, &b); err != nil {
		return err
	}
	if !b.BarrierOK {
		return fmt.Errorf("barrier not ok: %+v", b)
	}
	return nil
}

// history returns every version of path, newest first.
func history(cl *rpcClient, id, path string) ([]proto.FileVersion, error) {
	var all []proto.FileVersion
	var before *int64
	for {
		var res proto.FileHistoryResult
		if err := cl.call(proto.MethodFileHistory, proto.FileHistoryParams{WorkspaceID: id, Path: path, BeforeSeq: before, Limit: proto.FileHistoryMaxLimit}, &res); err != nil {
			return nil, err
		}
		all = append(all, res.Versions...)
		if res.NextBeforeSeq == nil {
			return all, nil
		}
		before = res.NextBeforeSeq
	}
}
