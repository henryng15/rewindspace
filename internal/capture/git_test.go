//go:build linux

package capture

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/store"
)

// appendReflog appends a .git/logs/HEAD line with message msg.
func appendReflog(t *testing.T, root, msg string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(root, ".git/logs/HEAD"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zero := strings.Repeat("0", 40)
	if _, err := fmt.Fprintf(f, "%s %s t <t@example.com> 1766700000 +0000\t%s\n", zero, zero, msg); err != nil {
		t.Fatal(err)
	}
}

// T1.3.3 (section 5.6): a run of changes to HEAD, the index and refs,
// with gaps of at most 1 s, is one operation from its first change to its
// last, reported once 1 s has passed after the last, and labelled with the
// newest .git/logs/HEAD line written during the run. Other paths do not
// count, and a run of index changes alone (the opportunistic index refresh
// of git status) is not an operation.
func TestGitDetectorWindows(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, ".git/logs")
	appendReflog(t, root, "commit (initial): first")
	t0 := time.UnixMilli(1_000_000)
	at := func(ms int64) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	d := NewGitDetector(root)

	for _, p := range []string{"src/a.go", "sub/.git/HEAD", "sub/.git/index", ".git/config", ".git/objects/ab/cd",
		".git/worktrees/wt/HEAD", ".git/modules/m/HEAD", ".git/modules/m/refs/heads/main", ".git/hooks/pre-commit"} {
		d.Event(Event{Op: OpCloseWrite, Path: p}, at(0))
	}
	appendReflog(t, root, "commit: unrelated")
	d.Event(Event{Op: OpModify, Path: ".git/logs/HEAD"}, at(10)) // no operation runs: ignored
	if ops := d.Ops(at(60_000)); len(ops) != 0 {
		t.Fatalf("ops of other paths = %+v, want none", ops)
	}

	// A checkout: the index lock, the worktree, the index, HEAD, the reflog.
	d.Event(Event{Op: OpCreate, Path: ".git/index.lock"}, at(100_000))
	d.Event(Event{Op: OpCloseWrite, Path: "src/a.go"}, at(100_200))
	d.Event(Event{Op: OpMovedTo, Path: ".git/index"}, at(100_300))
	d.Event(Event{Op: OpMovedTo, Path: ".git/HEAD"}, at(100_310))
	appendReflog(t, root, "checkout: moving from main to fix")
	d.Event(Event{Op: OpModify, Path: ".git/logs/HEAD"}, at(100_320))
	if ops := d.Ops(at(101_320)); len(ops) != 0 {
		t.Fatalf("ops at the end of the 1 s tail = %+v, want none yet", ops)
	}
	want := []store.GitOp{{FirstMS: at(100_000).UnixMilli(), LastMS: at(100_320).UnixMilli(), Label: "checkout: moving from main to fix"}}
	if ops := d.Ops(at(101_321)); !slices.Equal(ops, want) {
		t.Fatalf("ops after the tail = %+v, want %+v", ops, want)
	}
	if ops := d.Ops(at(200_000)); len(ops) != 0 {
		t.Fatalf("ops reported twice: %+v", ops)
	}

	// git status: index lock and index only.
	d.Event(Event{Op: OpCreate, Path: ".git/index.lock"}, at(300_000))
	d.Event(Event{Op: OpMovedTo, Path: ".git/index"}, at(300_005))
	d.Event(Event{Op: OpCreate, Path: ".git/index.lock"}, at(300_900))
	d.Event(Event{Op: OpDelete, Path: ".git/index.lock"}, at(300_905))
	if ops := d.Ops(at(400_000)); len(ops) != 0 {
		t.Fatalf("ops of index changes alone = %+v, want none", ops)
	}

	// A ref update without a reflog line has no label; a change within 1 s
	// of the last extends the run, one after more than 1 s starts another.
	d.Event(Event{Op: OpCreate, Path: ".git/refs/remotes/origin/main.lock"}, at(500_000))
	d.Event(Event{Op: OpMovedTo, Path: ".git/refs/remotes/origin/main"}, at(500_500))
	d.Event(Event{Op: OpMovedTo, Path: ".git/packed-refs"}, at(501_500))
	d.Event(Event{Op: OpCreate, Path: ".git/refs/heads/x.lock"}, at(502_501))
	d.Event(Event{Op: OpMovedTo, Path: ".git/refs/heads/x"}, at(502_502))
	appendReflog(t, root, "reset: moving to HEAD~1")
	d.Event(Event{Op: OpModify, Path: ".git/logs/HEAD"}, at(502_510))
	appendReflog(t, root, "reset: moving to HEAD~2")
	d.Event(Event{Op: OpModify, Path: ".git/logs/HEAD"}, at(502_520))
	want = []store.GitOp{
		{FirstMS: at(500_000).UnixMilli(), LastMS: at(501_500).UnixMilli()},
		{FirstMS: at(502_501).UnixMilli(), LastMS: at(502_520).UnixMilli(), Label: "reset: moving to HEAD~2"},
	}
	if ops := d.Ops(at(600_000)); !slices.Equal(ops, want) {
		t.Fatalf("ops = %+v, want %+v", ops, want)
	}
}

