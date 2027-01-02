//go:build linux

package capture

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// recheck is the second read of a young file (issue #74) whose first read
// made version v.
func recheck(path string, v int64) Work {
	return Work{Kind: WorkRead, Path: path, Recheck: true, Version: v}
}

func youngResult(st Stat, v int64) Result {
	r := durableResult(st, v)
	r.Recheck = true
	return r
}

// readOnce queues path with an event and lets its read go out.
func (h *sched) readOnce(path string) {
	h.t.Helper()
	h.ev(OpCreate, path)
	h.after(settleDelay)
	h.want(read(path))
}

// T1.2.12, issue #74 option (b): a durable read of a young file is read
// once more RecheckDelay after it, and only once.
func TestSchedRecheckYoungFile(t *testing.T) {
	h := newSched(t)
	h.readOnce("a.txt")
	st := Stat{Mode: 0o100600, Size: 3, MtimeNs: 5, CtimeNs: 5, Inode: 7}
	h.s.Complete(read("a.txt"), youngResult(st, 1))
	h.wantState("a.txt", PathClean)
	if d, ok := h.s.NextDeadline(); !ok || d != h.clock.now().Add(RecheckDelay) {
		t.Errorf("NextDeadline = %v, %v; want the second read at %v", d, ok, h.clock.now().Add(RecheckDelay))
	}
	h.after(RecheckDelay - time.Millisecond)
	h.want()
	h.after(time.Millisecond)
	h.want(recheck("a.txt", 1))
	h.wantState("a.txt", PathReading)

	h.s.Complete(recheck("a.txt", 1), durableResult(st, 1))
	h.wantState("a.txt", PathClean)
	if e, _ := h.tab.Lookup("a.txt"); e.Version != 1 || e.Stat != st {
		t.Errorf("entry after the second read = %+v, want version 1 with the stat read", e)
	}
	h.after(2 * RecheckDelay)
	h.want()
	if _, ok := h.s.NextDeadline(); ok {
		t.Error("a deadline is left after the second read")
	}
}

// A file that is not young gets no second read.
func TestSchedRecheckOnlyYoung(t *testing.T) {
	h := newSched(t)
	h.readOnce("a.txt")
	h.s.Complete(read("a.txt"), durableResult(Stat{Size: 1}, 1))
	h.after(2 * RecheckDelay)
	h.want()
}

// A second read whose content changed reports the new version, which the
// table takes.
func TestSchedRecheckNewVersion(t *testing.T) {
	h := newSched(t)
	h.readOnce("a.txt")
	h.s.Complete(read("a.txt"), youngResult(Stat{Size: 1, CtimeNs: 1}, 1))
	h.after(RecheckDelay)
	h.want(recheck("a.txt", 1))
	st := Stat{Size: 1, CtimeNs: 2}
	h.s.Complete(recheck("a.txt", 1), durableResult(st, 2))
	if e, _ := h.tab.Lookup("a.txt"); e.Version != 2 || e.Stat != st || e.State != PathClean {
		t.Errorf("entry after the second read = %+v, want clean version 2", e)
	}
}

// A change after the first read makes a read of its own, which takes the
// place of the second read: no second read is offered for the old version.
func TestSchedRecheckDroppedByLaterChange(t *testing.T) {
	h := newSched(t)
	h.readOnce("a.txt")
	h.s.Complete(read("a.txt"), youngResult(Stat{Size: 1}, 1))
	h.after(time.Second)
	h.ev(OpModify, "a.txt")
	h.after(settleDelay)
	h.want(read("a.txt"))
	h.s.Complete(read("a.txt"), durableResult(Stat{Size: 2}, 2))
	h.after(RecheckDelay)
	h.want()

	// Also while the change waits: the pending read goes out, the second
	// read does not.
	h.readOnce("b.txt")
	h.s.Complete(read("b.txt"), youngResult(Stat{Size: 1}, 3))
	h.after(RecheckDelay - 10*time.Millisecond)
	h.ev(OpModify, "b.txt")
	h.after(10 * time.Millisecond)
	h.want()
	h.after(settleDelay)
	h.want(read("b.txt"))
}

