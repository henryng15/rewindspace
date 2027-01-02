//go:build linux

package capture

import (
	"testing"
	"time"
)

// Issue #106: the live lag warning capture_slow (spec 7), on an injected
// clock.

func (h *sched) wantSlow(want bool, when string) {
	h.t.Helper()
	if got := h.s.Stats().Slow; got != want {
		h.t.Errorf("%s: Slow = %v, want %v", when, got, want)
	}
}

// start offers the read of an event on path and leaves it in flight.
func (h *sched) start(path string) {
	h.t.Helper()
	h.ev(OpModify, path)
	h.after(settleDelay)
	h.want(read(path))
}

// finished makes one finished sample of lag.
func (h *sched) finished(path string, lag time.Duration) {
	h.t.Helper()
	h.start(path)
	h.clock.add(lag - settleDelay)
	h.s.Complete(read(path), durableResult(Stat{Size: 1}, 1))
}

func TestSchedSlowThreeSamples(t *testing.T) {
	t.Run("finished", func(t *testing.T) {
		h := newSched(t)
		h.finished("a", 2*time.Second)
		h.finished("b", 2*time.Second)
		h.wantSlow(false, "2 slow finished samples")
		h.finished("c", 2*time.Second)
		h.wantSlow(true, "3 slow finished samples")
	})
	t.Run("waiting", func(t *testing.T) {
		h := newSched(t)
		h.w.room = 0
		h.ev(OpModify, "a")
		h.ev(OpModify, "b")
		h.after(2 * time.Second)
		h.wantSlow(false, "2 slow waiting samples")
		h.ev(OpModify, "c")
		h.after(time.Second)
		h.wantSlow(false, "a third sample of exactly 1 s")
		h.after(time.Millisecond)
		h.wantSlow(true, "3 slow waiting samples")
	})
	t.Run("p99 of many fast samples", func(t *testing.T) {
		h := newSched(t)
		for range 3 {
			h.finished("slow", 2*time.Second)
		}
		for range 296 {
			h.finished("fast", settleDelay)
		}
		h.wantSlow(true, "3 slow of 299: the p99 is slow")
		h.finished("fast", settleDelay)
		h.wantSlow(false, "3 slow of 300: the p99 is fast")
	})
}

func TestSchedSlowOneWaitingFile(t *testing.T) {
	h := newSched(t)
	h.w.room = 0
	h.ev(OpModify, "a")
	h.after(10 * time.Second)
	h.wantSlow(false, "waiting 10 s")
	h.after(time.Nanosecond)
	h.wantSlow(true, "waiting over 10 s")
}

// Many events on a waiting file are one sample, and its age does not
// restart.
func TestSchedSlowEventsOnWaitingFile(t *testing.T) {
	h := newSched(t)
	h.w.room = 0
	for i := range 10 {
		h.ev(OpModify, "a")
		h.after(time.Second)
		h.wantSlow(false, "one file, "+(time.Duration(i+1)*time.Second).String())
	}
	h.ev(OpModify, "a")
	h.after(time.Millisecond)
	h.wantSlow(true, "over 10 s after the first event")
}

// Events after a read started are not covered by it: the file waits again
// from the first of them, and the read's lag is from the event it covers.
func TestSchedSlowEventDuringRead(t *testing.T) {
	t.Run("clock of the later event", func(t *testing.T) {
		h := newSched(t)
		h.start("a")
		h.clock.add(time.Second)
		h.ev(OpModify, "a")
		h.clock.add(time.Second)
		h.ev(OpModify, "a")
		h.w.room = 0
		h.s.Complete(read("a"), durableResult(Stat{Size: 1}, 1))
		h.after(9 * time.Second)
		h.wantSlow(false, "10 s after the first later event")
		h.after(time.Millisecond)
		h.wantSlow(true, "over 10 s after the first later event")
	})
	t.Run("lag of the covered event", func(t *testing.T) {
		h := newSched(t)
		for _, p := range []string{"a", "b", "c"} {
			h.start(p)
			h.clock.add(time.Second)
			h.ev(OpModify, p)
			h.w.room = 0
			h.s.Complete(read(p), durableResult(Stat{Size: 1}, 1))
			h.s.SetScope(scopeFor(t, h.root, "/"+p)) // drops its waiting sample
			h.w.room = -1
		}
		h.wantSlow(true, "3 reads that took 1.15 s, each with a later event")
	})
}

