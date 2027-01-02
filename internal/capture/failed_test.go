//go:build linux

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

// Regression tests of the second PR #99 review: findings 2 and 3 and the
// chained-rename nit.

// A rename into a folder in scan mode that was not stored leaves its
// target with no version: the folder's scan must find it and read it as
// new content, since no event queues its read there.
func TestSchedRenameNotStoredScanMode(t *testing.T) {
	h := hotFolder(t)
	put(t, h.root, "hot/a.txt", "content")
	h.durable("hot/a.txt", 7)
	if err := os.Rename(filepath.Join(h.root, "hot/a.txt"), filepath.Join(h.root, "hot/b.txt")); err != nil {
		t.Fatal(err)
	}
	// The worker takes the rename only, so the folder's scan is not
	// offered yet when the rename fails: hot still drops its reads.
	h.w.room = 0
	h.move(OpMovedFrom, "hot/a.txt", false, 5)
	h.move(OpMovedTo, "hot/b.txt", false, 5)
	h.w.room = 1
	h.s.Advance()
	h.want(renamed("hot/a.txt", "hot/b.txt", 7))
	h.s.Complete(renamed("hot/a.txt", "hot/b.txt", 7), Result{Outcome: OutcomeChanged})
	h.wantModeDirs("hot")
	h.w.room = -1
	h.s.Advance()
	h.want(tomb("hot/a.txt", 7), modeScan("hot", 1))

	res, err := Scan(h.root, h.s.scope, "hot", h.tab)
	h.s.Scanned(modeScan("hot", 1), res, err)
	h.want(reconcile("hot/b.txt"))
}

// A regular file with a change not read yet that a rename replaces with
// a path that is not a file (a FIFO) lost that change: it gets a missed
// marker whether the rename comes before the read is offered or during
// the read (P1-FR-15). A replacement with no unread change, or a change
// of the FIFO itself, loses nothing.
func TestSchedReadNotFileReplaced(t *testing.T) {
	// replacedInFlight makes a.txt (version 7) dirty, offers its read and
	// then calls replace while the read is out. It returns the time of
	// the change the read was for.
	replacedInFlight := func(t *testing.T, replace func(h *sched)) (*sched, time.Time) {
		h := newSched(t)
		h.durable("a.txt", 7)
		h.ev(OpModify, "a.txt")
		at := h.clock.now()
		h.after(settleDelay)
		h.want(read("a.txt"))
		h.clock.add(time.Millisecond)
		replace(h)
		return h, at
	}
	// rereadNotFile completes the read of a.txt as not a file, expecting
	// the work first, then the second read, which finds the FIFO again.
	rereadNotFile := func(h *sched, first ...Work) {
		h.t.Helper()
		h.s.Complete(read("a.txt"), Result{Outcome: OutcomeNotFile})
		h.want(first...)
		h.after(settleDelay)
		h.want(read("a.txt"))
		h.s.Complete(read("a.txt"), Result{Outcome: OutcomeNotFile})
		h.want(tomb("a.txt", 7))
		h.after(time.Minute)
		h.want()
	}
	t.Run("during the read, unknown source", func(t *testing.T) {
		h, at := replacedInFlight(t, func(h *sched) {
			h.move(OpMovedFrom, "tmpfifo", false, 9)
			h.move(OpMovedTo, "a.txt", false, 9)
		})
		rereadNotFile(h, missed("a.txt", at))
	})
	t.Run("during the read, known source", func(t *testing.T) {
		h, at := replacedInFlight(t, func(h *sched) {
			h.ev(OpCreate, "tmpfifo")
			h.move(OpMovedFrom, "tmpfifo", false, 9)
			h.move(OpMovedTo, "a.txt", false, 9)
		})
		rereadNotFile(h, missed("a.txt", at))
	})
	t.Run("during the read, deleted and created again", func(t *testing.T) {
		h, at := replacedInFlight(t, func(h *sched) {
			h.ev(OpDelete, "a.txt")
			h.ev(OpCreate, "a.txt")
		})
		rereadNotFile(h, missed("a.txt", at))
	})
	t.Run("before the read, unknown source", func(t *testing.T) {
		h := newSched(t)
		h.durable("a.txt", 7)
		h.ev(OpModify, "a.txt")
		at := h.clock.now()
		h.clock.add(time.Millisecond)
		h.move(OpMovedFrom, "tmpfifo", false, 9)
		h.move(OpMovedTo, "a.txt", false, 9)
		h.want(missed("a.txt", at))
		h.after(settleDelay)
		h.want(read("a.txt"))
		h.s.Complete(read("a.txt"), Result{Outcome: OutcomeNotFile})
		h.want(tomb("a.txt", 7))
	})
	t.Run("no unread change", func(t *testing.T) {
		h := newSched(t)
		h.durable("a.txt", 7)
		h.move(OpMovedFrom, "tmpfifo", false, 9)
		h.move(OpMovedTo, "a.txt", false, 9)
		h.after(settleDelay)
		h.want(read("a.txt"))
		// A write to the FIFO during its read is no change of a file.
		h.ev(OpModify, "a.txt")
		rereadNotFile(h)
	})
}

// A rename chained on the target of a rename that was not stored has no
// version to copy: it is not offered, and its target is read as new
// content. The source of the first rename gets its tombstone; the middle
// path, which never had a version, gets nothing.
func TestSchedRenameChainNotStored(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "a.txt", "content")
	h.durable("a.txt", 7)
	for _, p := range [][2]string{{"a.txt", "b.txt"}, {"b.txt", "c.txt"}} {
		if err := os.Rename(filepath.Join(h.root, p[0]), filepath.Join(h.root, p[1])); err != nil {
			t.Fatal(err)
		}
	}
	h.move(OpMovedFrom, "a.txt", false, 1)
	h.move(OpMovedTo, "b.txt", false, 1)
	h.want(renamed("a.txt", "b.txt", 7))
	h.move(OpMovedFrom, "b.txt", false, 2)
	h.move(OpMovedTo, "c.txt", false, 2)
	h.want() // waits for the rename of b.txt to commit

	h.s.Complete(renamed("a.txt", "b.txt", 7), Result{Outcome: OutcomeChanged})
	h.want(tomb("a.txt", 7))
	if e, _ := h.tab.Lookup("c.txt"); e.Version != 0 {
		t.Errorf("version of c.txt after the rename it came from was not stored = %d, want 0", e.Version)
	}
	h.after(settleDelay)
	h.want(read("c.txt"))
	h.after(time.Minute)
	h.want()
	if e, ok := h.tab.Lookup("b.txt"); ok {
		t.Errorf("table entry of b.txt: %+v, want none", e)
	}
}
