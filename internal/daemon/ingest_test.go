package daemon

// Tests of the initial ingest (T1.2.8 part 2, phase 1 section 5.3).

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
	release := holdReads(t, r, func(rel string) bool { return rel == "a.txt" })
	id := register(t, r, root, false)
	waitLatest(t, r, id, "b.txt", content("b.txt"))
	// One worker is held; the other goes on. A queued file changes, and a
	// new one is made.
	writeFile(t, filepath.Join(root, "h.txt"), "changed during ingest")
	writeFile(t, filepath.Join(root, "new.txt"), "made during ingest")
	waitLatest(t, r, id, "h.txt", content("changed during ingest"))
	waitLatest(t, r, id, "new.txt", content("made during ingest"))
	release()
	waitCaughtUp(t, r, id)
	for _, p := range []string{"a.txt", "g.txt"} {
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
