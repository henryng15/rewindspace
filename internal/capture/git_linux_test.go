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

// Review of the S-16 fix: Git deletes a ref by creating its lock first,
// so git branch -D, which deletes refs only, is still a git_op.
func TestGitOpBranchDelete(t *testing.T) {
	root := gitRepo(t, "a.txt")
	gitIn(t, root, "branch", "fix")
	ops, changes := watchGitOp(t, root, true, func() { gitIn(t, root, "branch", "-q", "-D", "fix") })
	wantGitOp(t, ops, changes, "", ".git/refs/heads/fix")
}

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
