//go:build linux

package capture

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"pgregory.net/rapid"
)

// fakeClock is the scheduler's injected clock. It moves only when a test
// moves it, so no timing test sleeps.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fakeWorker records the work it is offered. It takes up to room items
// (any number when room is negative) and refuses the rest.
type fakeWorker struct {
	room int
	got  []Work
	// readAt holds the LastEvent of each read taken, which got leaves
	// out (TestSchedReadLastEvent checks it).
	readAt []time.Time
	// tombAt holds the LastEvent of each tombstone taken that no scan
	// found, which got leaves out (TestSchedDelete checks it).
	tombAt []time.Time
	// renameAt holds the LastEvent of each rename taken, which got leaves
	// out (TestSchedRenameEventTime checks it).
	renameAt []time.Time
	// scans holds each scan taken with its token, which got leaves out.
	scans []Work
}

func (w *fakeWorker) Offer(x Work) bool {
	if w.room == 0 {
		return false
	}
	if w.room > 0 {
		w.room--
	}
	x.Ingest = false // TestSchedIngest checks it
	if x.Kind == WorkScan {
		w.scans = append(w.scans, x) // with its token, for Scanned
	}
	x.Scan = 0 // the scheduler's own token
	if x.Kind == WorkRead {
		w.readAt = append(w.readAt, x.LastEvent)
		x.LastEvent = time.Time{}
	}
	if x.Kind == WorkTombstone && !x.Reconcile {
		w.tombAt = append(w.tombAt, x.LastEvent)
		x.LastEvent = time.Time{}
	}
	if x.Kind == WorkRename {
		w.renameAt = append(w.renameAt, x.LastEvent)
		x.LastEvent = time.Time{}
	}
	w.got = append(w.got, x)
	return true
}

// sched is a scheduler under test with its clock, worker and table, on a
// workspace in a temporary directory.
type sched struct {
	t     *testing.T
	root  string
	clock *fakeClock
	w     *fakeWorker
	tab   *Table
	s     *Scheduler
}

var t0 = time.Date(2026, 12, 24, 15, 41, 55, 0, time.UTC)

func newSched(t *testing.T, exclude ...string) *sched {
	t.Helper()
	root := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	return schedOn(t, root, exclude...)
}

// schedOn is newSched on the existing workspace root.
func schedOn(t *testing.T, root string, exclude ...string) *sched {
	t.Helper()
	h := &sched{t: t, root: root, clock: &fakeClock{t: t0}, w: &fakeWorker{room: -1}, tab: NewTable()}
	h.s = newScheduler(root, scopeFor(t, root, exclude...), h.tab, h.w, h.clock.now)
	t.Cleanup(h.ledger)
	return h
}

// after moves the clock by d and lets the scheduler act on it.
func (h *sched) after(d time.Duration) {
	h.clock.add(d)
	h.s.Advance()
	h.t.Helper()
	h.ledger()
}

func (h *sched) ev(op Op, path string) {
	h.t.Helper()
	h.s.Event(Event{Op: op, Path: path})
	h.ledger()
}

func (h *sched) move(op Op, path string, dir bool, cookie uint32) {
	h.t.Helper()
	h.s.Event(Event{Op: op, Path: path, Dir: dir, Cookie: cookie})
	h.ledger()
}

// durable records path as captured with version v: its stat is the one
// on disk, or a made-up one when the file does not exist.
func (h *sched) durable(path string, v int64) {
	h.t.Helper()
	st := Stat{Mode: 0o100600, Size: 1, MtimeNs: 1, CtimeNs: 1, Inode: 1}
	if _, err := os.Lstat(filepath.Join(h.root, path)); err == nil {
		st = diskStat(h.t, h.root, path)
	}
	set(h.t, h.tab, path, Entry{Stat: st, Version: v, State: PathClean})
}

// want checks the work offered since the last call, in order.
func (h *sched) want(ws ...Work) {
	h.t.Helper()
	h.ledger()
	got := h.w.got
	h.w.got = nil
	if !slices.Equal(got, ws) {
		h.t.Errorf("offered:\n%s\nwant:\n%s", workList(got), workList(ws))
	}
}

func workList(ws []Work) string {
	if len(ws) == 0 {
		return "  (nothing)"
	}
	var s string
	for _, w := range ws {
		s += fmt.Sprintf("  %+v\n", w)
	}
	return s
}

func (h *sched) state(path string) PathState {
	e, _ := h.tab.Lookup(path)
	return e.State
}

func (h *sched) wantState(path string, want PathState) {
	h.t.Helper()
	if got := h.state(path); got != want {
		h.t.Errorf("state of %s = %v, want %v", path, got, want)
	}
}

func read(path string) Work      { return Work{Kind: WorkRead, Path: path} }
func reconcile(path string) Work { return Work{Kind: WorkRead, Path: path, Reconcile: true} }
func scanOf(dir string) Work     { return Work{Kind: WorkScan, Path: dir} }

// modeScan is the scan of a folder in scan mode, with its scan id.
func modeScan(dir string, id int64) Work { return Work{Kind: WorkScan, Path: dir, Version: id} }

func tomb(path string, v int64) Work {
	return Work{Kind: WorkTombstone, Path: path, Version: v}
}

func missed(path string, at time.Time) Work {
	return Work{Kind: WorkMissed, Path: path, LastEvent: at}
}

func renamed(from, to string, v int64) Work {
	return Work{Kind: WorkRename, Path: to, From: from, Version: v}
}

func durableResult(st Stat, v int64) Result {
	return Result{Outcome: OutcomeDurable, Stat: st, Version: v}
}

// TestSchedSettle is P1-FR-12: a path is read once no event came for the
// settle delay (150 ms), and every event resets the deadline.
func TestSchedSettle(t *testing.T) {
	h := newSched(t)
	h.ev(OpCreate, "a.txt")
	h.wantState("a.txt", PathDirty)
	if e, _ := h.tab.Lookup("a.txt"); e.Deadline == 0 {
		t.Error("dirty entry has no settle deadline")
	}
	h.after(100 * time.Millisecond)
	h.ev(OpModify, "a.txt")
	h.after(149 * time.Millisecond)
	h.want()
	h.wantState("a.txt", PathDirty)
	h.after(time.Millisecond)
	h.want(read("a.txt"))
	h.wantState("a.txt", PathReading)
	h.after(time.Second)
	h.want()
}

// TestSchedReadLastEvent: a read of a change an event reported carries the
// time of the last event on its path, when the file changed (T1.3.7); a
// read the ingest queued carries none.
func TestSchedReadLastEvent(t *testing.T) {
	h := newSched(t)
	h.ev(OpCreate, "a.txt")
	h.after(100 * time.Millisecond)
	h.ev(OpModify, "a.txt")
	last := h.clock.now()
	h.after(settleDelay)
	h.want(read("a.txt"))
	h.s.Ingest("b.txt", IngestUntracked, Stat{Mode: 0o100600, Size: 1, Inode: 1})
	h.after(time.Millisecond)
	h.want(read("b.txt"))
	if !slices.Equal(h.w.readAt, []time.Time{last, {}}) {
		t.Errorf("LastEvent of the reads = %v, want %v and none", h.w.readAt, last)
	}
}

// TestSchedOldestUnread: the oldest event that no durable version covers,
// over the files waiting and being read; a refused read does not count.
func TestSchedOldestUnread(t *testing.T) {
	h := newSched(t)
	if at, ok := h.s.OldestUnread(); ok {
		t.Fatalf("OldestUnread = %v with nothing changed", at)
	}
	h.ev(OpCreate, "a.txt")
	first := h.clock.now()
	h.after(100 * time.Millisecond)
	h.ev(OpCreate, "b.txt")
	if at, ok := h.s.OldestUnread(); !ok || !at.Equal(first) {
		t.Errorf("OldestUnread waiting = %v %v, want %v", at, ok, first)
	}
	h.after(settleDelay) // both are being read now
	h.want(read("a.txt"), read("b.txt"))
	if at, ok := h.s.OldestUnread(); !ok || !at.Equal(first) {
		t.Errorf("OldestUnread reading = %v %v, want %v", at, ok, first)
	}
	h.s.Complete(read("a.txt"), Result{Outcome: OutcomeChanged, Denied: true})
	h.s.Complete(read("b.txt"), durableResult(Stat{Mode: 0o100600, Size: 1, MtimeNs: 1, CtimeNs: 1, Inode: 1}, 2))
	if at, ok := h.s.OldestUnread(); ok {
		t.Errorf("OldestUnread = %v after a refused and a durable read", at)
	}

	// A tombstone not handed over yet (the worker's queue is full) counts
	// by the time of its event until it is handed over (issue #167).
	h = newSched(t)
	h.durable("c.txt", 3)
	h.w.room = 0
	deleted := h.clock.now()
	h.ev(OpDelete, "c.txt")
	h.after(time.Second)
	if at, ok := h.s.OldestUnread(); !ok || !at.Equal(deleted) {
		t.Errorf("OldestUnread with a tombstone queued = %v %v, want %v", at, ok, deleted)
	}
	h.w.room = -1
	h.after(0)
	h.want(tomb("c.txt", 3))
	if at, ok := h.s.OldestUnread(); ok {
		t.Errorf("OldestUnread = %v after the tombstone was handed over", at)
	}

	// So does a missed marker not handed over yet.
	h = newSched(t)
	h.w.room = 0
	missedAt := h.clock.now()
	h.s.note(Work{Kind: WorkMissed, Path: "d.txt", LastEvent: missedAt})
	h.after(time.Second)
	if at, ok := h.s.OldestUnread(); !ok || !at.Equal(missedAt) {
		t.Errorf("OldestUnread with a missed marker queued = %v %v, want %v", at, ok, missedAt)
	}
	h.w.room = -1
	h.after(0)
	h.want(missed("d.txt", missedAt))
	if at, ok := h.s.OldestUnread(); ok {
		t.Errorf("OldestUnread = %v after the missed marker was handed over", at)
	}

	// So does the source tombstone of a stored rename while it waits for a
	// new file there (issue #218), by the time of the rename's version:
	// the target's version is not written in an action without it (review
	// of PR #219, blocking 1; issue #167).
	h = newSched(t)
	put(t, h.root, "e.txt", "e")
	h.durable("e.txt", 7)
	h.mv("e.txt", "f.txt", 5)
	h.want(renamed("e.txt", "f.txt", 7))
	renamedAt := h.clock.now()
	h.s.Complete(renamed("e.txt", "f.txt", 7), Result{Outcome: OutcomeDurable, Version: 8, At: renamedAt})
	h.after(renameAwayGrace / 2)
	h.want()
	if at, ok := h.s.OldestUnread(); !ok || !at.Equal(renamedAt) {
		t.Errorf("OldestUnread with a held tombstone = %v %v, want %v", at, ok, renamedAt)
	}
	h.after(renameAwayGrace / 2)
	h.want(tomb("e.txt", 7))
	if at, ok := h.s.OldestUnread(); ok {
		t.Errorf("OldestUnread = %v after the held tombstone was handed over", at)
	}
}

// TestSchedRenameLostKeepsEventTime: when storing a rename fails, the
// destination's re-read carries the rename's event time, as the source's
// tombstone does, so the two halves fall in one action; the read still
// waits from the failure (review of T1.3.11).
func TestSchedRenameLostKeepsEventTime(t *testing.T) {
	for _, tc := range []struct {
		name     string
		outcome  Outcome
		scanMode bool // the destination's folder, when the store fails
		wait     time.Duration
	}{
		{"store failed", OutcomeStoreFailed, false, settleDelay},
		{"changed", OutcomeChanged, false, settleDelay},
		{"store failed in scan mode", OutcomeStoreFailed, true, storeRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSched(t)
			if err := os.Mkdir(filepath.Join(h.root, "hot"), 0o700); err != nil {
				t.Fatal(err)
			}
			put(t, h.root, "a.txt", "a")
			h.durable("a.txt", 7)
			// The file keeps its stat, so hot/b is read only if the
			// rename is lost.
			at := h.clock.now()
			h.mv("a.txt", "hot/b", 1)
			h.want(renamed("a.txt", "hot/b", 7))
			if tc.scanMode {
				h.s.lowPaths, h.s.highPaths = 2, 4
				h.w.room = 0
				for i := range 5 {
					h.ev(OpModify, fmt.Sprintf("hot/f%d", i))
				}
				h.wantModeDirs("hot")
				h.w.room = -1
			}
			h.clock.add(time.Second)
			w := renamed("a.txt", "hot/b", 7)
			w.LastEvent = at
			h.s.Complete(w, Result{Outcome: tc.outcome})
			h.after(tc.wait - time.Millisecond)
			if slices.Contains(h.w.got, read("hot/b")) {
				t.Errorf("hot/b read before %v from the failure", tc.wait)
			}
			h.w.got, h.w.readAt = nil, nil
			h.after(time.Millisecond)
			i := slices.Index(h.w.got, read("hot/b"))
			if i < 0 {
				t.Fatalf("offered:\n%s\nwant the read of hot/b", workList(h.w.got))
			}
			// Only reads fill readAt, in the order of got.
			n := 0
			for _, x := range h.w.got[:i] {
				if x.Kind == WorkRead {
					n++
				}
			}
			if got := h.w.readAt[n]; !got.Equal(at) {
				t.Errorf("LastEvent of the re-read = %v, want %v", got, at)
			}
		})
	}
}

// TestSchedCloseWrite: IN_CLOSE_WRITE shortens the settle delay to 50 ms
// (section 5.4).
func TestSchedCloseWrite(t *testing.T) {
	h := newSched(t)
	h.ev(OpModify, "a.txt")
	h.after(10 * time.Millisecond)
	h.ev(OpCloseWrite, "a.txt")
	h.after(49 * time.Millisecond)
	h.want()
	h.after(time.Millisecond)
	h.want(read("a.txt"))
}

// TestSchedDurable: a committed read makes the path clean with its stat
// and version (Reading, Durable, Clean).
func TestSchedDurable(t *testing.T) {
	h := newSched(t)
	h.ev(OpCreate, "a.txt")
	h.after(150 * time.Millisecond)
	h.want(read("a.txt"))
	st := Stat{Mode: 0o100644, Size: 3, MtimeNs: 10, CtimeNs: 11, Inode: 12}
	h.s.Complete(read("a.txt"), durableResult(st, 9))
	e, ok := h.tab.Lookup("a.txt")
	if !ok || e.State != PathClean || e.Stat != st || e.Version != 9 {
		t.Errorf("after commit: %+v, %v; want clean with the read stat and version 9", e, ok)
	}
	h.after(time.Second)
	h.want()
}

// TestSchedEventDuringRead: a change that comes while the path is read
// makes it dirty again once the read is committed.
func TestSchedEventDuringRead(t *testing.T) {
	h := newSched(t)
	h.ev(OpModify, "a.txt")
	h.after(150 * time.Millisecond)
	h.want(read("a.txt"))
	h.ev(OpModify, "a.txt")
	h.wantState("a.txt", PathReading)
	h.s.Complete(read("a.txt"), durableResult(Stat{Size: 1}, 9))
	h.wantState("a.txt", PathDirty)
	if e, _ := h.tab.Lookup("a.txt"); e.Version != 9 {
		t.Errorf("version = %d, want 9", e.Version)
	}
	h.after(150 * time.Millisecond)
	h.want(read("a.txt"))
}

// TestSchedTornRead: a read whose stat changed is retried after the
// settle delay; after 3 such reads the path is unstable and is read again
// once it has been quiet for 2 s (section 5.2, spec section 8).
func TestSchedTornRead(t *testing.T) {
	h := newSched(t)
	h.ev(OpModify, "a.txt")
	for i := range 3 {
		h.after(150 * time.Millisecond)
		h.want(read("a.txt"))
		h.s.Complete(read("a.txt"), Result{Outcome: OutcomeChanged})
		if i < 2 {
			h.wantState("a.txt", PathDirty)
		}
	}
	h.wantState("a.txt", PathUnstable)
	h.after(time.Second)
	h.want()
	h.ev(OpModify, "a.txt") // resets the quiet period
	h.after(1999 * time.Millisecond)
	h.want()
	h.wantState("a.txt", PathUnstable)
	h.after(time.Millisecond)
	h.want(read("a.txt"))
	h.wantState("a.txt", PathReading)
	// A torn read after that counts from zero again.
	h.s.Complete(read("a.txt"), Result{Outcome: OutcomeChanged})
	h.wantState("a.txt", PathDirty)
}

// TestSchedVanished: a file gone before it could be read gets a missed
// marker with the time of its last event and, since it is absent, a
// tombstone that points back to its last durable version (section 5.2).
func TestSchedVanished(t *testing.T) {
	h := newSched(t)
	h.durable("a.txt", 4)
	h.after(time.Second)
	at := h.clock.now()
	h.ev(OpModify, "a.txt")
	h.after(150 * time.Millisecond)
	h.want(read("a.txt"))
	h.s.Complete(read("a.txt"), Result{Outcome: OutcomeVanished})
	h.want(missed("a.txt", at), tomb("a.txt", 4))
	if _, ok := h.tab.Lookup("a.txt"); ok {
		t.Error("vanished path still in the table")
	}
}

// TestSchedDelete: IN_DELETE handling of section 5.4.
func TestSchedDelete(t *testing.T) {
	t.Run("durable", func(t *testing.T) {
		h := newSched(t)
		h.durable("a.txt", 4)
		h.after(10 * time.Millisecond)
		at := h.clock.now()
		h.ev(OpDelete, "a.txt")
		h.want(tomb("a.txt", 4))
		if _, ok := h.tab.Lookup("a.txt"); ok {
			t.Error("deleted path still in the table")
		}
		// The tombstone has the time its event was received, not when a
		// worker takes it (issue #167).
		if !slices.Equal(h.w.tombAt, []time.Time{at}) {
			t.Errorf("tombstone LastEvent = %v, want %v", h.w.tombAt, at)
		}
	})
	t.Run("dirty, never durable", func(t *testing.T) {
		h := newSched(t)
		h.ev(OpCreate, "a.txt")
		h.after(10 * time.Millisecond)
		at := h.clock.now()
		h.ev(OpModify, "a.txt")
		h.ev(OpDelete, "a.txt")
		h.want(missed("a.txt", at))
		h.after(time.Second)
		h.want()
		if _, ok := h.tab.Lookup("a.txt"); ok {
			t.Error("deleted path still in the table")
		}
	})
	t.Run("dirty with a durable version", func(t *testing.T) {
		h := newSched(t)
		h.durable("a.txt", 4)
		h.ev(OpModify, "a.txt")
		h.ev(OpDelete, "a.txt")
		h.want(missed("a.txt", t0), tomb("a.txt", 4))
	})
	t.Run("while reading", func(t *testing.T) {
		h := newSched(t)
		h.durable("a.txt", 4)
		h.ev(OpModify, "a.txt")
		h.after(150 * time.Millisecond)
		h.want(read("a.txt"))
		h.ev(OpDelete, "a.txt")
		h.want()
		h.s.Complete(read("a.txt"), durableResult(Stat{Size: 2}, 5))
		h.want(tomb("a.txt", 5))
		if _, ok := h.tab.Lookup("a.txt"); ok {
			t.Error("deleted path still in the table")
		}
	})
	t.Run("unknown", func(t *testing.T) {
		h := newSched(t)
		h.ev(OpDelete, "a.txt")
		h.after(time.Second)
		h.want()
	})
}

// TestSchedAttrib: IN_ATTRIB marks a path dirty only if its mode changed.
func TestSchedAttrib(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "a.sh", "echo")
	h.durable("a.sh", 1)
	h.ev(OpAttrib, "a.sh")
	h.wantState("a.sh", PathClean)
	if err := os.Chmod(filepath.Join(h.root, "a.sh"), 0o700); err != nil {
		t.Fatal(err)
	}
	h.ev(OpAttrib, "a.sh")
	h.wantState("a.sh", PathDirty)
	h.after(150 * time.Millisecond)
	h.want(read("a.sh"))
}

// TestSchedAttribDuringRead: a chmod that comes while the path is read,
// after the read's last stat, makes it dirty again once the read is
// committed, even when the new mode is the one of the last durable
// version in the table: the read may store the mode it saw before the
// chmod (spec 1.2, the latest version has the file's mode bits).
func TestSchedAttribDuringRead(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "a.sh", "echo")
	chmod := func(perm os.FileMode) {
		t.Helper()
		if err := os.Chmod(filepath.Join(h.root, "a.sh"), perm); err != nil {
			t.Fatal(err)
		}
	}
	chmod(0o644)
	h.durable("a.sh", 1)
	chmod(0o700)
	h.ev(OpAttrib, "a.sh")
	h.after(150 * time.Millisecond)
	h.want(read("a.sh"))
	seen := diskStat(t, h.root, "a.sh") // the read's stat: mode 700
	chmod(0o644)                        // back to the table's mode
	h.ev(OpAttrib, "a.sh")
	h.s.Complete(read("a.sh"), durableResult(seen, 2))
	h.wantState("a.sh", PathDirty)
	h.after(150 * time.Millisecond)
	h.want(read("a.sh"))
}

// TestSchedExcluded: the scheduler applies the scope to every event.
func TestSchedExcluded(t *testing.T) {
	h := newSched(t, "*.log")
	for _, p := range []string{"build.log", ".env", "node_modules/x/index.js"} {
		h.ev(OpCreate, p)
		h.ev(OpModify, p)
	}
	h.after(time.Second)
	h.want()
	if n := h.tab.Len(); n != 0 {
		t.Errorf("table holds %d entries for excluded paths", n)
	}
}

// TestSchedPriority: work is offered in the priority order of
// architecture section 3.1: pending deletions first (nothing to read),
// then scans, then live changes, then the ingest classes of section 5.3.
// Work the worker refuses stays queued.
func TestSchedPriority(t *testing.T) {
	h := newSched(t)
	h.w.room = 0
	h.s.Ingest("clean.go", IngestClean, Stat{Size: 1})
	h.s.Ingest("modified.go", IngestModified, Stat{Size: 1})
	h.s.Ingest("untracked.go", IngestUntracked, Stat{Size: 1})
	h.ev(OpModify, "live.go")
	h.durable("gone.go", 3)
	h.ev(OpDelete, "gone.go")
	h.move(OpCreate, "newdir", true, 0)
	h.after(150 * time.Millisecond)
	h.want()
	h.w.room = 3
	h.s.Advance()
	h.want(tomb("gone.go", 3), scanOf("newdir"), read("live.go"))
	h.w.room = -1
	h.s.Advance()
	h.want(read("untracked.go"), read("modified.go"), read("clean.go"))
}

// TestSchedIngestPaused: ingest is low-priority work and pauses while
// the live queue holds more than the low bound of section 5.5 (10k paths
// or 256 MiB of pending bytes).
func TestSchedIngestPaused(t *testing.T) {
	t.Run("paths", func(t *testing.T) {
		h := newSched(t)
		h.s.lowPaths = 4
		for i := range 5 {
			h.ev(OpModify, fmt.Sprintf("f%d", i))
		}
		h.s.Ingest("ingest.go", IngestUntracked, Stat{Size: 1})
		h.s.Advance()
		h.want()
		h.after(150 * time.Millisecond)
		h.want(read("f0"), read("f1"), read("f2"), read("f3"), read("f4"), read("ingest.go"))
	})
	t.Run("bytes", func(t *testing.T) {
		h := newSched(t)
		h.s.maxBytes = 100
		set(t, h.tab, "big.bin", Entry{Stat: Stat{Size: 200}, Version: 1, State: PathClean})
		h.ev(OpModify, "big.bin")
		h.s.Ingest("ingest.go", IngestUntracked, Stat{Size: 1})
		h.s.Advance()
		h.want()
		h.after(150 * time.Millisecond)
		h.want(read("big.bin"), read("ingest.go"))
	})
}

// TestSchedHoldIngest: while the ingest is held (the memory ceiling of
// T1.5.4), no ingest read is offered and live reads still are; the
// release offers the held reads at once, without another event or tick.
func TestSchedHoldIngest(t *testing.T) {
	h := newSched(t)
	h.s.HoldIngest(true)
	h.s.Ingest("ingest.go", IngestUntracked, Stat{Size: 1})
	h.ev(OpModify, "live.go")
	h.after(150 * time.Millisecond)
	h.want(read("live.go"))
	h.after(time.Second)
	h.want()
	if d, ok := h.s.NextDeadline(); ok && !d.After(h.clock.now().Add(retryDelay)) {
		t.Errorf("NextDeadline %v while the ingest is held: the held read is retried every %v", d.Sub(h.clock.now()), retryDelay)
	}
	h.s.HoldIngest(false)
	h.want(read("ingest.go"))
}

// TestSchedBackpressure: above the high bound (50k paths) the folders
// with the most pending paths switch to scan mode until the queue is
// back at the low bound; their events no longer queue reads but deletes
// still make tombstones; the scan of each is offered once the queue is
// at the low bound, events queue reads again from then on, and the
// folder leaves scan mode when the scan succeeds (spec 5).
func TestSchedBackpressure(t *testing.T) {
	h := newSched(t)
	h.s.lowPaths, h.s.highPaths = 4, 8
	h.w.room = 0
	h.durable("hot/kept.go", 2)
	for i := range 6 {
		h.ev(OpModify, fmt.Sprintf("hot/f%d", i))
	}
	h.ev(OpModify, "warm/a")
	h.ev(OpModify, "warm/b")
	if got := h.s.BackpressureDirs(); len(got) != 0 {
		t.Errorf("BackpressureDirs at 8 paths = %q, want none", got)
	}
	h.ev(OpModify, "r") // 9 > 8
	if got := h.s.BackpressureDirs(); !slices.Equal(got, []string{"hot"}) {
		t.Errorf("BackpressureDirs = %q, want [hot]", got)
	}
	for i := range 6 {
		if st := h.state(fmt.Sprintf("hot/f%d", i)); st == PathDirty {
			t.Errorf("hot/f%d still dirty in scan mode", i)
		}
	}
	h.ev(OpModify, "hot/f0")
	h.ev(OpCreate, "hot/sub/new")
	h.wantState("hot/sub/new", 0)
	h.ev(OpDelete, "hot/kept.go")

	h.w.room = -1
	h.s.Advance()
	h.want(tomb("hot/kept.go", 2), modeScan("hot", 1))
	if got := h.s.BackpressureDirs(); !slices.Equal(got, []string{"hot"}) {
		t.Errorf("BackpressureDirs while the scan runs = %q, want [hot]", got)
	}
	h.ev(OpModify, "hot/f0") // recorded while the scan runs
	h.after(150 * time.Millisecond)
	h.want(read("hot/f0"), read("r"), read("warm/a"), read("warm/b"))
	h.s.Scanned(modeScan("hot", 1), ScanResult{}, nil)
	if got := h.s.BackpressureDirs(); len(got) != 0 {
		t.Errorf("BackpressureDirs after the scan succeeded = %q, want none", got)
	}
}

// TestSchedBackpressureScanWaits: the scan of a folder in scan mode
// waits until the live queue is back at the low bound.
func TestSchedBackpressureScanWaits(t *testing.T) {
	h := newSched(t)
	h.s.lowPaths, h.s.highPaths = 1, 4
	h.w.room = 0
	for i := range 3 {
		h.ev(OpModify, fmt.Sprintf("hot/f%d", i))
	}
	h.ev(OpModify, "a/x")
	h.ev(OpModify, "b/y") // 5 > 4: hot (2 left), then a (1 left)
	if got := h.s.BackpressureDirs(); !slices.Equal(got, []string{"a", "hot"}) {
		t.Errorf("BackpressureDirs = %q, want [a hot]", got)
	}
	h.ev(OpModify, "c/z") // 2 > 1: scans wait
	h.w.room = -1
	h.s.Advance()
	h.want()
	h.after(150 * time.Millisecond)
	h.want(read("b/y"), read("c/z"), modeScan("hot", 1), modeScan("a", 2))
}

// hotFolder puts the folder hot in scan mode: 5 pending paths in it are
// above the high bound of 4, and dropping them brings the queue to the
// low bound of 2. The worker takes nothing yet.
func hotFolder(t *testing.T) *sched {
	t.Helper()
	h := newSched(t)
	h.s.lowPaths, h.s.highPaths = 2, 4
	h.w.room = 0
	for i := range 5 {
		h.ev(OpModify, fmt.Sprintf("hot/f%d", i))
	}
	h.wantModeDirs("hot")
	h.w.room = -1
	return h
}