// T1.3.3: the label is the message of the last line, read from the end of
// a reflog of any size; without a reflog an operation has no label.
func TestGitDetectorLabelFromLongReflog(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, ".git/logs")
	for i := range 2000 {
		appendReflog(t, root, fmt.Sprintf("commit: change %d", i))
	}
	d := NewGitDetector(root)
	t0 := time.UnixMilli(1_000_000)
	d.Event(Event{Op: OpMovedTo, Path: ".git/HEAD"}, t0)
	d.Event(Event{Op: OpModify, Path: ".git/logs/HEAD"}, t0)
	if ops := d.Ops(t0.Add(2 * time.Second)); len(ops) != 1 || ops[0].Label != "commit: change 1999" {
		t.Fatalf("ops = %+v, want one labelled %q", ops, "commit: change 1999")
	}

	if err := os.Remove(filepath.Join(root, ".git/logs/HEAD")); err != nil {
		t.Fatal(err)
	}
	t1 := t0.Add(time.Minute)
	d.Event(Event{Op: OpMovedTo, Path: ".git/HEAD"}, t1)
	d.Event(Event{Op: OpDelete, Path: ".git/logs/HEAD"}, t1)
	if ops := d.Ops(t1.Add(2 * time.Second)); len(ops) != 1 || ops[0].Label != "" {
		t.Fatalf("ops without a reflog = %+v, want one without a label", ops)
	}
}

// T1.3.3: a .git/logs/HEAD that is a symlink is not followed for the label.
func TestGitDetectorReflogSymlinkNotFollowed(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, ".git/logs")
	outside := filepath.Join(t.TempDir(), "HEAD")
	if err := os.WriteFile(outside, []byte("a b c <d> 1 +0000\tsecret: outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, ".git/logs/HEAD")); err != nil {
		t.Fatal(err)
	}
	d := NewGitDetector(root)
	t0 := time.UnixMilli(1_000_000)
	d.Event(Event{Op: OpMovedTo, Path: ".git/HEAD"}, t0)
	d.Event(Event{Op: OpModify, Path: ".git/logs/HEAD"}, t0)
	if ops := d.Ops(t0.Add(2 * time.Second)); len(ops) != 1 || ops[0].Label != "" {
		t.Fatalf("ops = %+v, want one without a label", ops)
	}
}

