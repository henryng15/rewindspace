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

// T1.2.26 (c), issue #197: a second read that reads another file than the
// one its first read stored, one renamed over it, or one made after a
// delete that got the freed inode number (as for git reset --hard on
// ext4, told apart by its birth time), stores nothing and reports
// OutcomeReplaced: the events of the change have that file read.
// A second read of the same file with another content stores it, as
// before. The read runs here as a worker would run it.
func TestSecondReadOfReplacedFile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace func(t *testing.T, p string)
		want    capture.Outcome
		reused  bool // the case needs the old inode number and a birth time
	}{
		{"renamed over", func(t *testing.T, p string) {
			writeFile(t, p+".new", "after")
			if err := os.Rename(p+".new", p); err != nil {
				t.Fatal(err)
			}
		}, capture.OutcomeReplaced, false},
		{"written in place", func(t *testing.T, p string) {
			writeFile(t, p, "after")
		}, capture.OutcomeDurable, false},
		{"deleted and made again", func(t *testing.T, p string) {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			writeFile(t, p, "after")
		}, capture.OutcomeReplaced, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testRegistry(t, rootExt4)
			root := realTemp(t)
			writeFile(t, filepath.Join(root, "a.txt"), "before")
			id := register(t, r, root, false)
			waitLatest(t, r, id, "a.txt", content("before"))
			c := captureOf(r, id)
			e, ok := c.table.Lookup("a.txt")
			if !ok || e.Version <= 0 {
				t.Fatalf("table entry of a.txt %+v, want a stored version", e)
			}
			tc.replace(t, filepath.Join(root, "a.txt"))
			waitNotRacy(t, root, "a.txt")
			if tc.reused {
				st, birth, err := capture.LstatBorn(root, "a.txt")
				if err != nil || st.Inode != e.Stat.Inode || birth == 0 {
					t.Skipf("the new file has inode %d (old %d), birth time %d, err %v: no reused inode with a birth time here", st.Inode, e.Stat.Inode, birth, err)
				}
			}
			res := c.read(job{w: capture.Work{Kind: capture.WorkRead, Path: "a.txt", Recheck: true, Version: e.Version}, seq: c.seq.Add(1)})
			if res.Outcome != tc.want {
				t.Errorf("second read of a.txt: %+v, want outcome %v", res, tc.want)
			}
			if tc.want == capture.OutcomeReplaced && res.Version != 0 {
				t.Errorf("second read of a.txt stored version %d, want none", res.Version)
			}
		})
	}
}