// Issue #206: a later read that finds the file the young version stored
// reports that version again, young. Its second read is RecheckDelay
// after that later read, not after the first one.
func TestSchedRecheckAfterReadAgain(t *testing.T) {
	h := newSched(t)
	h.readOnce("a.txt")
	st := Stat{Mode: 0o100644, Size: 3, MtimeNs: 5, CtimeNs: 5, Inode: 7}
	h.s.Complete(read("a.txt"), youngResult(st, 1))
	h.after(time.Second)
	h.ev(OpModify, "a.txt")
	h.after(settleDelay)
	h.want(read("a.txt"))
	h.s.Complete(read("a.txt"), youngResult(st, 1))
	h.after(RecheckDelay - time.Second - settleDelay)
	h.want()
	h.after(time.Second + settleDelay)
	h.want(recheck("a.txt", 1))
}

// A change during the first read makes it read again at once: that read
// is a normal one, and the first read's young flag asks for nothing more.
func TestSchedRecheckNotAfterDirtiedRead(t *testing.T) {
	h := newSched(t)
	h.readOnce("a.txt")
	h.ev(OpModify, "a.txt")
	h.s.Complete(read("a.txt"), youngResult(Stat{Size: 1}, 1))
	h.wantState("a.txt", PathDirty)
	h.after(settleDelay)
	h.want(read("a.txt"))
	h.s.Complete(read("a.txt"), durableResult(Stat{Size: 2}, 2))
	h.after(2 * RecheckDelay)
	h.want()
}

// A deleted file gets no second read.
func TestSchedRecheckDroppedByDelete(t *testing.T) {
	h := newSched(t)
	h.readOnce("a.txt")
	h.s.Complete(read("a.txt"), youngResult(Stat{Size: 1}, 1))
	h.ev(OpDelete, "a.txt")
	h.want(tomb("a.txt", 1))
	h.after(2 * RecheckDelay)
	h.want()
}

// "In every mode": the second read goes out while the ingest is paused by
// a live queue above the low bound, as live reads do.
func TestSchedRecheckWhileQueueFull(t *testing.T) {
	h := newSched(t)
	h.s.lowPaths = 0
	h.readOnce("a.txt")
	h.s.Complete(read("a.txt"), youngResult(Stat{Size: 1}, 1))
	h.after(RecheckDelay - 100*time.Millisecond)
	h.ev(OpModify, "b.txt") // keeps the live queue above the low bound
	h.after(100 * time.Millisecond)
	h.want(recheck("a.txt", 1))
}

// After Close no second read goes out.
func TestSchedRecheckNotAfterClose(t *testing.T) {
	h := newSched(t)
	h.readOnce("a.txt")
	h.s.Complete(read("a.txt"), youngResult(Stat{Size: 1}, 1))
	h.s.Close()
	if _, ok := h.s.NextDeadline(); ok {
		t.Error("NextDeadline after Close with only a second read waiting: ok, want none")
	}
	h.after(2 * RecheckDelay)
	h.want()
}

// T1.2.12: SetScope judges events by the new scope and drops the pending
// reads of the paths it takes out, which keep their durable state.
func TestSchedSetScope(t *testing.T) {
	h := newSched(t, "out/")
	h.ev(OpCreate, "out/a.txt")
	h.after(settleDelay)
	h.want()

	h.s.SetScope(scopeFor(t, h.root, "keep/"))
	h.ev(OpCreate, "out/a.txt")
	h.after(settleDelay)
	h.want(read("out/a.txt"))
	h.s.Complete(read("out/a.txt"), durableResult(Stat{Size: 1}, 1))

	h.durable("keep/old.txt", 4)
	h.ev(OpModify, "out/a.txt")
	h.ev(OpCreate, "out/new.txt")
	h.s.SetScope(scopeFor(t, h.root, "out/"))
	h.after(settleDelay)
	h.want()
	if e, ok := h.tab.Lookup("out/a.txt"); !ok || e.State != PathClean || e.Version != 1 {
		t.Errorf("out/a.txt after its folder was excluded = %+v, %v; want clean version 1", e, ok)
	}
	if _, ok := h.tab.Lookup("out/new.txt"); ok {
		t.Error("out/new.txt, never captured, is still in the table after its folder was excluded")
	}
	h.ev(OpModify, "keep/old.txt")
	h.after(settleDelay)
	h.want(read("keep/old.txt"))
}

