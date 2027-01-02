//go:build linux

package capture

import (
	"testing"
	"time"
)

// wantDue checks that NextDeadline asks for Advance at once.
func (h *sched) wantDue() {
	h.t.Helper()
	d, ok := h.s.NextDeadline()
	if !ok || d.After(h.clock.now()) {
		h.t.Errorf("NextDeadline = now + %v (%v), want a time that is due", d.Sub(h.clock.now()), ok)
	}
}

// Issue #153: the caller stops its timer and asks for the next deadline
// after the old one fell due, before it ran Advance. What is due must
// still be reported, or it waits for an unrelated event.
func TestSchedNextDeadlineDue(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(h *sched)
		wait  time.Duration
		want  Work
	}{
		{"settle", func(h *sched) { h.ev(OpCreate, "a.txt") }, settleDelay, read("a.txt")},
		{"delete grace", func(h *sched) {
			h.s.Event(Event{Op: OpDelete, Path: "d", Dir: true})
		}, deleteGrace, scanOf("d")},
		{"second read", func(h *sched) {
			h.readOnce("a.txt")
			h.s.Complete(read("a.txt"), youngResult(Stat{Size: 1}, 1))
		}, RecheckDelay, recheck("a.txt", 1)},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newSched(t)
			c.setup(h)
			h.clock.add(c.wait)
			h.wantDue()
			h.s.Advance()
			h.want(c.want)
			if d, ok := h.s.NextDeadline(); ok {
				t.Errorf("NextDeadline = now + %v after Advance, want none", d.Sub(h.clock.now()))
			}
		})
	}
}

// Only Advance ends a rename half, so it stays due even after another
// call offered work.
func TestSchedNextDeadlineDueHalf(t *testing.T) {
	h := newSched(t)
	h.durable("a.txt", 1)
	h.move(OpMovedFrom, "a.txt", false, 1)
	h.clock.add(movePairWindow)
	h.wantDue()
	h.s.Complete(read("other"), Result{})
	h.wantDue()
	h.s.Advance()
	h.want(tomb("a.txt", 1))
	if d, ok := h.s.NextDeadline(); ok {
		t.Errorf("NextDeadline = now + %v after Advance, want none", d.Sub(h.clock.now()))
	}
}