// scanningHot is hotFolder with the first scan of hot offered.
func scanningHot(t *testing.T) *sched {
	t.Helper()
	h := hotFolder(t)
	h.s.Advance()
	h.want(modeScan("hot", 1))
	return h
}

func (h *sched) wantModeDirs(dirs ...string) {
	h.t.Helper()
	if got := h.s.BackpressureDirs(); !slices.Equal(got, dirs) {
		h.t.Errorf("BackpressureDirs = %q, want %q", got, dirs)
	}
}

// wantDeadline checks that NextDeadline is d from now.
func (h *sched) wantDeadline(d time.Duration) {
	h.t.Helper()
	got, ok := h.s.NextDeadline()
	if want := h.clock.now().Add(d); !ok || !got.Equal(want) {
		h.t.Errorf("NextDeadline = %v (%v), want now + %v", got.Sub(h.clock.now()), ok, d)
	}
}

var errScan = errors.New("scan failed")

// TestSchedScanModeSuccess: a folder leaves scan mode only when its own
// scan reports a whole subtree without an error; a scan of the same
// folder that is not the scan-mode scan does not count.
func TestSchedScanModeSuccess(t *testing.T) {
	h := scanningHot(t)
	h.wantModeDirs("hot")
	h.s.Scanned(scanOf("."), ScanResult{}, nil)
	h.s.Scanned(scanOf("hot"), ScanResult{}, nil)
	h.wantModeDirs("hot")
	h.s.Scanned(modeScan("hot", 1), ScanResult{}, nil)
	h.wantModeDirs()
	h.after(time.Hour)
	h.want()
}

// TestSchedScanModeRetry: a failed scan keeps the folder in scan mode and
// is retried after 1 s, doubling up to 30 s, until a scan succeeds.
func TestSchedScanModeRetry(t *testing.T) {
	h := scanningHot(t)
	for i, d := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		id := int64(i + 1)
		h.s.Scanned(modeScan("hot", id), ScanResult{}, errScan)
		h.wantModeDirs("hot")
		h.wantDeadline(d * time.Second)
		h.after(d*time.Second - time.Millisecond)
		h.want()
		h.after(time.Millisecond)
		h.want(modeScan("hot", id+1))
	}
	h.s.Scanned(modeScan("hot", 8), ScanResult{}, nil)
	h.wantModeDirs()
}

// TestSchedScanModePartial: a subfolder the scan could not read stays in
// scan mode with its own retried scan; the folder itself leaves. A scan
// that could not read the folder itself, or the directory above it,
// failed.
func TestSchedScanModePartial(t *testing.T) {
	t.Run("below", func(t *testing.T) {
		h := scanningHot(t)
		h.s.Scanned(modeScan("hot", 1), ScanResult{Unreadable: []string{"hot/locked"}}, nil)
		h.wantModeDirs("hot/locked")
		h.ev(OpModify, "hot/a")
		h.after(150 * time.Millisecond)
		h.want(read("hot/a"))
		h.wantDeadline(850 * time.Millisecond)
		h.after(850 * time.Millisecond)
		h.want(modeScan("hot/locked", 2))
		h.s.Scanned(modeScan("hot/locked", 2), ScanResult{Unreadable: []string{"hot/locked"}}, nil)
		h.wantModeDirs("hot/locked")
		h.after(2 * time.Second)
		h.want(modeScan("hot/locked", 3))
		h.s.Scanned(modeScan("hot/locked", 3), ScanResult{}, nil)
		h.wantModeDirs()
	})
	for _, u := range []string{"hot", "."} {
		t.Run("at "+u, func(t *testing.T) {
			h := scanningHot(t)
			h.s.Scanned(modeScan("hot", 1), ScanResult{Unreadable: []string{u}}, nil)
			h.wantModeDirs("hot")
			h.after(time.Second)
			h.want(modeScan("hot", 2))
		})
	}
}

// TestSchedScanModeRefused: a scan the worker refused is offered again
// within 10 ms, and the folder stays in scan mode meanwhile.
func TestSchedScanModeRefused(t *testing.T) {
	h := hotFolder(t)
	h.w.room = 0
	h.s.Advance()
	h.want()
	h.wantModeDirs("hot")
	h.wantDeadline(retryDelay)
	h.w.room = -1
	h.after(retryDelay)
	h.want(modeScan("hot", 1))
	h.wantModeDirs("hot")
}

// TestSchedScanModeSlow is the regression test of issue #62 item 1: the
// scan of a folder in scan mode is offered again only after the one out
// reported, however long it takes, so the folder is walked once at a
// time. Its late result still counts.
func TestSchedScanModeSlow(t *testing.T) {
	h := scanningHot(t)
	if d, ok := h.s.NextDeadline(); ok {
		t.Errorf("NextDeadline while the scan runs = now + %v, want none", d.Sub(h.clock.now()))
	}
	for range 4 {
		h.after(time.Minute)
		h.want()
	}
	h.wantModeDirs("hot")
	h.s.Scanned(modeScan("hot", 1), ScanResult{}, nil)
	h.wantModeDirs()
	h.after(time.Hour)
	h.want()
}

// TestSchedScanModeSlowChosenAgain: a folder chosen again while its scan
// runs gets its next scan once that scan reported, not at once beside it.
func TestSchedScanModeSlowChosenAgain(t *testing.T) {
	h := scanningHot(t)
	h.w.room = 0
	for i := range 5 {
		h.ev(OpModify, fmt.Sprintf("hot/g%d", i))
	}
	h.w.room = -1
	h.s.Advance()
	h.after(time.Hour)
	h.want()
	h.s.Scanned(modeScan("hot", 1), ScanResult{}, nil)
	h.want(modeScan("hot", 2))
	h.wantModeDirs("hot")
	h.s.Scanned(modeScan("hot", 2), ScanResult{}, nil)
	h.wantModeDirs()
}

// TestSchedScanModeEventsKept: once the scan of a folder is offered, its
// events queue reads again, while it stays in scan mode.
func TestSchedScanModeEventsKept(t *testing.T) {
	h := scanningHot(t)
	h.ev(OpModify, "hot/f0")
	h.ev(OpCreate, "hot/sub/new")
	h.after(150 * time.Millisecond)
	h.want(read("hot/f0"), read("hot/sub/new"))
	h.wantModeDirs("hot")
}

// TestSchedScanModeHighAgain: a folder whose events push the queue above
// the high bound again while its scan runs loses its reads again, and
// only a scan offered after that ends scan mode.
func TestSchedScanModeHighAgain(t *testing.T) {
	h := scanningHot(t)
	h.w.room = 0
	for i := range 5 {
		h.ev(OpModify, fmt.Sprintf("hot/g%d", i))
	}
	h.wantModeDirs("hot")
	for i := range 5 {
		if st := h.state(fmt.Sprintf("hot/g%d", i)); st == PathDirty {
			t.Errorf("hot/g%d still dirty after hot lost its reads again", i)
		}
	}
	h.s.Scanned(modeScan("hot", 1), ScanResult{}, nil)
	h.wantModeDirs("hot")
	h.w.room = -1
	h.s.Advance()
	h.want(modeScan("hot", 2))
	h.s.Scanned(modeScan("hot", 2), ScanResult{}, nil)
	h.wantModeDirs()
}

// TestSchedScanModeCandidates: the candidates of a scan do not count
// toward the high bound, so a scan that finds more changes than the bound
// does not put its folder back in scan mode, which would repeat forever.
func TestSchedScanModeCandidates(t *testing.T) {
	h := scanningHot(t)
	var res ScanResult
	var want []Work
	for i := range 6 {
		p := fmt.Sprintf("hot/c%d", i)
		put(t, h.root, p, "new")
		res.Changes = append(res.Changes, Change{Kind: ChangeCreated, Path: p, Stat: diskStat(t, h.root, p)})
		want = append(want, reconcile(p))
	}
	h.s.Scanned(modeScan("hot", 1), res, nil)
	h.wantModeDirs()
	h.want(want...)
}

// TestSchedScanModeQueueDrained: a folder does not leave scan mode
// because the queue drained: its scan goes out once the queue is at the
// low bound, and the folder stays until the scan reports.
func TestSchedScanModeQueueDrained(t *testing.T) {
	h := hotFolder(t)
	h.w.room = 0
	for _, p := range []string{"a/1", "a/2", "a/3"} {
		h.ev(OpModify, p) // 3 > 2: the scan waits
	}
	h.w.room = -1
	h.s.Advance()
	h.want()
	h.after(150 * time.Millisecond)
	h.want(read("a/1"), read("a/2"), read("a/3"), modeScan("hot", 1))
	for i, p := range []string{"a/1", "a/2", "a/3"} {
		h.s.Complete(read(p), durableResult(Stat{}, int64(i+1)))
	}
	h.wantModeDirs("hot")
	h.after(time.Hour)
	h.want()
	h.wantModeDirs("hot")
}

// TestSchedScanModeClose: Close returns the folders still in scan mode,
// whose scans are not finished; afterwards nothing is offered and a late
// result changes nothing, so restart reconciliation covers them.
func TestSchedScanModeClose(t *testing.T) {
	h := scanningHot(t)
	if got := h.s.Close(); !slices.Equal(got, []string{"hot"}) {
		t.Errorf("Close = %q, want [hot]", got)
	}
	h.s.Scanned(modeScan("hot", 1), ScanResult{}, nil)
	h.wantModeDirs("hot")
	h.ev(OpModify, "x")
	h.after(time.Hour)
	h.want()
	if _, ok := h.s.NextDeadline(); ok {
		t.Error("NextDeadline after Close is set")
	}
}

// TestSchedCloseNotes is the regression test of issue #62 item 2: Close
// stops reads and scans but not the tombstones, renames and missed
// markers, which read nothing: those queued at Close, those a Complete
// makes after it and those of a rename half still waiting for its pair
// are offered, so the write path stores them before the daemon exits.
// NextDeadline asks for Advance while any of them waits.
func TestSchedCloseNotes(t *testing.T) {
	t.Run("queued", func(t *testing.T) {
		h := newSched(t)
		h.durable("a.txt", 1)
		h.w.room = 0
		h.ev(OpModify, "a.txt")
		h.ev(OpDelete, "a.txt")
		if got := h.s.Close(); len(got) != 0 {
			t.Errorf("Close = %q, want none", got)
		}
		h.wantDeadline(retryDelay)
		h.w.room = -1
		h.after(retryDelay)
		h.want(missed("a.txt", t0), tomb("a.txt", 1))
		if _, ok := h.s.NextDeadline(); ok {
			t.Error("NextDeadline after every note went out is set")
		}
	})
	t.Run("complete after close", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "a.txt", "a")
		h.durable("a.txt", 1)
		h.ev(OpModify, "a.txt")
		h.after(150 * time.Millisecond)
		h.want(read("a.txt"))
		readStat := diskStat(t, h.root, "a.txt")
		h.clock.add(time.Second)
		at := h.clock.now()
		h.ev(OpModify, "a.txt")
		h.rm("a.txt")
		h.s.Close()
		h.want()
		h.s.Complete(read("a.txt"), durableResult(readStat, 2))
		h.want(missed("a.txt", at), tomb("a.txt", 2))
	})
	t.Run("rename after close", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "a", "a")
		h.durable("a", 1)
		h.mv("a", "b", 1)
		h.want(renamed("a", "b", 1))
		h.rm("b")
		h.want()
		h.s.Close()
		h.s.Complete(renamed("a", "b", 1), durableResult(Stat{}, 2))
		h.want(tomb("a", 1), tomb("b", 2))
	})
	t.Run("half at close", func(t *testing.T) {
		h := newSched(t)
		h.durable("a.txt", 1)
		h.ev(OpModify, "a.txt")
		h.move(OpMovedFrom, "a.txt", false, 1)
		h.want()
		h.s.Close()
		h.want(missed("a.txt", t0), tomb("a.txt", 1))
		h.after(time.Hour)
		h.want()
	})
}

// TestSchedScanFailed is the regression test of issue #62 item 3: a scan
// that is not a scan-mode scan (after an overflow, a directory create, a
// directory delete or a directory move) and fails puts its folder in
// scan mode, so its gap stays open, and the scan is retried after 1 s,
// doubling, until one succeeds. Events there still queue reads.
func TestSchedScanFailed(t *testing.T) {
	for _, tc := range []struct {
		name, dir string
		start     func(h *sched)
	}{
		{"overflow", ".", func(h *sched) { h.s.Event(Event{Op: OpOverflow}) }},
		{"dir create", "d", func(h *sched) { h.move(OpCreate, "d", true, 0) }},
		{"dir delete", "gone", func(h *sched) {
			h.move(OpDelete, "gone", true, 0)
			h.after(deleteGrace)
		}},
		{"dir move", "to", func(h *sched) {
			h.move(OpMovedFrom, "from", true, 1)
			h.move(OpMovedTo, "to", true, 1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSched(t)
			tc.start(h)
			h.want(scanOf(tc.dir))
			h.s.Scanned(scanOf(tc.dir), ScanResult{}, errScan)
			h.wantModeDirs(tc.dir)
			h.wantDeadline(time.Second)
			x := path.Join(tc.dir, "x")
			h.ev(OpModify, x)
			h.after(150 * time.Millisecond)
			h.want(read(x))
			h.after(850 * time.Millisecond)
			h.want(modeScan(tc.dir, 1))
			h.s.Scanned(modeScan(tc.dir, 1), ScanResult{}, errScan)
			h.after(2*time.Second - time.Millisecond)
			h.want()
			h.after(time.Millisecond)
			h.want(modeScan(tc.dir, 2))
			h.wantModeDirs(tc.dir)
			h.s.Scanned(modeScan(tc.dir, 2), ScanResult{}, nil)
			h.wantModeDirs()
		})
	}
}

// TestSchedScanFailedPartial: a scan that is not a scan-mode scan and
// could not read a directory below its folder puts that directory in scan
// mode; one that could not read the folder itself, or a directory above
// it, failed as a whole.
func TestSchedScanFailedPartial(t *testing.T) {
	t.Run("below", func(t *testing.T) {
		h := newSched(t)
		h.s.Event(Event{Op: OpOverflow})
		h.want(scanOf("."))
		h.s.Scanned(scanOf("."), ScanResult{Unreadable: []string{"a/locked"}}, nil)
		h.wantModeDirs("a/locked")
		h.after(time.Second)
		h.want(modeScan("a/locked", 1))
		h.s.Scanned(modeScan("a/locked", 1), ScanResult{}, nil)
		h.wantModeDirs()
	})
	for _, u := range []string{"d", "."} {
		t.Run("at "+u, func(t *testing.T) {
			h := newSched(t)
			h.move(OpCreate, "d", true, 0)
			h.want(scanOf("d"))
			h.s.Scanned(scanOf("d"), ScanResult{Unreadable: []string{u}}, nil)
			h.wantModeDirs("d")
			h.after(time.Second)
			h.want(modeScan("d", 1))
		})
	}
}

// TestSchedScanFailedInScanMode: a scan that misses the changes of a
// folder already in scan mode (here an overflow scan that could not read
// it) makes the scans of the folder offered so far count no more: they
// may have walked before the changes the overflow lost.
func TestSchedScanFailedInScanMode(t *testing.T) {
	h := scanningHot(t)
	h.s.Event(Event{Op: OpOverflow})
	h.want(scanOf("."))
	h.s.Scanned(scanOf("."), ScanResult{Unreadable: []string{"hot"}}, nil)
	h.s.Scanned(modeScan("hot", 1), ScanResult{}, nil)
	h.wantModeDirs("hot")
	h.after(time.Second)
	h.want(modeScan("hot", 2))
	h.s.Scanned(modeScan("hot", 2), ScanResult{}, nil)
	h.wantModeDirs()
}

// TestSchedRename: IN_MOVED_FROM and IN_MOVED_TO with the same cookie
// within 100 ms are one rename: the new path gets a version with the
// same object, nothing is read (P1-FR-16), in either order; the old path
// gets its tombstone once the rename is stored.
func TestSchedRename(t *testing.T) {
	for _, toFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("to first %v", toFirst), func(t *testing.T) {
			h := newSched(t)
			put(t, h.root, "a.txt", "content")
			h.durable("a.txt", 7)
			if err := os.Rename(filepath.Join(h.root, "a.txt"), filepath.Join(h.root, "b.txt")); err != nil {
				t.Fatal(err)
			}
			if toFirst {
				h.move(OpMovedTo, "b.txt", false, 5)
				h.after(99 * time.Millisecond)
				h.want()
				h.move(OpMovedFrom, "a.txt", false, 5)
			} else {
				h.move(OpMovedFrom, "a.txt", false, 5)
				h.after(99 * time.Millisecond)
				h.want()
				h.move(OpMovedTo, "b.txt", false, 5)
			}
			h.want(renamed("a.txt", "b.txt", 7))
			if _, ok := h.tab.Lookup("a.txt"); ok {
				t.Error("old path still in the table")
			}
			e, _ := h.tab.Lookup("b.txt")
			if e.State != PathClean || e.Stat != diskStat(t, h.root, "b.txt") {
				t.Errorf("new path: %+v, want clean with the stat on disk", e)
			}
			h.s.Complete(renamed("a.txt", "b.txt", 7), durableResult(Stat{}, 8))
			if e, _ := h.tab.Lookup("b.txt"); e.Version != 8 {
				t.Errorf("version of the new path = %d, want 8", e.Version)
			}
			h.after(time.Second)
			h.want(tomb("a.txt", 7)) // the old path's, once the rename is stored
		})
	}
}

// TestSchedRenameUnpaired: a moved-from without its pair is a delete, a
// moved-to without its pair a create, after the 100 ms window; a pair
// that comes later is not one.
func TestSchedRenameUnpaired(t *testing.T) {
	t.Run("from", func(t *testing.T) {
		h := newSched(t)
		h.durable("a.txt", 7)
		h.move(OpMovedFrom, "a.txt", false, 9)
		h.after(99 * time.Millisecond)
		h.want()
		h.after(time.Millisecond)
		h.want(tomb("a.txt", 7))
		h.move(OpMovedTo, "b.txt", false, 9)
		h.after(150 * time.Millisecond)
		h.want(read("b.txt"))
	})
	t.Run("to", func(t *testing.T) {
		h := newSched(t)
		h.move(OpMovedTo, "b.txt", false, 9)
		h.after(100 * time.Millisecond)
		h.want()
		h.wantState("b.txt", PathDirty)
		h.after(50 * time.Millisecond)
		h.want(read("b.txt"))
	})
}

// TestSchedMoveOutThenNew is the regression test of the move-out then
// create race found by the T1.2.10 model test: a file renamed out of the
// workspace (an IN_MOVED_FROM with no pair), then a new file at its path
// within the 100 ms pairing window. The note of the old file (its
// tombstone, or the missed marker of its change that was never read) is
// offered before the work that stores the new file, so the new file is
// the latest version of the path, and the note is not dropped (P1-FR-15).
// The new file comes by a write (IN_CLOSE_WRITE, read 50 ms later), a
// symlink that a barrier reads at once, a rename inside the workspace,
// a rename from outside that a scan finds, or a scan alone with no event;
// or the old file's folder was moved out and a new one made, a file was
// renamed into the new folder, or a folder renamed onto the old file's
// folder.
func TestSchedMoveOutThenNew(t *testing.T) {
	type way struct {
		name, at string // at is the path of the new file
		dir      bool   // the folder of the old file moved out
		make     func(h *sched) Work
	}
	ways := []way{
		{"write", "b", false, func(h *sched) Work {
			put(h.t, h.root, "b", "new")
			h.ev(OpCreate, "b")
			h.ev(OpModify, "b")
			h.ev(OpCloseWrite, "b")
			return read("b")
		}},
		{"symlink", "b", false, func(h *sched) Work {
			if err := os.Symlink("target", filepath.Join(h.root, "b")); err != nil {
				h.t.Fatal(err)
			}
			h.ev(OpCreate, "b")
			h.begin()
			return read("b")
		}},
		{"rename onto", "b", false, func(h *sched) Work {
			put(h.t, h.root, "c", "new")
			h.durable("c", 5)
			h.mv("c", "b", 2)
			return renamed("c", "b", 5)
		}},
		{"move in", "b", false, func(h *sched) Work {
			src := filepath.Join(h.t.TempDir(), "in")
			if err := os.WriteFile(src, []byte("new"), 0o600); err != nil {
				h.t.Fatal(err)
			}
			if err := os.Rename(src, filepath.Join(h.root, "b")); err != nil {
				h.t.Fatal(err)
			}
			h.move(OpMovedTo, "b", false, 3)
			res, err := Scan(h.root, scopeFor(h.t, h.root), ".", h.tab)
			if err != nil {
				h.t.Fatal(err)
			}
			h.s.Scanned(scanOf("."), res, nil)
			return reconcile("b")
		}},
		{"scan only", "b", false, func(h *sched) Work {
			// A file a scan finds with no event of its own: only the
			// pump's wait for the half orders it.
			put(h.t, h.root, "b", "new")
			res, err := Scan(h.root, scopeFor(h.t, h.root), ".", h.tab)
			if err != nil {
				h.t.Fatal(err)
			}
			h.s.Scanned(scanOf("."), res, nil)
			return reconcile("b")
		}},
		{"rename into new folder", "d/b", true, func(h *sched) Work {
			// The folder's own IN_CREATE is left out, so the rename onto
			// d/b, below the folder half, is what ends it.
			if err := os.Mkdir(filepath.Join(h.root, "d"), 0o700); err != nil {
				h.t.Fatal(err)
			}
			put(h.t, h.root, "c", "new")
			h.durable("c", 5)
			h.mv("c", "d/b", 2)
			return renamed("c", "d/b", 5)
		}},
		{"folder onto folder", "d/b", false, func(h *sched) Work {
			// e replaces the empty folder d: a folder moved-to above the
			// file half of d/b ends it.
			put(h.t, h.root, "e/b", "new")
			h.durable("e/b", 5)
			if err := unix.Rename(filepath.Join(h.root, "e"), filepath.Join(h.root, "d")); err != nil {
				h.t.Fatal(err)
			}
			h.move(OpMovedFrom, "e", true, 2)
			h.move(OpMovedTo, "d", true, 2)
			return renamed("e/b", "d/b", 5)
		}},
		{"folder", "d/b", true, func(h *sched) Work {
			put(h.t, h.root, "d/b", "new")
			h.move(OpCreate, "d", true, 0)
			h.ev(OpCreate, "d/b")
			h.ev(OpModify, "d/b")
			h.ev(OpCloseWrite, "d/b")
			return read("d/b")
		}},
	}
	for _, wy := range ways {
		for _, wasRead := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s read %v", wy.name, wasRead), func(t *testing.T) {
				h := newSched(t)
				put(t, h.root, wy.at, "old")
				var old Work
				if wasRead {
					h.durable(wy.at, 1)
					old = tomb(wy.at, 1)
				} else {
					h.ev(OpCreate, wy.at)
					old = missed(wy.at, t0)
				}
				gone, out := wy.at, filepath.Join(t.TempDir(), "out")
				if wy.dir {
					gone = path.Dir(wy.at)
				}
				if err := os.Rename(filepath.Join(h.root, gone), out); err != nil {
					t.Fatal(err)
				}
				h.move(OpMovedFrom, gone, wy.dir, 1)
				h.clock.add(10 * time.Millisecond)
				h.want()
				nw := wy.make(h)
				h.after(50 * time.Millisecond)
				h.after(time.Second)
				// A read of the new file may or may not be reconcile work.
				i, j := slices.Index(h.w.got, old), slices.IndexFunc(h.w.got, func(w Work) bool {
					w.Reconcile = nw.Reconcile
					return w == nw
				})
				if i < 0 || j < 0 || i > j {
					t.Errorf("offered:\n%s\nwant %+v before %+v", workList(h.w.got), old, nw)
				}
				h.w.got = nil
			})
		}
	}
}

// TestSchedMoveOutCreate: an IN_CREATE at a path that a moved-from half
// holds ends the half at once as unpaired, as no pair comes after it (the
// create needs the folder lock the rename held when it queued its
// IN_MOVED_TO). So the new file is read at its settle delay, not held for
// the 100 ms window, and every note of the old file comes first.
func TestSchedMoveOutCreate(t *testing.T) {
	out := func(h *sched, p string, cookie uint32) {
		h.t.Helper()
		if err := os.Rename(filepath.Join(h.root, p), filepath.Join(h.t.TempDir(), "out")); err != nil {
			h.t.Fatal(err)
		}
		h.move(OpMovedFrom, p, false, cookie)
	}
	save := func(h *sched, p string) {
		h.t.Helper()
		put(h.t, h.root, p, "new")
		h.ev(OpCreate, p)
		h.ev(OpModify, p)
		h.ev(OpCloseWrite, p)
	}
	t.Run("moved out again every 80 ms", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "b", "old")
		h.durable("b", 1)
		// Every new file is read and stored before it is moved out in
		// turn: each round's tombstone names the version stored in the
		// round before, and comes before the read of the next file.
		for i := range int64(4) {
			out(h, "b", uint32(i+1))
			save(h, "b")
			h.after(80 * time.Millisecond)
			h.want(tomb("b", i+1), read("b"))
			h.s.Complete(read("b"), durableResult(diskStat(t, h.root, "b"), i+2))
			h.want()
		}
	})
	t.Run("barrier after a save through a backup folder", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "b", "old")
		h.durable("b", 1)
		out(h, "b", 1)
		save(h, "b")
		h.begin()
		h.want(tomb("b", 1), read("b"))
	})
	t.Run("new file deleted in the window", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "b", "old")
		h.durable("b", 1)
		out(h, "b", 1)
		h.clock.add(5 * time.Millisecond)
		at := h.clock.now()
		save(h, "b")
		h.rm("b")
		h.after(time.Second)
		h.want(tomb("b", 1), missed("b", at))
	})
	t.Run("folder made again", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "d/b", "old")
		h.durable("d/b", 1)
		if err := os.Rename(filepath.Join(h.root, "d"), filepath.Join(t.TempDir(), "out")); err != nil {
			t.Fatal(err)
		}
		h.move(OpMovedFrom, "d", true, 1)
		if err := os.Mkdir(filepath.Join(h.root, "d"), 0o700); err != nil {
			t.Fatal(err)
		}
		h.move(OpCreate, "d", true, 0)
		h.want(tomb("d/b", 1), scanOf("d"))
	})
}

