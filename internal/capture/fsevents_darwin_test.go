package capture

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/macos"
)

// burst makes n files in the new folder dir.
func burst(t *testing.T, dir string, n int) {
	t.Helper()
	must(t, os.Mkdir(dir, 0o700))
	for i := range n {
		writeFile(t, filepath.Join(dir, fmt.Sprintf("f%06d", i)))
	}
}

// answer reads the events of w up to the OpSync of id. It returns them, and
// false when the answer did not come within wait.
func answer(t *testing.T, w *Watcher, id uint32, wait time.Duration) ([]Event, bool) {
	t.Helper()
	var got []Event
	timeout := time.After(wait)
	for {
		select {
		case ev, ok := <-w.Events():
			if !ok {
				t.Fatalf("event stream closed (err %v)", w.Err())
			}
			if ev.Op == OpSync && ev.Cookie == id {
				return got, true
			}
			got = append(got, ev)
		case <-timeout:
			return got, false
		}
	}
}

func overflowed(evs []Event) bool {
	for _, e := range evs {
		if e.Op == OpOverflow {
			return true
		}
	}
	return false
}

// S7, plan 2.2: 1,000 rounds on the stream of the workspace and the sync
// folder. Every change made before Sync is delivered before its answer, and
// none comes after it, unless an overflow was reported by then. Every 100th
// round has a burst that the reader does not keep up with, so a drop flag is
// set. The queue is short so that a burst of 10,000 files is enough.
func TestSyncNoMiss(t *testing.T) {
	const rounds, burstEvery, burstFiles = 1000, 100, 10_000
	root := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	w, err := newWatcher(root, scopeFor(t, root), 1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })

	var id uint32
	var overflows, unanswered, checked int
	previous := "" // the folder of the round before, fully answered
	for i := range rounds {
		name := fmt.Sprintf("r%04d", i)
		dir := filepath.Join(root, name)
		if i%burstEvery == burstEvery/2 {
			burst(t, filepath.Join(root, fmt.Sprintf("burst%04d", i)), burstFiles)
		}
		mkdirs(t, dir, "x/y")
		for _, f := range []string{"a", "b", "c"} {
			writeFile(t, filepath.Join(dir, f))
		}
		must(t, os.WriteFile(filepath.Join(dir, "a"), []byte("again"), 0o600))
		rename(t, filepath.Join(dir, "b"), filepath.Join(dir, "moved"))
		must(t, os.Remove(filepath.Join(dir, "c")))
		writeFile(t, filepath.Join(dir, "x/y/deep"))

		id++
		w.Sync(id)
		got, ok := answer(t, w, id, 5*time.Second)
		lost := overflowed(got)
		for !ok {
			// The sync file itself was dropped (S7): only after a loss, and
			// the next barrier's sync answers.
			if !lost {
				t.Fatalf("round %d: no answer to Sync and no overflow", i)
			}
			unanswered++
			if unanswered > rounds/burstEvery*5 {
				t.Fatalf("round %d: %d syncs without an answer", i, unanswered)
			}
			id++
			w.Sync(id)
			var more []Event
			more, ok = answer(t, w, id, 5*time.Second)
			got = append(got, more...)
		}
		if lost || overflowed(got) {
			overflows++
			previous = ""
			continue
		}
		checked++
		seen := map[string]bool{}
		for _, e := range got {
			seen[e.Path] = true
			if previous != "" && (e.Path == previous || strings.HasPrefix(e.Path, previous+"/")) {
				t.Fatalf("round %d: event %+v of round %s after its answer", i, e, previous)
			}
		}
		for _, p := range []string{"", "/x", "/x/y", "/a", "/b", "/c", "/moved", "/x/y/deep"} {
			if !seen[name+p] {
				t.Fatalf("round %d: %s not delivered before the answer; got %v", i, name+p, got)
			}
		}
		previous = name
	}
	t.Logf("%d rounds checked, %d with an overflow, %d syncs without an answer", checked, overflows, unanswered)
	if overflows == 0 {
		t.Error("no burst set a drop flag")
	}
	if checked < rounds*8/10 {
		t.Errorf("only %d of %d rounds had no overflow", checked, rounds)
	}
}