// T1.2.12: SetScope watches the folders the new scope brings in and drops
// the watches of those it takes out.
func TestWatcherSetScope(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "a", "b/c")
	w := startWatcher(t, root, []string{"b/"}, nil)
	equal(t, "watched", w.watchedDirs(), []string{".", "a"})

	w.SetScope(scopeFor(t, root, "a/"))
	equal(t, "watched after the change", w.watchedDirs(), []string{".", "b", "b/c"})
	if got := kernelWatches(t, w); got != 3 {
		t.Errorf("kernel holds %d watches after the change, want 3", got)
	}
	writeFile(t, filepath.Join(root, "b/c/f"))
	next(t, w, is(OpCloseWrite, "b/c/f"))
	if err := os.WriteFile(filepath.Join(root, "a/g"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "b/c/h"))
	// Events come in order: the one of b/c/h comes after any of a/g.
	_, before := next(t, w, is(OpCloseWrite, "b/c/h"))
	for _, e := range before {
		if e.Path == "a/g" {
			t.Errorf("event %+v from a folder the new scope excludes", e)
		}
	}
}

// ReadLink records a link as its target (P1-FR-21) and never follows it;
// a file that is not a link, and a missing path, have vanished for it.
func TestReadLink(t *testing.T) {
	root := t.TempDir()
	put(t, root, "dir/file.txt", "x")
	symlink(t, "dir/file.txt", filepath.Join(root, "link"))
	symlink(t, "../outside", filepath.Join(root, "dir/up"))
	symlink(t, "dir", filepath.Join(root, "dirlink"))
	for _, tc := range []struct {
		rel, target string
		status      ReadStatus
	}{
		{"link", "dir/file.txt", ReadDone},
		{"dir/up", "../outside", ReadDone},
		{"dir/file.txt", "", ReadVanished},
		{"missing", "", ReadVanished},
		{"dirlink/file.txt", "", ReadVanished}, // a link above rel is not followed
	} {
		target, res, err := ReadLink(root, tc.rel)
		if err != nil || res.Status != tc.status || target != tc.target {
			t.Errorf("ReadLink(%s) = %q, %v, %v; want %q, %v", tc.rel, target, res.Status, err, tc.target, tc.status)
		}
		if tc.status == ReadDone && res.Stat != diskStat(t, root, tc.rel) {
			t.Errorf("ReadLink(%s) stat %+v, want the link's own %+v", tc.rel, res.Stat, diskStat(t, root, tc.rel))
		}
	}
}

// A file deleted while its young-file second read is out lost nothing: its
// first read stored the content and no event came after it, so the read
// records no missed marker, only the tombstone (T1.2.25, as T1.2.24 does for
// a file saved over it). A marker there, dated when the second read went
// out, fell in another action than the delete, and the undo of the delete
// refused the file (scenario S-01 in CI).
func TestSchedRecheckDeletedWhileOut(t *testing.T) {
	for _, folder := range []bool{false, true} {
		t.Run(map[bool]string{false: "file", true: "folder"}[folder], func(t *testing.T) {
			h := newSched(t)
			h.readOnce("d/a")
			h.s.Complete(read("d/a"), youngResult(Stat{Size: 1}, 1))
			h.after(RecheckDelay)
			h.want(recheck("d/a", 1))
			h.ev(OpDelete, "d/a")
			if folder {
				h.s.Event(Event{Op: OpDelete, Path: "d", Dir: true})
			}
			h.want()
			h.s.Complete(recheck("d/a", 1), Result{Outcome: OutcomeVanished})
			h.want(tomb("d/a", 1))
		})
	}
}