// TestSchedMoveInThenGone is the regression test of the move-in then
// rename over loss found by the T1.2.10 model test (P1-FR-15): a file
// moved into the workspace from outside it, or from an excluded folder
// that has no watch (an IN_MOVED_TO with no pair), whose file is renamed
// over, moved in over, deleted or moved away within its pairing window,
// so before it is read. Its content was never read: it gets a missed
// marker before the work of the file that takes its place, and a barrier
// that began after the move-in hears of the loss. A file moved on inside
// the workspace is read at its new name, with no marker.
func TestSchedMoveInThenGone(t *testing.T) {
	type from struct {
		name string
		src  func(h *sched) string // where the file comes from, on disk
	}
	// An excluded folder has no watch, so its moved-from does not come.
	froms := []from{
		{name: "outside", src: func(h *sched) string { return filepath.Join(h.t.TempDir(), "c") }},
		{name: "excluded folder", src: func(h *sched) string { return filepath.Join(h.root, "node_modules", "c") }},
	}
	// in moves a new file to c from f, and returns the time of its event.
	in := func(h *sched, f from) time.Time {
		h.t.Helper()
		src := f.src(h)
		if err := os.MkdirAll(filepath.Dir(src), 0o700); err != nil {
			h.t.Fatal(err)
		}
		if err := os.WriteFile(src, []byte("first"), 0o600); err != nil {
			h.t.Fatal(err)
		}
		if err := os.Rename(src, filepath.Join(h.root, "c")); err != nil {
			h.t.Fatal(err)
		}
		h.clock.add(5 * time.Millisecond)
		h.move(OpMovedTo, "c", false, 1)
		return h.clock.now()
	}
	// fromOutside moves another new file from outside to p.
	fromOutside := func(h *sched, p string, cookie uint32) {
		h.t.Helper()
		src := filepath.Join(h.t.TempDir(), "x")
		put(h.t, filepath.Dir(src), "x", "other")
		if err := os.Rename(src, filepath.Join(h.root, p)); err != nil {
			h.t.Fatal(err)
		}
		h.move(OpMovedTo, p, false, cookie)
	}
	// toOutside moves p out of the workspace.
	toOutside := func(h *sched, p string, cookie uint32) {
		h.t.Helper()
		if err := os.Rename(filepath.Join(h.root, p), filepath.Join(h.t.TempDir(), "out")); err != nil {
			h.t.Fatal(err)
		}
		h.move(OpMovedFrom, p, false, cookie)
	}
	create := func(h *sched, p string) {
		h.t.Helper()
		put(h.t, h.root, p, "new")
		h.ev(OpCreate, p)
		h.ev(OpCloseWrite, p)
	}
	for _, f := range froms {
		t.Run(f.name+", renamed over", func(t *testing.T) {
			h := newSched(t, "node_modules")
			put(t, h.root, "a", "second")
			h.durable("a", 1)
			at := in(h, f)
			mark := h.begin()
			h.mv("a", "c", 2)
			h.want(missed("c", at), renamed("a", "c", 1))
			h.wantLost(mark, true)
			h.after(time.Second)
			h.want()
		})
		t.Run(f.name+", new file renamed over", func(t *testing.T) {
			h := newSched(t, "node_modules")
			create(h, "a.tmp")
			at := in(h, f)
			h.mv("a.tmp", "c", 2)
			h.want(missed("c", at))
			h.after(time.Second)
			h.want(read("c"))
		})
		t.Run(f.name+", moved in over again", func(t *testing.T) {
			h := newSched(t, "node_modules")
			at := in(h, f)
			mark := h.begin()
			fromOutside(h, "c", 2)
			h.want(missed("c", at))
			h.wantLost(mark, true)
			h.after(time.Second)
			h.want(read("c"))
		})
		t.Run(f.name+", deleted and made again", func(t *testing.T) {
			h := newSched(t, "node_modules")
			at := in(h, f)
			mark := h.begin()
			h.rm("c")
			create(h, "c")
			h.after(time.Second)
			h.want(missed("c", at), read("c"))
			h.wantLost(mark, true)
		})
		t.Run(f.name+", moved out and made again", func(t *testing.T) {
			h := newSched(t, "node_modules")
			at := in(h, f)
			mark := h.begin()
			toOutside(h, "c", 2)
			create(h, "c")
			h.after(time.Second)
			h.want(missed("c", at), read("c"))
			h.wantLost(mark, true)
		})
		t.Run(f.name+", renamed in the workspace", func(t *testing.T) {
			h := newSched(t, "node_modules")
			in(h, f)
			mark := h.begin()
			h.mv("c", "d", 2)
			h.after(time.Second)
			h.want(read("d"))
			h.wantLost(mark, false)
		})
	}
}

// TestSchedMoveInMarkerTime is the regression test of the marker time
// found by the T1.2.10 model test on the move-in fix: a file moved in from
// outside the workspace and written before its pairing window ends, then
// deleted before it is read. The end of the window, or the delete that
// ends it early, makes the moved-in file pending with the time of its
// move-in, which must not take the place of the later write's time: the
// missed marker carries the time of the last event before the loss
// (P1-FR-15).
func TestSchedMoveInMarkerTime(t *testing.T) {
	for _, c := range []struct {
		name string
		wait time.Duration // from the write to the delete
	}{
		{"deleted in the window", 5 * time.Millisecond},
		{"deleted after the window", 90 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newSched(t)
			put(t, filepath.Dir(h.root), "x", "first")
			if err := os.Rename(filepath.Join(filepath.Dir(h.root), "x"), filepath.Join(h.root, "c")); err != nil {
				t.Fatal(err)
			}
			h.move(OpMovedTo, "c", false, 1)
			h.clock.add(15 * time.Millisecond)
			put(t, h.root, "c", "second")
			h.ev(OpModify, "c")
			at := h.clock.now()
			h.after(c.wait)
			h.rm("c")
			h.after(time.Second)
			h.want(missed("c", at))
		})
	}
}

// TestSchedMoveInReadOut: a file moved in from outside the workspace whose
// read is out when its pairing window ends, early (a rename over it) or
// on time. A read that went out for a write after the move-in reads the
// moved-in file: it stores that content, so a rename over the file after
// it gets no missed marker and tells no barrier of a loss (review of the
// move-in fix). A read that went out before the move-in did not read the
// moved-in file, and a change during it keeps its own time in the marker
// it gets when the file is deleted (P1-FR-15).
func TestSchedMoveInReadOut(t *testing.T) {
	// moveIn moves a new file from outside to c.
	moveIn := func(h *sched) {
		h.t.Helper()
		put(h.t, filepath.Dir(h.root), "x", "first")
		if err := os.Rename(filepath.Join(filepath.Dir(h.root), "x"), filepath.Join(h.root, "c")); err != nil {
			h.t.Fatal(err)
		}
		h.move(OpMovedTo, "c", false, 1)
	}
	// write writes c and tells the scheduler, closing it when closed.
	write := func(h *sched, content string, closed bool) {
		h.t.Helper()
		put(h.t, h.root, "c", content)
		h.ev(OpModify, "c")
		if closed {
			h.ev(OpCloseWrite, "c")
		}
	}
	// readStat is the stat of the file c as the read out reads it, with a
	// ctime from before any barrier of the test.
	readStat := func(h *sched) Stat {
		h.t.Helper()
		st := diskStat(h.t, h.root, "c")
		st.CtimeNs = beforeCall.CtimeNs
		return st
	}
	for _, c := range []struct {
		name string
		wait time.Duration // from the read going out to the rename over
	}{
		{"renamed over in the window", 0},
		{"renamed over after the window", 50 * time.Millisecond},
	} {
		t.Run(c.name+", read after the move-in", func(t *testing.T) {
			h := newSched(t)
			h.clock.add(5 * time.Millisecond)
			moveIn(h)
			h.clock.add(5 * time.Millisecond)
			write(h, "second", true)
			h.after(55 * time.Millisecond)
			h.want(read("c"))
			st := readStat(h)
			h.after(c.wait)
			h.want()
			mark := h.begin()
			put(t, h.root, "n", "third")
			h.mv("n", "c", 2)
			h.want()
			h.s.Complete(read("c"), durableResult(st, 9))
			h.want()
			h.wantLost(mark, false)
			h.after(settleDelay)
			h.want(read("c"))
		})
	}
	for _, c := range []struct {
		name string
		gone func(h *sched) // the file goes, inside the window
		want []Work
	}{
		{"renamed over", func(h *sched) {
			put(h.t, h.root, "n", "third")
			h.mv("n", "c", 2)
		}, nil},
		{"deleted", func(h *sched) { h.rm("c") }, []Work{tomb("c", 9)}},
	} {
		t.Run("read done in the window, then "+c.name, func(t *testing.T) {
			h := newSched(t)
			h.clock.add(5 * time.Millisecond)
			moveIn(h)
			h.clock.add(5 * time.Millisecond)
			write(h, "second", true)
			h.after(55 * time.Millisecond)
			h.want(read("c"))
			mark := h.begin()
			h.s.Complete(read("c"), durableResult(readStat(h), 9))
			h.want()
			h.clock.add(10 * time.Millisecond)
			c.gone(h)
			h.want(c.want...)
			h.wantLost(mark, false)
			h.after(time.Second)
			if c.want == nil {
				h.want(read("c"))
			} else {
				h.want()
			}
		})
	}
	t.Run("barrier from before the write waits for the read", func(t *testing.T) {
		h := newSched(t)
		moveIn(h)
		mark := h.begin()
		h.clock.add(5 * time.Millisecond)
		write(h, "second", true)
		h.after(55 * time.Millisecond)
		h.want(read("c"))
		st := readStat(h)
		h.after(50 * time.Millisecond)
		if !h.s.Owed(mark).Work {
			t.Error("the barrier does not wait for the read of the moved-in file")
		}
		h.s.Complete(read("c"), durableResult(st, 9))
		h.want()
		h.wantLost(mark, false)
	})
	t.Run("written during the read, deleted after the window", func(t *testing.T) {
		h := newSched(t)
		moveIn(h)
		h.clock.add(5 * time.Millisecond)
		write(h, "second", true)
		h.after(55 * time.Millisecond)
		h.want(read("c"))
		st := readStat(h)
		h.clock.add(10 * time.Millisecond)
		write(h, "third", false)
		at := h.clock.now()
		h.after(40 * time.Millisecond)
		h.rm("c")
		h.s.Complete(read("c"), durableResult(st, 9))
		h.want(missed("c", at), tomb("c", 9))
	})
	t.Run("read before the move-in, written during it, deleted after the window", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "c", "old")
		h.ev(OpModify, "c")
		h.after(settleDelay)
		h.want(read("c"))
		st := readStat(h)
		h.clock.add(5 * time.Millisecond)
		moveIn(h)
		h.clock.add(65 * time.Millisecond)
		write(h, "second", false)
		at := h.clock.now()
		h.after(40 * time.Millisecond)
		h.want()
		h.rm("c")
		h.s.Complete(read("c"), durableResult(st, 9))
		h.want(missed("c", at), tomb("c", 9))
	})
}

// TestSchedRenameEventTime (issue #167): a rename and the tombstone of a
// file moved out of the workspace have the time their event was received,
// not the time a worker takes them, and until the rename's version is
// stored OldestUnread counts it by that time.
func TestSchedRenameEventTime(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "a.txt", "a")
	h.durable("a.txt", 7)
	// The file keeps its stat, so b.txt is not read and only the rename
	// itself can hold OldestUnread.
	if err := os.Rename(filepath.Join(h.root, "a.txt"), filepath.Join(h.root, "b.txt")); err != nil {
		t.Fatal(err)
	}
	h.after(10 * time.Millisecond)
	at := h.clock.now()
	h.move(OpMovedFrom, "a.txt", false, 1)
	h.move(OpMovedTo, "b.txt", false, 1)
	if !slices.Equal(h.w.renameAt, []time.Time{at}) {
		t.Errorf("rename LastEvent = %v, want %v", h.w.renameAt, at)
	}
	h.after(time.Second)
	if got, ok := h.s.OldestUnread(); !ok || !got.Equal(at) {
		t.Errorf("OldestUnread with a rename out = %v %v, want %v", got, ok, at)
	}
	h.s.Complete(renamed("a.txt", "b.txt", 7), durableResult(Stat{}, 8))
	if got, ok := h.s.OldestUnread(); ok {
		t.Errorf("OldestUnread = %v after the rename was stored", got)
	}

	h = newSched(t)
	h.durable("c.txt", 3)
	at = h.clock.now()
	h.move(OpMovedFrom, "c.txt", false, 2) // no moved-to: moved out
	h.after(150 * time.Millisecond)
	h.want(tomb("c.txt", 3))
	if !slices.Equal(h.w.tombAt, []time.Time{at}) {
		t.Errorf("moved-out tombstone LastEvent = %v, want %v", h.w.tombAt, at)
	}

	// The same for a file taken away while it is read: OldestUnread counts
	// it until the read ends and its tombstone goes out.
	for _, op := range []Op{OpDelete, OpMovedFrom} {
		h = newSched(t)
		h.durable("d.txt", 3)
		h.ev(OpModify, "d.txt")
		h.after(time.Second)
		h.want(read("d.txt"))
		at = h.clock.now()
		h.move(op, "d.txt", false, 3)
		h.after(time.Second)
		if got, ok := h.s.OldestUnread(); !ok || !got.Equal(at) {
			t.Errorf("%v: OldestUnread with the read out = %v %v, want %v", op, got, ok, at)
		}
		h.s.Complete(read("d.txt"), durableResult(Stat{Size: 1}, 4))
		h.want(tomb("d.txt", 4))
		if !slices.Equal(h.w.tombAt, []time.Time{at}) {
			t.Errorf("%v: tombstone LastEvent = %v, want %v", op, h.w.tombAt, at)
		}
	}
}

// TestSchedAtomicSave: an editor writes a temp file and renames it over
// the target: a modify of the target, with no marker or tombstone for
// the temp file (section 5.4).
func TestSchedAtomicSave(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "f.txt", "old")
	h.durable("f.txt", 3)
	h.ev(OpCreate, "f.txt.tmp")
	h.ev(OpModify, "f.txt.tmp")
	h.ev(OpCloseWrite, "f.txt.tmp")
	h.move(OpMovedFrom, "f.txt.tmp", false, 4)
	h.move(OpMovedTo, "f.txt", false, 4)
	h.want()
	if _, ok := h.tab.Lookup("f.txt.tmp"); ok {
		t.Error("temp file still in the table")
	}
	h.after(150 * time.Millisecond)
	h.want(read("f.txt"))
}

// TestSchedRenameDirty: a file renamed before its change was read keeps
// its history (rename) and its change is read at the new path; a target
// whose change was not read yet gets a missed marker.
func TestSchedRenameDirty(t *testing.T) {
	t.Run("source", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "a.txt", "v1")
		h.durable("a.txt", 7)
		put(t, h.root, "a.txt", "v2 longer")
		h.ev(OpModify, "a.txt")
		if err := os.Rename(filepath.Join(h.root, "a.txt"), filepath.Join(h.root, "b.txt")); err != nil {
			t.Fatal(err)
		}
		h.move(OpMovedFrom, "a.txt", false, 5)
		h.move(OpMovedTo, "b.txt", false, 5)
		h.want(renamed("a.txt", "b.txt", 7))
		h.wantState("b.txt", PathDirty)
		// The read of b.txt waits for the rename onto it to commit, so
		// the new content gets a later version than the renamed one.
		h.after(150 * time.Millisecond)
		h.want()
		h.s.Complete(renamed("a.txt", "b.txt", 7), durableResult(Stat{}, 8))
		h.want(read("b.txt"))
		h.after(renameAwayGrace) // a.txt waited for a new file (issue #218)
		h.want(tomb("a.txt", 7))
	})
	t.Run("target", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "a.txt", "a")
		h.durable("a.txt", 7)
		h.ev(OpModify, "b.txt")
		if err := os.Rename(filepath.Join(h.root, "a.txt"), filepath.Join(h.root, "b.txt")); err != nil {
			t.Fatal(err)
		}
		h.move(OpMovedFrom, "a.txt", false, 5)
		h.move(OpMovedTo, "b.txt", false, 5)
		h.want(missed("b.txt", t0), renamed("a.txt", "b.txt", 7))
		h.wantState("b.txt", PathClean)
		h.after(time.Second)
		h.want()
	})
}

// TestSchedRenameAway: the source of a rename gets its tombstone once the
// rename is stored, unless a file was made at it again by then (scenario
// S-07, vim with backupcopy=no: notes.txt is renamed to notes.txt~, a new
// notes.txt is written and the backup deleted). The path then keeps its
// history: the new file is read as a modify, and it gets the tombstone of
// the earlier version if it goes before its read; a rename of it gives
// the new name no version of the earlier content (section 5.4).
func TestSchedRenameAway(t *testing.T) {
	// saved runs the save up to the commit of the rename: the new
	// notes.txt is made but not read yet.
	saved := func(t *testing.T) *sched {
		h := newSched(t)
		put(t, h.root, "notes.txt", "v1")
		h.durable("notes.txt", 7)
		h.mv("notes.txt", "notes.txt~", 5)
		h.want(renamed("notes.txt", "notes.txt~", 7))
		put(t, h.root, "notes.txt", "v1 and v2")
		h.ev(OpCreate, "notes.txt")
		h.ev(OpModify, "notes.txt")
		h.ev(OpCloseWrite, "notes.txt")
		h.rm("notes.txt~")
		h.want()
		h.s.Complete(renamed("notes.txt", "notes.txt~", 7), durableResult(Stat{}, 8))
		h.want(tomb("notes.txt~", 8))
		if e, _ := h.tab.Lookup("notes.txt"); e.Version != 7 {
			t.Errorf("entry of the new notes.txt %+v, want the version 7 of the earlier file", e)
		}
		return h
	}
	t.Run("save", func(t *testing.T) {
		h := saved(t)
		h.after(150 * time.Millisecond)
		h.want(read("notes.txt"))
	})
	t.Run("deleted before its read", func(t *testing.T) {
		h := saved(t)
		at := h.clock.now()
		h.rm("notes.txt")
		h.want(missed("notes.txt", at), tomb("notes.txt", 7))
	})
	t.Run("renamed before its read", func(t *testing.T) {
		h := saved(t)
		h.mv("notes.txt", "other.txt", 6)
		h.want(tomb("notes.txt", 7))
		h.after(150 * time.Millisecond)
		h.want(read("other.txt"))
	})
	// Review of the rename-away fix, should-fix 1 (spec 2.2): a barrier
	// that began after the rename and before the new file was made saw
	// the path absent, so the path keeps its tombstone, which goes out
	// with the rename's generation: the barrier waits for it (the worker
	// holds it once offered), not for the new file.
	t.Run("barrier before the new file", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "notes.txt", "v1")
		h.durable("notes.txt", 7)
		h.mv("notes.txt", "notes.txt~", 5)
		h.want(renamed("notes.txt", "notes.txt~", 7))
		h.begin()
		put(t, h.root, "notes.txt", "v1 and v2")
		h.ev(OpCreate, "notes.txt")
		h.ev(OpCloseWrite, "notes.txt")
		h.s.Complete(renamed("notes.txt", "notes.txt~", 7), durableResult(Stat{}, 8))
		h.want(tomb("notes.txt", 7))
		if e, _ := h.tab.Lookup("notes.txt"); e.Version != 0 || e.Earlier {
			t.Errorf("entry of the new notes.txt %+v, want a new file with no version", e)
		}
	})
	t.Run("nothing made again", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "a.txt", "a")
		h.durable("a.txt", 7)
		h.mv("a.txt", "b.txt", 5)
		h.want(renamed("a.txt", "b.txt", 7))
		h.s.Complete(renamed("a.txt", "b.txt", 7), durableResult(Stat{}, 8))
		h.want()
		h.after(renameAwayGrace) // no new file came (issue #218)
		h.want(tomb("a.txt", 7))
	})
}

// Issue #218: the rename of a save commits before the scheduler hears of
// the new file at the old path (the editor paused between the rename and
// the new file, or its IN_CREATE is handled late). The source's tombstone
// waits renameAwayGrace for that file, so the save is still no delete;
// with no file made there by then, at a barrier, at Close or at another
// event of the path, the tombstone goes out at once.
func TestSchedRenameAwayLate(t *testing.T) {
	// stored runs the save up to the commit of the rename, before the new
	// notes.txt is made.
	stored := func(t *testing.T) *sched {
		h := newSched(t)
		put(t, h.root, "notes.txt", "v1")
		h.durable("notes.txt", 7)
		h.mv("notes.txt", "notes.txt~", 5)
		h.want(renamed("notes.txt", "notes.txt~", 7))
		h.s.Complete(renamed("notes.txt", "notes.txt~", 7), durableResult(Stat{}, 8))
		h.want()
		return h
	}
	t.Run("file made in the window", func(t *testing.T) {
		h := stored(t)
		h.after(renameAwayGrace - time.Millisecond)
		put(t, h.root, "notes.txt", "v1 and v2")
		h.ev(OpCreate, "notes.txt")
		h.ev(OpCloseWrite, "notes.txt")
		h.rm("notes.txt~")
		h.want(tomb("notes.txt~", 8))
		if e, _ := h.tab.Lookup("notes.txt"); e.Version != 7 || !e.Earlier {
			t.Errorf("entry of the new notes.txt %+v, want the version 7 of the earlier file", e)
		}
		h.after(time.Second)
		h.want(read("notes.txt"))
	})
	t.Run("no file made", func(t *testing.T) {
		h := stored(t)
		h.after(renameAwayGrace - time.Millisecond)
		h.want()
		h.after(time.Millisecond)
		h.want(tomb("notes.txt", 7))
		put(t, h.root, "notes.txt", "v2")
		h.ev(OpCreate, "notes.txt")
		h.after(time.Second)
		h.want(read("notes.txt"))
		if e, _ := h.tab.Lookup("notes.txt"); e.Earlier {
			t.Errorf("entry of the file made after the window %+v, want a new file", e)
		}
	})
	t.Run("barrier in the window", func(t *testing.T) {
		h := stored(t)
		h.w.room = 0
		mark := h.begin()
		if !h.s.Owed(mark).Work {
			t.Error("the barrier does not wait for the tombstone of the rename")
		}
		h.w.room = -1
		h.s.Kick()
		h.want(tomb("notes.txt", 7))
		put(t, h.root, "notes.txt", "v2")
		h.ev(OpCreate, "notes.txt")
		if e, _ := h.tab.Lookup("notes.txt"); e.Version != 0 || e.Earlier {
			t.Errorf("entry of the file made after the barrier began %+v, want a new file with no version", e)
		}
	})
	t.Run("close in the window", func(t *testing.T) {
		h := stored(t)
		h.s.Close()
		h.want(tomb("notes.txt", 7))
	})
	t.Run("other event in the window", func(t *testing.T) {
		h := stored(t)
		put(t, h.root, "other.txt", "o")
		h.durable("other.txt", 9)
		h.mv("other.txt", "notes.txt", 6)
		h.want(tomb("notes.txt", 7), renamed("other.txt", "notes.txt", 9))
	})
	// Review of PR #219, should-fix 1: each other release point sends the
	// tombstone out ahead of what it queues for the path.
	storedIn := func(t *testing.T, h *sched, p string) {
		t.Helper()
		put(t, h.root, p, "v1")
		h.durable(p, 7)
		h.mv(p, p+"~", 5)
		h.want(renamed(p, p+"~", 7))
		h.s.Complete(renamed(p, p+"~", 7), durableResult(Stat{}, 8))
		h.want()
	}
	t.Run("scan finds the new file", func(t *testing.T) {
		h := stored(t)
		put(t, h.root, "notes.txt", "v2")
		res, err := Scan(h.root, scopeFor(t, h.root), ".", h.tab)
		if err != nil {
			t.Fatal(err)
		}
		h.s.Scanned(scanOf("."), res, nil)
		h.want(tomb("notes.txt", 7), reconcile("notes.txt"))
	})
	t.Run("folder deleted", func(t *testing.T) {
		h := newSched(t)
		storedIn(t, h, "d/notes.txt")
		h.move(OpDelete, "d", true, 0)
		h.want(tomb("d/notes.txt", 7))
	})
	t.Run("folder moved away", func(t *testing.T) {
		h := newSched(t)
		storedIn(t, h, "d/notes.txt")
		h.move(OpMovedFrom, "d", true, 9)
		h.want(tomb("d/notes.txt", 7))
	})
	t.Run("overflow", func(t *testing.T) {
		h := stored(t)
		h.ev(OpOverflow, "")
		h.want(tomb("notes.txt", 7), scanOf("."))
	})
	t.Run("scope change", func(t *testing.T) {
		h := stored(t)
		h.s.SetScope(scopeFor(t, h.root))
		h.after(0)
		h.want(tomb("notes.txt", 7))
	})
	t.Run("ingest of the path", func(t *testing.T) {
		h := stored(t)
		put(t, h.root, "notes.txt", "v2")
		h.s.Ingest("notes.txt", IngestUntracked, diskStat(t, h.root, "notes.txt"))
		h.after(0)
		h.want(tomb("notes.txt", 7), read("notes.txt"))
	})
	t.Run("new file out of scope", func(t *testing.T) {
		h := stored(t)
		h.s.mu.Lock()
		h.s.scope = scopeFor(t, h.root, "notes.txt") // as if no release ran
		h.s.mu.Unlock()
		put(t, h.root, "notes.txt", "v2")
		h.ev(OpCreate, "notes.txt")
		h.want(tomb("notes.txt", 7))
	})
	t.Run("new file in a folder in scan mode", func(t *testing.T) {
		h := newSched(t)
		h.s.lowPaths, h.s.highPaths = 2, 4
		storedIn(t, h, "hot/notes.txt")
		// hot enters scan mode during the window, its scan not out yet.
		h.w.room = 0
		for i := range 5 {
			h.ev(OpModify, fmt.Sprintf("hot/f%d", i))
		}
		h.wantModeDirs("hot")
		put(t, h.root, "hot/notes.txt", "v2")
		h.ev(OpCreate, "hot/notes.txt")
		if e, _ := h.tab.Lookup("hot/notes.txt"); e.Earlier {
			t.Errorf("entry of hot/notes.txt %+v, want no earlier version: the folder's scan finds the file new", e)
		}
		h.w.room = -1
		h.s.Kick()
		if got := h.w.got; len(got) == 0 || got[0] != tomb("hot/notes.txt", 7) {
			t.Errorf("offered:\n%s\nwant the tombstone of hot/notes.txt first", workList(got))
		}
		h.w.got = nil
	})
}

// TestSchedDirMove: a directory renamed inside the workspace renames
// every known file below it (P1-FR-17), then its new path is scanned.
func TestSchedDirMove(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "src/x.go", "x")
	put(t, h.root, "src/sub/y.go", "y")
	h.durable("src/x.go", 1)
	h.durable("src/sub/y.go", 2)
	if err := os.Rename(filepath.Join(h.root, "src"), filepath.Join(h.root, "dst")); err != nil {
		t.Fatal(err)
	}
	h.move(OpMovedFrom, "src", true, 3)
	h.move(OpMovedTo, "dst", true, 3)
	h.want(renamed("src/sub/y.go", "dst/sub/y.go", 2), renamed("src/x.go", "dst/x.go", 1), scanOf("dst"))
	if n := len(contents(h.tab, "src")); n != 0 {
		t.Errorf("%d entries left under src", n)
	}
	// Until a rename commits, its target holds a placeholder version.
	for p := range map[string]bool{"dst/x.go": true, "dst/sub/y.go": true} {
		if e, _ := h.tab.Lookup(p); e.State != PathClean || e.Version >= 0 {
			t.Errorf("%s: %+v, want clean with a placeholder version", p, e)
		}
	}
	h.s.Complete(renamed("src/sub/y.go", "dst/sub/y.go", 2), durableResult(Stat{}, 11))
	h.s.Complete(renamed("src/x.go", "dst/x.go", 1), durableResult(Stat{}, 12))
	for p, v := range map[string]int64{"dst/x.go": 12, "dst/sub/y.go": 11} {
		if e, _ := h.tab.Lookup(p); e.State != PathClean || e.Version != v {
			t.Errorf("%s: %+v, want clean with version %d", p, e, v)
		}
	}
}

// TestSchedDirMoveOut: a directory moved out of the workspace (no pair
// within 100 ms, or a pair whose new name is excluded) gets a tombstone
// for every known file below it.
func TestSchedDirMoveOut(t *testing.T) {
	t.Run("unpaired", func(t *testing.T) {
		h := newSched(t)
		h.durable("src/x.go", 1)
		h.durable("src/y.go", 2)
		h.move(OpMovedFrom, "src", true, 3)
		h.after(99 * time.Millisecond)
		h.want()
		h.after(time.Millisecond)
		h.want(tomb("src/x.go", 1), tomb("src/y.go", 2))
	})
	t.Run("excluded", func(t *testing.T) {
		h := newSched(t)
		h.durable("src/x.go", 1)
		h.move(OpMovedFrom, "src", true, 3)
		h.move(OpMovedTo, "node_modules", true, 3)
		h.want(tomb("src/x.go", 1))
	})
}

// TestSchedDirScans: the scans section 5.4 asks for: the new directory
// at once, the whole workspace after an overflow, and a deleted
// directory after a 200 ms grace period.
func TestSchedDirScans(t *testing.T) {
	h := newSched(t)
	h.move(OpCreate, "d", true, 0)
	h.want(scanOf("d"))
	h.s.Event(Event{Op: OpOverflow})
	h.want(scanOf("."))
	h.move(OpDelete, "gone", true, 0)
	h.after(199 * time.Millisecond)
	h.want()
	h.after(time.Millisecond)
	h.want(scanOf("gone"))
}

