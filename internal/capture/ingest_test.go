package capture

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// gitIn runs git in dir, which t owns, without the user's configuration.
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com",
		"-c", "protocol.file.allow=always", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func wantClasses(t *testing.T, root string, want map[string]IngestClass) {
	t.Helper()
	class, err := ClassifyIngest(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	for p, c := range want {
		if got := class(p); got != c {
			t.Errorf("class of %s = %d, want %d", p, got, c)
		}
	}
}

// T1.2.8: untracked and ignored files, modified tracked files and clean
// tracked files get their class. What the outer repository cannot tell
// about (.git/, nested repositories and submodules) goes first.
func TestClassifyIngest(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	sub := t.TempDir()
	gitIn(t, sub, "init", "-q")
	put(t, sub, "s.txt", "s")
	gitIn(t, sub, "add", ".")
	gitIn(t, sub, "commit", "-qm", "s")

	root := t.TempDir()
	gitIn(t, root, "init", "-q")
	for _, p := range []string{"clean.txt", "dir/clean.txt", "modified.txt", "with space.txt", "moved.txt", ".gitignore"} {
		put(t, root, p, p+"\n")
	}
	put(t, root, ".gitignore", "*.log\nout/\n")
	gitIn(t, root, "submodule", "add", "-q", sub, "vendor/sub")
	gitIn(t, root, "add", ".")
	gitIn(t, root, "commit", "-qm", "one")
	put(t, root, "modified.txt", "changed")
	put(t, root, "with space.txt", "changed")
	gitIn(t, root, "mv", "moved.txt", "renamed.txt")
	put(t, root, "staged.txt", "new")
	gitIn(t, root, "add", "staged.txt")
	put(t, root, "new/deep/untracked.txt", "u")
	put(t, root, "a.log", "ignored")
	put(t, root, "out/x/y.txt", "ignored")
	put(t, root, "nested/n.txt", "n")
	gitIn(t, filepath.Join(root, "nested"), "init", "-q")

	wantClasses(t, root, map[string]IngestClass{
		"clean.txt": IngestClean, "dir/clean.txt": IngestClean, ".gitignore": IngestClean,
		"modified.txt": IngestModified, "with space.txt": IngestModified,
		"renamed.txt": IngestModified, "staged.txt": IngestModified,
		"new/deep/untracked.txt": IngestUntracked, "a.log": IngestUntracked,
		"out/x/y.txt": IngestUntracked, "nested/n.txt": IngestUntracked,
		"vendor/sub/s.txt": IngestUntracked, ".git/config": IngestUntracked,
	})
}

func TestClassifyIngestNoCommits(t *testing.T) {
	root := t.TempDir()
	gitIn(t, root, "init", "-q")
	put(t, root, "a.txt", "a")
	put(t, root, "b.txt", "b")
	gitIn(t, root, "add", "b.txt")
	wantClasses(t, root, map[string]IngestClass{"a.txt": IngestUntracked, "b.txt": IngestModified})
}

func TestClassifyIngestNotARepository(t *testing.T) {
	root := t.TempDir()
	put(t, root, "a.txt", "a")
	wantClasses(t, root, map[string]IngestClass{"a.txt": IngestUntracked, "d/b.txt": IngestUntracked})
}

// A repository Git cannot read still has every file ingested, in one
// class. A .git that is no repository does not borrow the one above.
func TestClassifyIngestGitFails(t *testing.T) {
	outer := t.TempDir()
	gitIn(t, outer, "init", "-q")
	for name, spoil := range map[string]func(root string){
		"corrupt index": func(root string) {
			gitIn(t, root, "init", "-q")
			put(t, root, ".git/index", "not an index")
		},
		"empty .git": func(root string) {
			if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
	} {
		root := filepath.Join(outer, name)
		put(t, root, "a.txt", "a")
		spoil(root)
		class, err := ClassifyIngest(context.Background(), root)
		if err == nil {
			t.Errorf("%s: no error", name)
		}
		if got := class("a.txt"); got != IngestUntracked {
			t.Errorf("%s: class = %d, want %d", name, got, IngestUntracked)
		}
	}
}

// The repository's configuration runs no command of its own.
func TestClassifyIngestRunsNoRepositoryCommand(t *testing.T) {
	root := t.TempDir()
	gitIn(t, root, "init", "-q")
	put(t, root, "a.txt", "a\n")
	put(t, root, ".gitattributes", "*.txt filter=x.y\n")
	gitIn(t, root, "add", ".")
	gitIn(t, root, "commit", "-qm", "one")
	ran := filepath.Join(t.TempDir(), "ran")
	touch := "touch " + ran
	gitIn(t, root, "config", "core.fsmonitor", touch)
	gitIn(t, root, "config", "filter.x.y.clean", touch+"; cat")
	gitIn(t, root, "config", "filter.x.y.required", "true")
	put(t, root, "a.txt", "b\n") // same size: Git has to compare the content
	wantClasses(t, root, map[string]IngestClass{"a.txt": IngestModified})
	if _, err := os.Stat(ran); err == nil {
		t.Error("git ran a command from the repository's configuration")
	}
}