// The same delete in the other order, and the two cases that keep the
// marker (review of 6a4d992): the second read finds the file gone before
// the delete reaches the scheduler, with the folder already unwatched as
// after its IN_IGNORED; a path exposed while the read was out; and a file
// changed while the read was out.
func TestSchedRecheckDeletedOrders(t *testing.T) {
	// offered runs a up to its second read, lets during act, ends the
	// read with r, delivers the deletes, and returns all work offered.
	offered := func(t *testing.T, during func(h *sched), r Result) []Work {
		h := newSched(t)
		h.readOnce("d/a")
		h.s.Complete(read("d/a"), youngResult(Stat{Size: 1}, 1))
		h.after(RecheckDelay)
		h.want(recheck("d/a", 1))
		during(h)
		h.s.Complete(recheck("d/a", 1), r)
		h.ev(OpDelete, "d/a")
		h.s.Event(Event{Op: OpDelete, Path: "d", Dir: true})
		h.after(deleteGrace)
		got := h.w.got
		h.w.got = nil
		return got
	}
	missed := func(ws []Work) bool {
		return slices.ContainsFunc(ws, func(w Work) bool { return w.Kind == WorkMissed })
	}
	tombed := func(ws []Work) bool {
		return slices.ContainsFunc(ws, func(w Work) bool { return w.Kind == WorkTombstone && w.Path == "d/a" })
	}

	t.Run("read ends before the delete event", func(t *testing.T) {
		got := offered(t, func(h *sched) { h.s.watched = func(dir string) bool { return dir != "d" } }, Result{Outcome: OutcomeVanished})
		if missed(got) || !tombed(got) {
			t.Errorf("offered:\n%s\nwant the tombstone of d/a and no missed marker", workList(got))
		}
	})
	for name, during := range map[string]func(h *sched){
		"exposed while out": func(h *sched) { h.s.Expose(".") },
		"changed while out": func(h *sched) { h.ev(OpModify, "d/a") },
	} {
		t.Run(name, func(t *testing.T) {
			got := offered(t, during, Result{Outcome: OutcomeVanished})
			if !missed(got) {
				t.Errorf("offered:\n%s\nwant a missed marker for d/a", workList(got))
			}
		})
	}
}