// TestSchedScanned: scan candidates are read at once with source
// reconcile; a deleted candidate gets its tombstone.
func TestSchedScanned(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "mod.txt", "old")
	h.durable("mod.txt", 1)
	h.durable("gone.txt", 5)
	put(t, h.root, "mod.txt", "new content")
	put(t, h.root, "new.txt", "n")
	res, err := Scan(h.root, scopeFor(t, h.root), ".", h.tab)
	if err != nil {
		t.Fatal(err)
	}
	h.s.Scanned(scanOf("."), res, nil)
	h.want(
		Work{Kind: WorkTombstone, Path: "gone.txt", Version: 5, Reconcile: true},
		reconcile("mod.txt"), reconcile("new.txt"))
}

// TestSchedScanStale: a candidate older than what the table already
// holds is dropped.
func TestSchedScanStale(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "a.txt", "a")
	set(t, h.tab, "a.txt", Entry{Stat: Stat{CtimeNs: 9}, Version: 2, State: PathClean})
	h.s.Scanned(scanOf("."), ScanResult{Changes: []Change{{Kind: ChangeModified, Path: "a.txt", Stat: Stat{CtimeNs: 5}}}}, nil)
	h.after(time.Second)
	h.want()
}

// TestSchedScanRace is the regression test of issue #56 item 1: a scan
// reads the live table after its walk, so an event handled during the
// walk turns into a false candidate. A file created after its directory
// was listed comes out deleted, a file deleted after it was stat'ed comes
// out created. Neither may give a tombstone, a missed marker or a read.
func TestSchedScanRace(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "d/one", "1")
	put(t, h.root, "d/two", "2")
	h.durable("d/one", 1)
	h.durable("d/two", 2)
	h.w.room = 0

	var first string
	scanHook = func(step, rel string) {
		if step != "stat" || filepath.Dir(rel) != "d" {
			return
		}
		if first == "" {
			first = rel
			return
		}
		// d is listed and first is stat'ed: the event router handles a
		// delete of first and a create in d.
		if err := os.Remove(filepath.Join(h.root, first)); err != nil {
			t.Error(err)
		}
		h.ev(OpDelete, first)
		put(t, h.root, "d/new", "n")
		h.ev(OpCreate, "d/new")
	}
	defer func() { scanHook = func(string, string) {} }()
	res, err := Scan(h.root, scopeFor(t, h.root), ".", h.tab)
	if err != nil {
		t.Fatal(err)
	}
	scanHook = func(string, string) {}
	if got := changeList(res); !slices.Contains(got, "created "+first) || !slices.Contains(got, "deleted d/new") {
		t.Fatalf("the race did not happen: changes %q", got)
	}
	h.s.Scanned(scanOf("."), res, nil)
	h.w.room = -1
	v := map[string]int64{"d/one": 1, "d/two": 2}[first]
	h.after(150 * time.Millisecond)
	h.want(tomb(first, v), read("d/new"))
	h.wantState("d/new", PathReading)
}

// TestSchedNextDeadline: the caller's timer wakes the scheduler for the
// next settle deadline or pairing window.
func TestSchedNextDeadline(t *testing.T) {
	h := newSched(t)
	if d, ok := h.s.NextDeadline(); ok {
		t.Errorf("NextDeadline of an idle scheduler = %v", d)
	}
	h.ev(OpModify, "a.txt")
	if d, ok := h.s.NextDeadline(); !ok || !d.Equal(t0.Add(150*time.Millisecond)) {
		t.Errorf("NextDeadline = %v, %v; want the settle deadline", d, ok)
	}
	h.move(OpMovedFrom, "b.txt", false, 1)
	if d, ok := h.s.NextDeadline(); !ok || !d.Equal(t0.Add(100*time.Millisecond)) {
		t.Errorf("NextDeadline = %v, %v; want the end of the pairing window", d, ok)
	}
}

// TestSchedConcurrent runs the event router, a reader pool and the timer
// on their own goroutines, for the race detector; every path ends clean
// with a version.
func TestSchedConcurrent(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{t: t0}
	tab := NewTable()
	work := make(chan Work, 1024)
	s := newScheduler(root, scopeFor(t, root), tab, chanWorker(work), clock.now)

	var wg sync.WaitGroup
	var version sync.Mutex
	next := int64(0)
	for range 4 {
		wg.Go(func() {
			for w := range work {
				if w.Kind != WorkRead {
					continue
				}
				version.Lock()
				next++
				v := next
				version.Unlock()
				s.Complete(w, durableResult(Stat{Size: v}, v))
			}
		})
	}
	var router sync.WaitGroup
	for g := range 4 {
		router.Go(func() {
			for i := range 200 {
				p := fmt.Sprintf("g%d/f%d", g, i%50)
				s.Event(Event{Op: OpModify, Path: p})
				if i%7 == 0 {
					s.Event(Event{Op: OpCloseWrite, Path: p})
				}
			}
		})
	}
	router.Wait()
	// The readers complete on their own goroutines: move the clock until
	// every path is clean, without sleeping.
	clean := func() bool {
		for _, e := range tab.Subtree(".") {
			if e.State != PathClean {
				return false
			}
		}
		return tab.Len() > 0
	}
	for i := 0; !clean(); i++ {
		if i == 1_000_000 {
			t.Fatal("paths never became clean")
		}
		clock.add(50 * time.Millisecond)
		s.Advance()
		runtime.Gosched()
	}
	close(work)
	wg.Wait()
	if n := tab.Len(); n != 200 {
		t.Errorf("table holds %d paths, want 200", n)
	}
	for p, e := range tab.Subtree(".") {
		if e.State != PathClean || e.Version == 0 {
			t.Errorf("%s ended %+v, want clean with a version", p, e)
		}
	}
}

// chanWorker hands work to a reader pool through a buffered channel.
type chanWorker chan Work

func (c chanWorker) Offer(w Work) bool {
	select {
	case c <- w:
		return true
	default:
		return false
	}
}

// TestSchedScanDeletedBehindLink: the lstat that checks a deleted
// candidate follows no link below the root, as Scan does: a file whose
// directory was replaced by a link to a copy of it is gone.
func TestSchedScanDeletedBehindLink(t *testing.T) {
	h := newSched(t)
	h.durable("d/a.txt", 3)
	put(t, h.root, "../elsewhere/a.txt", "a")
	symlink(t, filepath.Join(h.root, "../elsewhere"), filepath.Join(h.root, "d"))
	h.s.Scanned(scanOf("."), ScanResult{Changes: []Change{{Kind: ChangeDeleted, Path: "d/a.txt"}}}, nil)
	h.want(Work{Kind: WorkTombstone, Path: "d/a.txt", Version: 3, Reconcile: true})
}

// TestSchedScanMeetsRead is the regression test of the PR 57 review,
// blocking finding: a change or delete that a scan finds on a path being
// read must not be dropped, nor an event during a read in a folder in
// scan mode. The read in progress may have taken its last stat before
// the change, so the path is read again, or gets its tombstone.
func TestSchedScanMeetsRead(t *testing.T) {
	t.Run("modified, event lost in an overflow", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "a.txt", "v1")
		h.durable("a.txt", 1)
		put(t, h.root, "a.txt", "v2 longer")
		h.ev(OpModify, "a.txt")
		h.after(150 * time.Millisecond)
		h.want(read("a.txt"))
		readStat := diskStat(t, h.root, "a.txt")
		put(t, h.root, "a.txt", "v3 longer still") // its event is lost
		h.s.Event(Event{Op: OpOverflow})
		h.want(scanOf("."))
		res, err := Scan(h.root, scopeFor(t, h.root), ".", h.tab)
		if err != nil {
			t.Fatal(err)
		}
		h.s.Scanned(scanOf("."), res, nil)
		h.s.Complete(read("a.txt"), durableResult(readStat, 2))
		h.after(150 * time.Millisecond)
		h.want(reconcile("a.txt")) // the scan found the change
	})
	t.Run("deleted in an overflow", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "d/a.txt", "v1")
		h.durable("d/a.txt", 1)
		h.ev(OpModify, "d/a.txt")
		h.after(150 * time.Millisecond)
		h.want(read("d/a.txt"))
		readStat := diskStat(t, h.root, "d/a.txt")
		if err := os.Remove(filepath.Join(h.root, "d/a.txt")); err != nil {
			t.Fatal(err)
		}
		h.s.Event(Event{Op: OpOverflow})
		h.want(scanOf("."))
		res, err := Scan(h.root, scopeFor(t, h.root), ".", h.tab)
		if err != nil {
			t.Fatal(err)
		}
		h.s.Scanned(scanOf("."), res, nil)
		h.s.Complete(read("d/a.txt"), durableResult(readStat, 2))
		h.want(Work{Kind: WorkTombstone, Path: "d/a.txt", Version: 2, Reconcile: true})
		if _, ok := h.tab.Lookup("d/a.txt"); ok {
			t.Error("deleted path still in the table")
		}
	})
	t.Run("event in a folder in scan mode", func(t *testing.T) {
		h := newSched(t)
		h.s.lowPaths, h.s.highPaths = 1, 3
		put(t, h.root, "hot/a", "v1")
		h.ev(OpModify, "hot/a")
		h.after(150 * time.Millisecond)
		h.want(read("hot/a"))
		readStat := diskStat(t, h.root, "hot/a")
		h.w.room = 0
		for i := range 4 {
			h.ev(OpModify, fmt.Sprintf("hot/f%d", i))
		}
		if got := h.s.BackpressureDirs(); !slices.Equal(got, []string{"hot"}) {
			t.Fatalf("BackpressureDirs = %q, want [hot]", got)
		}
		put(t, h.root, "hot/a", "v2 longer")
		h.ev(OpModify, "hot/a")
		h.w.room = -1
		h.s.Advance()
		h.want(modeScan("hot", 1))
		res, err := Scan(h.root, scopeFor(t, h.root), "hot", h.tab)
		h.s.Scanned(modeScan("hot", 1), res, err)
		h.s.Complete(read("hot/a"), durableResult(readStat, 1))
		h.after(150 * time.Millisecond)
		h.want(reconcile("hot/a"))
	})
}

// TestSchedRefusedRetry is the regression test of PR 57 review
// should-fix 1: work the worker refused comes back without a new event,
// through NextDeadline.
func TestSchedRefusedRetry(t *testing.T) {
	h := newSched(t)
	h.durable("a.txt", 1)
	h.w.room = 0
	h.ev(OpDelete, "a.txt")
	h.want()
	d, ok := h.s.NextDeadline()
	if !ok {
		t.Fatal("NextDeadline sets no deadline while refused work waits")
	}
	h.w.room = -1
	h.after(d.Sub(h.clock.now()))
	h.want(tomb("a.txt", 1))
	if d, ok := h.s.NextDeadline(); ok {
		t.Errorf("NextDeadline = %v after the work was taken, want none", d)
	}
}

// TestSchedDirMoveReadExcluded is the regression test of PR 57 review
// should-fix 2: a file being read when its directory is renamed is read
// again at its new path only if the scope allows that path.
func TestSchedDirMoveReadExcluded(t *testing.T) {
	h := newSched(t, "dst/keep.log")
	put(t, h.root, "src/keep.log", "k")
	h.ev(OpModify, "src/keep.log")
	h.after(150 * time.Millisecond)
	h.want(read("src/keep.log"))
	if err := os.Rename(filepath.Join(h.root, "src"), filepath.Join(h.root, "dst")); err != nil {
		t.Fatal(err)
	}
	h.move(OpMovedFrom, "src", true, 3)
	h.move(OpMovedTo, "dst", true, 3)
	h.want(scanOf("dst"))
	h.after(150 * time.Millisecond)
	h.want()
	if _, ok := h.tab.Lookup("dst/keep.log"); ok {
		t.Error("excluded path in the table")
	}
}

// TestSchedRenameThenDelete is the regression test of PR 57 review
// should-fix 3: a tombstone of a renamed path that comes before the
// rename is committed points at the rename's version, not at the row of
// the old path.
func TestSchedRenameThenDelete(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "a.txt", "content")
	h.durable("a.txt", 7)
	if err := os.Rename(filepath.Join(h.root, "a.txt"), filepath.Join(h.root, "b.txt")); err != nil {
		t.Fatal(err)
	}
	h.move(OpMovedFrom, "a.txt", false, 5)
	h.move(OpMovedTo, "b.txt", false, 5)
	h.want(renamed("a.txt", "b.txt", 7))
	if err := os.Remove(filepath.Join(h.root, "b.txt")); err != nil {
		t.Fatal(err)
	}
	h.ev(OpDelete, "b.txt")
	h.want()
	h.s.Complete(renamed("a.txt", "b.txt", 7), durableResult(Stat{}, 8))
	h.want(tomb("b.txt", 8))
	h.after(renameAwayGrace) // a.txt waited for a new file (issue #218)
	h.want(tomb("a.txt", 7))
}

// TestSchedAtomicSaveTempRead is the regression test of PR 57 review
// nit 3: the temp file of an atomic save that is being read when it is
// renamed over the target gets no missed marker; the target is read.
func TestSchedAtomicSaveTempRead(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "f.txt", "old")
	h.durable("f.txt", 3)
	put(t, h.root, "f.txt.tmp", "new")
	h.ev(OpCreate, "f.txt.tmp")
	h.ev(OpCloseWrite, "f.txt.tmp")
	h.after(50 * time.Millisecond)
	h.want(read("f.txt.tmp"))
	if err := os.Rename(filepath.Join(h.root, "f.txt.tmp"), filepath.Join(h.root, "f.txt")); err != nil {
		t.Fatal(err)
	}
	h.move(OpMovedFrom, "f.txt.tmp", false, 4)
	h.move(OpMovedTo, "f.txt", false, 4)
	h.want()
	h.s.Complete(read("f.txt.tmp"), Result{Outcome: OutcomeVanished})
	h.want()
	h.after(150 * time.Millisecond)
	h.want(read("f.txt"))
}

// mv renames from to to on disk and hands the scheduler both halves.
func (h *sched) mv(from, to string, cookie uint32) {
	h.t.Helper()
	if err := os.Rename(filepath.Join(h.root, from), filepath.Join(h.root, to)); err != nil {
		h.t.Fatal(err)
	}
	h.move(OpMovedFrom, from, false, cookie)
	h.move(OpMovedTo, to, false, cookie)
}

func (h *sched) rm(p string) {
	h.t.Helper()
	if err := os.Remove(filepath.Join(h.root, p)); err != nil {
		h.t.Fatal(err)
	}
	h.ev(OpDelete, p)
}

// Issue #208: a folder renamed and then removed before the watcher
// placed its delete events (the watcher reports an overflow). The scan
// that runs while the rename of a file below it still commits finds the
// file gone at its new name, whose entry holds the rename's placeholder
// version. The placeholder stands for a version newer than any mount of
// Mounts.Since, so the root's own mount does not hide the path: it gets
// its tombstone once the rename has its version.
func TestSchedRenamedFolderGoneBeforeCommit(t *testing.T) {
	h := newSched(t)
	scope := scopeFor(t, h.root).WithMounts(Mounts{Since: map[string]int64{".": 0}})
	h.s = newScheduler(h.root, scope, h.tab, h.w, h.clock.now)
	put(t, h.root, "e/c", "c")
	h.durable("e/c", 5)
	if err := os.Rename(filepath.Join(h.root, "e"), filepath.Join(h.root, "d")); err != nil {
		t.Fatal(err)
	}
	h.move(OpMovedFrom, "e", true, 1)
	h.move(OpMovedTo, "d", true, 1)
	h.want(renamed("e/c", "d/c", 5), scanOf("d"))
	if err := os.RemoveAll(filepath.Join(h.root, "d")); err != nil {
		t.Fatal(err)
	}
	h.ev(OpOverflow, "")
	h.want(scanOf("."))
	for _, dir := range []string{".", "d"} {
		res, err := Scan(h.root, scope, dir, h.tab)
		if err != nil {
			t.Fatal(err)
		}
		h.s.Scanned(scanOf(dir), res, nil)
	}
	h.s.Complete(renamed("e/c", "d/c", 5), Result{Outcome: OutcomeDurable, Version: 6, At: h.clock.now()})
	h.want(Work{Kind: WorkTombstone, Path: "d/c", Version: 6, Reconcile: true})
	h.after(renameAwayGrace) // e/c waited for a new file (issue #218)
	h.want(tomb("e/c", 5))
}

// TestSchedRenameOrder is the regression test of the second review of
// PR 57: rename and tombstone work on a path goes out in event order,
// each item waits until every earlier rename on its paths has committed,
// and its version id is the one its path holds by then.
func TestSchedRenameOrder(t *testing.T) {
	t.Run("mv a b; rm b; mv c b", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "a.txt", "aaa")
		put(t, h.root, "c.txt", "cc")
		h.durable("a.txt", 7)
		h.durable("c.txt", 9)
		h.mv("a.txt", "b.txt", 1)
		h.want(renamed("a.txt", "b.txt", 7))
		h.rm("b.txt")
		h.mv("c.txt", "b.txt", 2)
		h.want()
		h.s.Complete(renamed("a.txt", "b.txt", 7), durableResult(Stat{}, 8))
		h.want(tomb("b.txt", 8), renamed("c.txt", "b.txt", 9))
		h.after(renameAwayGrace) // a.txt waited for a new file (issue #218)
		h.want(tomb("a.txt", 7))
	})
	t.Run("mv a b; mv b c; mv d b", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "a.txt", "aaa")
		put(t, h.root, "d.txt", "dd")
		h.durable("a.txt", 7)
		h.durable("d.txt", 20)
		h.mv("a.txt", "b.txt", 1)
		h.want(renamed("a.txt", "b.txt", 7))
		h.mv("b.txt", "c.txt", 2)
		h.mv("d.txt", "b.txt", 3)
		h.want()
		h.s.Complete(renamed("a.txt", "b.txt", 7), durableResult(Stat{}, 8))
		h.want(renamed("b.txt", "c.txt", 8))
		h.s.Complete(renamed("b.txt", "c.txt", 8), durableResult(Stat{}, 9))
		h.want(tomb("b.txt", 8), renamed("d.txt", "b.txt", 20))
		h.after(renameAwayGrace) // a.txt waited for a new file (issue #218)
		h.want(tomb("a.txt", 7))
	})
	t.Run("mv a b; mv b c; rm c", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "a.txt", "aaa")
		h.durable("a.txt", 7)
		h.mv("a.txt", "b.txt", 1)
		h.want(renamed("a.txt", "b.txt", 7))
		h.mv("b.txt", "c.txt", 2)
		h.rm("c.txt")
		h.want()
		h.s.Complete(renamed("a.txt", "b.txt", 7), durableResult(Stat{}, 8))
		h.want(renamed("b.txt", "c.txt", 8))
		h.s.Complete(renamed("b.txt", "c.txt", 8), durableResult(Stat{}, 9))
		h.want(tomb("c.txt", 9))
		h.after(renameAwayGrace) // a.txt and b.txt waited for new files (issue #218)
		h.want(tomb("a.txt", 7), tomb("b.txt", 8))
	})
}

// TestSchedScanReadReconcile is the regression test of the nit of the
// second review of PR 57: a scan finding handed to a read in progress
// keeps its source (P1-FR-19).
func TestSchedScanReadReconcile(t *testing.T) {
	t.Run("deleted", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "a.txt", "v1")
		h.durable("a.txt", 1)
		h.ev(OpModify, "a.txt")
		h.after(150 * time.Millisecond)
		h.want(read("a.txt"))
		readStat := diskStat(t, h.root, "a.txt")
		if err := os.Remove(filepath.Join(h.root, "a.txt")); err != nil {
			t.Fatal(err)
		}
		h.s.Scanned(scanOf("."), ScanResult{Changes: []Change{{Kind: ChangeDeleted, Path: "a.txt"}}}, nil)
		h.s.Complete(read("a.txt"), durableResult(readStat, 2))
		h.want(Work{Kind: WorkTombstone, Path: "a.txt", Version: 2, Reconcile: true})
	})
	t.Run("modified", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "a.txt", "v1")
		h.durable("a.txt", 1)
		h.ev(OpModify, "a.txt")
		h.after(150 * time.Millisecond)
		h.want(read("a.txt"))
		readStat := diskStat(t, h.root, "a.txt")
		put(t, h.root, "a.txt", "v2 longer")
		h.s.Scanned(scanOf("."), ScanResult{Changes: []Change{{Kind: ChangeModified, Path: "a.txt", Stat: diskStat(t, h.root, "a.txt")}}}, nil)
		h.s.Complete(read("a.txt"), durableResult(readStat, 2))
		h.after(150 * time.Millisecond)
		h.want(reconcile("a.txt"))
	})
}

// TestSchedScanSeesWhatReadRead is the regression test of the duplicate
// versions in folders with no watch (found by the S-13 scenario, T1.8.1):
// a second scan of a folder (the rescan of a folder left without a watch)
// finds a file while its read is out. When the read ends durable with the
// stat that scan found, and the file still had it when the scan reported,
// the read covered what the scan found: the path is not read again, which
// would store a second version of the same content, and a barrier does not
// wait for it. A young file still gets its second read (section 5.4).
func TestSchedScanSeesWhatReadRead(t *testing.T) {
	// start makes d/f.txt, which a first scan of d finds, and lets its read
	// go out; then a second scan of d finds it again while it is read.
	start := func(t *testing.T) (*sched, Stat, int64) {
		h := newSched(t)
		put(t, h.root, "d/f.txt", "made in a folder with no watch")
		res, err := Scan(h.root, scopeFor(t, h.root), "d", h.tab)
		h.s.Scanned(scanOf("d"), res, err)
		h.want(reconcile("d/f.txt"))
		res, err = Scan(h.root, scopeFor(t, h.root), "d", h.tab)
		if err != nil || len(res.Changes) != 1 {
			t.Fatalf("second scan = %+v, %v; want d/f.txt found again", res, err)
		}
		h.s.Scanned(scanOf("d"), res, nil)
		return h, diskStat(t, h.root, "d/f.txt"), h.begin()
	}
	t.Run("same stat", func(t *testing.T) {
		h, st, mark := start(t)
		h.s.Complete(reconcile("d/f.txt"), durableResult(st, 1))
		h.wantState("d/f.txt", PathClean)
		if h.s.Owed(mark).Work {
			t.Error("the barrier waits for a read of what the read out read")
		}
		h.after(time.Second)
		h.want() // no second version of the same content
	})
	t.Run("young file keeps its second read", func(t *testing.T) {
		h, st, _ := start(t)
		h.s.Complete(reconcile("d/f.txt"), youngResult(st, 1))
		h.after(settleDelay)
		h.want()
		h.after(RecheckDelay)
		h.want(recheck("d/f.txt", 1))
	})
	t.Run("changed after the scan", func(t *testing.T) {
		h, _, mark := start(t)
		put(t, h.root, "d/f.txt", "written again, longer, after the scan")
		h.s.Complete(reconcile("d/f.txt"), durableResult(diskStat(t, h.root, "d/f.txt"), 1))
		if !h.s.Owed(mark).Work {
			t.Error("the barrier does not wait for the change the scan found")
		}
		h.after(settleDelay)
		h.want(reconcile("d/f.txt")) // the read did not read what the scan saw
	})
	t.Run("event during the read", func(t *testing.T) {
		h, st, _ := start(t)
		h.ev(OpModify, "d/f.txt")
		h.s.Complete(reconcile("d/f.txt"), durableResult(st, 1))
		h.after(settleDelay)
		h.want(read("d/f.txt"))
	})
	// readOut makes d/f.txt, which a first scan of d finds, and lets its
	// read go out.
	readOut := func(t *testing.T) *sched {
		h := newSched(t)
		put(t, h.root, "d/f.txt", "made in a folder with no watch")
		res, err := Scan(h.root, scopeFor(t, h.root), "d", h.tab)
		h.s.Scanned(scanOf("d"), res, err)
		h.want(reconcile("d/f.txt"))
		return h
	}
	t.Run("changed between the walk and the report", func(t *testing.T) {
		// The walk saw S1, the file was written to S2 with no event, then
		// the scan reported; the read out had taken S1 and ends with it.
		h := readOut(t)
		s1 := diskStat(t, h.root, "d/f.txt")
		res, err := Scan(h.root, scopeFor(t, h.root), "d", h.tab)
		if err != nil || len(res.Changes) != 1 {
			t.Fatalf("second scan = %+v, %v; want d/f.txt found again", res, err)
		}
		put(t, h.root, "d/f.txt", "written again, longer, before the scan reported")
		h.s.Scanned(scanOf("d"), res, nil)
		mark := h.begin()
		h.s.Complete(reconcile("d/f.txt"), durableResult(s1, 1))
		if !h.s.Owed(mark).Work {
			t.Error("the barrier does not wait for the change made before the scan reported")
		}
		h.after(settleDelay)
		h.want(reconcile("d/f.txt"))
	})
	t.Run("two scans with different stats", func(t *testing.T) {
		// A scan finds S1, the file is written to S2, another scan finds
		// S2; the read out ended with S1 before the write. Only the first
		// scan found what it read.
		h := readOut(t)
		s1 := diskStat(t, h.root, "d/f.txt")
		res, err := Scan(h.root, scopeFor(t, h.root), "d", h.tab)
		h.s.Scanned(scanOf("d"), res, err)
		put(t, h.root, "d/f.txt", "written again, longer, between the two scans")
		res, err = Scan(h.root, scopeFor(t, h.root), "d", h.tab)
		h.s.Scanned(scanOf("d"), res, err)
		mark := h.begin()
		h.s.Complete(reconcile("d/f.txt"), durableResult(s1, 1))
		if !h.s.Owed(mark).Work {
			t.Error("the barrier does not wait for the change the second scan found")
		}
		h.after(settleDelay)
		h.want(reconcile("d/f.txt"))
	})
}

// modelStore is the write path of TestSchedRenameModel: the versions it
// committed and the last live version of each path.
type modelStore struct {
	t       *rapid.T
	root    string
	next    int64
	content map[int64]string // version -> content
	pathOf  map[int64]string // version -> path
	latest  map[string]int64 // path -> last version, 0 when none or deleted
	reads   []modelRead
	renames []Work
	scans   []*modelScan
	// renamed and tombstoned count the items checked.
	renamed, tombstoned int
	// scanned counts the scans by how they ended: succeeded, failed and
	// partial.
	scanned [3]int
}

// modelScan is a scan offered to the model worker. A scan walks the
// disk at one moment and reports later, so its result can be older than
// the events the scheduler has seen since.
type modelScan struct {
	w      Work
	walked bool
	res    ScanResult
	err    error
}

type modelRead struct {
	w       Work
	content string
	stat    Stat
	gone    bool
}

// Offer checks every tombstone and rename against the versions the store
// holds and keeps reads and renames to complete later, in any order.
func (m *modelStore) Offer(w Work) bool {
	switch w.Kind {
	case WorkRead:
		r := modelRead{w: w}
		b, err := os.ReadFile(filepath.Join(m.root, w.Path))
		if err != nil {
			r.gone = true
		} else {
			var st Stat
			st, err = lstatStat(filepath.Join(m.root, w.Path))
			r.content, r.stat, r.gone = string(b), st, err != nil
		}
		m.reads = append(m.reads, r)
	case WorkTombstone:
		if w.Version == 0 || m.pathOf[w.Version] != w.Path || m.latest[w.Path] != w.Version {
			m.t.Fatalf("tombstone %s version %d: that version is of %q, the last version of %s is %d",
				w.Path, w.Version, m.pathOf[w.Version], w.Path, m.latest[w.Path])
		}
		m.latest[w.Path] = 0
		m.tombstoned++
	case WorkRename:
		if m.pathOf[w.Version] != w.From || m.latest[w.From] != w.Version {
			m.t.Fatalf("rename %s -> %s version %d: that version is of %q, the last version of %s is %d",
				w.From, w.Path, w.Version, m.pathOf[w.Version], w.From, m.latest[w.From])
		}
		m.renames = append(m.renames, w)
		m.renamed++
	case WorkScan:
		m.scans = append(m.scans, &modelScan{w: w})
	}
	return true
}

func lstatStat(name string) (Stat, error) {
	var st unix.Stat_t
	if err := unix.Lstat(name, &st); err != nil {
		return Stat{}, err
	}
	return statOf(&st), nil
}