// S7: a burst that the reader does not keep up with drops events, flagged on
// a watched path: the watcher reports an overflow, and keeps working.
func TestDropIsOverflow(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	// A short queue, so that a burst of 10,000 files is enough.
	w, err := newWatcher(root, scopeFor(t, root), 1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	var got []Event
	for n := 0; !overflowed(got); n++ {
		if n == 3 {
			t.Fatal("no overflow after 30,000 files")
		}
		// More than the stream's queue and the event channel hold.
		burst(t, filepath.Join(root, fmt.Sprintf("b%d", n)), 10_000)
		// Nothing is read while the files are made. Now read what came.
		for idle := false; !idle && !overflowed(got); {
			select {
			case ev, ok := <-w.Events():
				if !ok {
					t.Fatalf("event stream closed (err %v)", w.Err())
				}
				if ev.Op == OpOverflow {
					got = append(got, ev)
				}
			case <-time.After(time.Second):
				idle = true
			}
		}
		t.Logf("%d files made, overflow %v", (n+1)*10_000, overflowed(got))
	}
	writeFile(t, filepath.Join(root, "after"))
	// What is left of the burst comes first, and the sync file may be among
	// what is dropped.
	for id := uint32(1); ; id++ {
		w.Sync(id)
		evs, ok := answer(t, w, id, 30*time.Second)
		got = append(got, evs...)
		if ok {
			break
		}
		if id == 3 {
			t.Fatal("no answer to Sync after the burst")
		}
	}
	wantEvent(t, got, "after", OpCloseWrite)
}

// The translator needs the lstat of the exact name (T1.9.10): on the
// case-insensitive APFS a case-only rename is a pair, and a name is told in
// the bytes it was made with.
func TestWatcherExactNames(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	root := t.TempDir()
	const nfd = "cafe\u0301"
	writeFile(t, filepath.Join(root, "a"))
	writeFile(t, filepath.Join(root, nfd))
	w := contractWatcher(t, root)
	syncedEvents(t, w, 1)

	rename(t, filepath.Join(root, "a"), filepath.Join(root, "A"))
	got := syncedEvents(t, w, 2)
	from, to := wantEvent(t, got, "a", OpMovedFrom), wantEvent(t, got, "A", OpMovedTo)
	if from.Cookie != to.Cookie {
		t.Errorf("case-only rename: %+v, %+v, want one cookie", from, to)
	}
	must(t, os.WriteFile(filepath.Join(root, nfd), []byte("y"), 0o600))
	wantEvent(t, syncedEvents(t, w, 3), nfd, OpCloseWrite)
	must(t, os.Remove(filepath.Join(root, nfd)))
	wantEvent(t, syncedEvents(t, w, 4), nfd, OpDelete)
}

// Plan 2.2: the sync folder is private, outside the workspace, in the state
// folder, and goes with the watcher.
func TestWatcherSyncFolder(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", state)
	w, err := NewWatcher(root, scopeFor(t, root))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	for _, e := range syncedEvents(t, w, 1) {
		t.Errorf("event %+v with no change in the workspace", e)
	}
	folders, err := filepath.Glob(filepath.Join(state, "rewindspace", SyncDirPrefix+"*"))
	must(t, err)
	if len(folders) != 1 {
		t.Fatalf("sync folders %v, want one", folders)
	}
	if fi, err := os.Stat(folders[0]); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("sync folder: %v, %v, want 0700", fi, err)
	}
	must(t, w.Close())
	if _, err := os.Stat(folders[0]); !os.IsNotExist(err) {
		t.Errorf("sync folder after Close: %v", err)
	}
}

// In production the workspace and the sync folder are under /Users, behind
// the firmlink of the Data volume: FSEvents reports them as the watcher
// compares them.
func TestWatcherContractHome(t *testing.T) {
	home, err := os.UserHomeDir()
	must(t, err)
	root, err := os.MkdirTemp(home, "rws-contract-*")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	t.Setenv("XDG_RUNTIME_DIR", "")
	watcherContract(t, root)
}

// A record that is in neither of the stream's paths must not be lost without
// a trace: it is an overflow, which costs a gap and a scan.
func TestUnmatchedRecordIsOverflow(t *testing.T) {
	w := &Watcher{root: "/r", syncDir: "/s", tr: newFSTranslator(1), scope: scopeFor(t, t.TempDir()), syncs: map[string]uint32{}}
	got := w.handle([]macos.Record{{Path: "/elsewhere/f", Flags: macos.ItemModified, ID: 2, Inode: 3}})
	if len(got) != 1 || got[0].Op != OpOverflow {
		t.Errorf("events %v, want one overflow", got)
	}
}

