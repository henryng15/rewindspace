//go:build failpoint

package daemon

import (
	"context"
	"testing"

	"github.com/henryng15/rewindspace/internal/failpoint"
)

// T1.4.4 review, finding 4: a group commit of the checkpoint's versions
// that fails takes no checkpoint.
func TestPreRestoreCheckpointCommitFails(t *testing.T) {
	t.Cleanup(failpoint.Reset)
	r, id, _, _, _ := failingStore(t)
	checkpoints := queryInt(t, r, id, `SELECT count(*) FROM checkpoints`)
	if err := failpoint.Set("object-commit", failpoint.Error, 1); err != nil {
		t.Fatal(err)
	}
	if got, err := captureOf(r, id).Snapshot(context.Background(), []string{"f1", "f2"}); err == nil {
		t.Errorf("snapshot %+v with a failed commit: no error", got)
	}
	if n := queryInt(t, r, id, `SELECT count(*) FROM checkpoints`); n != checkpoints {
		t.Errorf("%d checkpoints, want %d: none taken", n, checkpoints)
	}
}