// Review of T1.3.3, finding 1: while Git writes .git/index.lock, a gap of
// more than 1 s does not end the run, so a checkout whose worktree phase
// is slow stays one operation from the lock to the index. A lock held
// longer than gitLockMax, left by a git that crashed, no longer does.
func TestGitDetectorHeldIndexLock(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, ".git/logs")
	t0 := time.UnixMilli(1_000_000)
	at := func(ms int64) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	d := NewGitDetector(root)
	d.Event(Event{Op: OpCreate, Path: ".git/index.lock"}, at(0))
	if ops := d.Ops(at(5000)); len(ops) != 0 {
		t.Fatalf("ops while the index lock is held = %+v, want none", ops)
	}
	d.Event(Event{Op: OpModify, Path: ".git/index.lock"}, at(5000))
	d.Event(Event{Op: OpMovedFrom, Path: ".git/index.lock"}, at(5001))
	d.Event(Event{Op: OpMovedTo, Path: ".git/index"}, at(5001))
	d.Event(Event{Op: OpMovedTo, Path: ".git/HEAD"}, at(5002))
	appendReflog(t, root, "checkout: moving from main to fix")
	d.Event(Event{Op: OpModify, Path: ".git/logs/HEAD"}, at(5003))
	want := []store.GitOp{{FirstMS: at(0).UnixMilli(), LastMS: at(5003).UnixMilli(), Label: "checkout: moving from main to fix"}}
	if ops := d.Ops(at(7000)); !slices.Equal(ops, want) {
		t.Fatalf("ops = %+v, want %+v", ops, want)
	}

	// A stale lock: a git that crashed left .git/index.lock behind.
	s := int64(100_000)
	d.Event(Event{Op: OpCreate, Path: ".git/index.lock"}, at(s))
	d.Event(Event{Op: OpMovedTo, Path: ".git/HEAD"}, at(s+10))
	if ops := d.Ops(at(s + gitLockMax.Milliseconds())); len(ops) != 0 {
		t.Fatalf("ops within gitLockMax of the lock = %+v, want none", ops)
	}
	want = []store.GitOp{{FirstMS: at(s).UnixMilli(), LastMS: at(s + 10).UnixMilli()}}
	if ops := d.Ops(at(s + gitLockMax.Milliseconds() + 1)); !slices.Equal(ops, want) {
		t.Fatalf("ops after gitLockMax = %+v, want %+v", ops, want)
	}
	// The stale lock no longer holds later runs open either.
	d.Event(Event{Op: OpMovedTo, Path: ".git/refs/heads/x"}, at(s+gitLockMax.Milliseconds()+5000))
	if ops := d.Ops(at(s + gitLockMax.Milliseconds() + 7000)); len(ops) != 1 {
		t.Fatalf("ops of a run after a stale lock = %+v, want one", ops)
	}
}

// Review of T1.3.3 round 2, finding 1: git commit -a and git commit
// <paths> write and close .git/index.lock at once, then keep it while the
// message editor is open. A closed lock does not hold the run open, so
// the changes made meanwhile are not part of the commit's operation.
func TestGitDetectorClosedLockNoBridge(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, ".git/logs")
	t0 := time.UnixMilli(1_000_000)
	at := func(ms int64) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	d := NewGitDetector(root)
	d.Event(Event{Op: OpCreate, Path: ".git/index.lock"}, at(0))
	d.Event(Event{Op: OpModify, Path: ".git/index.lock"}, at(1))
	d.Event(Event{Op: OpCloseWrite, Path: ".git/index.lock"}, at(1))
	d.Event(Event{Op: OpCreate, Path: ".git/HEAD.lock"}, at(3000))
	d.Event(Event{Op: OpDelete, Path: ".git/HEAD.lock"}, at(3000))
	d.Event(Event{Op: OpMovedTo, Path: ".git/refs/heads/main"}, at(3001))
	appendReflog(t, root, "commit: msg")
	d.Event(Event{Op: OpModify, Path: ".git/logs/HEAD"}, at(3001))
	d.Event(Event{Op: OpMovedFrom, Path: ".git/index.lock"}, at(3002))
	d.Event(Event{Op: OpMovedTo, Path: ".git/index"}, at(3002))
	want := []store.GitOp{{FirstMS: at(3000).UnixMilli(), LastMS: at(3002).UnixMilli(), Label: "commit: msg"}}
	if ops := d.Ops(at(10_000)); !slices.Equal(ops, want) {
		t.Fatalf("ops = %+v, want %+v", ops, want)
	}
}

