package daemon

import (
	"context"

	"github.com/henryng15/rewindspace/internal/restore"
)

// recoverRestores runs at daemon start and at each start of a capture
// that is not paused (a restart after a mount change or a refused
// permission), before the capture runs: it removes the temporary files of the unfinished
// restores, resumes those a crash interrupted and rolls back one whose
// resume fails (spec sections 4.1 and 4.3 step 5). A failed restore is not
// resumed. It runs under r.mu, so no pause is taken meanwhile. Each item
// the resume or the rollback skipped is logged with its path and reason.
func (c *wsCapture) recoverRestores(ctx context.Context) {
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
}
