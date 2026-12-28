package daemon

import (
	"context"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/restore"
	"github.com/henryng15/rewindspace/internal/store"
)

// recoverRestores runs at daemon start and at each start of a capture
// that is not paused (a restart after a mount change or a refused
// permission), before the capture runs: it removes the temporary files of the unfinished
// restores, resumes those a crash interrupted and rolls back one whose
// resume fails (spec sections 4.1 and 4.3 step 5). A failed restore is not
// resumed. It runs under r.mu, so no pause is taken meanwhile. Each item
// the resume or the rollback skipped is logged with its path and reason.
// What a resume or a rollback wrote is the restore's write for the capture
// that starts next (T1.4.5).
func (c *wsCapture) recoverRestores(ctx context.Context) []restore.Recovered {
	got, err := c.applier().Recover(ctx)
	if err != nil {
		c.log.Error("cannot recover the restores", "err", err)
	}
	for _, g := range got {
		if g.State < 0 {
			c.log.Error("cannot read a restore record: left as it is", "restore_id", g.ID, "err", g.Err)
			continue
		}
		log := c.log.Info
		if g.Err != nil {
			log = c.log.Warn
		}
		log("restore recovered", "restore_id", g.ID, "state", int64(g.State), "err", g.Err)
		if g.Results != nil || g.Rollback != nil {
			c.recoveredWrites(ctx, g)
		}
		for _, phase := range []struct {
			name string
			res  []restore.Result
		}{{"resume", g.Results}, {"rollback", g.Rollback}} {
			for _, x := range phase.res {
				if x.Outcome == restore.Skipped {
					c.log.Warn("restore item skipped", "restore_id", g.ID, "phase", phase.name,
						"path", x.Path, "outcome", string(x.Outcome), "reason", string(x.Reason))
				}
			}
		}
	}
	return got
}

// noteRecovered keeps, for restore.list (T1.7.12), how a capture start of
// workspace id ended each restore it resumed or rolled back. In memory
// only. r.mu must be held.
func (r *registry) noteRecovered(id string, got []restore.Recovered) {
	for _, g := range got {
		rec := proto.RestoreRecovered{Total: int64(g.Total), Skipped: []proto.RestorePath{}}
		var results []restore.Result
		switch g.State {
		case store.RestoreCommitted:
			rec.Outcome, rec.Unreported = proto.RecoveredResumed, int64(g.From)
			results = g.Results
		case store.RestoreRolledBack:
			rec.Outcome = proto.RecoveredRolledBack
			results = append(g.Rollback, g.Left...)
		default:
			continue
		}
		for _, x := range results {
			if x.Outcome == restore.Skipped {
				rec.Skipped = append(rec.Skipped, proto.RestorePath{Path: x.Path, Reason: string(x.Reason)})
			}
		}
		rec.Done = rec.Total - int64(len(rec.Skipped))
		if r.recovered == nil {
			r.recovered = map[recoveredKey]proto.RestoreRecovered{}
		}
		r.recovered[recoveredKey{id, g.ID, g.CreatedAtMS}] = rec
	}
}

// recoveredKey names a restore. Restore ids start again after a purge, so
// the time it was recorded is part of it.
type recoveredKey struct {
	ws                     string
	restoreID, createdAtMS int64
}

// recoveredWrites tells the capture what the resume or the rollback of g
// left at the paths of its restore: the restore's target, or for a
// rollback the pre-restore state of each item it brought back. A rollback
// leaves an item the checkpoint did not capture as the restore wrote it.
func (c *wsCapture) recoveredWrites(ctx context.Context, g restore.Recovered) {
	rec, err := (&restore.MetaJournal{Meta: c.meta}).Load(ctx, g.ID)
	if err != nil {
		c.log.Warn("cannot read a recovered restore: its writes are grouped as another source's", "restore_id", g.ID, "err", err)
		return
	}
	targets := map[string]restore.State{}
	for i, it := range rec.Plan.Items {
		st, pre := targetOf(it), rec.Pre[i]
		if g.State == store.RestoreRolledBack && pre.Reason == "" {
			if pre.State == st {
				continue
			}
			st = pre.State
		}
		targets[it.Path] = st
	}
	c.restoreRecovered(g.ID, targets)
}
