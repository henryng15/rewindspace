package capture

import (
	"os"
	"path/filepath"
	"testing"
)

// A pass of the unwatched loop that starts after the mark finds changes of
// any age: its find deleted before it is read is lost.
func TestSchedBarrierLoopScan(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ws")
	mkdirs(t, root, "u")
	add, _ := raisableBudget(1)
	w := startWatcher(t, root, nil, add)
	h := schedOn(t, root)
	l := NewUnwatchedLoop(w, h.s)
	mark := h.begin()
	put(t, root, "u/f", "x")
	l.Tick()
	h.want(reconcile("u/f"))
	if err := os.Remove(filepath.Join(root, "u/f")); err != nil {
		t.Fatal(err)
	}
	h.s.Complete(reconcile("u/f"), Result{Outcome: OutcomeVanished})
	h.wantLost(mark, true)
}