// Review of T1.3.3 round 3, finding 1: git commit -p renames a refreshed
// temporary index onto .git/index.lock. A file renamed into place is
// written and closed already, so it does not hold the run open.
func TestGitDetectorRenamedLockNoBridge(t *testing.T) {
	root := t.TempDir()
	t0 := time.UnixMilli(1_000_000)
	at := func(ms int64) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	d := NewGitDetector(root)
	d.Event(Event{Op: OpCreate, Path: ".git/index.lock"}, at(0))
	d.Event(Event{Op: OpCloseWrite, Path: ".git/index.lock"}, at(0))
	d.Event(Event{Op: OpMovedTo, Path: ".git/index.lock"}, at(1))
	d.Event(Event{Op: OpCloseWrite, Path: ".git/index.lock"}, at(3000))
	d.Event(Event{Op: OpMovedTo, Path: ".git/refs/heads/main"}, at(3001))
	d.Event(Event{Op: OpMovedTo, Path: ".git/index"}, at(3002))
	want := []store.GitOp{{FirstMS: at(3000).UnixMilli(), LastMS: at(3002).UnixMilli()}}
	if ops := d.Ops(at(10_000)); !slices.Equal(ops, want) {
		t.Fatalf("ops = %+v, want %+v", ops, want)
	}
}

// Review of T1.3.3 round 2, finding 2: a run that ended more than 1 s
// before a new index lock is closed, however often Ops is called: the new
// lock does not keep it open.
func TestGitDetectorNewLockAfterEndedRun(t *testing.T) {
	root := t.TempDir()
	t0 := time.UnixMilli(1_000_000)
	at := func(ms int64) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	d := NewGitDetector(root)
	d.Event(Event{Op: OpMovedTo, Path: ".git/refs/heads/main"}, at(0))
	d.Event(Event{Op: OpCreate, Path: ".git/index.lock"}, at(5000))
	d.Event(Event{Op: OpMovedTo, Path: ".git/index"}, at(5001))
	d.Event(Event{Op: OpMovedTo, Path: ".git/HEAD"}, at(5002))
	want := []store.GitOp{
		{FirstMS: at(0).UnixMilli(), LastMS: at(0).UnixMilli()},
		{FirstMS: at(5000).UnixMilli(), LastMS: at(5002).UnixMilli()},
	}
	if ops := d.Ops(at(10_000)); !slices.Equal(ops, want) {
		t.Fatalf("ops = %+v, want %+v", ops, want)
	}
}

// Review of T1.3.3 round 2, finding 3: a queue overflow may have dropped
// the release of the index lock, so it stops holding the run open.
func TestGitDetectorOverflowReleasesLock(t *testing.T) {
	root := t.TempDir()
	t0 := time.UnixMilli(1_000_000)
	at := func(ms int64) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	d := NewGitDetector(root)
	d.Event(Event{Op: OpCreate, Path: ".git/index.lock"}, at(0))
	d.Event(Event{Op: OpMovedTo, Path: ".git/HEAD"}, at(10))
	d.Event(Event{Op: OpOverflow}, at(20))
	want := []store.GitOp{{FirstMS: at(0).UnixMilli(), LastMS: at(10).UnixMilli()}}
	if ops := d.Ops(at(2000)); !slices.Equal(ops, want) {
		t.Fatalf("ops = %+v, want %+v", ops, want)
	}
}