// completeRead commits the i-th pending read.
func (m *modelStore) completeRead(s *Scheduler, i int) {
	r := m.reads[i]
	m.reads = slices.Delete(m.reads, i, i+1)
	if r.gone {
		s.Complete(r.w, Result{Outcome: OutcomeVanished})
		return
	}
	m.next++
	m.content[m.next], m.pathOf[m.next], m.latest[r.w.Path] = r.content, r.w.Path, m.next
	s.Complete(r.w, durableResult(r.stat, m.next))
}

// completeRename commits the i-th pending rename.
func (m *modelStore) completeRename(s *Scheduler, i int) {
	w := m.renames[i]
	m.renames = slices.Delete(m.renames, i, i+1)
	m.next++
	m.content[m.next], m.pathOf[m.next] = m.content[w.Version], w.Path
	m.latest[w.Path] = m.next // the source's tombstone is queued now
	s.Complete(w, durableResult(Stat{}, m.next))
}

// Scan outcomes of TestSchedScanModeModel. A scan the worker took is
// always reported (the Scanned contract); one still running at the end
// is the slow case.
const (
	scanSucceeds = iota
	scanFails
	scanPartial
)

// walkScan runs the walk of the i-th pending scan, if it has not run.
func (m *modelStore) walkScan(scope *Scope, tab *Table, i int) {
	sc := m.scans[i]
	if !sc.walked {
		sc.res, sc.err = Scan(m.root, scope, sc.w.Path, tab)
		sc.walked = true
	}
}

// completeScan ends the i-th pending scan with the given outcome. A
// partial scan could not read a subfolder: the folder sub when it lies
// below the scanned one, whose changes the result then leaves out, else
// one that does not exist, or at random the scanned folder itself.
func (m *modelStore) completeScan(rt *rapid.T, s *Scheduler, scope *Scope, tab *Table, i, outcome int) {
	if outcome == scanSucceeds || outcome == scanPartial {
		m.walkScan(scope, tab, i)
	}
	sc := m.scans[i]
	m.scans = slices.Delete(m.scans, i, i+1)
	m.scanned[outcome]++
	switch outcome {
	case scanSucceeds:
		s.Scanned(sc.w, sc.res, sc.err)
	case scanPartial:
		res := sc.res
		u := path.Join(sc.w.Path, "locked")
		if inSubtree("sub", sc.w.Path) && sc.w.Path != "sub" {
			u = "sub"
		}
		if rapid.Bool().Draw(rt, "unreadable self") {
			u = sc.w.Path
		}
		res.Changes = slices.DeleteFunc(slices.Clone(res.Changes), func(c Change) bool { return inSubtree(c.Path, u) })
		res.Unreadable = append(slices.Clone(res.Unreadable), u)
		s.Scanned(sc.w, res, sc.err)
	case scanFails:
		s.Scanned(sc.w, ScanResult{}, errScan)
	}
}

// TestSchedRenameModel runs random sequences of writes, deletes and
// renames over 4 files, with reads and renames committed late and out of
// order, against a model of the write path. Every tombstone and rename
// must name the last version of its path when it is offered, and once
// everything is committed the table must hold, for every file on disk,
// the version of its content, and nothing for a deleted file.
//
// rapid runs 100 sequences per Check (-rapid.checks); the test runs 10
// rounds, so 1000 sequences, about 0.3 s.
func TestSchedRenameModel(t *testing.T) {
	base := t.TempDir()
	paths := []string{"a", "b", "c", "d"}
	var sequences, renames, tombstones int
	for range 10 {
		if t.Failed() {
			break // one shrunk failure is enough
		}
		rapid.Check(t, func(rt *rapid.T) {
			m := modelSequence(rt, base, paths, false)
			sequences++
			renames += m.renamed
			tombstones += m.tombstoned
		})
	}
	t.Logf("%d sequences, %d renames and %d tombstones checked", sequences, renames, tombstones)
}

// TestSchedScanModeModel is TestSchedRenameModel with bounds of a few
// paths, so the root folder or sub switches to scan mode, overflows (a
// change whose events are lost, then IN_Q_OVERFLOW), and scans that walk
// early and report late, and succeed, fail or are partial. The worker may
// not finish its scans before the end. Then every file must be as the
// model says or lie in a folder still in scan mode or under a scan still
// running: a change dropped in scan mode or missed by a failed scan is
// never lost without a gap still open (issue #62 item 3).
func TestSchedScanModeModel(t *testing.T) {
	base := t.TempDir()
	paths := []string{"a", "b", "sub/c", "sub/d"}
	var sequences int
	var scanned [3]int
	for range 10 {
		if t.Failed() {
			break // one shrunk failure is enough
		}
		rapid.Check(t, func(rt *rapid.T) {
			m := modelSequence(rt, base, paths, true)
			sequences++
			for i, n := range m.scanned {
				scanned[i] += n
			}
		})
	}
	t.Logf("%d sequences; scans: %d succeeded, %d failed, %d partial",
		sequences, scanned[scanSucceeds], scanned[scanFails], scanned[scanPartial])
}

// modelSequence runs one random sequence of TestSchedRenameModel, or of
// TestSchedScanModeModel with scans. A quarter of the sequences call
// Close before the end (issue #62 item 2): the reads and renames out then
// complete after it, and every deleted file must still get its
// tombstone; a file on disk is left to the reconcile scan of the next
// start.
func modelSequence(rt *rapid.T, base string, paths []string, scans bool) *modelStore {
	{
		root, err := os.MkdirTemp(base, "ws")
		if err != nil {
			rt.Fatal(err)
		}
		scope, err := NewScope(os.DirFS(root), nil, false, true)
		if err != nil {
			rt.Fatal(err)
		}
		for _, p := range paths {
			if err := os.MkdirAll(filepath.Join(root, filepath.Dir(p)), 0o700); err != nil {
				rt.Fatal(err)
			}
		}
		clock := &fakeClock{t: t0}
		tab := NewTable()
		m := &modelStore{t: rt, root: root, content: map[int64]string{}, pathOf: map[int64]string{}, latest: map[string]int64{}}
		s := newScheduler(root, scope, tab, m, clock.now)
		finish := true // the worker finishes its scans at the end
		if scans {
			s.highPaths = rapid.IntRange(1, 3).Draw(rt, "high")
			s.lowPaths = rapid.IntRange(0, s.highPaths-1).Draw(rt, "low")
			finish = rapid.Bool().Draw(rt, "finish scans")
		}
		exists := func(p string) bool {
			_, err := os.Lstat(filepath.Join(root, p))
			return err == nil
		}
		var writes int
		var cookie uint32
		// silent writes p with no event; it reports whether p existed.
		silent := func(p string) bool {
			writes++
			existed := exists(p)
			content := fmt.Sprintf("w%d%s", writes, strings.Repeat("x", writes%5))
			if err := os.WriteFile(filepath.Join(root, p), []byte(content), 0o600); err != nil {
				rt.Fatal(err)
			}
			return existed
		}
		write := func(p string) {
			if !silent(p) {
				s.Event(Event{Op: OpCreate, Path: p})
			}
			s.Event(Event{Op: OpModify, Path: p})
			s.Event(Event{Op: OpCloseWrite, Path: p})
		}
		// Start from captured files, so renames have versions to move.
		for _, p := range paths[:rapid.IntRange(0, len(paths)).Draw(rt, "initial")] {
			write(p)
		}
		clock.add(time.Second)
		s.Advance()
		for len(m.reads) > 0 {
			m.completeRead(s, 0)
		}
		steps := rapid.IntRange(1, 60).Draw(rt, "steps")
		for range steps {
			if err := ledgerError(s); err != nil {
				rt.Fatalf("ledger: %v", err)
			}
			p := rapid.SampledFrom(paths).Draw(rt, "path")
			ops := 9
			if scans {
				ops = 13
			}
			switch op := rapid.IntRange(0, ops).Draw(rt, "op"); {
			case op <= 1:
				write(p)
			case op == 2: // rm
				if exists(p) {
					if err := os.Remove(filepath.Join(root, p)); err != nil {
						rt.Fatal(err)
					}
					s.Event(Event{Op: OpDelete, Path: p})
				}
			case op <= 5: // mv
				q := rapid.SampledFrom(paths).Draw(rt, "to")
				if q != p && exists(p) {
					if err := os.Rename(filepath.Join(root, p), filepath.Join(root, q)); err != nil {
						rt.Fatal(err)
					}
					cookie++
					s.Event(Event{Op: OpMovedFrom, Path: p, Cookie: cookie})
					s.Event(Event{Op: OpMovedTo, Path: q, Cookie: cookie})
				}
			case op == 6: // commit a read
				if len(m.reads) > 0 {
					m.completeRead(s, rapid.IntRange(0, len(m.reads)-1).Draw(rt, "read"))
				}
			case op <= 8: // commit a rename
				if len(m.renames) > 0 {
					m.completeRename(s, rapid.IntRange(0, len(m.renames)-1).Draw(rt, "rename"))
				}
			case op == 9:
				clock.add(time.Duration(rapid.IntRange(1, 200).Draw(rt, "ms")) * time.Millisecond)
				s.Advance()
			case op == 10: // end a scan
				if len(m.scans) > 0 {
					i := rapid.IntRange(0, len(m.scans)-1).Draw(rt, "scan")
					m.completeScan(rt, s, scope, tab, i, rapid.IntRange(scanSucceeds, scanPartial).Draw(rt, "outcome"))
				}
			case op == 11: // a scan walks now and reports later
				if len(m.scans) > 0 {
					m.walkScan(scope, tab, rapid.IntRange(0, len(m.scans)-1).Draw(rt, "walk"))
				}
			case op == 12: // past the backoff, or a slow scan
				clock.add(time.Duration(rapid.IntRange(1, 61).Draw(rt, "s")) * time.Second)
				s.Advance()
			default: // an overflow: a write or rm whose events are lost
				if rapid.Bool().Draw(rt, "silent rm") {
					if exists(p) {
						if err := os.Remove(filepath.Join(root, p)); err != nil {
							rt.Fatal(err)
						}
					}
				} else {
					silent(p)
				}
				s.Event(Event{Op: OpOverflow})
			}
		}
		closed := rapid.IntRange(0, 3).Draw(rt, "close") == 0
		var open []string
		if closed {
			// The gaps that stay open: the folders in scan mode and
			// the scans still running, whose results Close ignores.
			open = s.Close()
			for _, sc := range m.scans {
				open = append(open, sc.w.Path)
			}
		}
		for i := range 200 {
			for len(m.reads) > 0 {
				m.completeRead(s, 0)
			}
			for len(m.renames) > 0 {
				m.completeRename(s, 0)
			}
			for range len(m.scans) { // not the scans these offer
				if !finish && !closed {
					break // slow scans: they never report
				}
				m.completeScan(rt, s, scope, tab, 0, scanSucceeds)
			}
			clock.add(3 * time.Second)
			s.Advance()
			_, ok := s.NextDeadline()
			if len(m.reads) == 0 && len(m.renames) == 0 && (!finish || len(m.scans) == 0) && (!ok || !finish && i >= 25) {
				break
			}
		}
		if len(m.reads) > 0 || len(m.renames) > 0 || finish && len(m.scans) > 0 {
			rt.Fatalf("work never settled: %d reads, %d renames, %d scans", len(m.reads), len(m.renames), len(m.scans))
		}
		if err := ledgerError(s); err != nil {
			rt.Fatalf("ledger: %v", err)
		}
		if !closed {
			open = s.BackpressureDirs()
			if finish && len(open) > 0 {
				rt.Fatalf("folders still in scan mode after every scan succeeded: %q", open)
			}
			for _, sc := range m.scans {
				open = append(open, sc.w.Path)
			}
		}
		for _, p := range paths {
			if slices.ContainsFunc(open, func(d string) bool { return inSubtree(p, d) }) {
				continue // its gap is still open
			}
			e, ok := tab.Lookup(p)
			b, err := os.ReadFile(filepath.Join(root, p))
			if err != nil {
				if ok || m.latest[p] != 0 {
					rt.Fatalf("%s is deleted: table %+v (%v), last version %d", p, e, ok, m.latest[p])
				}
				continue
			}
			if closed {
				continue // left to the reconcile scan of the next start
			}
			v := m.latest[p]
			if !ok || e.State != PathClean || e.Version != v || m.content[v] != string(b) {
				rt.Fatalf("%s holds %q: table %+v (%v), last version %d with %q", p, b, e, ok, v, m.content[v])
			}
		}
		return m
	}
}

// TestSchedCloseOffersNoReadOrScan is issue #65 item 1: after Close the
// scheduler offers notes only. A read, a scan and a scan-mode scan that
// were queued at Close are never offered, so the shutdown order in the
// Close doc (wait for the reads and renames taken before Close, then
// drain the notes) cannot let a read run while the daemon exits.
func TestSchedCloseOffersNoReadOrScan(t *testing.T) {
	t.Run("read, scan and note queued", func(t *testing.T) {
		h := newSched(t)
		h.durable("b.txt", 1)
		h.w.room = 0
		h.ev(OpModify, "a.txt")
		h.move(OpCreate, "d", true, 0)
		h.ev(OpDelete, "b.txt")
		h.s.Close()
		h.w.room = -1
		h.after(time.Hour)
		h.want(tomb("b.txt", 1))
	})
	t.Run("scan-mode scan queued", func(t *testing.T) {
		h := hotFolder(t)
		h.s.Close()
		h.after(time.Hour)
		h.want()
	})
}

// After Close, Missed lists the changes seen by an event that no read
// stored, also those of a read that was out, and only counts what a scan
// found. No note is made for them.
func TestSchedCloseListsMissed(t *testing.T) {
	h := newSched(t)
	h.ev(OpModify, "a.txt")
	at := h.clock.now()
	h.after(time.Second)
	h.want(read("a.txt"))
	h.w.room = 0
	h.ev(OpModify, "b.txt")
	h.s.Close()
	h.s.Complete(read("a.txt"), Result{Outcome: OutcomeChanged})
	h.w.room = -1
	h.after(time.Second)
	h.want()
	got, scanned := h.s.Missed()
	if want := []MissedChange{{"a.txt", at}, {"b.txt", at.Add(time.Second)}}; !slices.Equal(got, want) || scanned != 0 {
		t.Errorf("Missed = %v, %d; want %v", got, scanned, want)
	}
}

// T1.2.12: the status engine's snapshot. Pending counts the paths waiting
// to be read, Reconciling those a scan found, and the lag is the p99 time
// from the last event to the end of a durable read, over the event reads
// of the last minute only.
func TestSchedStats(t *testing.T) {
	h := newSched(t)
	if got := h.s.Stats(); got != (Stats{}) {
		t.Errorf("Stats of a new scheduler = %+v, want zero", got)
	}
	h.ev(OpCreate, "a.txt")
	h.ev(OpCreate, "b.txt")
	put(t, h.root, "c.txt", "c")
	h.w.room = 0 // a scan candidate is due at once: keep it pending
	h.s.Scanned(scanOf("."), ScanResult{Changes: []Change{{Path: "c.txt", Kind: ChangeCreated, Stat: diskStat(t, h.root, "c.txt")}}}, nil)
	if got := h.s.Stats(); got.Pending != 3 || got.Reconciling != 1 {
		t.Errorf("Stats with two events and a scan candidate = %+v, want 3 pending, 1 reconciling", got)
	}
	h.w.room = -1
	h.after(150 * time.Millisecond)
	h.want(reconcile("c.txt"), read("a.txt"), read("b.txt"))
	h.clock.add(50 * time.Millisecond)
	h.s.Complete(read("a.txt"), durableResult(Stat{Size: 1}, 1))
	h.clock.add(100 * time.Millisecond)
	h.s.Complete(read("b.txt"), durableResult(Stat{Size: 1}, 2))
	// A scan's read does not count: its time is the scan's, not an event's.
	h.clock.add(30 * time.Second)
	h.s.Complete(reconcile("c.txt"), durableResult(Stat{Size: 1}, 3))
	got := h.s.Stats()
	if got.Pending != 0 || got.Reconciling != 0 || got.LagP99 != 300*time.Millisecond {
		// a.txt took 200 ms, b.txt 300 ms: the p99 of two reads is the larger.
		t.Errorf("Stats after the reads = %+v, want none pending and a p99 lag of 300ms", got)
	}
	h.clock.add(time.Hour)
	if got := h.s.Stats(); got.LagP99 != 0 {
		t.Errorf("lag an hour later = %v, want 0: no read in the last minute", got.LagP99)
	}
}

// T1.2.12: every period a folder spends in scan mode is reported once,
// also one that began and ended between two calls, so the status engine
// records a gap for it.
func TestSchedScanModePeriods(t *testing.T) {
	h := newSched(t)
	if err := os.Mkdir(filepath.Join(h.root, "d"), 0o700); err != nil {
		t.Fatal(err)
	}
	h.s.Scanned(scanOf("d"), ScanResult{}, errors.New("open failed"))
	from := h.clock.now()
	open, ended := h.s.ScanModePeriods()
	if want := []ScanModePeriod{{Dir: "d", From: from}}; !slices.Equal(open, want) || len(ended) != 0 {
		t.Fatalf("ScanModePeriods = %+v, %+v; want %+v open and none ended", open, ended, want)
	}
	h.after(time.Second)
	h.want(modeScan("d", 1))
	h.s.Scanned(modeScan("d", 1), ScanResult{}, nil)
	to := h.clock.now()
	open, ended = h.s.ScanModePeriods()
	if want := []ScanModePeriod{{Dir: "d", From: from, To: to}}; len(open) != 0 || !slices.Equal(ended, want) {
		t.Fatalf("ScanModePeriods after the scan = %+v, %+v; want none open and %+v ended", open, ended, want)
	}
	if open, ended = h.s.ScanModePeriods(); len(open) != 0 || len(ended) != 0 {
		t.Errorf("ScanModePeriods again = %+v, %+v; want nothing: each period is reported once", open, ended)
	}
	// In and out between two calls.
	h.s.Scanned(scanOf("d"), ScanResult{}, errors.New("open failed"))
	from = h.clock.now()
	h.after(time.Second)
	h.want(modeScan("d", 2))
	h.s.Scanned(modeScan("d", 2), ScanResult{}, nil)
	if open, ended = h.s.ScanModePeriods(); len(open) != 0 || !slices.Equal(ended, []ScanModePeriod{{Dir: "d", From: from, To: h.clock.now()}}) {
		t.Errorf("ScanModePeriods after a short period = %+v, %+v; want it ended", open, ended)
	}
}

// T1.2.12 (issue #65, issue #75): Unfinished names the paths of the work
// the shutdown drain waits for: notes not offered, and reads and renames
// offered and not reported. It is empty once every one is done.
func TestSchedUnfinished(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "a", "a")
	h.durable("a", 1)
	h.durable("gone.txt", 2)
	h.mv("a", "b", 1)
	h.want(renamed("a", "b", 1))
	h.ev(OpModify, "r.txt")
	h.after(150 * time.Millisecond)
	h.want(read("r.txt"))
	h.w.room = 0
	h.ev(OpDelete, "gone.txt")
	h.s.Close()
	if got, want := h.s.Unfinished(), []string{"a", "b", "gone.txt", "r.txt"}; !slices.Equal(got, want) {
		t.Errorf("Unfinished = %q, want %q", got, want)
	}
	h.w.room = -1
	h.after(retryDelay)
	h.want(tomb("gone.txt", 2))
	h.s.Complete(renamed("a", "b", 1), durableResult(Stat{}, 3))
	h.s.Complete(read("r.txt"), durableResult(Stat{Size: 1}, 4))
	if got := h.s.Unfinished(); len(got) != 0 {
		t.Errorf("Unfinished once all is done = %q, want none", got)
	}
}

// PR #105 review, findings 1 and 7: a read of a scan candidate counts as
// queued and reconciling until it has ended, and one that cannot succeed
// stops counting as reconciling after its tries, while it is retried.
func TestSchedStatsReconcileInFlight(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "c.txt", "c")
	h.s.Scanned(scanOf("."), ScanResult{Changes: []Change{{Path: "c.txt", Kind: ChangeCreated, Stat: diskStat(t, h.root, "c.txt")}}}, nil)
	for try := range tornReads {
		h.want(reconcile("c.txt"))
		if got := h.s.Stats(); got.Pending != 1 || got.Reconciling != 1 {
			t.Fatalf("Stats during read %d = %+v, want 1 pending, 1 reconciling", try+1, got)
		}
		h.s.Complete(reconcile("c.txt"), Result{Outcome: OutcomeChanged})
		if try < tornReads-1 {
			h.after(settleDelay)
		}
	}
	if got := h.s.Stats(); got.Pending != 1 || got.Reconciling != 0 {
		t.Errorf("Stats of an unstable file = %+v, want 1 pending, none reconciling", got)
	}
	h.after(quietDelay)
	h.want(reconcile("c.txt"))
	if got := h.s.Stats(); got.Pending != 1 || got.Reconciling != 0 {
		t.Errorf("Stats while it is read again = %+v, want 1 pending, none reconciling", got)
	}
}

// Issue #107: a second read is not pending work, but one during which a
// change dirtied its path is: the path waits to be read again.
func TestSchedStatsDirtiedRecheck(t *testing.T) {
	for name, tc := range map[string]struct {
		change      func(h *sched)
		reconciling int
	}{
		"event": {func(h *sched) { h.ev(OpModify, "a") }, 0},
		"scan": {func(h *sched) {
			h.s.Scanned(scanOf("."), ScanResult{Changes: []Change{{Path: "a", Kind: ChangeModified, Stat: diskStat(h.t, h.root, "a")}}}, nil)
		}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			h := newSched(t)
			put(t, h.root, "a", "v1")
			h.ev(OpCreate, "a")
			h.after(settleDelay)
			h.want(read("a"))
			h.s.Complete(read("a"), Result{Outcome: OutcomeDurable, Stat: diskStat(t, h.root, "a"), Version: 1, Recheck: true})
			h.after(RecheckDelay)
			h.want(recheck("a", 1))
			if got := h.s.Stats(); got.Pending != 0 || got.Reconciling != 0 {
				t.Errorf("Stats during a clean second read = %+v, want none pending", got)
			}
			put(t, h.root, "a", "v2 v2")
			tc.change(h)
			if got := h.s.Stats(); got.Pending != 1 || got.Reconciling != tc.reconciling {
				t.Errorf("Stats during a dirtied second read = %+v, want 1 pending, %d reconciling", got, tc.reconciling)
			}
		})
	}
}

// Third PR #105 review: a path whose write to the store failed is read
// again without end and stays counted until it is stored, deleted, moved
// or out of scope; a move carries it to the new path.
func TestSchedStoreFailed(t *testing.T) {
	failed := func(h *sched, path string) {
		h.t.Helper()
		put(h.t, h.root, path, path)
		h.ev(OpCreate, path)
		h.after(settleDelay)
		h.want(read(path))
		h.s.Complete(read(path), Result{Outcome: OutcomeStoreFailed})
	}
	count := func(h *sched, want int, when string) {
		h.t.Helper()
		if got := h.s.Stats().StoreFailed; got != want {
			h.t.Errorf("%s: StoreFailed = %d, want %d", when, got, want)
		}
	}
	t.Run("retried until stored", func(t *testing.T) {
		h := newSched(t)
		failed(h, "a")
		for range 2 * tornReads {
			count(h, 1, "while it fails")
			h.after(quietDelay)
			h.want(read("a"))
			h.s.Complete(read("a"), Result{Outcome: OutcomeStoreFailed})
		}
		h.after(quietDelay)
		h.want(read("a"))
		count(h, 1, "during the retry")
		h.s.Complete(read("a"), durableResult(Stat{Size: 1}, 1))
		count(h, 0, "once stored")
	})
	t.Run("deleted", func(t *testing.T) {
		h := newSched(t)
		failed(h, "a")
		h.ev(OpDelete, "a")
		count(h, 0, "deleted")
	})
	t.Run("moved", func(t *testing.T) {
		h := newSched(t)
		failed(h, "a")
		h.mv("a", "b", 1)
		count(h, 1, "moved")
		h.after(quietDelay)
		h.s.Complete(read("b"), durableResult(Stat{Size: 1}, 1))
		count(h, 0, "new path stored")
	})
	t.Run("out of scope", func(t *testing.T) {
		h := newSched(t)
		failed(h, "a")
		h.s.SetScope(scopeFor(t, h.root, "a"))
		count(h, 0, "excluded")
	})
}

// Issue #107: the read of an unstored path stays through back-pressure, as
// a scan may not find the path, and does not count toward the high bound.
func TestSchedBackpressureKeepsUnstored(t *testing.T) {
	// unstored runs n files in d up to a failed write each.
	unstored := func(t *testing.T, n int) *sched {
		h := newSched(t)
		h.s.lowPaths, h.s.highPaths = 2, 4
		for i := range n {
			p := fmt.Sprintf("d/u%d", i)
			put(t, h.root, p, "u")
			h.ev(OpCreate, p)
			h.after(settleDelay)
			h.want(read(p))
			h.s.Complete(read(p), Result{Outcome: OutcomeStoreFailed})
		}
		return h
	}
	t.Run("not counted", func(t *testing.T) {
		h := unstored(t, 6)
		h.ev(OpCreate, "d/new")
		h.wantModeDirs()
	})
	t.Run("not dropped", func(t *testing.T) {
		h := unstored(t, 1)
		for i := range 5 {
			h.ev(OpCreate, fmt.Sprintf("d/f%d", i))
		}
		h.wantModeDirs("d")
		if got := h.s.Stats(); got.Pending != 1 || got.StoreFailed != 1 {
			t.Errorf("Stats in scan mode = %+v, want the unstored path pending", got)
		}
		h.after(storeRetry)
		if !slices.Contains(h.w.got, read("d/u0")) {
			t.Errorf("offered:\n%s\nwant the read of d/u0", workList(h.w.got))
		}
		h.w.got = nil
	})
}

// Issue #107: a rename that was not stored counts on its target.
func TestSchedStoreFailedRename(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "a", "a")
	h.durable("a", 1)
	h.mv("a", "b", 1)
	h.want(renamed("a", "b", 1))
	h.s.Complete(renamed("a", "b", 1), Result{Outcome: OutcomeStoreFailed})
	if got := h.s.Stats().StoreFailed; got != 1 {
		t.Errorf("StoreFailed after the failed rename = %d, want 1", got)
	}
	// The count is on b: deleting it ends it.
	h.ev(OpDelete, "b")
	if got := h.s.Stats().StoreFailed; got != 0 {
		t.Errorf("StoreFailed after deleting the target = %d, want 0", got)
	}
}

// Issue #107: a rename that replaces an unstored path ends its count, as
// the content that was not stored is gone.
func TestSchedStoreFailedReplaced(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "a", "a")
	h.durable("a", 1)
	put(t, h.root, "b", "b")
	h.ev(OpCreate, "b")
	h.after(settleDelay)
	h.want(read("b"))
	h.s.Complete(read("b"), Result{Outcome: OutcomeStoreFailed})
	h.mv("a", "b", 1)
	if got := h.s.Stats().StoreFailed; got != 0 {
		t.Errorf("StoreFailed after b was replaced = %d, want 0", got)
	}
}

// keptWalk counts the pending reads back-pressure keeps as it did before
// the running counter (issue #107): by walking all of them.
func keptWalk(s *Scheduler) int {
	kept := 0
	for p, it := range s.pending {
		if s.mustKeep(p) && it.prio == prioLive && !it.reconcile {
			kept++
		}
	}
	return kept
}