// T1.2.26 (a): a second read that races the file's replacement ends
// changed (racy) before the delete reaches the scheduler; the delete, a
// delete and create, or a rename over the path follows. The first read
// stored the content and no event came after it, so this records no
// missed marker, only the tombstone of the delete. A marker there was
// dated when the second read went out, before the Git operation whose
// unlink and create of the file raced it: it fell in another action, and
// the undo of git reset --hard refused the file (scenario S-02 in CI,
// issue #197). A file changed or a path exposed since the first read keeps
// the marker.
func TestSchedRecheckRacedThenDeleted(t *testing.T) {
	// offered runs a.txt up to its racy second read, lets before act
	// before the read ends, ends it, lets end take the file away, and
	// returns all work offered from the second read on.
	offered := func(t *testing.T, before func(h *sched), end func(h *sched)) []Work {
		h := newSched(t)
		h.readOnce("a.txt")
		h.s.Complete(read("a.txt"), youngResult(Stat{Size: 1}, 1))
		h.after(RecheckDelay)
		h.want(recheck("a.txt", 1))
		before(h)
		h.s.Complete(recheck("a.txt", 1), Result{Outcome: OutcomeChanged, Racy: true})
		end(h)
		h.after(deleteGrace)
		got := h.w.got
		h.w.got = nil
		return got
	}
	hasMissed := func(ws []Work) bool {
		return slices.ContainsFunc(ws, func(w Work) bool { return w.Kind == WorkMissed && w.Path == "a.txt" })
	}
	nothing := func(*sched) {}
	deleted := func(h *sched) { h.ev(OpDelete, "a.txt") }
	recreated := func(h *sched) { // git checkout of a file: unlink, then create
		h.ev(OpDelete, "a.txt")
		h.ev(OpCreate, "a.txt")
		h.ev(OpCloseWrite, "a.txt")
	}
	renamedOver := func(h *sched) {
		h.move(OpMovedFrom, "b.txt", false, 7)
		h.move(OpMovedTo, "a.txt", false, 7)
	}
	for name, end := range map[string]func(*sched){"deleted": deleted, "deleted and made again": recreated, "renamed over": renamedOver} {
		t.Run(name, func(t *testing.T) {
			if got := offered(t, nothing, end); hasMissed(got) {
				t.Errorf("offered:\n%s\nwant no missed marker for a.txt", workList(got))
			}
		})
	}
	t.Run("deleted, tombstone", func(t *testing.T) {
		got := offered(t, nothing, deleted)
		if !slices.Contains(got, tomb("a.txt", 1)) {
			t.Errorf("offered:\n%s\nwant the tombstone of a.txt", workList(got))
		}
	})
	for name, before := range map[string]func(*sched){
		"exposed while out": func(h *sched) { h.s.Expose(".") },
		"changed while out": func(h *sched) { h.ev(OpModify, "a.txt") },
	} {
		t.Run(name, func(t *testing.T) {
			if got := offered(t, before, deleted); !hasMissed(got) {
				t.Errorf("offered:\n%s\nwant a missed marker for a.txt", workList(got))
			}
		})
	}
	t.Run("changed after the read", func(t *testing.T) {
		got := offered(t, nothing, func(h *sched) {
			h.ev(OpModify, "a.txt")
			h.ev(OpDelete, "a.txt")
		})
		if !hasMissed(got) {
			t.Errorf("offered:\n%s\nwant a missed marker for a.txt", workList(got))
		}
	})
}

// secondReadOut runs a.txt up to its second read, which is out.
func secondReadOut(t *testing.T) *sched {
	h := newSched(t)
	h.readOnce("a.txt")
	h.s.Complete(read("a.txt"), youngResult(Stat{Size: 1, Inode: 5}, 1))
	h.after(RecheckDelay)
	h.want(recheck("a.txt", 1))
	return h
}

// T1.2.26 (b): a second read that finds its file gone before the delete
// reaches the scheduler records nothing: the delete event gives the
// tombstone, dated when it is handled. A tombstone dated when the second
// read ended fell before the Git operation that deleted the file (issue
// #197). An exposed path keeps the tombstone at once.
func TestSchedRecheckVanishedBeforeEvent(t *testing.T) {
	h := secondReadOut(t)
	h.s.Complete(recheck("a.txt", 1), Result{Outcome: OutcomeVanished})
	h.after(deleteGrace)
	h.want()
	h.wantState("a.txt", PathClean)
	h.after(time.Second)
	at := h.clock.now()
	h.ev(OpDelete, "a.txt")
	h.want(tomb("a.txt", 1))
	if n := len(h.w.tombAt); n == 0 || !h.w.tombAt[n-1].Equal(at) {
		t.Errorf("tombstone times %v, want the last one %v, when the delete was handled", h.w.tombAt, at)
	}

	t.Run("exposed", func(t *testing.T) {
		h := secondReadOut(t)
		h.s.Expose(".")
		h.s.Complete(recheck("a.txt", 1), Result{Outcome: OutcomeVanished})
		got := h.w.got
		h.w.got = nil
		if !slices.Contains(got, tomb("a.txt", 1)) {
			t.Errorf("offered:\n%s\nwant the tombstone of a.txt at once", workList(got))
		}
	})
}

