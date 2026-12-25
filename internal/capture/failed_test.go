package capture

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Regression tests of the PR #99 review, findings 1 and 2.

// A read that finds the path is not a file in scope (a FIFO, a socket, a
// device or a directory, spec 1.1) records no missed marker: no version
// of an in-scope file was lost (spec 2.1). The path is forgotten, and
// gets a tombstone only if it had a durable version, the file it held.
func TestSchedReadNotFile(t *testing.T) {
	t.Run("new path", func(t *testing.T) {
		h := newSched(t)
		h.ev(OpCreate, "pipe")
		h.after(settleDelay)
		h.want(read("pipe"))
		h.s.Complete(read("pipe"), Result{Outcome: OutcomeNotFile})
		h.after(time.Minute)
		h.want()
		if e, ok := h.tab.Lookup("pipe"); ok {
			t.Errorf("table entry of a path that is not a file: %+v, want none", e)
		}
	})
	t.Run("file replaced", func(t *testing.T) {
		h := newSched(t)
		h.durable("a.txt", 7)
		h.ev(OpCreate, "a.txt")
		h.after(settleDelay)
		h.want(read("a.txt"))
		h.s.Complete(read("a.txt"), Result{Outcome: OutcomeNotFile})
		h.want(tomb("a.txt", 7))
		h.after(time.Minute)
		h.want()
		if e, ok := h.tab.Lookup("a.txt"); ok {
			t.Errorf("table entry of a path that is not a file: %+v, want none", e)
		}
	})
}

// A rename that was not stored (its commit failed) leaves its target
// with no version: the target is read again as new content, and the
// source gets its tombstone again, before the later work on the source.
func TestSchedRenameNotStored(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "a.txt", "content")
	h.durable("a.txt", 7)
	if err := os.Rename(filepath.Join(h.root, "a.txt"), filepath.Join(h.root, "b.txt")); err != nil {
		t.Fatal(err)
	}
	h.move(OpMovedFrom, "a.txt", false, 5)
	h.move(OpMovedTo, "b.txt", false, 5)
	h.want(renamed("a.txt", "b.txt", 7))
	// A new a.txt, created and deleted before it was read, while the
	// rename is out: its missed marker waits for the rename.
	h.ev(OpCreate, "a.txt")
	at := h.clock.now()
	h.ev(OpDelete, "a.txt")
	h.after(time.Second)
	h.want()

	h.s.Complete(renamed("a.txt", "b.txt", 7), Result{Outcome: OutcomeChanged})
	h.want(tomb("a.txt", 7), missed("a.txt", at))
	if e, _ := h.tab.Lookup("b.txt"); e.Version != 0 {
		t.Errorf("version of the target of a rename not stored = %d, want 0", e.Version)
	}
	h.after(settleDelay)
	h.want(read("b.txt"))
	h.s.Complete(read("b.txt"), durableResult(diskStat(t, h.root, "b.txt"), 8))
	h.wantState("b.txt", PathClean)
	if e, _ := h.tab.Lookup("b.txt"); e.Version != 8 {
		t.Errorf("version of b.txt after its read = %d, want 8", e.Version)
	}
}