// Issue #107: the running count of kept reads equals the walk it replaced
// after any order of events, results, scans, renames, scope changes and
// barriers, so back-pressure decides as before.
func TestSchedKeptCountRandom(t *testing.T) {
	rng := rand.New(rand.NewPCG(107, 107))
	h := newSched(t)
	h.s.lowPaths, h.s.highPaths = 3, 6
	var out []Work
	h.s.worker = workerFunc(func(w Work) bool {
		out = append(out, w)
		return true
	})
	var names []string
	for _, d := range []string{"d", "e", "d/s"} {
		for i := range 16 {
			names = append(names, fmt.Sprintf("%s/f%d", d, i))
		}
	}
	for _, p := range names {
		put(t, h.root, p, "x")
	}
	peak := 0
	for step := range 20000 {
		p, q := names[rng.IntN(len(names))], names[rng.IntN(len(names))]
		switch rng.IntN(12) {
		case 0, 1:
			put(t, h.root, p, strconv.Itoa(step))
			h.s.Event(Event{Op: OpCreate, Path: p})
		case 2:
			_ = os.Remove(filepath.Join(h.root, p))
			h.s.Event(Event{Op: OpDelete, Path: p})
		case 3:
			if p != q && os.Rename(filepath.Join(h.root, p), filepath.Join(h.root, q)) == nil {
				h.s.Event(Event{Op: OpMovedFrom, Path: p, Cookie: uint32(step + 1)})
				h.s.Event(Event{Op: OpMovedTo, Path: q, Cookie: uint32(step + 1)})
			}
		case 4:
			if st, err := h.s.lstat(p); err == nil {
				h.s.Scanned(scanOf("."), ScanResult{Changes: []Change{{Path: p, Kind: ChangeModified, Stat: st}}}, nil)
			}
		case 5:
			if rng.IntN(20) == 0 {
				h.s.SetScope(scopeFor(t, h.root, "e"))
			} else {
				h.s.SetScope(scopeFor(t, h.root))
			}
		case 6:
			mark, _ := h.s.Begin(0)
			if err := ledgerError(h.s); err != nil {
				t.Fatalf("step %d: %v", step, err)
			}
			h.s.End(mark)
		case 7:
			h.clock.add(time.Duration(rng.IntN(200)) * time.Millisecond)
			h.s.Advance()
		default:
			if len(out) == 0 {
				break
			}
			i := rng.IntN(len(out))
			w := out[i]
			out = slices.Delete(out, i, i+1)
			switch w.Kind {
			case WorkScan:
				h.s.Scanned(w, ScanResult{}, nil)
			case WorkRead, WorkRename:
				st, _ := h.s.lstat(w.Path)
				r := []Result{
					durableResult(st, int64(step+1)),
					{Outcome: OutcomeStoreFailed},
					{Outcome: OutcomeStoreFailed},
					{Outcome: OutcomeChanged},
					{Outcome: OutcomeChanged, Denied: true},
					{Outcome: OutcomeVanished},
				}[rng.IntN(6)]
				h.s.Complete(w, r)
			}
		}
		if err := ledgerError(h.s); err != nil {
			t.Fatalf("step %d: %v", step, err)
		}
		h.s.mu.Lock()
		peak = max(peak, h.s.kept)
		h.s.mu.Unlock()
	}
	if peak <= h.s.highPaths {
		t.Errorf("peak kept = %d, want over the high bound %d", peak, h.s.highPaths)
	}
}

// A table rebuilt at daemon start can hold a ctime later than the file's:
// the wall clock stepped back before the file was changed while the daemon
// was down. The candidate is what is on disk, so it is read.
func TestSchedScanAfterClockStepBack(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "a.txt", "a")
	set(t, h.tab, "a.txt", Entry{Stat: Stat{CtimeNs: 1 << 62}, Version: 2, State: PathClean})
	res, err := Scan(h.root, scopeFor(t, h.root), ".", h.tab)
	if err != nil {
		t.Fatal(err)
	}
	h.s.Scanned(scanOf("."), res, nil)
	h.want(reconcile("a.txt"))
}

// A file replaced by a directory while no event was seen is deleted.
func TestSchedScanFileReplacedByDir(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "a/b.txt", "b")
	set(t, h.tab, "a", Entry{Stat: Stat{Mode: 0o100600, Size: 1}, Version: 3, State: PathClean})
	res, err := Scan(h.root, scopeFor(t, h.root), ".", h.tab)
	if err != nil {
		t.Fatal(err)
	}
	h.s.Scanned(scanOf("."), res, nil)
	h.want(Work{Kind: WorkTombstone, Path: "a", Version: 3, Reconcile: true}, reconcile("a/b.txt"))
}

// T1.2.8: a path the table knows is not queued again, the reads of the
// ingest are marked, the table holds the stat of the walk until the read,
// and the counts follow the reads.
func TestSchedIngest(t *testing.T) {
	h := newSched(t)
	var marked []bool
	h.s.worker = workerFunc(func(w Work) bool {
		if !h.w.Offer(w) {
			return false
		}
		marked = append(marked, w.Ingest)
		return true
	})
	h.w.room = 0
	st := Stat{Mode: 0o100600, Size: 1, Inode: 1}
	h.durable("known", 7)
	h.s.Ingest("known", IngestClean, st)
	h.s.Ingest("a", IngestUntracked, st)
	h.s.Ingest("b", IngestClean, st)
	got := h.s.Stats()
	if got.IngestLeft != 2 || got.IngestHolding != 2 || !got.IngestUntracked || got.Pending != 2 {
		t.Errorf("Stats after queueing = %+v, want 2 left, one untracked", got)
	}
	if e, _ := h.tab.Lookup("a"); e.Stat != st {
		t.Errorf("table stat of a queued file = %+v, want the walk's", e.Stat)
	}
	h.w.room = -1
	h.s.Advance()
	h.want(read("a"), read("b"))
	if !slices.Equal(marked, []bool{true, true}) {
		t.Errorf("Ingest of the reads = %v, want both", marked)
	}
	h.s.Complete(read("a"), durableResult(st, 8))
	h.s.Complete(read("b"), Result{Outcome: OutcomeVanished})
	got = h.s.Stats()
	if got.IngestLeft != 0 || got.IngestGone != 1 || got.IngestUntracked {
		t.Errorf("Stats after the reads = %+v, want none left and one gone", got)
	}
}

type workerFunc func(Work) bool

func (f workerFunc) Offer(w Work) bool { return f(w) }

// Issue #125: back-pressure drops waiting ingest files, so a file that is
// not in the table is still left, not gone, while it is at or below a folder
// in scan mode, until the scan of that folder ends.
func TestSchedIngestBackpressure(t *testing.T) {
	const n = 30
	queued := func(t *testing.T) *sched {
		h := newSched(t)
		h.s.lowPaths, h.s.highPaths = 5, 20
		h.w.room = 0
		for i := range n {
			h.s.Ingest(fmt.Sprintf("u/f%02d", i), IngestUntracked, Stat{Size: 1})
		}
		return h
	}
	want := func(t *testing.T, h *sched, left, gone int, when string) {
		t.Helper()
		st := h.s.Stats()
		if st.IngestLeft != left || st.IngestHolding != left || st.IngestGone != gone || !st.IngestUntracked {
			t.Errorf("%s: left %d, holding %d, gone %d, untracked %v; want %d, %d, %d, true",
				when, st.IngestLeft, st.IngestHolding, st.IngestGone, st.IngestUntracked, left, left, gone)
		}
	}
	rename := func(h *sched, from, to string, cookie uint32) {
		h.move(OpMovedFrom, from, true, cookie)
		h.move(OpMovedTo, to, true, cookie)
	}
	// found reports the scan of dir with all but one of the files, now
	// below dir: that one is gone.
	found := func(t *testing.T, h *sched, dir string, id int64) {
		t.Helper()
		var res ScanResult
		for i := range n - 1 {
			p := fmt.Sprintf("%s/f%02d", dir, i)
			put(t, h.root, p, "x")
			res.Changes = append(res.Changes, Change{Path: p, Kind: ChangeModified, Stat: diskStat(t, h.root, p)})
		}
		h.s.Scanned(modeScan(dir, id), res, nil)
	}
	t.Run("renamed folder", func(t *testing.T) {
		h := queued(t)
		rename(h, "u", "w", 1)
		h.wantModeDirs("w")
		want(t, h, n, 0, "in scan mode")
		h.w.room = -1
		h.s.Advance()
		h.want(modeScan("w", 1), Work{Kind: WorkScan, Path: "w"})
		want(t, h, n, 0, "while the scan runs")
		h.w.room = 0
		found(t, h, "w", 1)
		h.wantModeDirs()
		want(t, h, n-1, 1, "after the scan")
	})
	t.Run("events", func(t *testing.T) {
		h := queued(t)
		for i := range n {
			h.ev(OpModify, fmt.Sprintf("u/f%02d", i))
		}
		h.wantModeDirs("u")
		want(t, h, n, 0, "in scan mode")
	})
	t.Run("renamed again in scan mode", func(t *testing.T) {
		h := queued(t)
		rename(h, "u", "w", 1)
		rename(h, "w", "x", 2)
		want(t, h, n, 0, "after the second rename")
		h.w.room = -1
		h.s.Advance()
		h.after(time.Second)
		h.s.Scanned(modeScan("w", 1), ScanResult{}, nil) // nothing is there now
		want(t, h, n, 0, "after the scan of the old name")
	})
	// Second review of PR #126: a scan offered before a rename may have
	// passed the new name, so it does not end the scan mode there.
	t.Run("renamed back while the scan is out", func(t *testing.T) {
		h := queued(t)
		rename(h, "u", "w", 1)
		h.w.room = -1
		h.s.Advance()
		h.w.room = 0
		rename(h, "w", "x", 2)
		rename(h, "x", "w", 3)
		h.s.Scanned(modeScan("w", 1), ScanResult{}, nil)
		want(t, h, n, 0, "after the old scan")
	})
	t.Run("renamed inside a folder while its scan is out", func(t *testing.T) {
		h := newSched(t)
		h.s.lowPaths, h.s.highPaths = 5, 20
		h.w.room = 0
		for i := range n {
			h.s.Ingest(fmt.Sprintf("u/a/f%02d", i), IngestUntracked, Stat{Size: 1})
		}
		rename(h, "u", "x", 1)
		for i := range 21 { // x itself goes to scan mode too
			h.ev(OpModify, fmt.Sprintf("x/g%02d", i))
		}
		h.wantModeDirs("x", "x/a")
		h.w.room = -1
		h.s.Advance()
		out := h.w.got
		h.w.room = 0
		rename(h, "x/a", "x/b", 2)
		for _, w := range out {
			if w.Kind == WorkScan && w.Version != 0 {
				h.s.Scanned(w, ScanResult{}, nil)
			}
		}
		want(t, h, n, 0, "after the old scan")
	})
}

// First review of PR #122, finding 1: a file renamed before its read stays
// in the ingest in its class, also between the two halves of the rename,
// and a file whose reads ran out of tries is still not done.
func TestSchedIngestRenameAndTried(t *testing.T) {
	queued := func(t *testing.T) *sched {
		h := newSched(t)
		h.w.room = 0
		h.s.Ingest("u/a", IngestUntracked, Stat{Size: 1})
		h.s.Ingest("u/b", IngestUntracked, Stat{Size: 1})
		h.s.Ingest("c", IngestClean, Stat{Size: 1})
		return h
	}
	want := func(t *testing.T, h *sched, left, gone int, untracked bool, when string) {
		t.Helper()
		if st := h.s.Stats(); st.IngestLeft != left || st.IngestGone != gone || st.IngestUntracked != untracked {
			t.Errorf("%s: left %d, gone %d, untracked %v; want %d, %d, %v",
				when, st.IngestLeft, st.IngestGone, st.IngestUntracked, left, gone, untracked)
		}
	}
	for _, c := range []struct {
		name, from, to string
		dir            bool
	}{{"folder", "u", "w", true}, {"file", "u/a", "u/z", false}} {
		t.Run(c.name, func(t *testing.T) {
			h := queued(t)
			h.move(OpMovedFrom, c.from, c.dir, 1)
			want(t, h, 3, 0, true, "between the halves")
			h.move(OpMovedTo, c.to, c.dir, 1)
			want(t, h, 3, 0, true, "after the rename")
		})
	}
	t.Run("moved out", func(t *testing.T) {
		h := queued(t)
		h.move(OpMovedFrom, "u", true, 1)
		h.after(time.Second)
		want(t, h, 1, 2, false, "after the pairing window")
	})
	t.Run("out of tries", func(t *testing.T) {
		h := newSched(t)
		h.s.Ingest("u/a", IngestUntracked, Stat{Size: 1})
		for range tornReads {
			h.after(quietDelay)
			h.s.Complete(read("u/a"), Result{Outcome: OutcomeChanged, Denied: true})
		}
		want(t, h, 1, 0, true, "out of tries")
		if st := h.s.Stats(); st.IngestHolding != 0 {
			t.Errorf("holding = %d, want 0", st.IngestHolding)
		}
	})
}

// T1.2.9: a barrier takes the reads it is owed ahead of the queue and
// waits for them only; after it they go back to their queues.
func TestSchedBarrierMark(t *testing.T) {
	h := newSched(t)
	h.w.room = 0
	put(t, h.root, "i", "i")
	h.s.Ingest("i", IngestClean, Stat{Size: 1})
	put(t, h.root, "a", "a")
	h.ev(OpModify, "a")
	mark := h.begin()
	put(t, h.root, "b", "b")
	h.ev(OpModify, "b")
	if !h.s.Owed(mark).Work {
		t.Fatal("nothing is owed with two reads waiting")
	}
	h.w.room = -1
	h.s.Advance()
	h.want(read("a"), read("i")) // both due at the mark
	h.s.Complete(read("i"), durableResult(Stat{Size: 1}, 1))
	h.s.Complete(read("a"), durableResult(Stat{Size: 1}, 2))
	if h.s.Owed(mark).Work {
		t.Error("the barrier waits for a change made after its mark")
	}
	h.s.End(mark)
	h.after(settleDelay)
	h.want(read("b"))
}

func (h *sched) offered(w Work) {
	h.t.Helper()
	if !slices.Contains(h.w.got, w) {
		h.t.Errorf("offered:\n%s\nwant also %+v", workList(h.w.got), w)
	}
	h.w.got = nil
}

// intoScanMode puts the folder d in scan mode with two more pending
// files. The worker must refuse work.
func (h *sched) intoScanMode() {
	h.t.Helper()
	h.s.SetBounds(0, 1)
	h.ev(OpModify, "d/a")
	h.ev(OpModify, "d/b")
	h.wantModeDirs("d")
	h.s.SetBounds(10, 20)
}

// readOut leaves a read of d/x out.
func readOut(t *testing.T) *sched {
	t.Helper()
	h := newSched(t)
	put(t, h.root, "d/x", "x")
	h.ev(OpModify, "d/x")
	h.after(settleDelay)
	h.want(read("d/x"))
	h.w.room = 0
	return h
}

// T1.2.9: a folder that enters scan mode after the mark drops
// nothing a barrier waits for.
func TestSchedBarrierScanModeAfterMark(t *testing.T) {
	t.Run("change during a read", func(t *testing.T) {
		h := readOut(t)
		h.ev(OpModify, "d/x")
		mark := h.begin()
		h.intoScanMode()
		h.s.Complete(read("d/x"), durableResult(Stat{Size: 1}, 1))
		if !h.s.Owed(mark).Work {
			t.Error("the change of d/x made before the mark is not owed")
		}
		h.w.room = -1
		h.after(settleDelay)
		h.offered(read("d/x"))
	})
	t.Run("candidate of a scan", func(t *testing.T) {
		h := newSched(t)
		h.w.room = 0
		put(t, h.root, "d/x", "x")
		w := h.s.TrackScan("d")
		mark := h.begin()
		h.intoScanMode()
		h.s.Scanned(w, ScanResult{Changes: []Change{{Kind: ChangeCreated, Path: "d/x", Stat: diskStat(t, h.root, "d/x")}}}, nil)
		if !h.s.Owed(mark).Work {
			t.Error("the file the scan found is not owed")
		}
		h.w.room = -1
		h.s.Advance()
		h.offered(reconcile("d/x"))
	})
	t.Run("rename not stored", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "d/x", "x")
		h.durable("d/x", 1)
		st, _ := h.tab.Delete("d/x")
		set(t, h.tab, "a", st)
		h.move(OpMovedFrom, "a", false, 1)
		h.move(OpMovedTo, "d/x", false, 1)
		h.want(renamed("a", "d/x", 1))
		mark := h.begin()
		h.w.room = 0
		h.intoScanMode()
		h.s.Complete(renamed("a", "d/x", 1), Result{Outcome: OutcomeChanged})
		h.w.room = -1
		h.after(settleDelay)
		h.offered(read("d/x"))
		if !h.s.Owed(mark).Work {
			t.Error("the target of the rename is not owed")
		}
	})
	t.Run("path not stored", func(t *testing.T) {
		h := readOut(t)
		h.ev(OpModify, "d/x")
		h.intoScanMode()
		h.s.Complete(read("d/x"), Result{Outcome: OutcomeStoreFailed})
		h.w.room = -1
		h.after(storeRetry)
		h.offered(read("d/x"))
	})
}

// A scan of a folder in scan mode that ends after the mark passes on the
// generation of what the folder has to find.
func TestSchedBarrierModeScanResult(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "d/x", "x")
	w := h.s.TrackScan("d")
	mark := h.begin()
	h.s.Scanned(w, ScanResult{}, errors.New("failed"))
	if got := h.s.Owed(mark).Modes; !slices.Equal(got, []string{"d"}) {
		t.Errorf("Owed.Modes = %q, want d", got)
	}
	h.after(scanRetryMin)
	h.want(modeScan("d", 1))
	h.w.room = 0
	h.s.Scanned(modeScan("d", 1), ScanResult{Changes: []Change{{Kind: ChangeCreated, Path: "d/x", Stat: diskStat(t, h.root, "d/x")}}}, nil)
	if !h.s.Owed(mark).Work {
		t.Error("the file the scan found is not owed")
	}
}

// The tombstone of a read whose file a scan from before the mark no
// longer found is owed.
func TestSchedBarrierTombstoneAfterRead(t *testing.T) {
	h := newSched(t)
	h.durable("a", 1)
	w := h.s.TrackScan(".")
	mark := h.begin()
	h.ev(OpModify, "a")
	h.after(settleDelay)
	h.want(read("a"))
	h.s.Scanned(w, ScanResult{Changes: []Change{{Kind: ChangeDeleted, Path: "a"}}}, nil)
	h.w.room = 0
	h.s.Complete(read("a"), durableResult(Stat{Size: 1}, 2))
	if !h.s.Owed(mark).Work {
		t.Error("the tombstone of a is not owed")
	}
}

// exposedRecheck has a second read of a waiting in a folder with no watch.
func exposedRecheck(t *testing.T) *sched {
	t.Helper()
	h := newSched(t)
	h.s.watched = func(string) bool { return false }
	put(t, h.root, "a", "a")
	h.ev(OpModify, "a")
	h.after(settleDelay)
	h.want(read("a"))
	h.s.Complete(read("a"), Result{Outcome: OutcomeDurable, Stat: diskStat(t, h.root, "a"), Version: 1, Recheck: true})
	return h
}

// An exposed second read that a later change supersedes stays waited for.
func TestSchedBarrierSupersededRecheck(t *testing.T) {
	h := exposedRecheck(t)
	mark := h.begin()
	h.ev(OpModify, "a")
	h.w.room = 0
	h.after(RecheckDelay)
	if got := h.s.Owed(mark).Young; !slices.Equal(got, []string{"a"}) {
		t.Fatalf("Young = %q, want a until it is read again", got)
	}
	h.w.room = -1
	h.s.Advance()
	h.want(read("a"))
	h.s.Complete(read("a"), durableResult(diskStat(t, h.root, "a"), 2))
	if o := h.s.Owed(mark); o.Work || len(o.Young) != 0 {
		t.Errorf("Owed = %+v after the read, want nothing", o)
	}
}

// A file renamed while its exposed second read waits is read under its
// new name, also when the second read is due between the two events.
func TestSchedBarrierRecheckDueInRename(t *testing.T) {
	h := exposedRecheck(t)
	mark := h.begin()
	h.after(RecheckDelay - movePairWindow/2)
	// The rename is made before its events, as the kernel does: a moved-from
	// handled with the file still at a would be a read that raced it, and b
	// would get no version of a (T1.2.22).
	if err := os.Rename(filepath.Join(h.root, "a"), filepath.Join(h.root, "b")); err != nil {
		t.Fatal(err)
	}
	h.move(OpMovedFrom, "a", false, 1)
	h.after(movePairWindow / 2)
	h.move(OpMovedTo, "b", false, 1)
	h.want(renamed("a", "b", 1))
	h.s.Complete(renamed("a", "b", 1), Result{Outcome: OutcomeDurable, Version: 2})
	h.after(settleDelay)
	h.offered(read("b"))
	if !h.s.Owed(mark).Work {
		t.Error("the read of b is not owed")
	}
}

// A change from before the mark that is deleted or replaced before it is
// read is reported as lost.
func TestSchedBarrierLost(t *testing.T) {
	pending := func(t *testing.T) *sched {
		h := newSched(t)
		h.w.room = 0
		put(t, h.root, "a", "a")
		h.ev(OpModify, "a")
		return h
	}
	out := func(t *testing.T) *sched {
		h := pending(t)
		h.w.room = -1
		h.after(settleDelay)
		h.want(read("a"))
		return h
	}
	remove := func(h *sched) {
		_ = os.Remove(filepath.Join(h.root, "a"))
		h.ev(OpDelete, "a")
	}
	replace := func(h *sched) {
		h.move(OpMovedFrom, "tmp", false, 7)
		h.move(OpMovedTo, "a", false, 7)
	}
	for _, c := range []struct {
		name  string
		setup func(t *testing.T) *sched
		act   func(h *sched)
		end   Outcome
	}{
		{"pending deleted", pending, remove, 0},
		{"pending replaced", pending, replace, 0},
		{"read deleted", out, remove, OutcomeVanished},
		{"read replaced", out, replace, OutcomeChanged},
		{"vanished", out, func(*sched) {}, OutcomeVanished},
		{"second read deleted", exposedRecheck, remove, 0},
		{"second read replaced", exposedRecheck, replace, 0},
		{"refused deleted", func(t *testing.T) *sched {
			h := out(t)
			h.s.Complete(read("a"), Result{Outcome: OutcomeChanged, Denied: true})
			return h
		}, remove, OutcomeVanished},
		{"newer read of a second read deleted", exposedRecheck, func(h *sched) {
			h.ev(OpModify, "a")
			h.after(settleDelay)
			h.want(read("a"))
			remove(h)
		}, OutcomeVanished},
		{"refused moved away", func(t *testing.T) *sched {
			h := out(t)
			h.s.Complete(read("a"), Result{Outcome: OutcomeChanged, Denied: true})
			return h
		}, func(h *sched) {
			h.move(OpMovedFrom, "a", false, 7)
			h.after(movePairWindow)
		}, OutcomeVanished},
		{"rename not stored, target deleted", func(t *testing.T) *sched {
			h := newSched(t)
			h.durable("b", 1)
			st, _ := h.tab.Delete("b")
			set(t, h.tab, "a", st)
			h.move(OpMovedFrom, "a", false, 1)
			put(t, h.root, "b", "b")
			h.move(OpMovedTo, "b", false, 1)
			h.want(renamed("a", "b", 1))
			return h
		}, func(h *sched) {
			_ = os.Remove(filepath.Join(h.root, "b"))
			h.ev(OpDelete, "b")
			h.s.Complete(renamed("a", "b", 1), Result{Outcome: OutcomeChanged})
		}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := c.setup(t)
			mark := h.begin()
			if h.s.Lost(mark) {
				t.Fatal("lost at the mark")
			}
			c.act(h)
			if c.end != 0 {
				h.s.Complete(read("a"), Result{Outcome: c.end})
			}
			if !h.s.Lost(mark) {
				t.Error("the loss is not reported")
			}
		})
	}
	t.Run("deleted before the mark", func(t *testing.T) {
		h := pending(t)
		remove(h)
		if mark := h.begin(); h.s.Lost(mark) {
			t.Error("lost: the deletion came before the barrier")
		}
	})
}

// Losses are tracked from the mark.
func TestSchedBarrierFromMark(t *testing.T) {
	remove := func(h *sched, p string) {
		_ = os.Remove(filepath.Join(h.root, p))
		h.ev(OpDelete, p)
	}
	create := func(h *sched, p string) {
		put(h.t, h.root, p, p)
		h.ev(OpModify, p)
	}
	t.Run("deleted after the mark", func(t *testing.T) {
		h := newSched(t)
		h.w.room = 0
		create(h, "a")
		w := h.begin()
		remove(h, "a")
		if !h.s.Lost(w) {
			t.Error("the loss is not reported")
		}
	})
	t.Run("made and deleted after the mark", func(t *testing.T) {
		h := newSched(t)
		h.w.room = 0
		w := h.begin()
		create(h, "tmp")
		remove(h, "tmp")
		if h.s.Lost(w) {
			t.Error("lost: the change was made after the mark")
		}
	})
	t.Run("ingest", func(t *testing.T) {
		h := newSched(t)
		h.w.room = 0
		w := h.begin()
		put(t, h.root, "a", "a")
		h.s.Ingest("a", IngestClean, Stat{Size: 1})
		remove(h, "a")
		if !h.s.Lost(w) {
			t.Error("the loss of an ingest file is not reported")
		}
	})
	t.Run("scan asked for before the mark", func(t *testing.T) {
		h := newSched(t)
		h.w.room = 0
		gen := h.s.Generation()
		w := h.begin()
		put(t, h.root, "a", "a")
		h.s.Scanned(h.s.TrackScanAt(".", gen), ScanResult{Changes: []Change{{Kind: ChangeCreated, Path: "a", Stat: diskStat(t, h.root, "a")}}}, nil)
		remove(h, "a")
		if !h.s.Lost(w) {
			t.Error("the loss of a file the scan found is not reported")
		}
	})
}

// A file deleted or replaced before the mark, its read still out, is not
// a loss.
func TestSchedBarrierLostBeforeMark(t *testing.T) {
	for _, c := range []struct {
		name string
		act  func(h *sched)
		end  Outcome
	}{
		{"deleted", func(h *sched) {
			_ = os.Remove(filepath.Join(h.root, "a"))
			h.ev(OpDelete, "a")
		}, OutcomeVanished},
		{"replaced", func(h *sched) {
			h.move(OpMovedFrom, "tmp", false, 7)
			h.move(OpMovedTo, "a", false, 7)
		}, OutcomeChanged},
		{"moved out", func(h *sched) {
			h.move(OpMovedFrom, "a", false, 7)
			h.after(movePairWindow)
		}, OutcomeVanished},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newSched(t)
			put(t, h.root, "a", "a")
			h.ev(OpModify, "a")
			h.after(settleDelay)
			h.want(read("a"))
			c.act(h)
			mark := h.begin()
			h.s.Complete(read("a"), Result{Outcome: c.end})
			if h.s.Lost(mark) {
				t.Error("lost: the file was gone before the barrier")
			}
		})
	}
}

