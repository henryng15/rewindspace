package daemon

// Tests of the initial ingest (T1.2.8 part 2, phase 1 section 5.3).

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/proto"
)

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com",
		"-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// gitFixture is a repository whose path order is the reverse of its
// ingest priority.
func gitFixture(t *testing.T) string {
	t.Helper()
	root := realTemp(t)
	gitIn(t, root, "init", "-q")
	for _, p := range []string{"a_clean.txt", "b_clean.txt", "c_modified.txt", "d_modified.txt"} {
		writeFile(t, filepath.Join(root, p), p)
	}
	writeFile(t, filepath.Join(root, ".gitignore"), "*.log\n")
	gitIn(t, root, "add", ".")
	gitIn(t, root, "commit", "-qm", "one")
	for _, p := range []string{"c_modified.txt", "d_modified.txt", "e_untracked.txt", "f_ignored.log"} {
		writeFile(t, filepath.Join(root, p), "new content of "+p)
	}
	return root
}

// captureOrder returns the captured paths outside .git/ in the order
// their reads were handed out (versions.seq).
func captureOrder(t *testing.T, r *registry, id string) []string {
	t.Helper()
	rows, err := metaDB(t, r, id).Query(`SELECT p.rel_path FROM versions v JOIN paths p ON p.id = v.path_id ORDER BY v.seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(p, ".git/") {
			out = append(out, p)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// Test (1): untracked and ignored files, then modified tracked files,
// then clean tracked files.
func TestIngestPriorityOrder(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id := register(t, r, gitFixture(t), false)
	waitCaughtUp(t, r, id)
	got := captureOrder(t, r, id)
	want := []string{"e_untracked.txt", "f_ignored.log", "c_modified.txt", "d_modified.txt",
		".gitignore", "a_clean.txt", "b_clean.txt"}
	if !slices.Equal(got, want) {
		t.Errorf("captured in the order %v, want %v", got, want)
	}
}

// Test (3): a non-Git root is ingested in path order.
func TestIngestNonGitPathOrder(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	want := []string{"a.txt", "b/a.txt", "b/c.txt", "c.txt", "d/e/f.txt", "g.txt", "h.txt", "i.txt"}
	for _, p := range slices.Backward(want) {
		writeFile(t, filepath.Join(root, p), p)
	}
	var ingest, other int
	log := &readLog{}
	r.holdWork = func(_ context.Context, w capture.Work) {
		log.mu.Lock()
		defer log.mu.Unlock()
		if w.Kind == capture.WorkRead && w.Ingest {
			ingest++
		} else if w.Kind == capture.WorkRead && !w.Recheck {
			other++
		}
	}
	id := register(t, r, root, false)
	waitCaughtUp(t, r, id)
	if got := captureOrder(t, r, id); !slices.Equal(got, want) {
		t.Errorf("captured in the order %v, want %v", got, want)
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	if ingest != len(want) || other != 0 {
		t.Errorf("%d ingest reads and %d others, want %d and 0", ingest, other, len(want))
	}
}

// holdReads holds the ingest reads of the paths hold says until release
// is called.
func holdReads(t *testing.T, r *registry, hold func(rel string) bool) (release func()) {
	t.Helper()
	ch := make(chan struct{})
	r.holdWork = func(ctx context.Context, w capture.Work) {
		if w.Kind == capture.WorkRead && w.Ingest && hold(w.Path) {
			select {
			case <-ch:
			case <-ctx.Done():
			}
		}
	}
	var done bool
	release = func() {
		if !done {
			done = true
			close(ch)
		}
	}
	t.Cleanup(release)
	return release
}

// Test (4): a change made during ingest is captured, and does not wait
// for the ingest to end.
func TestIngestChangeDuringIngest(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	for _, p := range []string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt", "f.txt", "g.txt", "h.txt"} {
		writeFile(t, filepath.Join(root, p), p)
	}
	// Both low-priority threads (lowWorkers) are held, one at a.txt and
	// the other at c.txt once it has read b.txt, so the ingest stops with
	// d.txt to h.txt queued. With one thread free, it could read h.txt
	// before the test changes it (CI flake of 2026-12-27).
	release := holdReads(t, r, func(rel string) bool { return rel == "a.txt" || rel == "c.txt" })
	id := register(t, r, root, false)
	waitLatest(t, r, id, "b.txt", content("b.txt"))
	// However long the test thread lags, h.txt is still queued.
	time.Sleep(200 * time.Millisecond)
	if vs := versionsOf(t, r, id, "h.txt"); len(vs) != 0 {
		t.Fatalf("versions of h.txt before the change = %v, want none: it is still queued", vs)
	}
	// A queued file changes, and a new one is made.
	writeFile(t, filepath.Join(root, "h.txt"), "changed during ingest")
	writeFile(t, filepath.Join(root, "new.txt"), "made during ingest")
	waitLatest(t, r, id, "h.txt", content("changed during ingest"))
	waitLatest(t, r, id, "new.txt", content("made during ingest"))
	release()
	waitCaughtUp(t, r, id)
	for _, p := range []string{"a.txt", "c.txt", "g.txt"} {
		waitLatest(t, r, id, p, content(p))
	}
	for _, p := range []string{"h.txt", "new.txt"} {
		if vs := versionsOf(t, r, id, p); len(vs) != 1 {
			t.Errorf("versions of %s = %v, want one: it was read once", p, vs)
		}
	}
}

// Test (5): during ingest the status is Catching up with the files
// protected, and says when the untracked files are done.
func TestIngestStatus(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := gitFixture(t)
	if err := os.RemoveAll(filepath.Join(root, ".git", "hooks")); err != nil {
		t.Fatal(err)
	}
	release := holdReads(t, r, func(rel string) bool { return strings.HasSuffix(rel, "_modified.txt") })
	id := register(t, r, root, false)
	status := func() proto.WorkspaceStatusResult {
		res, rerr := r.status(context.Background(), proto.WorkspaceStatusParams{WorkspaceID: id})
		if rerr != nil {
			t.Fatalf("status: %+v", rerr)
		}
		return res
	}
	var st proto.WorkspaceStatusResult
	waitFor(t, "the untracked files", func() bool {
		st = status()
		return st.Ingest != nil && st.Ingest.UntrackedDone
	})
	// Held: the two modified files, and so the three clean ones behind them.
	if st.State != proto.StateCatchingUp {
		t.Errorf("state = %s %v, want catching_up", st.State, st.Reasons)
	}
	if left := st.Ingest.FilesTotal - st.Ingest.FilesProtected; left != 5 {
		t.Errorf("ingest = %+v, want 5 files left", st.Ingest)
	}
	release()
	waitCaughtUp(t, r, id)
	if st = status(); st.State != proto.StateProtected || st.Ingest != nil {
		t.Errorf("status after ingest = %s %+v, want protected without ingest", st.State, st.Ingest)
	}
	if _, err := os.Stat(filepath.Join(r.dataDir, workspacesDir, id, ingestedName)); err != nil {
		t.Errorf("no record that the ingest is done: %v", err)
	}
}

// untrackedFixture is a repository with one clean tracked file and ten
// untracked files in u/.
func untrackedFixture(t *testing.T) string {
	t.Helper()
	root := realTemp(t)
	gitIn(t, root, "init", "-q")
	writeFile(t, filepath.Join(root, "c.txt"), "clean")
	gitIn(t, root, "add", ".")
	gitIn(t, root, "commit", "-qm", "one")
	for i := range 10 {
		writeFile(t, filepath.Join(root, "u", fmt.Sprintf("f%d", i)), "untracked")
	}
	return root
}

// First review of PR #122, finding 1: a folder renamed before its files
// are read stays in the ingest, and its untracked files are not done.
func TestIngestStatusRenamedFolder(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := untrackedFixture(t)
	release := holdReads(t, r, func(rel string) bool { return strings.HasPrefix(rel, "u/") })
	id := register(t, r, root, false)
	c := captureOf(r, id)
	var before proto.WorkspaceStatusResult
	waitFor(t, "the ingest to reach u/", func() bool {
		before = statusOf(t, r, id)
		return before.Ingest != nil && before.Ingest.FilesTotal-before.Ingest.FilesProtected == 11
	})
	if err := os.Rename(filepath.Join(root, "u"), filepath.Join(root, "w")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the rename", func() bool {
		_, ok := c.table.Lookup("w/f9")
		return ok
	})
	st := statusOf(t, r, id)
	if st.Ingest == nil || st.Ingest.UntrackedDone || st.Ingest.FilesTotal != before.Ingest.FilesTotal {
		t.Errorf("ingest after the rename = %+v, want %d files and untracked not done", st.Ingest, before.Ingest.FilesTotal)
	}
	release()
	waitCaughtUp(t, r, id)
	waitLatest(t, r, id, "w/f9", content("untracked"))
}

// First review of PR #122, finding 1: an untracked file that cannot be
// read is not done.
func TestIngestStatusUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	r := testRegistry(t, rootExt4)
	root := untrackedFixture(t)
	if err := os.Chmod(filepath.Join(root, "u/f0"), 0); err != nil {
		t.Fatal(err)
	}
	release := holdReads(t, r, func(rel string) bool { return rel == "c.txt" })
	id := register(t, r, root, false)
	c := captureOf(r, id)
	waitFor(t, "the reads of u/f0 to run out of tries", func() bool {
		st := c.sched.Stats()
		return st.IngestLeft == 2 && st.IngestHolding == 1
	})
	if st := statusOf(t, r, id); st.Ingest == nil || st.Ingest.UntrackedDone {
		t.Errorf("ingest = %+v, want untracked not done", st.Ingest)
	}
	release()
}

// First review of PR #122, nit 6: a file the scope takes out between the
// walk and its queueing is not part of the ingest.
func TestIngestScopeChangedBeforeQueue(t *testing.T) {
	r := testRegistry(t, rootExt4)
	root := realTemp(t)
	id := register(t, r, root, false)
	waitCaughtUp(t, r, id)
	mustSet(t, r, id, "exclude", `["out.txt"]`)
	waitCaughtUp(t, r, id)
	writeFile(t, filepath.Join(root, "out.txt"), "out")
	c := captureOf(r, id)
	st := capture.Stat{Mode: 0o100644, Size: 3}
	c.ingest(&capture.ScanResult{
		State:   map[string]capture.Stat{"out.txt": st},
		Changes: []capture.Change{{Kind: capture.ChangeCreated, Path: "out.txt", Stat: st}},
	}, nil)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ingestTotal != 0 {
		t.Errorf("files of the ingest = %d, want 0", c.ingestTotal)
	}
}

// First review of PR #122, nit 5: a start that cannot tell whether the
// ingest is done leaves no watcher behind.
func TestIngestRecordUnreadableLeavesNoWatcher(t *testing.T) {
	r := testRegistry(t, rootExt4)
	id := register(t, r, realTemp(t), false)
	r.stop()
	record := filepath.Join(r.dataDir, workspacesDir, id, ingestedName)
	if err := os.RemoveAll(record); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ingestedName, record); err != nil { // stat: ELOOP
		t.Fatal(err)
	}
	inotify := func() (n int) {
		fds, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		for _, fd := range fds {
			if l, _ := os.Readlink("/proc/self/fd/" + fd.Name()); l == "anon_inode:inotify" {
				n++
			}
		}
		return n
	}
	before := inotify()
	n := restart(t, r)
	if captureOf(n, id) != nil {
		t.Fatal("the capture started")
	}
	if got := inotify(); got != before {
		t.Errorf("%d inotify instances after the failed start, want %d", got, before)
	}
}
