//go:build failpoint

package daemon

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/failpoint"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/restore"
)

// T1.7.12: restore.list says a restore the daemon's start rolled back was
// rolled back, and lists the uncovered item the rollback could not bring
// back.
func TestRestoreListRolledBack(t *testing.T) {
	t.Cleanup(failpoint.Reset)
	r, id, root := idle(t)
	ctx := context.Background()
	writeFile(t, filepath.Join(root, "a"), "small")
	writeFile(t, filepath.Join(root, "b"), "b1")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	va, vb := newestVersion(t, r, id, "a"), newestVersion(t, r, id, "b")
	mustSet(t, r, id, "maxFileSizeMiB", "1")
	writeFile(t, filepath.Join(root, "a"), strings.Repeat("x", 2<<20)) // over the limit: uncovered
	writeFile(t, filepath.Join(root, "b"), "b2")
	wantOK(t, barrier(t, r, id, 10*time.Second))
	time.Sleep(capture.RecheckDelay + 200*time.Millisecond)
	c := captureOf(r, id)
	planner := &restore.Planner{Meta: c.meta, Objects: c.objs}
	var plan restore.Plan
	for _, v := range []int64{va, vb} {
		p, err := planner.File(ctx, v)
		if err != nil || len(p.Items) != 1 {
			t.Fatalf("plan of version %d: %+v, %v", v, p, err)
		}
		plan.Items = append(plan.Items, p.Items...)
		plan.Uncovered = append(plan.Uncovered, p.Uncovered...)
	}
	actx, cancel := context.WithCancel(ctx)
	a := c.applier()
	a.Journal = cancelAfterBegin{a.Journal, cancel}
	if _, err := a.Apply(actx, plan, restore.PolicySkip); err == nil {
		t.Fatal("canceled apply: no error")
	}
	rid := lastRestore(t, r, id)
	// The resume at start writes a, then fails on b.
	if err := failpoint.Set("restore.replace", failpoint.Error, 2); err != nil {
		t.Fatal(err)
	}
	r = restart(t, r)
	got := newIPCClient(t, r).restoreList(id, 0)
	if len(got.Restores) != 1 || got.Restores[0].RestoreID != rid || got.Restores[0].State != proto.RestoreRolledBack {
		t.Fatalf("restores %+v", got.Restores)
	}
	rec := got.Restores[0].Recovered
	if rec == nil || rec.Outcome != proto.RecoveredRolledBack || rec.Done != 1 || rec.Total != 2 || rec.Unreported != 0 ||
		len(rec.Skipped) != 1 || rec.Skipped[0].Path != "a" {
		t.Errorf("recovered %+v", rec)
	}
}