// T1.2.26 (c): a second read that read another file, which replaced its
// own (OutcomeReplaced: the worker stored nothing), records nothing; the
// events of the replacement have that file read. A version stored by the
// second read was dated when it was stored, before the Git operation that
// wrote the file, and the undo restored the reset's content (issue #197).
// On an exposed path the file found is read again and stored.
func TestSchedRecheckReplacedFile(t *testing.T) {
	other := Result{Outcome: OutcomeReplaced, Stat: Stat{Size: 2, Inode: 6}}
	h := secondReadOut(t)
	h.s.Complete(recheck("a.txt", 1), other)
	h.after(settleDelay + RecheckDelay)
	h.want()
	h.wantState("a.txt", PathClean)
	h.ev(OpDelete, "a.txt")
	h.ev(OpCreate, "a.txt")
	h.ev(OpCloseWrite, "a.txt")
	h.after(settleDelay)
	h.want(tomb("a.txt", 1), read("a.txt"))

	t.Run("exposed", func(t *testing.T) {
		h := secondReadOut(t)
		h.s.Expose(".")
		h.s.Complete(recheck("a.txt", 1), other)
		h.after(settleDelay)
		got := h.w.got
		h.w.got = nil
		if !slices.Contains(got, read("a.txt")) || slices.ContainsFunc(got, func(w Work) bool { return w.Kind == WorkTombstone }) {
			t.Errorf("offered:\n%s\nwant a read of a.txt and no tombstone", workList(got))
		}
	})
}

// T1.2.26: a racy second read on a path that is not exposed is read again,
// as before: a write through a shared memory map makes no event, and that
// read is its only net. The read again is still the second read: it goes
// out as one, with the first read's version, so the worker can tell a
// file that replaced it (OutcomeReplaced, review of PR #204). If it finds
// the file gone or replaced before an event reaches the scheduler, it
// records nothing, and the events give the tombstone and the read.
func TestSchedRecheckRacedReadAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		r     Result
		after func(h *sched)
		want  []Work
	}{
		"gone": {Result{Outcome: OutcomeVanished}, func(h *sched) { h.ev(OpDelete, "a.txt") }, []Work{tomb("a.txt", 1)}},
		"replaced": {Result{Outcome: OutcomeReplaced, Stat: Stat{Size: 2, Inode: 6}}, func(h *sched) {
			h.ev(OpDelete, "a.txt")
			h.ev(OpCreate, "a.txt")
			h.ev(OpCloseWrite, "a.txt")
			h.after(settleDelay)
		}, []Work{tomb("a.txt", 1), read("a.txt")}},
	} {
		t.Run(name, func(t *testing.T) {
			h := secondReadOut(t)
			h.s.Complete(recheck("a.txt", 1), Result{Outcome: OutcomeChanged, Racy: true})
			h.after(settleDelay)
			h.want(recheck("a.txt", 1))
			h.s.Complete(recheck("a.txt", 1), tc.r)
			h.after(settleDelay + deleteGrace)
			h.want()
			h.wantState("a.txt", PathClean)
			tc.after(h)
			h.want(tc.want...)
		})
	}
}

// A path exposed while the read again of a racy second read waits (a
// folder that lost its watch) is no longer trusted: a delete then gives
// the marker, as for any change not read (review of PR #204, nit 3).
func TestSchedRecheckRacedThenExposed(t *testing.T) {
	h := secondReadOut(t)
	h.s.Complete(recheck("a.txt", 1), Result{Outcome: OutcomeChanged, Racy: true})
	h.s.Expose(".")
	h.ev(OpDelete, "a.txt")
	got := h.w.got
	h.w.got = nil
	if !slices.ContainsFunc(got, func(w Work) bool { return w.Kind == WorkMissed && w.Path == "a.txt" }) {
		t.Errorf("offered:\n%s\nwant a missed marker for a.txt", workList(got))
	}
}
