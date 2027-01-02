// The tests of the Watcher contract, which the inotify watcher of Linux and
// the FSEvents watcher of macOS both keep (T1.10.1).

package capture

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// watcherWait bounds every wait for an event; the race detector is slow.
const watcherWait = 10 * time.Second

// contractWatcher opens a watcher on root and closes it with the test.
func contractWatcher(t *testing.T, root string, exclude ...string) *Watcher {
	t.Helper()
	w, err := NewWatcher(root, scopeFor(t, root, exclude...))
	if err != nil {
		t.Fatalf("NewWatcher(%s): %v", root, err)
	}
	t.Cleanup(func() { w.Close() })
	return w
}

// untilEvent returns the events of w up to the first one that match
// accepts, that one included.
func untilEvent(t *testing.T, w *Watcher, match func(Event) bool) []Event {
	t.Helper()
	var got []Event
	timeout := time.After(watcherWait)
	for {
		select {
		case ev, ok := <-w.Events():
			if !ok {
				t.Fatalf("event stream closed (err %v); got %v", w.Err(), got)
			}
			got = append(got, ev)
			if match(ev) {
				return got
			}
		case <-timeout:
			t.Fatalf("no matching event after %v; got %v", watcherWait, got)
		}
	}
}

// syncedEvents asks for a sync and returns the events delivered before its answer.
func syncedEvents(t *testing.T, w *Watcher, id uint32) []Event {
	t.Helper()
	w.Sync(id)
	got := untilEvent(t, w, func(e Event) bool { return e.Op == OpSync && e.Cookie == id })
	return got[:len(got)-1]
}

// wantEvent returns the first event of path with one of ops.
func wantEvent(t *testing.T, got []Event, path string, ops ...Op) Event {
	t.Helper()
	for _, e := range got {
		if e.Path == path && slices.Contains(ops, e.Op) {
			return e
		}
	}
	t.Fatalf("no event %v of %s in %v", ops, path, got)
	return Event{}
}

// noEvent fails if an event of path is in got.
func noEvent(t *testing.T, got []Event, path string) {
	t.Helper()
	if i := slices.IndexFunc(got, func(e Event) bool { return e.Path == path }); i >= 0 {
		t.Errorf("unexpected event %+v", got[i])
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestWatcherContract(t *testing.T) {
	// macOS keeps its sync folder in the state folder: not the user's.
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	watcherContract(t, t.TempDir())
}

// watcherContract runs the contract on the empty folder root.
func watcherContract(t *testing.T, root string) {
	t.Helper()
	at := func(rel string) string { return filepath.Join(root, filepath.FromSlash(rel)) }
	w := contractWatcher(t, root, "skip/")
	var id uint32
	sync := func() []Event {
		t.Helper()
		id++
		got := syncedEvents(t, w, id)
		if slices.ContainsFunc(got, func(e Event) bool { return e.Op == OpOverflow }) {
			t.Errorf("overflow with a few changes: %v", got)
		}
		return got
	}
	pair := func(got []Event, from, to string, dir bool) {
		t.Helper()
		f := wantEvent(t, got, from, OpMovedFrom)
		m := wantEvent(t, got, to, OpMovedTo)
		if f.Cookie == 0 || f.Cookie != m.Cookie || f.Dir != dir || m.Dir != dir {
			t.Errorf("rename events %+v, %+v: want one nonzero cookie, Dir=%v", f, m, dir)
		}
	}

	mkdirs(t, root, "d")
	if e := wantEvent(t, sync(), "d", OpCreate); !e.Dir {
		t.Errorf("event %+v, want Dir", e)
	}
	writeFile(t, at("d/f"))
	wantEvent(t, sync(), "d/f", OpCloseWrite)
	must(t, os.Chmod(at("d/f"), 0o644))
	wantEvent(t, sync(), "d/f", OpAttrib, OpCloseWrite)
	rename(t, at("d/f"), at("d/g"))
	pair(sync(), "d/f", "d/g", false)

	mkdirs(t, root, "d/sub")
	sync()
	writeFile(t, at("d/sub/h"))
	wantEvent(t, sync(), "d/sub/h", OpCloseWrite)
	rename(t, at("d"), at("e"))
	pair(sync(), "d", "e", true)
	writeFile(t, at("e/sub/h"))
	wantEvent(t, sync(), "e/sub/h", OpCloseWrite)

	must(t, os.Remove(at("e/g")))
	wantEvent(t, sync(), "e/g", OpDelete)
	must(t, os.Remove(at("e/sub/h")))
	must(t, os.Remove(at("e/sub")))
	if e := wantEvent(t, sync(), "e/sub", OpDelete); !e.Dir {
		t.Errorf("event %+v, want Dir", e)
	}

	// An excluded folder is reported, what is in it is not.
	mkdirs(t, root, "node_modules")
	wantEvent(t, sync(), "node_modules", OpCreate)
	writeFile(t, at("node_modules/x"))
	mkdirs(t, root, "skip")
	sync()
	writeFile(t, at("skip/y"))
	got := sync()
	noEvent(t, got, "node_modules/x")
	noEvent(t, got, "skip/y")

	w.SetScope(scopeFor(t, root, "e/"))
	writeFile(t, at("e/z"))
	writeFile(t, at("skip/z"))
	got = sync()
	noEvent(t, got, "e/z")
	wantEvent(t, got, "skip/z", OpCloseWrite)

	if u := w.UnwatchedDirs(); len(u) != 0 {
		t.Errorf("UnwatchedDirs = %v, want none", u)
	}
	w.RetryWatches()
	if !w.Watched(".") || !w.Watched("skip") || w.Watched("e") || w.Watched("missing") {
		t.Error("Watched: want . and skip, not the excluded e nor a missing folder")
	}

	must(t, os.RemoveAll(root))
	untilEvent(t, w, func(e Event) bool { return e.Op == OpRootGone })
	must(t, w.Err())
	must(t, w.Close())
	timeout := time.After(watcherWait)
	for open := true; open; {
		select {
		case ev, ok := <-w.Events():
			if open = ok; ok && ev.Op == OpRootGone {
				t.Error("a second root_gone")
			}
		case <-timeout:
			t.Fatal("event stream still open after Close")
		}
	}
	must(t, w.Close())
	w.Sync(99) // after Close: ignored

	missing := filepath.Join(t.TempDir(), "missing")
	if w, err := NewWatcher(missing, scopeFor(t, missing)); err == nil {
		w.Close()
		t.Fatal("NewWatcher on a missing root succeeded")
	}
}