// The clock moves with a renamed file, and a delete or a scope change
// drops the sample.
func TestSchedSlowRenameDeleteScope(t *testing.T) {
	waiting := func(t *testing.T, path string) *sched {
		h := newSched(t)
		h.w.room = 0
		h.ev(OpModify, path)
		h.after(8 * time.Second)
		return h
	}
	t.Run("file renamed", func(t *testing.T) {
		h := waiting(t, "a")
		put(t, h.root, "a", "a")
		h.mv("a", "b", 1)
		h.after(2 * time.Second)
		h.wantSlow(false, "10 s")
		h.after(time.Millisecond)
		h.wantSlow(true, "over 10 s, under the new name")
	})
	t.Run("directory renamed", func(t *testing.T) {
		h := waiting(t, "d/a")
		h.move(OpMovedFrom, "d", true, 1)
		h.move(OpMovedTo, "e", true, 1)
		h.after(2*time.Second + time.Millisecond)
		h.wantSlow(true, "over 10 s, under the new folder")
	})
	t.Run("renamed during the read", func(t *testing.T) {
		h := newSched(t)
		h.start("a")
		h.clock.add(8 * time.Second)
		put(t, h.root, "a", "a")
		h.w.room = 0
		h.mv("a", "b", 1)
		h.after(2 * time.Second)
		h.wantSlow(true, "over 10 s, under the new name")
	})
	// Review of PR #117: a clean file renamed over one being read leaves
	// content that is not durable, however the read ends.
	for name, end := range map[string]Outcome{"out": 0, "torn": OutcomeChanged, "durable": OutcomeDurable} {
		t.Run("renamed over a file being read, "+name, func(t *testing.T) {
			h := newSched(t)
			put(t, h.root, "b", "b")
			h.durable("b", 1)
			h.start("a")
			h.w.room = 0
			h.mv("b", "a", 1)
			if end != 0 {
				h.s.Complete(read("a"), Result{Outcome: end, Stat: Stat{Size: 1}, Version: 2})
			}
			h.after(10 * time.Second)
			h.wantSlow(false, "10 s after the rename")
			h.after(time.Millisecond)
			h.wantSlow(true, "over 10 s after the rename")
		})
	}
	t.Run("deleted", func(t *testing.T) {
		h := waiting(t, "a")
		h.ev(OpDelete, "a")
		h.after(time.Hour)
		h.wantSlow(false, "deleted")
	})
	t.Run("out of scope", func(t *testing.T) {
		h := waiting(t, "a")
		h.s.SetScope(scopeFor(t, h.root, "/a"))
		h.after(time.Hour)
		h.wantSlow(false, "out of scope")
	})
}

// A file whose read is torn or whose write failed is one sample that
// keeps its age.
func TestSchedSlowRetries(t *testing.T) {
	for name, outcome := range map[string]Outcome{"torn": OutcomeChanged, "not stored": OutcomeStoreFailed} {
		t.Run(name, func(t *testing.T) {
			h := newSched(t)
			h.start("a")
			h.clock.add(5 * time.Second)
			h.s.Complete(read("a"), Result{Outcome: outcome})
			h.w.room = 0
			h.after(5 * time.Second)
			h.wantSlow(true, "over 10 s after the event")
		})
	}
}

// After recovery the state holds until the slow finished samples leave
// the window, with no new event.
func TestSchedSlowExit(t *testing.T) {
	h := newSched(t)
	for _, p := range []string{"a", "b", "c"} {
		h.ev(OpModify, p)
	}
	h.after(settleDelay)
	h.want(read("a"), read("b"), read("c"))
	h.clock.add(2 * time.Second)
	for i, p := range []string{"a", "b", "c"} {
		h.s.Complete(read(p), durableResult(Stat{Size: 1}, int64(i+1)))
	}
	h.clock.add(59 * time.Second)
	h.wantSlow(true, "59 s after the last slow finish")
	h.clock.add(time.Second)
	h.wantSlow(false, "60 s after the last slow finish")
}

func TestSchedSlowNotCounted(t *testing.T) {
	// Review of PR #117: an ingest read is caused by no event.
	t.Run("ingest reads", func(t *testing.T) {
		h := newSched(t)
		for _, p := range []string{"a", "b", "c"} {
			h.s.Ingest(p, IngestClean, Stat{Size: 1})
		}
		h.want(read("a"), read("b"), read("c"))
		h.clock.add(5 * time.Second)
		for i, p := range []string{"a", "b", "c"} {
			h.s.Complete(read(p), durableResult(Stat{Size: 1}, int64(i+1)))
		}
		if got := h.s.Stats(); got.Slow || got.LagP99 != 0 {
			t.Errorf("Stats after slow ingest reads = %+v, want not slow and no lag", got)
		}
	})
	t.Run("reconcile reads", func(t *testing.T) {
		h := newSched(t)
		var changes []Change
		for _, p := range []string{"a", "b", "c", "d"} {
			put(t, h.root, p, p)
			changes = append(changes, Change{Path: p, Kind: ChangeCreated, Stat: diskStat(t, h.root, p)})
		}
		h.s.Scanned(scanOf("."), ScanResult{Changes: changes}, nil)
		h.want(reconcile("a"), reconcile("b"), reconcile("c"), reconcile("d"))
		h.w.room = 0
		h.after(time.Hour)
		h.wantSlow(false, "reconcile reads in flight")
		for _, p := range []string{"a", "b", "c"} {
			h.s.Complete(reconcile(p), durableResult(Stat{Size: 1}, 1))
		}
		h.wantSlow(false, "reconcile reads done")
	})
	t.Run("second reads", func(t *testing.T) {
		h := newSched(t)
		var again []Work
		for i, p := range []string{"a", "b", "c"} {
			h.start(p)
			r := durableResult(Stat{Size: 1}, int64(i+1))
			r.Recheck = true
			h.s.Complete(read(p), r)
			again = append(again, Work{Kind: WorkRead, Path: p, Recheck: true, Version: int64(i + 1)})
		}
		h.after(RecheckDelay)
		h.want(again...)
		h.clock.add(30 * time.Second)
		h.wantSlow(false, "second reads in flight")
		for i, w := range again {
			h.s.Complete(w, durableResult(Stat{Size: 1}, int64(i+1)))
		}
		h.wantSlow(false, "second reads done")
	})
	t.Run("read denied", func(t *testing.T) {
		h := newSched(t)
		h.start("a")
		h.s.Complete(read("a"), Result{Outcome: OutcomeChanged, Denied: true})
		h.after(settleDelay)
		h.want(read("a"))
		h.ev(OpAttrib, "a")
		h.ev(OpModify, "a")
		h.clock.add(time.Hour)
		h.wantSlow(false, "denied file being read")
		h.w.room = 0
		h.s.Complete(read("a"), Result{Outcome: OutcomeChanged, Denied: true})
		h.ev(OpModify, "a")
		h.after(time.Hour)
		h.wantSlow(false, "denied file waiting")
	})
}