// Review of T1.3.3, finding 2: a rewrite of .git/logs/HEAD (git reflog
// expire, run by git gc, renames a new file into place) appends no line,
// so it gives no label; only a line appended during the run does.
func TestGitDetectorReflogRewriteNoLabel(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, ".git/logs")
	appendReflog(t, root, "checkout: moving from fix to main")
	d := NewGitDetector(root)
	t0 := time.UnixMilli(1_000_000)
	d.Event(Event{Op: OpMovedTo, Path: ".git/packed-refs"}, t0)
	d.Event(Event{Op: OpCreate, Path: ".git/logs/HEAD.lock"}, t0)
	d.Event(Event{Op: OpCloseWrite, Path: ".git/logs/HEAD.lock"}, t0)
	d.Event(Event{Op: OpMovedFrom, Path: ".git/logs/HEAD.lock"}, t0)
	d.Event(Event{Op: OpMovedTo, Path: ".git/logs/HEAD"}, t0)
	if ops := d.Ops(t0.Add(2 * time.Second)); len(ops) != 1 || ops[0].Label != "" {
		t.Fatalf("ops = %+v, want one without a label", ops)
	}
}

// S-16, review of T1.4.8: rm -rf .git deletes the files of .git/ in
// readdir order, the reflogs, COMMIT_EDITMSG and the hooks before
// packed-refs, the index, the refs and HEAD (the order rm took with ext4
// and Git 2.43). When those first deletes were received a millisecond
// before the first ref delete, the git_op began at the ref delete and
// the earlier ones went to an external_burst, so the undo of either one
// alone left .git broken. Git never deletes a ref without creating its
// lock first (git branch -D creates refs/heads/<name>.lock), so a run of
// deletes alone is the repository being removed, not a Git operation:
// the whole rm is one action.
func TestGitDetectorRepoRemovedNoOp(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, ".git/logs")
	t0 := time.UnixMilli(1_000_000)
	d := NewGitDetector(root)
	var changes []store.Change
	for i, e := range []struct {
		path string
		ms   int64
		dir  bool
	}{
		{".git/logs/refs/heads/main", 0, false}, {".git/logs/refs/heads", 0, true}, {".git/logs/refs", 0, true},
		{".git/logs/HEAD", 0, false}, {".git/logs", 0, true}, {".git/branches", 0, true},
		{".git/COMMIT_EDITMSG", 0, false}, {".git/hooks/pre-commit.sample", 0, false},
		{".git/hooks/pre-push.sample", 1, false}, {".git/hooks", 1, true},
		{".git/packed-refs", 2, false}, {".git/index", 2, false}, {".git/refs/tags", 2, true},
		{".git/refs/heads/main", 2, false}, {".git/refs/heads", 2, true}, {".git/refs", 2, true},
		{".git/HEAD", 2, false}, {".git/info/exclude", 2, false}, {".git/info", 2, true},
		{".git/description", 2, false}, {".git/config", 2, false}, {".git/objects", 3, true},
	} {
		at := t0.Add(time.Duration(e.ms) * time.Millisecond)
		d.Event(Event{Op: OpDelete, Path: e.path, Dir: e.dir}, at)
		if !e.dir {
			n := int64(i + 1)
			changes = append(changes, store.Change{VersionID: n, Seq: n, Path: e.path, AtMS: at.UnixMilli()})
		}
	}
	ops := d.Ops(t0.Add(10 * time.Second))
	if len(ops) != 0 {
		t.Errorf("ops of rm -rf .git = %+v, want none", ops)
	}
	actions := store.Group(changes, ops, nil)
	if len(actions) != 1 || actions[0].Kind != store.ActionExternalBurst || len(actions[0].VersionIDs) != len(changes) {
		t.Fatalf("actions = %+v, want one external_burst of all %d deletes", actions, len(changes))
	}
}