// A file a scan walk saw, gone or replaced before the mark, its scan
// reported after the mark, is not a loss (issue #205): the ctimes on its
// path tell that it left before the mark. Gone after the mark, it is.
func TestSchedBarrierScanGoneBeforeMark(t *testing.T) {
	remove := func(h *sched, p string) {
		_ = os.Remove(filepath.Join(h.root, p))
		h.ev(OpDelete, p)
	}
	replace := func(h *sched, p string) {
		tmp := path.Join(path.Dir(p), "tmp")
		put(h.t, h.root, tmp, "new")
		if err := os.Rename(filepath.Join(h.root, tmp), filepath.Join(h.root, p)); err != nil {
			h.t.Fatal(err)
		}
		h.move(OpMovedFrom, tmp, false, 7)
		h.move(OpMovedTo, p, false, 7)
	}
	// replaceThenBusy replaces p, then makes a file next to it a tick
	// later: the ctime of the file there, not that of its folder, dates
	// the replacement.
	replaceThenBusy := func(h *sched, p string) {
		replace(h, p)
		waitCoarsePast(h.t, diskStat(h.t, h.root, p).CtimeNs)
		put(h.t, h.root, path.Join(path.Dir(p), "b"), "b")
		h.ev(OpCreate, path.Join(path.Dir(p), "b"))
	}
	// swap puts another folder x, with an older file at the same path, in
	// the place of x.
	swap := func(h *sched, _ string) {
		for _, m := range [][2]string{{"x", "gone"}, {"y", "x"}} {
			if err := os.Rename(filepath.Join(h.root, m[0]), filepath.Join(h.root, m[1])); err != nil {
				h.t.Fatal(err)
			}
		}
	}
	// removeDir deletes p and its folder: with no folder to date it, the
	// loss is told even before the mark.
	removeDir := func(h *sched, p string) {
		if err := os.RemoveAll(filepath.Join(h.root, path.Dir(p))); err != nil {
			h.t.Fatal(err)
		}
		h.ev(OpDelete, p)
	}
	// denied makes p unreadable: with no ctime to date it, the loss is
	// told even before the mark.
	denied := func(h *sched, p string) {
		h.s.lstat = func(rel string) (Stat, error) {
			if rel == p {
				return Stat{}, unix.EACCES
			}
			return h.s.lstatBeneath(rel)
		}
	}
	realNow := coarseNow
	t.Cleanup(func() { coarseNow = realNow })
	for _, c := range []struct {
		name       string
		path       string
		act        func(h *sched, p string)
		inFlight   bool // a read of the file is out when the scan reports
		lostBefore bool // the loss is told even before the mark
	}{
		{"deleted", "a", remove, false, false},
		{"deleted in a folder", "d/a", remove, false, false},
		{"folder removed", "d/a", removeDir, false, true},
		{"unreadable", "d/a", denied, false, true},
		{"replaced", "a", replace, false, false},
		{"replaced, read out", "a", replace, true, false},
		{"replaced in a busy folder", "d/a", replaceThenBusy, false, false},
		{"folder above swapped", "x/d/a", swap, false, false},
	} {
		for _, before := range []bool{true, false} {
			name := c.name + ", after the mark"
			if before {
				name = c.name + ", before the mark"
			}
			t.Run(name, func(t *testing.T) {
				h := newSched(t)
				if !c.inFlight {
					h.w.room = 0
				}
				put(t, h.root, "y/d/a", "old")
				put(t, h.root, c.path, "a")
				walk := diskStat(t, h.root, c.path)
				w := h.s.TrackScanAt(".", h.s.Generation())
				// The coarse clock at the mark: past every ctime the
				// change gave, or not past the clock before it.
				var marked int64
				if before {
					c.act(h, c.path)
					marked = time.Now().UnixNano() + 1
					if c.name == "replaced in a busy folder" {
						marked = diskStat(t, h.root, c.path).CtimeNs + 1
					}
				} else {
					marked = realNow()
				}
				coarseNow = func() int64 { return marked }
				mark := h.begin()
				coarseNow = realNow
				if !before {
					c.act(h, c.path)
				}
				if c.inFlight {
					h.after(settleDelay)
					h.want(read(c.path))
				}
				h.s.Scanned(w, ScanResult{Changes: []Change{{Kind: ChangeCreated, Path: c.path, Stat: walk}}}, nil)
				h.wantLost(mark, !before || c.lostBefore)
			})
		}
	}
}

// refusedRecheck has an exposed second read of a and a refused read of a
// later change of it.
func refusedRecheck(t *testing.T) *sched {
	t.Helper()
	h := exposedRecheck(t)
	h.ev(OpModify, "a")
	h.after(settleDelay)
	h.want(read("a"))
	h.s.Complete(read("a"), Result{Outcome: OutcomeChanged, Denied: true})
	return h
}

// A refused read is the answer for a file: no second read of it is waited
// for.
func TestSchedBarrierRefusedRecheck(t *testing.T) {
	h := refusedRecheck(t)
	mark := h.begin()
	if o := h.s.Owed(mark); len(o.Young) != 0 {
		t.Errorf("Young = %q before the second read is due, want none", o.Young)
	}
	h.w.room = 0
	h.after(RecheckDelay)
	if o := h.s.Owed(mark); len(o.Young) != 0 {
		t.Errorf("Young = %q once the second read was due, want none", o.Young)
	}
}

// A refused file replaced while its retry is out is lost.
func TestSchedBarrierRefusedReplaced(t *testing.T) {
	h := refusedRecheck(t)
	h.after(settleDelay)
	h.offered(read("a"))
	mark := h.begin()
	h.move(OpMovedFrom, "tmp", false, 7)
	h.move(OpMovedTo, "a", false, 7)
	h.s.Complete(read("a"), Result{Outcome: OutcomeChanged})
	if !h.s.Lost(mark) {
		t.Error("the loss is not reported")
	}
}

// A second read of an older version waits for nothing.
func TestSchedBarrierOldRecheck(t *testing.T) {
	h := exposedRecheck(t)
	h.ev(OpModify, "a")
	h.after(settleDelay)
	h.want(read("a"))
	h.s.Complete(read("a"), durableResult(diskStat(t, h.root, "a"), 2))
	mark := h.begin()
	_ = os.Remove(filepath.Join(h.root, "a"))
	h.ev(OpDelete, "a")
	if h.s.Lost(mark) {
		t.Error("lost: the newest version is stored and has no second read")
	}
}

// A second read superseded by a read whose write fails is still waited
// for: the path is retried.
func TestSchedBarrierRecheckStoreFailed(t *testing.T) {
	h := exposedRecheck(t)
	h.ev(OpModify, "a")
	h.after(settleDelay)
	h.want(read("a"))
	h.s.Complete(read("a"), Result{Outcome: OutcomeStoreFailed})
	mark := h.begin()
	if o := h.s.Owed(mark); !o.Work {
		t.Errorf("Owed = %+v, want the retry", o)
	}
}

// barrierSince is the clock of a barrier in the tests below: content with
// an older ctime is from before the call, newer one from after it.
const barrierSince = 1000

var (
	beforeCall = Stat{Size: 1, CtimeNs: 1}
	afterCall  = Stat{Size: 1, CtimeNs: 2 * barrierSince}
)

func (h *sched) begin() int64 {
	mark, _ := h.s.Begin(barrierSince)
	return mark
}

func (h *sched) wantLost(mark int64, want bool) {
	h.t.Helper()
	if got := h.s.Lost(mark); got != want {
		h.t.Errorf("Lost = %v, want %v", got, want)
	}
}

// change writes p and tells the scheduler.
func (h *sched) change(p string) {
	h.t.Helper()
	put(h.t, h.root, p, p)
	h.ev(OpModify, p)
}

// reading leaves a read of p out.
func (h *sched) reading(p string) {
	h.t.Helper()
	h.change(p)
	h.after(settleDelay)
	h.want(read(p))
}

func (h *sched) remove(p string) {
	_ = os.Remove(filepath.Join(h.root, p))
	h.ev(OpDelete, p)
}

// renameOver replaces p with a file the scheduler does not know.
func (h *sched) renameOver(p string) {
	h.move(OpMovedFrom, "new.tmp", false, 7)
	h.move(OpMovedTo, p, false, 7)
}

// A change that came during a read and was then
// renamed over is lost, with a missed marker.
func TestSchedBarrierReplacedDuringRead(t *testing.T) {
	h := newSched(t)
	h.reading("a")
	h.clock.add(time.Second)
	h.change("a")
	at := h.clock.now()
	mark := h.begin()
	h.renameOver("a")
	h.s.Complete(read("a"), durableResult(beforeCall, 1))
	h.wantLost(mark, true)
	h.offered(missed("a", at))
}

// A read that was queued may have read the file that replaced its own:
// content from after the call pays no debt of the old file.
func TestSchedBarrierQueuedRead(t *testing.T) {
	for _, c := range []struct {
		name string
		st   Stat
		lost bool
	}{{"new content", afterCall, true}, {"old content", beforeCall, false}} {
		t.Run(c.name, func(t *testing.T) {
			h := newSched(t)
			h.reading("a")
			mark := h.begin()
			h.renameOver("a")
			h.s.Complete(read("a"), durableResult(c.st, 1))
			h.wantLost(mark, c.lost)
		})
	}
}

// The replacement is handled only after the read of the new file ended.
func TestSchedBarrierLate(t *testing.T) {
	h := newSched(t)
	h.reading("a")
	mark := h.begin()
	h.s.Complete(read("a"), durableResult(afterCall, 1))
	h.wantLost(mark, false)
	h.renameOver("a")
	h.wantLost(mark, true)
}

// The read finds no file before the delete is handled.
func TestSchedBarrierNotFileThenDelete(t *testing.T) {
	h := newSched(t)
	h.reading("a")
	mark := h.begin()
	h.s.Complete(read("a"), Result{Outcome: OutcomeNotFile})
	h.remove("a")
	h.wantLost(mark, true)
}

// A file renamed over from outside the workspace has no moved-from.
func TestSchedBarrierMovedToAlone(t *testing.T) {
	h := newSched(t)
	h.w.room = 0
	h.change("a")
	mark := h.begin()
	h.move(OpMovedTo, "a", false, 9)
	h.wantLost(mark, true)
}

func TestSchedBarrierMovedOut(t *testing.T) {
	t.Run("before the mark, expired after it", func(t *testing.T) {
		h := newSched(t)
		h.w.room = 0
		h.change("a")
		h.move(OpMovedFrom, "a", false, 7)
		mark := h.begin()
		h.after(movePairWindow)
		h.wantLost(mark, false)
	})
	t.Run("read out and stored", func(t *testing.T) {
		h := newSched(t)
		h.reading("a")
		mark := h.begin()
		h.move(OpMovedFrom, "a", false, 7)
		h.s.Complete(read("a"), durableResult(beforeCall, 1))
		h.after(movePairWindow)
		h.wantLost(mark, false)
	})
}

// A read that finds its file gone between the halves of a rename is not a
// loss: the new name is owed.
func TestSchedBarrierVanishedInRename(t *testing.T) {
	h := newSched(t)
	h.reading("a")
	mark := h.begin()
	h.move(OpMovedFrom, "a", false, 7)
	h.s.Complete(read("a"), Result{Outcome: OutcomeVanished})
	h.move(OpMovedTo, "b", false, 7)
	h.wantLost(mark, false)
	if !h.s.Owed(mark).Work {
		t.Error("b is not owed")
	}
	h.after(settleDelay)
	h.offered(read("b"))
}

// found is the result of a scan that found p with st.
func found(p string, st Stat) ScanResult {
	return ScanResult{Changes: []Change{{Kind: ChangeCreated, Path: p, Stat: st}}}
}

// A file a scan found before the mark that is gone or replaced without an
// event is lost.
func TestSchedBarrierScanFind(t *testing.T) {
	setup := func(t *testing.T) (*sched, Work, Stat, int64) {
		h := newSched(t)
		w := h.s.TrackScan(".")
		put(t, h.root, "a", "a")
		st := diskStat(t, h.root, "a")
		return h, w, st, h.begin()
	}
	t.Run("gone at report", func(t *testing.T) {
		h, w, st, mark := setup(t)
		if err := os.Remove(filepath.Join(h.root, "a")); err != nil {
			t.Fatal(err)
		}
		h.s.Scanned(w, found("a", st), nil)
		h.wantLost(mark, true)
	})
	t.Run("another inode at report", func(t *testing.T) {
		h, w, st, mark := setup(t)
		put(t, h.root, "b", "b")
		if err := os.Rename(filepath.Join(h.root, "b"), filepath.Join(h.root, "a")); err != nil {
			t.Fatal(err)
		}
		h.s.Scanned(w, found("a", st), nil)
		h.wantLost(mark, true)
	})
	t.Run("another inode at read", func(t *testing.T) {
		h, w, st, mark := setup(t)
		h.s.Scanned(w, found("a", st), nil)
		h.offered(reconcile("a"))
		h.s.Complete(reconcile("a"), durableResult(Stat{Size: 1, CtimeNs: 1, Inode: st.Inode + 1}, 1))
		h.wantLost(mark, true)
	})
}

// A file a scan found that another file replaced before the scan was
// reported is lost when the report is handled. A barrier that begins after
// that does not hear of it, also when the read of the file there now ends
// after its mark: the read is of the file the report saw, not the one the
// walk saw (git init renames config over itself, TestRiskyRmGit).
func TestSchedBarrierScanFindReplacedBefore(t *testing.T) {
	for _, event := range []bool{false, true} {
		t.Run(fmt.Sprintf("event=%v", event), func(t *testing.T) {
			h := newSched(t)
			w := h.s.TrackScan(".")
			put(t, h.root, "a", "a")
			walked := diskStat(t, h.root, "a")
			put(t, h.root, "b", "bb")
			if err := os.Rename(filepath.Join(h.root, "b"), filepath.Join(h.root, "a")); err != nil {
				t.Fatal(err)
			}
			if event {
				h.move(OpMovedFrom, "b", false, 7)
				h.move(OpMovedTo, "a", false, 7)
			}
			now := diskStat(t, h.root, "a")
			h.s.Scanned(w, found("a", walked), nil)
			mark := h.begin()
			h.after(settleDelay)
			r := reconcile("a")
			if event {
				r = read("a") // the event's read
			}
			h.offered(r)
			h.s.Complete(r, durableResult(now, 1))
			h.wantLost(mark, false)
		})
	}
	// The same with a read of the walked file out: it reads that file, and
	// the read the report asks for reads the file there now.
	t.Run("read out", func(t *testing.T) {
		h := newSched(t)
		h.reading("a")
		w := h.s.TrackScan(".")
		walked := diskStat(t, h.root, "a")
		now := h.replaceSilently("a", "bb")
		h.s.Scanned(w, found("a", walked), nil)
		mark := h.begin()
		h.s.Complete(read("a"), durableResult(walked, 1))
		h.after(settleDelay)
		h.offered(reconcile("a"))
		h.s.Complete(reconcile("a"), durableResult(now, 2))
		h.wantLost(mark, false)
	})
}

// A pass of the unwatched loop that starts after the mark finds changes of
// any age: its find deleted before it is read is lost.
func TestSchedBarrierLoopScan(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ws")
	mkdirs(t, root, "u")
	add, _ := raisableBudget(1)
	w := startWatcher(t, root, nil, add)
	h := schedOn(t, root)
	l := NewUnwatchedLoop(w, h.s)
	mark := h.begin()
	put(t, root, "u/f", "x")
	l.Tick()
	h.want(reconcile("u/f"))
	if err := os.Remove(filepath.Join(root, "u/f")); err != nil {
		t.Fatal(err)
	}
	h.s.Complete(reconcile("u/f"), Result{Outcome: OutcomeVanished})
	h.wantLost(mark, true)
}

// A loss between the marks of two barriers reaches only the first.
func TestSchedBarrierTwo(t *testing.T) {
	h := newSched(t)
	h.w.room = 0
	h.change("a")
	first := h.begin()
	h.remove("a")
	second := h.begin()
	h.wantLost(first, true)
	h.wantLost(second, false)
}

func TestSchedBarrierNoLoss(t *testing.T) {
	t.Run("made and deleted after the mark", func(t *testing.T) {
		h := newSched(t)
		h.w.room = 0
		mark := h.begin()
		h.change("tmp")
		h.remove("tmp")
		h.wantLost(mark, false)
	})
	t.Run("deleted before the mark, made and deleted after it", func(t *testing.T) {
		h := newSched(t)
		h.reading("a")
		h.remove("a")
		mark := h.begin()
		h.change("a")
		h.remove("a")
		h.s.Complete(read("a"), Result{Outcome: OutcomeVanished})
		h.wantLost(mark, false)
	})
	t.Run("atomic save over a stored file", func(t *testing.T) {
		h := newSched(t)
		h.w.room = 0
		put(t, h.root, "a", "a")
		h.durable("a", 1)
		mark := h.begin()
		h.change("new.tmp")
		h.renameOver("a")
		h.wantLost(mark, false)
	})
	t.Run("excluded by a new scope", func(t *testing.T) {
		h := newSched(t)
		h.w.room = 0
		h.change("a")
		mark := h.begin()
		h.s.SetScope(scopeFor(t, h.root, "a"))
		h.wantLost(mark, false)
		if h.s.Owed(mark).Work {
			t.Error("an excluded file is owed")
		}
	})
}

// ledgerError says how the debt ledger of s is inconsistent, or nil: a
// debt nothing will pay makes every later barrier time out.
func ledgerError(s *Scheduler) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	asked := func(p string, d *debt) bool {
		return slices.ContainsFunc(s.rechecks, func(r *recheckReq) bool { return r.path == p && r.version == d.youngVer })
	}
	if n := keptWalk(s); s.kept != n {
		return fmt.Errorf("kept = %d, the walk counts %d", s.kept, n)
	}
	for p, d := range s.debts {
		if d.unread != 0 && s.pending[p] == nil && s.flights[p] == nil && !s.closed {
			return fmt.Errorf("%s owes a change that nothing reads: %+v", p, d)
		}
		if d.young != 0 && s.pending[p] == nil && s.flights[p] == nil && !asked(p, d) {
			return fmt.Errorf("%s owes a second read that nothing asks for: %+v", p, d)
		}
	}
	for p := range s.pending {
		if d := s.debts[p]; d == nil || d.unread == 0 {
			return fmt.Errorf("the pending read of %s is owed by nothing", p)
		}
	}
	idle := len(s.pending) == 0 && len(s.flights) == 0 && len(s.rechecks) == 0 && len(s.halves) == 0 && len(s.runs) == 0
	if idle && !s.closed && len(s.debts) != 0 {
		return fmt.Errorf("idle with %d debts: %v", len(s.debts), slices.Sorted(maps.Keys(s.debts)))
	}
	return nil
}

func (h *sched) ledger() {
	h.t.Helper()
	if err := ledgerError(h.s); err != nil {
		h.t.Errorf("ledger: %v", err)
	}
}

// A change made during a read, whose file is moved out after it, still
// gets its missed marker when the read ends before the pair window does.
func TestSchedBarrierMovedOutMarker(t *testing.T) {
	h := newSched(t)
	h.reading("a")
	h.change("a")
	at := h.clock.now()
	h.move(OpMovedFrom, "a", false, 7)
	h.s.Complete(read("a"), durableResult(beforeCall, 1))
	h.offered(missed("a", at))
}

// Content that was stored gets no missed marker when its file is moved
// out, also when a barrier cannot tell whose content it was.
func TestSchedBarrierMovedOutStored(t *testing.T) {
	h := newSched(t)
	h.reading("a")
	h.begin()
	h.s.Complete(read("a"), durableResult(afterCall, 1))
	h.reading("a")
	h.move(OpMovedFrom, "a", false, 7)
	h.after(movePairWindow)
	h.s.Complete(read("a"), durableResult(afterCall, 2))
	h.want(Work{Kind: WorkTombstone, Path: "a", Version: 2})
}

// A file deleted while its read is out, whose write to the store then
// fails, still gets a missed marker: nothing else records the content.
func TestSchedDeletedStoreFailed(t *testing.T) {
	h := newSched(t)
	at := h.clock.now()
	h.reading("a")
	h.remove("a")
	h.s.Complete(read("a"), Result{Outcome: OutcomeStoreFailed})
	h.offered(missed("a", at))
}

// folderSwap has a change of dir/x from before a barrier, its read out,
// and a folder of the same shape ready to take the place of top.
type folderSwap struct {
	*sched
	p, top string
	mark   int64
	at     time.Time // the change of p
}

func newFolderSwap(t *testing.T, top string, exclude ...string) folderSwap {
	t.Helper()
	h := newSched(t, exclude...)
	p := path.Join(top, "b/x")
	put(t, h.root, path.Join("new.tmp", "b/x"), "new")
	at := h.clock.now()
	h.reading(p)
	time.Sleep(20 * time.Millisecond) // past the tick of the ctimes
	mark, _ := h.s.Begin(CoarseNow())
	return folderSwap{sched: h, p: p, top: top, mark: mark, at: at}
}

// wantOneMarker checks that the work offered since the last check holds
// one missed marker of p, for the change at, and that it comes before the
// tombstone of p.
func (h folderSwap) wantOneMarker() {
	h.t.Helper()
	var marks []Work
	tombAt := -1
	for i, w := range h.w.got {
		switch {
		case w.Path == h.p && w.Kind == WorkMissed:
			marks = append(marks, w)
		case w.Path == h.p && w.Kind == WorkTombstone && tombAt < 0:
			tombAt = i
			if len(marks) == 0 {
				h.t.Errorf("the tombstone of %s comes before its missed marker", h.p)
			}
		}
	}
	if !slices.Equal(marks, []Work{missed(h.p, h.at)}) {
		h.t.Errorf("offered:\n%s\nwant one %+v", workList(h.w.got), missed(h.p, h.at))
	}
	if tombAt < 0 {
		h.t.Errorf("offered:\n%s\nwant a tombstone of %s", workList(h.w.got), h.p)
	}
	h.w.got = nil
}

func (h folderSwap) rename(from, to string) {
	h.t.Helper()
	if err := os.Rename(filepath.Join(h.root, from), filepath.Join(h.root, to)); err != nil {
		h.t.Fatal(err)
	}
}

// A folder above a file keeps the ctime of the file, so content
// with an old ctime does not prove that the old file was read.
func TestSchedBarrierFolderSwap(t *testing.T) {
	// Each way takes the folder away on disk and returns its events.
	for name, way := range map[string]func(h folderSwap) func(){
		"moved out": func(h folderSwap) func() {
			h.rename(h.top, "../out")
			h.rename("new.tmp", h.top)
			return func() {
				h.move(OpMovedFrom, h.top, true, 1)
				h.move(OpMovedFrom, "new.tmp", true, 2)
				h.move(OpMovedTo, h.top, true, 2)
			}
		},
		"kept inside": func(h folderSwap) func() {
			h.rename(h.top, "old")
			h.rename("new.tmp", h.top)
			return func() {
				h.move(OpMovedFrom, h.top, true, 1)
				h.move(OpMovedTo, "old", true, 1)
				h.move(OpMovedFrom, "new.tmp", true, 2)
				h.move(OpMovedTo, h.top, true, 2)
			}
		},
		"removed": func(h folderSwap) func() {
			if err := os.RemoveAll(filepath.Join(h.root, h.top)); err != nil {
				h.t.Fatal(err)
			}
			h.rename("new.tmp", h.top)
			return func() {
				h.ev(OpDelete, h.p)
				h.move(OpMovedFrom, "new.tmp", true, 2)
				h.move(OpMovedTo, h.top, true, 2)
			}
		},
	} {
		for _, top := range []string{"dist", "a"} {
			for _, readFirst := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s %s read first %v", name, top, readFirst), func(t *testing.T) {
					h := newFolderSwap(t, top)
					events := way(h)
					done := func() {
						h.s.Complete(read(h.p), durableResult(diskStat(t, h.root, h.p), 1))
					}
					if readFirst {
						done()
						events()
					} else {
						events()
						done()
					}
					h.after(movePairWindow)
					if name == "kept inside" {
						// The old file is read where it is now. A read
						// reported first read the file that came in, with
						// its inode and ctime: racedRead tells it, and what
						// it paid moves with the old file, which is read
						// after the settle delay (T1.2.20). The old name
						// gets no version of the file that came in, which
						// it never held (T1.2.22).
						h.wantLost(h.mark, false)
						old := path.Join("old", strings.TrimPrefix(h.p, h.top))
						if !h.s.Owed(h.mark).Work {
							t.Errorf("the barrier owes nothing before %s is read", old)
						}
						h.after(settleDelay)
						for _, w := range h.w.got {
							if w.Kind == WorkRename && w.Path == old {
								t.Errorf("%s gets a version of the file that came in: %+v", old, w)
							}
						}
						if readFirst && !slices.Contains(h.w.got, tomb(h.p, 1)) {
							t.Errorf("offered:\n%s\nwant also %+v", workList(h.w.got), tomb(h.p, 1))
						}
						h.offered(read(old))
						h.s.Complete(read(old), durableResult(diskStat(t, h.root, old), 2))
						for _, w := range h.w.scans {
							h.s.Scanned(w, ScanResult{}, nil)
						}
						if h.s.Owed(h.mark).Work {
							t.Errorf("the barrier still owes work once %s is read", old)
						}
						h.wantLost(h.mark, false)
						return
					}
					// The change of p is lost, also with the read still
					// out when the folder is swapped (T1.2.22): it gets
					// one marker.
					h.wantOneMarker()
					h.wantLost(h.mark, true)
				})
			}
		}
	}
}

// A folder moved away with nothing left at its old path costs one lstat,
// not one per file below it, while the scheduler lock is held (T1.2.22;
// the third review of T1.2.20 measured 195 ms for 100k files).
func TestSchedRacedMovedFolderGone(t *testing.T) {
	h := newSched(t)
	const files = 100_000
	for i := range files {
		set(t, h.tab, fmt.Sprintf("d/f%06d", i), Entry{Stat: Stat{Mode: 0o100600, Size: 1, Inode: uint64(i + 1)}, Version: int64(i + 1), State: PathClean, Event: t0.UnixNano()})
	}
	calls := 0
	lstat, born := h.s.lstat, h.s.born
	h.s.lstat = func(rel string) (Stat, error) { calls++; return lstat(rel) }
	h.s.born = func(rel string) (Stat, int64, error) { calls++; return born(rel) }
	best := time.Duration(1 << 62)
	for range 3 {
		calls = 0
		start := time.Now()
		raced := h.s.racedMoved(&half{op: OpMovedFrom, path: "d", dir: true, inScope: true})
		best = min(best, time.Since(start))
		if len(raced) != 0 {
			t.Fatalf("raced = %v, want none", raced)
		}
	}
	t.Logf("racedMoved of %d files, folder gone: %v, %d lstat", files, best, calls)
	if calls > 1 {
		t.Errorf("racedMoved made %d lstat calls, want at most 1", calls)
	}
	if best > 50*time.Millisecond {
		t.Errorf("racedMoved took %v, want under 50ms", best)
	}
}

// A read of a file whose folder is swapped, reported between the two
// halves of the folder's rename, waits for the half to end before it is
// judged (review of T1.2.22): a rename inside the workspace takes the
// change to the new name, where it is read, so it gets no marker; a move
// out, ended by the moved-to of the folder that comes in or by the end of
// the pair window, gives one before the tombstone.
func TestSchedBarrierFolderSwapBetween(t *testing.T) {
	for _, top := range []string{"dist", "a"} {
		t.Run("kept inside "+top, func(t *testing.T) {
			h := newFolderSwap(t, top)
			h.rename(h.top, "old")
			h.rename("new.tmp", h.top)
			h.move(OpMovedFrom, h.top, true, 1)
			h.s.Complete(read(h.p), durableResult(diskStat(t, h.root, h.p), 1))
			h.move(OpMovedTo, "old", true, 1)
			h.move(OpMovedFrom, "new.tmp", true, 2)
			h.move(OpMovedTo, h.top, true, 2)
			h.after(movePairWindow)
			h.after(settleDelay)
			old := path.Join("old", strings.TrimPrefix(h.p, h.top))
			for _, w := range h.w.got {
				if w.Kind == WorkMissed {
					t.Errorf("a move inside the workspace gives a missed marker: %+v", w)
				}
			}
			if !slices.Contains(h.w.got, tomb(h.p, 1)) {
				t.Errorf("offered:\n%s\nwant also %+v", workList(h.w.got), tomb(h.p, 1))
			}
			h.offered(read(old))
		})
		for name, end := range map[string]func(h folderSwap){
			"moved out, ended by the moved-to": func(h folderSwap) {
				h.move(OpMovedFrom, "new.tmp", true, 2)
				h.move(OpMovedTo, h.top, true, 2)
				h.after(movePairWindow)
			},
			"moved out, ended by the window": func(h folderSwap) {
				h.after(movePairWindow)
				h.move(OpMovedFrom, "new.tmp", true, 2)
				h.move(OpMovedTo, h.top, true, 2)
			},
			// The file read is gone before the half ends: the check was
			// made when the read was reported (second review of T1.2.22).
			"moved out, file gone before the end": func(h folderSwap) {
				if err := os.Remove(filepath.Join(h.root, h.p)); err != nil {
					h.t.Fatal(err)
				}
				h.move(OpMovedFrom, "new.tmp", true, 2)
				h.move(OpMovedTo, h.top, true, 2)
				h.after(movePairWindow)
			},
		} {
			t.Run(name+" "+top, func(t *testing.T) {
				h := newFolderSwap(t, top)
				h.rename(h.top, "../out")
				h.rename("new.tmp", h.top)
				h.move(OpMovedFrom, h.top, true, 1)
				h.s.Complete(read(h.p), durableResult(diskStat(t, h.root, h.p), 1))
				end(h)
				h.wantOneMarker()
				h.wantLost(h.mark, true)
			})
		}
		// A half that Close ends, or that pairs with an excluded name, ends
		// as a move out: the waiting read gets its marker before the
		// tombstone (second review of T1.2.22, nit 2).
		t.Run("ended by Close "+top, func(t *testing.T) {
			h := newFolderSwap(t, top)
			h.rename(h.top, "../out")
			h.rename("new.tmp", h.top)
			h.move(OpMovedFrom, h.top, true, 1)
			h.s.Complete(read(h.p), durableResult(diskStat(t, h.root, h.p), 1))
			h.s.Close()
			h.after(movePairWindow)
			h.wantOneMarker()
		})
		t.Run("moved to an excluded name "+top, func(t *testing.T) {
			h := newFolderSwap(t, top, "skip")
			h.rename(h.top, "skip")
			h.rename("new.tmp", h.top)
			h.move(OpMovedFrom, h.top, true, 1)
			h.s.Complete(read(h.p), durableResult(diskStat(t, h.root, h.p), 1))
			h.move(OpMovedTo, "skip", true, 1)
			h.move(OpMovedFrom, "new.tmp", true, 2)
			h.move(OpMovedTo, h.top, true, 2)
			h.after(movePairWindow)
			h.wantOneMarker()
			h.wantLost(h.mark, true)
		})
	}
}

