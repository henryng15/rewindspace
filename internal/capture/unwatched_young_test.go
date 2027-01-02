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

// Review of issue #247, should-fix 2: a young file in a folder with no
// watch that is replaced with no event before its second read is gone as
// well, so the scan that finds the new inode gives the old one a missed
// marker before the new file is read.
func TestSchedUnwatchedYoungReplaced(t *testing.T) {
	h := exposedRecheck(t)
	b := h.replaceSilently("a", "bb")
	h.s.Scanned(h.s.TrackScanAt(".", 1), found("a", b), nil)
	h.after(2 * RecheckDelay)
	var got []WorkKind
	for _, w := range h.w.got {
		if w.Path == "a" {
			got = append(got, w.Kind)
		}
	}
	if !slices.Contains(got, WorkMissed) {
		t.Errorf("offered:\n%s\nwant a missed marker for the replaced a", workList(h.w.got))
	}
}
