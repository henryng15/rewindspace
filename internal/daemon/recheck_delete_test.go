package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
)

// The undo of a command that deletes young files while their second reads
// are out restores them all (T1.2.25, scenario S-01 in CI: "241 can be
// restored, 64 were never captured"). The second reads are held in put, as
// on a slow runner, until the command has deleted the files.
func TestUndoDeleteDuringSecondRead(t *testing.T) {
	var hold atomic.Bool
	gate := make(chan struct{})
	var open sync.Once
	release := func() { open.Do(func() { close(gate) }) }
	r, id, root := idle(t)
	// Cleanups run last first: this one, after idle's, runs before the
	// daemon stops, so a test that fails early leaves no read held.
	t.Cleanup(release)
	r.failPut = func(string) error {
		if hold.Load() {
			<-gate
		}
		return nil
	}
	notes := collectRisky(r)
	const n = 30
	for i := range n {
		writeFile(t, filepath.Join(root, "d", fmt.Sprintf("f%02d", i)), fileData("d", i))
	}
	wantOK(t, barrier(t, r, id, 20*time.Second))
	hold.Store(true)
	time.Sleep(capture.RecheckDelay + 3*time.Second) // the second reads are out; the creates' action is written
	runCommand(t, r, root, "rm.1", "rm -rf d", func() {
		if err := os.RemoveAll(filepath.Join(root, "d")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		hold.Store(false)
		release()
	})
	var p proto.ActionRiskyParams
	within(t, 15*time.Second, "an action.risky with its action", func() bool {
		for _, x := range notes.all() {
			if x.p.ActionID > 0 {
				p = x.p
				return true
			}
		}
		return false
	})
	if p.Files != n || p.Restorable != n {
		t.Errorf("action.risky %+v: want all %d deleted files restorable", p, n)
	}
}