// A file renamed inside the workspace after a read of the file made at its
// old name since was reported gives its new name no version of that
// content (review of T1.2.22, nit 3): the old name gets a plain tombstone,
// both names are read, and the barrier loses nothing once they are.
func TestSchedRacedFileRename(t *testing.T) {
	h := newSched(t)
	h.reading("a")
	time.Sleep(20 * time.Millisecond) // past the tick of the ctimes
	mark, _ := h.s.Begin(CoarseNow())
	if err := os.Rename(filepath.Join(h.root, "a"), filepath.Join(h.root, "b")); err != nil {
		t.Fatal(err)
	}
	put(t, h.root, "a", "new")
	h.s.Complete(read("a"), durableResult(diskStat(t, h.root, "a"), 1))
	h.move(OpMovedFrom, "a", false, 1)
	h.move(OpMovedTo, "b", false, 1)
	h.ev(OpCreate, "a")
	h.after(settleDelay)
	got := h.w.got
	for _, w := range got {
		if w.Kind == WorkRename || w.Kind == WorkMissed {
			t.Errorf("offered %+v", w)
		}
	}
	for _, w := range []Work{tomb("a", 1), read("a"), read("b")} {
		if !slices.Contains(got, w) {
			t.Errorf("offered:\n%s\nwant also %+v", workList(got), w)
		}
	}
	h.w.got = nil
	h.s.Complete(read("a"), durableResult(diskStat(t, h.root, "a"), 2))
	h.s.Complete(read("b"), durableResult(diskStat(t, h.root, "b"), 3))
	if h.s.Owed(mark).Work {
		t.Error("the barrier still owes work once a and b are read")
	}
	h.wantLost(mark, false)
}

// What happens to the swapped-in file before the events are handled does
// not hide that it, and not the file that owed the change, was read.
func TestSchedBarrierFolderSwapThen(t *testing.T) {
	moveIn := func(h folderSwap) func() {
		h.rename("dist", "../out")
		h.rename("new.tmp", "dist")
		return func() {
			h.move(OpMovedFrom, "dist", true, 1)
			h.move(OpMovedFrom, "new.tmp", true, 2)
			h.move(OpMovedTo, "dist", true, 2)
		}
	}
	remove := func(h folderSwap, p string) {
		if err := os.RemoveAll(filepath.Join(h.root, p)); err != nil {
			h.t.Fatal(err)
		}
	}
	// Each way is a swap and what follows it, on disk, with their events.
	for _, c := range []struct {
		name       string
		swap, then func(h folderSwap) func()
	}{
		{"swapped again", moveIn, func(h folderSwap) func() {
			put(h.t, h.root, "new2/b/x", "newer")
			h.rename("dist", "../out2")
			h.rename("new2", "dist")
			return func() {
				h.move(OpMovedFrom, "dist", true, 3)
				h.move(OpMovedFrom, "new2", true, 4)
				h.move(OpMovedTo, "dist", true, 4)
			}
		}},
		{"deleted", moveIn, func(h folderSwap) func() {
			remove(h, h.p)
			return func() { h.ev(OpDelete, h.p) }
		}},
		{"renamed over", moveIn, func(h folderSwap) func() {
			h.replaceSilently(h.p, "newer")
			return func() {
				h.move(OpMovedFrom, h.p+".new", false, 3)
				h.move(OpMovedTo, h.p, false, 3)
			}
		}},
		{"removed, then written in place", func(h folderSwap) func() {
			remove(h, "dist")
			h.rename("new.tmp", "dist")
			return func() {
				h.ev(OpDelete, h.p)
				h.move(OpMovedFrom, "new.tmp", true, 2)
				h.move(OpMovedTo, "dist", true, 2)
			}
		}, func(h folderSwap) func() {
			put(h.t, h.root, h.p, "written")
			return func() { h.ev(OpModify, h.p) }
		}},
		// The new folder has no watch yet when dist/b is moved into it.
		{"made again, then deleted", func(h folderSwap) func() {
			remove(h, "dist")
			mkdirs(h.t, h.root, "dist")
			h.rename("new.tmp/b", "dist/b")
			return func() {
				h.ev(OpDelete, h.p)
				h.s.Event(Event{Op: OpCreate, Path: "dist", Dir: true})
			}
		}, func(h folderSwap) func() {
			remove(h, h.p)
			return func() { h.ev(OpDelete, h.p) }
		}},
	} {
		for _, readFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s read first %v", c.name, readFirst), func(t *testing.T) {
				h := newFolderSwap(t, "dist")
				swapped := c.swap(h)
				st := diskStat(t, h.root, h.p)
				then := c.then(h)
				if readFirst {
					h.s.Complete(read(h.p), durableResult(st, 1))
				}
				swapped()
				then()
				if !readFirst {
					h.s.Complete(read(h.p), durableResult(st, 1))
				}
				h.after(movePairWindow)
				h.wantLost(h.mark, true)
			})
		}
	}
}

// Two folders that change places in one call: the moved-to comes before
// the moved-from of the folder that was there.
func TestSchedBarrierFolderExchange(t *testing.T) {
	for _, readFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("read first %v", readFirst), func(t *testing.T) {
			h := newFolderSwap(t, "dist")
			h.rename("dist", "tmp")
			h.rename("new.tmp", "dist")
			h.rename("tmp", "new.tmp")
			done := func() { h.s.Complete(read(h.p), durableResult(diskStat(t, h.root, h.p), 1)) }
			if readFirst {
				done()
			}
			h.move(OpMovedFrom, "new.tmp", true, 1)
			h.move(OpMovedTo, "dist", true, 1)
			h.move(OpMovedFrom, "dist", true, 2)
			h.move(OpMovedTo, "new.tmp", true, 2)
			if !readFirst {
				done()
			}
			if !h.s.Lost(h.mark) && !h.s.Owed(h.mark).Work {
				t.Error("the change is neither lost nor owed")
			}
		})
	}
}

// A file moved away whose place a new one took before the read, and left
// again: the file that moved is still owed under its new name.
func TestSchedBarrierMovedThenReplaced(t *testing.T) {
	h := newSched(t)
	h.reading("a")
	mark := h.begin()
	h.s.Complete(read("a"), durableResult(afterCall, 1))
	if err := os.Rename(filepath.Join(h.root, "a"), filepath.Join(h.root, "b")); err != nil {
		t.Fatal(err)
	}
	h.move(OpMovedFrom, "a", false, 7)
	h.move(OpMovedTo, "b", false, 7)
	h.wantLost(mark, false)
	if !h.s.Owed(mark).Work {
		t.Error("b is not owed")
	}
}

// A read that pays after the events were drained asks for another drain.
func TestSchedBarrierLateAgain(t *testing.T) {
	h := newSched(t)
	h.reading("a")
	h.reading("b")
	mark := h.begin()
	h.s.Complete(read("a"), durableResult(beforeCall, 1))
	if !h.s.Late(mark) {
		t.Error("Late = false after a read")
	}
	if h.s.Late(mark) {
		t.Error("Late = true with no read since")
	}
	h.s.Complete(read("b"), durableResult(beforeCall, 1))
	if !h.s.Late(mark) {
		t.Error("Late = false after another read")
	}
}

// An overflow drops events that may have said that another file took the
// place of one that owed a change: no read before or after it proves that
// the change was read.
func TestSchedBarrierOverflow(t *testing.T) {
	overflow := func(h *sched) { h.s.Event(Event{Op: OpOverflow}) }
	paid := func(h *sched) { h.s.Complete(read("a"), durableResult(beforeCall, 1)) }
	for _, c := range []struct {
		name string
		lost bool
		run  func(h *sched) (mark int64)
	}{
		{"after the read", true, func(h *sched) int64 {
			h.reading("a")
			mark := h.begin()
			paid(h)
			overflow(h)
			return mark
		}},
		{"during the read", true, func(h *sched) int64 {
			h.reading("a")
			mark := h.begin()
			overflow(h)
			paid(h)
			return mark
		}},
		{"before the read", true, func(h *sched) int64 {
			h.w.room = 0
			h.change("a")
			mark := h.begin()
			overflow(h)
			return mark
		}},
		{"after the read and the end of the file", true, func(h *sched) int64 {
			h.reading("a")
			mark := h.begin()
			paid(h)
			h.remove("a")
			overflow(h)
			return mark
		}},
		{"during the read of a file that is gone", true, func(h *sched) int64 {
			h.reading("a")
			mark := h.begin()
			h.remove("a")
			overflow(h)
			paid(h)
			return mark
		}},
		{"between the halves of a rename", true, func(h *sched) int64 {
			h.w.room = 0
			h.change("a")
			mark := h.begin()
			h.move(OpMovedFrom, "a", false, 7)
			overflow(h)
			h.move(OpMovedTo, "b", false, 7)
			return mark
		}},
		{"with nothing owed", false, func(h *sched) int64 {
			mark := h.begin()
			h.reading("a")
			overflow(h)
			paid(h)
			return mark
		}},
		{"before the mark", false, func(h *sched) int64 {
			h.reading("a")
			overflow(h)
			mark := h.begin()
			paid(h)
			return mark
		}},
		// The inode tells whether the second read finds the same file.
		{"with a second read waiting", false, func(h *sched) int64 {
			h.reading("a")
			h.s.Complete(read("a"), Result{Outcome: OutcomeDurable, Stat: diskStat(h.t, h.root, "a"), Version: 1, Recheck: true})
			mark := h.begin()
			overflow(h)
			return mark
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newSched(t)
			h.wantLost(c.run(h), c.lost)
		})
	}
}

// A folder renamed or moved out during a barrier, after its files were
// read, loses nothing.
func TestSchedBarrierFolderMoved(t *testing.T) {
	for name, to := range map[string]string{"renamed": "moved", "moved out": "../out"} {
		for _, readFirst := range []bool{true, false} {
			if !readFirst && name == "moved out" {
				continue // the read finds no file there
			}
			t.Run(fmt.Sprintf("%s read first %v", name, readFirst), func(t *testing.T) {
				h := newFolderSwap(t, "dist")
				st := diskStat(t, h.root, h.p)
				done := func() { h.s.Complete(read(h.p), durableResult(st, 1)) }
				if readFirst {
					done()
				}
				h.rename("dist", to)
				h.move(OpMovedFrom, "dist", true, 1)
				if name == "renamed" {
					h.move(OpMovedTo, to, true, 1)
				}
				if !readFirst {
					done()
				}
				h.after(movePairWindow)
				h.wantLost(h.mark, false)
			})
		}
	}
}

// replaceSilently puts another file at p, with no event.
func (h *sched) replaceSilently(p, content string) Stat {
	h.t.Helper()
	put(h.t, h.root, p+".new", content)
	if err := os.Rename(filepath.Join(h.root, p+".new"), filepath.Join(h.root, p)); err != nil {
		h.t.Fatal(err)
	}
	return diskStat(h.t, h.root, p)
}

// In a folder with no watch the inode of a find is all that says which
// file a read saw.
func TestSchedBarrierReplacedSilently(t *testing.T) {
	t.Run("found while the older file is read", func(t *testing.T) {
		h := newSched(t)
		h.s.watched = func(string) bool { return false }
		h.reading("a")
		a := diskStat(t, h.root, "a")
		mark := h.begin()
		b := h.replaceSilently("a", "bb")
		h.s.Scanned(h.s.TrackScanAt(".", 1), found("a", b), nil)
		c := h.replaceSilently("a", "ccc")
		h.s.Complete(read("a"), durableResult(a, 1))
		h.after(settleDelay)
		h.offered(reconcile("a"))
		h.s.Complete(reconcile("a"), durableResult(c, 2))
		h.wantLost(mark, true)
	})
	t.Run("found while the second read waits", func(t *testing.T) {
		h := exposedRecheck(t)
		mark := h.begin()
		b := h.replaceSilently("a", "bb")
		h.s.Scanned(h.s.TrackScanAt(".", 1), found("a", b), nil)
		h.wantLost(mark, true)
	})
}

// T1.5.3, owner decision Q2: a read whose content the quota policy refused
// leaves the queue: it is not retried, it is counted apart, QuotaRefused
// lists it, and it is no lag sample. A new change reads it again, and a
// stored version ends it.
func TestSchedQuotaRefused(t *testing.T) {
	h := newSched(t)
	h.start("a")
	h.s.Complete(read("a"), Result{Outcome: OutcomeStoreFailed, Quota: true})
	if got := h.s.Stats(); got.Pending != 0 || got.StoreFailed != 0 || got.StoreFailedQuota != 1 {
		t.Errorf("Stats after a refused read = %+v, want none pending, none failed, 1 refused", got)
	}
	if got := h.s.QuotaRefused(); !slices.Equal(got, []string{"a"}) {
		t.Errorf("QuotaRefused = %q, want [a]", got)
	}
	h.after(time.Minute)
	h.want()
	h.wantSlow(false, "a minute after the refusal")
	h.ev(OpModify, "a")
	h.after(settleDelay)
	h.want(read("a"))
	h.s.Complete(read("a"), durableResult(Stat{Size: 1}, 1))
	if got := h.s.Stats(); got.StoreFailedQuota != 0 {
		t.Errorf("Stats once stored = %+v, want nothing refused", got)
	}
	if got := h.s.QuotaRefused(); len(got) != 0 {
		t.Errorf("QuotaRefused once stored = %q, want none", got)
	}
}

// Review of T1.5.3, finding 3: more refused files than the high bound of
// the queue hold nothing in it, so back-pressure has nothing to keep and
// no folder goes to scan mode.
func TestSchedQuotaRefusedMany(t *testing.T) {
	h := newSched(t)
	h.s.lowPaths, h.s.highPaths = 5, 20
	for i := range 30 {
		p := fmt.Sprintf("f%02d", i)
		h.start(p)
		h.s.Complete(read(p), Result{Outcome: OutcomeStoreFailed, Quota: true})
	}
	if got := h.s.Stats(); got.Pending != 0 || got.StoreFailedQuota != 30 {
		t.Errorf("Stats = %+v, want none pending and 30 refused", got)
	}
	if open, _ := h.s.ScanModePeriods(); len(open) != 0 {
		t.Errorf("scan mode = %+v, want none", open)
	}
	h.after(time.Minute)
	h.want()
}

// A refused change is a missed change: at a stop, and when its file is
// deleted before it is stored.
func TestSchedQuotaRefusedMissed(t *testing.T) {
	t.Run("stop", func(t *testing.T) {
		h := newSched(t)
		at := h.clock.t
		h.start("a")
		h.s.Complete(read("a"), Result{Outcome: OutcomeStoreFailed, Quota: true})
		h.s.Close()
		if got, _ := h.s.Missed(); !slices.Equal(got, []MissedChange{{Path: "a", At: at}}) {
			t.Errorf("Missed = %+v, want a at %v", got, at)
		}
	})
	t.Run("deleted", func(t *testing.T) {
		h := newSched(t)
		put(h.t, h.root, "a", "a")
		at := h.clock.t
		h.start("a")
		h.s.Complete(read("a"), Result{Outcome: OutcomeStoreFailed, Quota: true})
		if err := os.Remove(filepath.Join(h.root, "a")); err != nil {
			t.Fatal(err)
		}
		h.ev(OpDelete, "a")
		h.after(settleDelay)
		h.want(missed("a", at))
		if got := h.s.QuotaRefused(); len(got) != 0 {
			t.Errorf("QuotaRefused after the delete = %q, want none", got)
		}
	})
}

// Review of T1.5.3 round 2, finding 2: a file of the initial ingest whose
// content the quota refused keeps no stat of the walk in the table, so the
// reconcile scan run when the refusal ends finds it and it is read.
func TestSchedQuotaRefusedIngest(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "big", "b")
	h.s.Ingest("big", IngestUntracked, diskStat(t, h.root, "big"))
	h.s.Advance()
	h.want(read("big"))
	h.s.Complete(read("big"), Result{Outcome: OutcomeStoreFailed, Quota: true})
	h.want()
	w := h.s.TrackScanAt(".", h.s.Generation())
	res, err := Scan(h.root, scopeFor(t, h.root), ".", h.tab)
	h.s.Scanned(w, res, err)
	h.after(settleDelay)
	h.want(reconcile("big"))
	h.s.Complete(reconcile("big"), durableResult(diskStat(t, h.root, "big"), 1))
	if got := h.s.Stats(); got.StoreFailedQuota != 0 || got.IngestLeft != 0 {
		t.Errorf("Stats once stored = %+v, want nothing refused and the ingest done", got)
	}
}

// scanOffered returns the scan of dir the scheduler offered, and fails
// the test when it offered other work or none.
func (h *sched) scanOffered(dir string) Work {
	h.t.Helper()
	got := h.w.got
	h.w.got = nil
	if len(got) != 1 || got[0].Kind != WorkScan || got[0].Path != dir {
		h.t.Fatalf("offered:\n%s\nwant the scan of %s", workList(got), dir)
	}
	return h.w.scans[len(h.w.scans)-1]
}

// TestSchedSubtreeScanLastEvent: the read of a change that the scan a
// folder event asked for found (a folder created, as when a build writes
// into a folder it made) carries the time the scan found it, so the
// timeline counts it as an event's (T1.3.7), also when its read is tried
// again. The reconcile scan of the whole root gives none, and neither
// does a scan the caller runs (a scope change, a folder with no watch).
func TestSchedSubtreeScanLastEvent(t *testing.T) {
	h := newSched(t)
	put(t, h.root, "out/a.o", "a")
	put(t, h.root, "b.txt", "b")
	put(t, h.root, "old/c.txt", "c")
	h.s.Event(Event{Op: OpCreate, Path: "out", Dir: true})
	h.s.Advance()
	w := h.scanOffered("out")
	found := h.clock.now()
	h.s.Scanned(w, ScanResult{Changes: []Change{{Kind: ChangeCreated, Path: "out/a.o", Stat: diskStat(t, h.root, "out/a.o")}}}, nil)
	h.s.Scanned(scanOf("."), ScanResult{Changes: []Change{{Kind: ChangeCreated, Path: "b.txt", Stat: diskStat(t, h.root, "b.txt")}}}, nil)
	h.s.Scanned(h.s.TrackScanAt("old", 1), ScanResult{Changes: []Change{{Kind: ChangeCreated, Path: "old/c.txt", Stat: diskStat(t, h.root, "old/c.txt")}}}, nil)
	h.want(reconcile("out/a.o"), reconcile("b.txt"), reconcile("old/c.txt"))
	if !slices.Equal(h.w.readAt, []time.Time{found, {}, {}}) {
		t.Fatalf("LastEvent of the reads = %v, want %v, none and none", h.w.readAt, found)
	}
	// Read again after a torn read: the time stays.
	h.s.Complete(reconcile("out/a.o"), Result{Outcome: OutcomeChanged})
	h.after(settleDelay)
	h.want(reconcile("out/a.o"))
	if got := h.w.readAt[len(h.w.readAt)-1]; !got.Equal(found) {
		t.Errorf("LastEvent of the read tried again = %v, want %v", got, found)
	}
}

// TestSchedSubtreeScanTombstone: the tombstone of a file that the scan a
// folder event asked for found gone (a folder deleted whose files gave no
// event of their own) carries the time the scan found it; one the
// reconcile scan of the whole root found gone carries none (T1.3.7).
func TestSchedSubtreeScanTombstone(t *testing.T) {
	h := newSched(t)
	for i, p := range []string{"build/a.o", "c.txt"} {
		put(t, h.root, p, "x")
		h.ev(OpCreate, p)
		h.after(settleDelay)
		h.want(read(p))
		h.s.Complete(read(p), durableResult(diskStat(t, h.root, p), int64(i+1)))
	}
	if err := os.RemoveAll(filepath.Join(h.root, "build")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(h.root, "c.txt")); err != nil {
		t.Fatal(err)
	}
	h.s.Event(Event{Op: OpDelete, Path: "build", Dir: true})
	h.after(deleteGrace)
	w := h.scanOffered("build")
	found := h.clock.now()
	h.s.Scanned(w, ScanResult{Changes: []Change{{Kind: ChangeDeleted, Path: "build/a.o"}}}, nil)
	h.s.Scanned(scanOf("."), ScanResult{Changes: []Change{{Kind: ChangeDeleted, Path: "c.txt"}}}, nil)
	h.want(Work{Kind: WorkTombstone, Path: "build/a.o", Version: 1, Reconcile: true, LastEvent: found},
		Work{Kind: WorkTombstone, Path: "c.txt", Version: 2, Reconcile: true})
}

// TestSchedKick: work the worker refused is offered again at once when
// the worker kicks the scheduler, not at the retry deadline (slow initial
// ingest: a freed ingest thread waited for the 10 ms retry, which every
// nudge pushed back).
func TestSchedKick(t *testing.T) {
	h := newSched(t)
	h.w.room = 0
	h.s.Ingest("a.go", IngestUntracked, Stat{Size: 1})
	h.s.Advance()
	h.want()
	h.w.room = -1
	h.s.Kick()
	h.want(read("a.go"))
}

// A second read of a young file that runs just after an atomic rename
// onto its path loses nothing: its first read stored the content it was
// for, so it records no missed marker (T1.2.24). A change that no read
// stored before the rename still gets one.
func TestSchedRecheckRenamedOver(t *testing.T) {
	recheck := Work{Kind: WorkRead, Path: "a", Recheck: true, Version: 1}
	// out runs a up to its second read, then saves over it atomically,
	// after change if set.
	out := func(t *testing.T, change func(h *sched)) *sched {
		h := newSched(t)
		put(t, h.root, "a", "v1")
		h.ev(OpCreate, "a")
		h.after(settleDelay)
		h.want(read("a"))
		h.s.Complete(read("a"), Result{Outcome: OutcomeDurable, Stat: diskStat(t, h.root, "a"), Version: 1, Recheck: true})
		h.after(RecheckDelay)
		h.want(recheck)
		if change != nil {
			change(h)
		}
		put(t, h.root, "a.tmp", "v2 v2")
		h.ev(OpCreate, "a.tmp")
		h.ev(OpCloseWrite, "a.tmp")
		if err := os.Rename(filepath.Join(h.root, "a.tmp"), filepath.Join(h.root, "a")); err != nil {
			t.Fatal(err)
		}
		h.move(OpMovedFrom, "a.tmp", false, 1)
		h.move(OpMovedTo, "a", false, 1)
		return h
	}
	// noMarker wants only the read of the new content.
	noMarker := func(h *sched) {
		h.t.Helper()
		h.after(settleDelay)
		h.want(read("a"))
	}
	t.Run("reads the new file", func(t *testing.T) {
		h := out(t, nil)
		h.s.Complete(recheck, durableResult(diskStat(t, h.root, "a"), 2))
		noMarker(h)
	})
	t.Run("finds its file replaced", func(t *testing.T) {
		h := out(t, nil)
		h.s.Complete(recheck, Result{Outcome: OutcomeVanished})
		noMarker(h)
	})
	t.Run("replaced before the rename is handled", func(t *testing.T) {
		h := newSched(t)
		put(t, h.root, "a", "v1")
		h.ev(OpCreate, "a")
		h.after(settleDelay)
		h.want(read("a"))
		h.s.Complete(read("a"), Result{Outcome: OutcomeDurable, Stat: diskStat(t, h.root, "a"), Version: 1, Recheck: true})
		h.after(RecheckDelay)
		h.want(recheck)
		h.s.Complete(recheck, Result{Outcome: OutcomeVanished})
		if slices.ContainsFunc(h.w.got, func(w Work) bool { return w.Kind == WorkMissed }) {
			t.Errorf("offered:\n%s\nwant no missed marker", workList(h.w.got))
		}
		h.w.got = nil
	})
	// With no event to end a write, only the second read could have stored
	// it: the marker stays and a barrier is not ok.
	for name, expose := range map[string]func(h *sched){
		"exposed":       func(h *sched) { h.s.Expose(".") },
		"overflow open": func(h *sched) { h.ev(OpOverflow, "") },
	} {
		for end, result := range map[string]func(h *sched) Result{
			"reads the new file":      func(h *sched) Result { return durableResult(diskStat(h.t, h.root, "a"), 2) },
			"finds its file replaced": func(*sched) Result { return Result{Outcome: OutcomeVanished} },
		} {
			t.Run(name+", "+end, func(t *testing.T) {
				var mark int64
				h := out(t, func(h *sched) {
					expose(h)
					mark = h.begin()
				})
				h.s.Complete(recheck, result(h))
				if !slices.ContainsFunc(h.w.got, func(w Work) bool { return w.Kind == WorkMissed && w.Path == "a" }) {
					t.Errorf("offered:\n%s\nwant a missed marker", workList(h.w.got))
				}
				h.wantLost(mark, true)
				h.w.got = nil
			})
		}
	}
	t.Run("a change before the rename", func(t *testing.T) {
		var at time.Time
		h := out(t, func(h *sched) {
			put(h.t, h.root, "a", "v1 and more")
			at = h.clock.now()
			h.ev(OpModify, "a")
			h.clock.add(time.Millisecond)
		})
		h.s.Complete(recheck, durableResult(diskStat(t, h.root, "a"), 2))
		if !slices.ContainsFunc(h.w.got, func(w Work) bool { return w.Kind == WorkMissed && !w.LastEvent.Before(at) }) {
			t.Errorf("offered:\n%s\nwant a missed marker of the change before the rename", workList(h.w.got))
		}
		h.w.got = nil
	})
}

// TestSchedDeniedSince: a refused file keeps the time of its first
// refusal through later refusals and torn reads, and leaves the set once
// a read is durable (review of PR #188).
func TestSchedDeniedSince(t *testing.T) {
	h := newSched(t)
	h.ev(OpCreate, "a.txt")
	h.after(settleDelay)
	h.want(read("a.txt"))
	first := h.clock.now()
	h.s.Complete(read("a.txt"), Result{Outcome: OutcomeChanged, Denied: true})
	if at, ok := h.s.DeniedSince()["a.txt"]; !ok || !at.Equal(first) {
		t.Fatalf("DeniedSince after the first refusal = %v %v, want %v", at, ok, first)
	}
	h.after(settleDelay)
	h.want(read("a.txt"))
	h.s.Complete(read("a.txt"), Result{Outcome: OutcomeChanged, Denied: true})
	if at := h.s.DeniedSince()["a.txt"]; !at.Equal(first) {
		t.Errorf("DeniedSince after a second refusal = %v, want %v", at, first)
	}
	h.after(settleDelay)
	h.want(read("a.txt"))
	h.s.Complete(read("a.txt"), Result{Outcome: OutcomeChanged, Racy: true})
	if at := h.s.DeniedSince()["a.txt"]; !at.Equal(first) {
		t.Errorf("DeniedSince after a torn read = %v, want %v", at, first)
	}
	// Three tries leave the path unstable: it is read again after a
	// quiet time.
	h.after(quietDelay)
	h.want(read("a.txt"))
	h.s.Complete(read("a.txt"), durableResult(Stat{Mode: 0o100600, Size: 1, MtimeNs: 1, CtimeNs: 1, Inode: 1}, 2))
	if at, ok := h.s.DeniedSince()["a.txt"]; ok {
		t.Errorf("DeniedSince after a durable read = %v, want none", at)
	}
}
