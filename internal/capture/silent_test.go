package capture

import (
	"slices"
	"testing"
)

// youngClean is a scheduler under the rule of macOS whose file a.txt is
// clean with version 1 and waits for its second read.
func youngClean(t *testing.T) *sched {
	t.Helper()
	h := newSched(t)
	h.s.SetSilentWrites(true)
	h.readOnce("a.txt")
	h.s.Complete(read("a.txt"), youngResult(Stat{Size: 1, Inode: 5}, 1))
	return h
}

// T1.10.2, spec section 2.1 (macOS): a file written while it is open sends
// no event, so one that is deleted, renamed over or moved away while its
// second read is pending gets a missed marker.
func TestSchedSilentYoungGone(t *testing.T) {
	for name, end := range map[string]func(h *sched){
		"deleted": func(h *sched) { h.ev(OpDelete, "a.txt") },
		"renamed over": func(h *sched) {
			h.move(OpMovedFrom, "b.txt", false, 7)
			h.move(OpMovedTo, "a.txt", false, 7)
		},
		"moved away": func(h *sched) { h.move(OpMovedFrom, "a.txt", false, 8) },
	} {
		t.Run(name, func(t *testing.T) {
			h := youngClean(t)
			end(h)
			h.after(2 * RecheckDelay)
			var n int
			for _, w := range h.w.got {
				if w.Kind == WorkMissed && w.Path == "a.txt" {
					n++
				}
			}
			if n != 1 {
				t.Errorf("offered:\n%s\nwant one missed marker for a.txt", workList(h.w.got))
			}
		})
	}
}

// A change seen before the delete has its own marker, and one only.
func TestSchedSilentYoungChangedThenDeleted(t *testing.T) {
	h := youngClean(t)
	h.ev(OpModify, "a.txt")
	h.ev(OpDelete, "a.txt")
	n := len(slices.DeleteFunc(slices.Clone(h.w.got), func(w Work) bool { return w.Kind != WorkMissed }))
	if n != 1 {
		t.Errorf("offered:\n%s\nwant one missed marker", workList(h.w.got))
	}
}

// T1.10.2, spec section 2.2 (macOS): every path counts as exposed, so a
// barrier waits for every pending second read.
func TestSchedSilentBarrierOwesYoung(t *testing.T) {
	h := youngClean(t)
	mark, _ := h.s.Begin(CoarseNow())
	defer h.s.End(mark)
	if o := h.s.Owed(mark); !slices.Equal(o.Young, []string{"a.txt"}) {
		t.Errorf("Owed = %+v, want the second read of a.txt", o)
	}
}

// T1.10.2, spec section 8 (macOS): a second read that is out records what it
// finds gone or replaced, whether the event comes before or after it ends.
func TestSchedSilentSecondReadOutGone(t *testing.T) {
	gone := Result{Outcome: OutcomeVanished}
	other := Result{Outcome: OutcomeReplaced, Stat: Stat{Size: 2, Inode: 6}}
	deleted := func(h *sched) { h.ev(OpDelete, "a.txt") }
	renamedOver := func(h *sched) {
		h.move(OpMovedFrom, "b.txt", false, 7)
		h.move(OpMovedTo, "a.txt", false, 7)
	}
	for name, c := range map[string]struct {
		event func(h *sched)
		r     Result
		// eventFirst says the event comes before the read ends.
		eventFirst bool
		// want is the work that records what became of the file.
		want []WorkKind
	}{
		"deleted, then gone":          {deleted, gone, true, []WorkKind{WorkMissed, WorkTombstone}},
		"gone, then deleted":          {deleted, gone, false, []WorkKind{WorkMissed, WorkTombstone}},
		"renamed over, then replaced": {renamedOver, other, true, []WorkKind{WorkRead}},
		"replaced, then renamed over": {renamedOver, other, false, []WorkKind{WorkRead}},
	} {
		t.Run(name, func(t *testing.T) {
			h := youngClean(t)
			h.after(RecheckDelay)
			h.want(recheck("a.txt", 1))
			mark, _ := h.s.Begin(CoarseNow())
			defer h.s.End(mark)
			if c.eventFirst {
				c.event(h)
				h.s.Complete(recheck("a.txt", 1), c.r)
			} else {
				h.s.Complete(recheck("a.txt", 1), c.r)
				c.event(h)
			}
			h.after(settleDelay)
			var got []WorkKind
			for _, w := range h.w.got {
				if w.Path == "a.txt" {
					got = append(got, w.Kind)
				}
			}
			for _, k := range c.want {
				if !slices.Contains(got, k) {
					t.Errorf("offered:\n%s\nwant %v for a.txt", workList(h.w.got), c.want)
				}
			}
		})
	}
}
