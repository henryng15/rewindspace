package capture

import (
	"slices"
	"testing"
)

// Issue #247, spec section 8: a young file in a folder with no watch is
// exposed, so one deleted before its second read ends gets a missed marker
// before its tombstone, whether that read has gone out or not.
func TestSchedUnwatchedYoungDeleted(t *testing.T) {
	for name, out := range map[string]bool{"before the second read": false, "while the second read is out": true} {
		t.Run(name, func(t *testing.T) {
			h := newSched(t)
			h.s.watched = func(dir string) bool { return dir != "d" }
			h.readOnce("d/a")
			h.s.Complete(read("d/a"), youngResult(Stat{Size: 1, Inode: 5}, 1))
			if out {
				h.after(RecheckDelay)
				h.want(recheck("d/a", 1))
			}
			// No event comes from d: a scan finds the delete.
			h.s.Scanned(h.s.TrackScan("d"), ScanResult{Changes: []Change{{Kind: ChangeDeleted, Path: "d/a"}}}, nil)
			if out {
				h.s.Complete(recheck("d/a", 1), Result{Outcome: OutcomeVanished})
			}
			h.after(2 * RecheckDelay)
			var got []WorkKind
			for _, w := range h.w.got {
				if w.Path == "d/a" {
					got = append(got, w.Kind)
				}
			}
			if !slices.Equal(got, []WorkKind{WorkMissed, WorkTombstone}) {
				t.Errorf("offered:\n%s\nwant a missed marker, then the tombstone of d/a", workList(h.w.got))
			}
		})
	}
}