// A sync folder removed under the watcher, as by a user who clears the state
// folder, is made again, and its records still arrive on the stream.
func TestSyncFolderRemoved(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	root := t.TempDir()
	w := contractWatcher(t, root)
	syncedEvents(t, w, 1)
	for id, dir := range map[uint32]string{2: w.syncDir, 3: filepath.Dir(w.syncDir)} {
		must(t, os.RemoveAll(dir))
		name := fmt.Sprintf("after%d", id)
		writeFile(t, filepath.Join(root, name))
		wantEvent(t, syncedEvents(t, w, id), name, OpCloseWrite)
	}
}

// A sync folder that cannot be made again ends the watcher with an error, so
// that the workspace does not look protected while every barrier times out.
func TestSyncFolderLost(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	w := contractWatcher(t, t.TempDir())
	syncedEvents(t, w, 1)
	must(t, os.RemoveAll(w.syncDir))
	writeFile(t, w.syncDir) // a file in its place
	w.Sync(2)
	timeout := time.After(watcherWait)
	for {
		select {
		case ev, ok := <-w.Events():
			if !ok {
				if w.Err() == nil {
					t.Error("events closed with no error")
				}
				return
			}
			if ev.Op == OpSync {
				t.Fatalf("answer %+v with no sync folder", ev)
			}
		case <-timeout:
			t.Fatalf("events still open, Err %v", w.Err())
		}
	}
}

// The answer to a sync covers the earlier ones, whose records were dropped:
// their entries and files go.
func TestSyncClearsEarlier(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	w := contractWatcher(t, t.TempDir())
	lost := filepath.Join(w.syncDir, "0")
	writeFile(t, lost)
	syncedEvents(t, w, 1)
	w.mu.Lock()
	w.syncs["0"] = 77 // as one whose record was dropped
	w.mu.Unlock()

	got := syncedEvents(t, w, 2)
	if !slices.ContainsFunc(got, func(e Event) bool { return e.Op == OpSync && e.Cookie == 77 }) {
		t.Errorf("events %v, want the answer of the earlier sync first", got)
	}
	w.mu.Lock()
	n := len(w.syncs)
	w.mu.Unlock()
	if n != 0 {
		t.Errorf("%d syncs still wait", n)
	}
	if _, err := os.Stat(lost); !os.IsNotExist(err) {
		t.Errorf("sync file of the earlier sync: %v", err)
	}
}

// Close returns its first result again.
func TestWatcherCloseError(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", state)
	w := contractWatcher(t, t.TempDir())
	parent := filepath.Dir(w.syncDir)
	must(t, os.Chmod(parent, 0o500))
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	first := w.Close()
	if second := w.Close(); first == nil || second != first {
		t.Errorf("Close = %v then %v, want the same error twice", first, second)
	}
}

// newSyncDir without XDG_RUNTIME_DIR: the state folder under HOME, or
// $TMPDIR when the workspace holds it, as a home folder does.
func TestSyncFolderFromHome(t *testing.T) {
	for _, isRoot := range []bool{false, true} {
		t.Run(fmt.Sprintf("workspace is home=%v", isRoot), func(t *testing.T) {
			root, home := t.TempDir(), t.TempDir()
			if isRoot {
				home = root
			}
			t.Setenv("XDG_RUNTIME_DIR", "")
			t.Setenv("HOME", home)
			w := contractWatcher(t, root)
			syncedEvents(t, w, 1)
			real := func(p string) string {
				r, err := filepath.EvalSymlinks(p)
				must(t, err)
				return r
			}
			want := filepath.Join(real(home), ".local", "state", "rewindspace", "run")
			if isRoot {
				want = real(os.TempDir())
			}
			if got := filepath.Dir(w.syncDir); got != want {
				t.Errorf("sync folder in %s, want in %s", got, want)
			}
			if _, inside := below(w.root, w.syncDir); inside {
				t.Errorf("sync folder %s is inside the workspace", w.syncDir)
			}
		})
	}
}

// One round on the production queue with a burst that the reader does not
// keep up with: a file made before Sync is delivered before its answer,
// unless an overflow was reported by then.
func TestSyncNoMissProductionQueue(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	root := t.TempDir()
	w := contractWatcher(t, root)
	burst(t, filepath.Join(root, "b"), 200_000)
	writeFile(t, filepath.Join(root, "last"))
	var got []Event
	for id := uint32(1); ; id++ {
		w.Sync(id)
		evs, ok := answer(t, w, id, time.Minute)
		got = append(got, evs...)
		if ok {
			break
		}
		if !overflowed(got) || id == 3 {
			t.Fatalf("no answer to Sync %d, overflow %v", id, overflowed(got))
		}
	}
	t.Logf("%d events, overflow %v", len(got), overflowed(got))
	if !overflowed(got) {
		wantEvent(t, got, "last", OpCloseWrite)
	}
}
