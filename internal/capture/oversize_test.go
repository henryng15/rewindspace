//go:build linux

package capture

import (
	"slices"
	"testing"
	"time"
)

// T1.2.23 (P1-FR-05, spec 1.1): a read that finds a regular file over the
// per-file limit stores nothing, and the file is out of scope. Like a path
// the scope takes out, it is clean again with its last durable stat and
// version, or forgotten if it has none: its versions stay, it gets no
// tombstone and no missed marker, and it is not read again until a new
// change.
func TestSchedReadOverSize(t *testing.T) {
	t.Run("new file", func(t *testing.T) {
		h := newSched(t)
		h.ev(OpCreate, "big.bin")
		h.after(settleDelay)
		h.want(read("big.bin"))
		h.s.Complete(read("big.bin"), Result{Outcome: OutcomeOverSize})
		h.after(time.Minute)
		h.want()
		if e, ok := h.tab.Lookup("big.bin"); ok {
			t.Errorf("table entry of an over-size file with no version: %+v, want none", e)
		}
		// A new change reads it again: it may be under the limit now.
		h.ev(OpModify, "big.bin")
		h.after(settleDelay)
		h.want(read("big.bin"))
	})
	t.Run("file with a version", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "a.bin", "small")
		h.durable("a.bin", 7)
		before, _ := h.tab.Lookup("a.bin")
		h.ev(OpModify, "a.bin")
		h.after(settleDelay)
		h.want(read("a.bin"))
		h.s.Complete(read("a.bin"), Result{Outcome: OutcomeOverSize})
		h.after(time.Minute)
		h.want()
		e, ok := h.tab.Lookup("a.bin")
		if !ok || e.Version != 7 || e.State != PathClean || e.Stat != before.Stat {
			t.Errorf("table entry %+v (known %v), want clean at version 7 with its last durable stat %+v", e, ok, before.Stat)
		}
		if st := h.s.Stats(); st.Reconciling != 0 || st.StoreFailed != 0 {
			t.Errorf("stats %+v, want nothing left to read or store", st)
		}
	})
	t.Run("changed during the read", func(t *testing.T) {
		h := newSched(t)
		h.durable("a.bin", 7)
		h.reading("a.bin")
		h.ev(OpModify, "a.bin")
		h.s.Complete(read("a.bin"), Result{Outcome: OutcomeOverSize})
		h.want()
		h.after(settleDelay)
		h.want(read("a.bin"))
	})
	t.Run("deleted during the read", func(t *testing.T) {
		h := newSched(t)
		h.durable("a.bin", 7)
		h.reading("a.bin")
		mark := h.begin()
		h.remove("a.bin")
		h.s.Complete(read("a.bin"), Result{Outcome: OutcomeOverSize})
		h.wantLost(mark, false) // the read found the over-size file
		h.want(tomb("a.bin", 7))
		h.after(time.Minute)
		h.want()
	})
	t.Run("renamed over during the read", func(t *testing.T) {
		// The read may have found the file that took the place of its
		// own: the change it was for is lost.
		h := newSched(t)
		h.durable("a.bin", 7)
		h.reading("a.bin")
		mark := h.begin()
		h.renameOver("a.bin")
		h.s.Complete(read("a.bin"), Result{Outcome: OutcomeOverSize})
		h.wantLost(mark, true)
		if !slices.ContainsFunc(h.w.got, func(w Work) bool { return w.Kind == WorkMissed && w.Path == "a.bin" }) {
			t.Errorf("offered:\n%s\nwant a missed marker of a.bin", workList(h.w.got))
		}
	})
	t.Run("barrier", func(t *testing.T) {
		h := newSched(t)
		h.durable("a.bin", 7)
		h.reading("a.bin")
		mark := h.begin()
		if !h.s.Owed(mark).Work {
			t.Fatal("a barrier owes nothing while the read is out")
		}
		h.s.Complete(read("a.bin"), Result{Outcome: OutcomeOverSize})
		if h.s.Owed(mark).Work {
			t.Error("a barrier still waits for an over-size file")
		}
		h.wantLost(mark, false)
	})
}