// gitRepo makes a repository at a new root with one commit on main that
// holds files, each with its name as content.
func gitRepo(t *testing.T, files ...string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	gitIn(t, root, "init", "-q", "-b", "main")
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(root, f), []byte(f+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-q", "-m", "first")
	return root
}

// watchGitOp watches root with protectGitDir, runs op, and returns what a
// detector fed by the watcher found, and the changes to in-scope files,
// each stamped with the time its event was received. With protectGitDir
// the mutable files of .git/ are among them.
func watchGitOp(t *testing.T, root string, protectGitDir bool, op func()) ([]store.GitOp, []store.Change) {
	t.Helper()
	scope, err := NewScope(os.DirFS(root), nil, false, protectGitDir)
	if err != nil {
		t.Fatal(err)
	}
	w, err := newWatcher(root, scope, unix.InotifyAddWatch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	d := NewGitDetector(root)
	var changes []store.Change
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range w.Events() {
			if ev.Op == OpSync {
				return
			}
			at := time.Now()
			d.Event(ev, at)
			if ev.Path == "" || ev.Dir || scope.Decide(ev.Path, false).Class != InScope {
				continue
			}
			n := int64(len(changes) + 1)
			changes = append(changes, store.Change{VersionID: n, Seq: n, Path: ev.Path, AtMS: at.UnixMilli()})
		}
	}()
	op()
	w.Sync(1)
	select {
	case <-done:
	case <-time.After(eventTimeout):
		t.Fatal("no sync event")
	}
	if err := w.Err(); err != nil {
		t.Fatal(err)
	}
	return d.Ops(time.Now().Add(2 * time.Second)), changes
}

// wantGitOp checks that ops is one operation labelled label, and that the
// grouper puts every change, among them a change of each of paths, into
// one git_op action with that label.
func wantGitOp(t *testing.T, ops []store.GitOp, changes []store.Change, label string, paths ...string) {
	t.Helper()
	if len(ops) != 1 || ops[0].Label != label {
		t.Fatalf("ops = %+v, want one labelled %q", ops, label)
	}
	for _, p := range paths {
		if !slices.ContainsFunc(changes, func(c store.Change) bool { return c.Path == p }) {
			t.Errorf("no change of %s among %+v", p, changes)
		}
	}
	actions := store.Group(changes, ops, nil)
	if len(actions) != 1 || actions[0].Kind != store.ActionGitOp || actions[0].Label != label ||
		len(actions[0].VersionIDs) != len(changes) {
		t.Fatalf("actions = %+v, want one git_op %q of all %d changes %+v", actions, label, len(changes), changes)
	}
}

// T1.3.3: git checkout of another branch is one git_op labelled with its
// reflog line, also with protectGitDir false, which excludes the content
// of .git/ but still watches it (spec 1.5, T1.2.14).
func TestGitOpCheckout(t *testing.T) {
	for _, protect := range []bool{true, false} {
		t.Run(fmt.Sprintf("protectGitDir=%v", protect), func(t *testing.T) {
			root := gitRepo(t, "a.txt", "c.txt")
			gitIn(t, root, "checkout", "-q", "-b", "fix")
			if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("fixed\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("new\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			gitIn(t, root, "rm", "-q", "c.txt")
			gitIn(t, root, "add", "-A")
			gitIn(t, root, "commit", "-q", "-m", "fix")
			gitIn(t, root, "checkout", "-q", "main")

			ops, changes := watchGitOp(t, root, protect, func() { gitIn(t, root, "checkout", "-q", "fix") })
			paths := []string{"a.txt", "b.txt", "c.txt"}
			if protect {
				paths = append(paths, ".git/HEAD", ".git/index", ".git/logs/HEAD") // versioned with the worktree
			}
			wantGitOp(t, ops, changes, "checkout: moving from main to fix", paths...)
			if i := slices.IndexFunc(changes, func(c store.Change) bool { return strings.HasPrefix(c.Path, ".git/") }); !protect && i >= 0 {
				t.Errorf("change of %s with protectGitDir false", changes[i].Path)
			}
		})
	}
}

// T1.3.3, the detection part of scenario S-02: uncommitted edits to 12
// tracked files, then git reset --hard, are one git_op.
func TestGitOpResetHard(t *testing.T) {
	var files []string
	for i := range 12 {
		files = append(files, fmt.Sprintf("f%02d.txt", i))
	}
	root := gitRepo(t, files...)
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(root, f), []byte("edited\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ops, changes := watchGitOp(t, root, true, func() { gitIn(t, root, "reset", "-q", "--hard") })
	wantGitOp(t, ops, changes, "reset: moving to HEAD", files...)
}

// T1.3.3: a rebase, made of a checkout of the new base, a pick and a
// return to the branch, is one git_op labelled with its last reflog line.
func TestGitOpRebase(t *testing.T) {
	root := gitRepo(t, "f.txt")
	gitIn(t, root, "checkout", "-q", "-b", "fix")
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("fixed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, root, "commit", "-q", "-am", "fix")
	gitIn(t, root, "checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(root, "m.txt"), []byte("main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, root, "add", "m.txt")
	gitIn(t, root, "commit", "-q", "-m", "main")
	gitIn(t, root, "checkout", "-q", "fix")

	ops, changes := watchGitOp(t, root, true, func() { gitIn(t, root, "rebase", "-q", "main") })
	wantGitOp(t, ops, changes, "rebase (finish): returning to refs/heads/fix", "m.txt")
}

// Review of T1.3.3, finding 1: a checkout whose worktree phase takes more
// than 1 s (a slow smudge filter, as Git LFS downloads) is still one
// git_op holding all its changes.
func TestGitOpSlowCheckout(t *testing.T) {
	root := gitRepo(t, "a.txt")
	gitIn(t, root, "config", "filter.slow.smudge", "sleep 1.5; cat")
	gitIn(t, root, "config", "filter.slow.clean", "cat")
	gitIn(t, root, "checkout", "-q", "-b", "fix")
	for name, content := range map[string]string{".gitattributes": "big.txt filter=slow\n", "a.txt": "fixed\n", "big.txt": "big\n", "z.txt": "z\n"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-q", "-m", "fix")
	gitIn(t, root, "checkout", "-q", "main")

	ops, changes := watchGitOp(t, root, false, func() { gitIn(t, root, "checkout", "-q", "fix") })
	wantGitOp(t, ops, changes, "checkout: moving from main to fix", ".gitattributes", "a.txt", "big.txt", "z.txt")
	if last, first := slices.MaxFunc(changes, byAt).AtMS, slices.MinFunc(changes, byAt).AtMS; last-first < 1000 {
		t.Fatalf("the checkout took %d ms, want more than 1 s for the test to hold", last-first)
	}
}

// Review of T1.3.3, finding 2: git gc rewrites the reflog; the operation
// it makes is not labelled with the last line of an earlier one.
func TestGitOpGCNoOldLabel(t *testing.T) {
	root := gitRepo(t, "a.txt")
	gitIn(t, root, "checkout", "-q", "-b", "fix")
	gitIn(t, root, "checkout", "-q", "main")
	ops, _ := watchGitOp(t, root, false, func() { gitIn(t, root, "gc", "-q") })
	for _, op := range ops {
		if op.Label != "" {
			t.Errorf("git gc gave an operation labelled %q, want no label", op.Label)
		}
	}
}

// Review of T1.3.3 round 2, finding 1: git commit -a keeps the index
// lock while the message editor is open; a file saved meanwhile is not
// part of the commit's git_op.
func TestGitOpCommitEditor(t *testing.T) {
	root := gitRepo(t, "a.txt", "b.txt")
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The editor saves b.txt 1.5 s after it opens, then writes the message
	// 1.5 s later.
	editor := `sh -c 'sleep 1.5; echo other > b.txt; sleep 1.5; echo msg > "$1"' -`
	ops, changes := watchGitOp(t, root, false, func() {
		cmd := exec.Command("git", "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-a")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_EDITOR="+editor)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git commit: %v\n%s", err, out)
		}
	})
	if len(ops) != 1 || ops[0].Label != "commit: msg" {
		t.Fatalf("ops = %+v, want one labelled %q", ops, "commit: msg")
	}
	if len(changes) == 0 || slices.ContainsFunc(changes, func(c store.Change) bool { return c.Path != "b.txt" }) {
		t.Fatalf("changes = %+v, want those of b.txt only", changes)
	}
	for _, a := range store.Group(changes, ops, nil) {
		if a.Kind == store.ActionGitOp {
			t.Errorf("the save of b.txt is in the commit's git_op: %+v", a)
		}
	}
}

// Review of T1.3.3 round 3, finding 1: git commit -p keeps the index
// lock while it asks about each hunk; a file saved meanwhile is not part
// of the commit's git_op.
func TestGitOpCommitPatch(t *testing.T) {
	root := gitRepo(t, "a.txt", "b.txt")
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ops, changes := watchGitOp(t, root, false, func() {
		// b.txt is saved 1.5 s into the prompt, the hunk of a.txt is
		// staged 1.5 s later.
		cmd := exec.Command("sh", "-c", "(sleep 1.5; echo other > b.txt; sleep 1.5; echo y) | "+
			"git -c user.name=t -c user.email=t@example.com -c commit.gpgsign=false commit -q -p -m msg")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git commit -p: %v\n%s", err, out)
		}
	})
	if len(ops) != 1 || ops[0].Label != "commit: msg" {
		t.Fatalf("ops = %+v, want one labelled %q", ops, "commit: msg")
	}
	if len(changes) == 0 || slices.ContainsFunc(changes, func(c store.Change) bool { return c.Path != "b.txt" }) {
		t.Fatalf("changes = %+v, want those of b.txt only", changes)
	}
	for _, a := range store.Group(changes, ops, nil) {
		if a.Kind == store.ActionGitOp {
			t.Errorf("the save of b.txt is in the commit's git_op: %+v", a)
		}
	}
}

func byAt(a, b store.Change) int { return cmp.Compare(a.AtMS, b.AtMS) }

// S-16: a real rm -rf .git, also with protectGitDir false, is no Git
// operation, so its deletes are one action whatever their timing.
func TestGitOpRmGitDir(t *testing.T) {
	if _, err := exec.LookPath("rm"); err != nil {
		t.Skip("rm not installed")
	}
	for _, protect := range []bool{true, false} {
		t.Run(fmt.Sprintf("protectGitDir=%v", protect), func(t *testing.T) {
			root := gitRepo(t, "a.txt")
			gitIn(t, root, "branch", "fix")
			ops, changes := watchGitOp(t, root, protect, func() {
				cmd := exec.Command("rm", "-rf", ".git")
				cmd.Dir = root
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("rm -rf .git: %v\n%s", err, out)
				}
			})
			if len(ops) != 0 {
				t.Errorf("ops of rm -rf .git = %+v, want none", ops)
			}
			if protect && !slices.ContainsFunc(changes, func(c store.Change) bool { return c.Path == ".git/HEAD" }) {
				t.Errorf("no change of .git/HEAD among %+v", changes)
			}
			if actions := store.Group(changes, ops, nil); len(changes) > 0 && len(actions) != 1 {
				t.Fatalf("actions = %+v, want one of all %d changes", actions, len(changes))
			}
		})
	}
}

// Review of the S-16 fix: Git deletes a ref by creating its lock first,
// so git branch -D, which deletes refs only, is still a git_op.
func TestGitOpBranchDelete(t *testing.T) {
	root := gitRepo(t, "a.txt")
	gitIn(t, root, "branch", "fix")
	ops, changes := watchGitOp(t, root, true, func() { gitIn(t, root, "branch", "-q", "-D", "fix") })
	wantGitOp(t, ops, changes, "", ".git/refs/heads/fix")
}
