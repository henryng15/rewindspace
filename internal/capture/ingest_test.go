//go:build linux

package capture

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

// ranMarker is a command that records that it ran, and the check that it
// did not.
func ranMarker(t *testing.T) (command string, check func()) {
	t.Helper()
	ran := filepath.Join(t.TempDir(), "ran")
	return "touch " + ran, func() {
		t.Helper()
		if _, err := os.Stat(ran); err == nil {
			t.Error("git ran a command of the repository or the environment")
		}
	}
}

// dirtyRepo is a repository whose a.txt has another content of the same
// size, so git status has to compare contents, with attributes for it.
func dirtyRepo(t *testing.T, attributes string) string {
	t.Helper()
	root := t.TempDir()
	gitIn(t, root, "init", "-q")
	put(t, root, "a.txt", "a\n")
	put(t, root, ".gitattributes", attributes)
	gitIn(t, root, "add", ".")
	gitIn(t, root, "commit", "-qm", "one")
	put(t, root, "a.txt", "b\n")
	return root
}

// First review of PR #122, finding 2: a partial clone with a missing
// object makes git fetch it, which runs what the remote's configuration
// names. A git that does not know GIT_NO_LAZY_FETCH, played here by a
// wrapper that drops it, must not fetch either.
func TestClassifyIngestFetchesNothing(t *testing.T) {
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nunset GIT_NO_LAZY_FETCH\nexec "+real+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A command git takes as a program, not a shell line.
	script := func(t *testing.T, root, rel, command string) string {
		p := filepath.Join(root, rel)
		put(t, root, rel, "#!/bin/sh\n"+command+"\n")
		if err := os.Chmod(p, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// git fetch reads fetch.bundleURI before it opens a transport, and an
	// https bundle goes through a proxy whose password git then asks for.
	bundleProxy := map[string]string{"remote.origin.url": "x", "fetch.bundleURI": "https://h.invalid/x", "http.proxy": "http://u@127.0.0.1:1"}
	for name, remote := range map[string]func(root, command string) map[string]string{
		// The empty name is a transport too: git runs "remote-".
		"transport with no name": func(_, command string) map[string]string {
			return map[string]string{"remote.origin.url": "::x", "alias.remote-": "!" + command + ";:"}
		},
		"empty remote.vcs": func(_, command string) map[string]string {
			return map[string]string{"remote.origin.url": "x", "remote.origin.vcs": "", "alias.remote-": "!" + command + ";:"}
		},
		"bundle credential.helper": func(_, command string) map[string]string {
			conf := maps.Clone(bundleProxy)
			conf["credential.helper"] = "!" + command + ";:"
			return conf
		},
		"bundle core.askPass": func(root, command string) map[string]string {
			conf := maps.Clone(bundleProxy)
			conf["core.askPass"] = script(t, root, ".git/askpass", command)
			return conf
		},
		// A local bundle makes git write refs, which runs a hook.
		"bundle hook": func(root, command string) map[string]string {
			src := dirtyRepo(t, "")
			bundle := filepath.Join(root, ".git", "b.bundle")
			gitIn(t, src, "commit", "-qam", "two")
			gitIn(t, src, "bundle", "create", "-q", bundle, "HEAD", "--branches")
			script(t, root, ".git/hooks/reference-transaction", command)
			return map[string]string{"remote.origin.url": "x", "fetch.bundleURI": bundle}
		},
		"ext url": func(_, command string) map[string]string {
			return map[string]string{"remote.origin.url": "ext::sh -c " + strings.ReplaceAll(command, " ", "% "), "protocol.ext.allow": "always"}
		},
		"core.sshCommand": func(_, command string) map[string]string {
			return map[string]string{"remote.origin.url": "ssh://h/x", "core.sshCommand": command + ";:", "protocol.ssh.allow": "always"}
		},
		"uploadpack": func(root, command string) map[string]string {
			return map[string]string{"remote.origin.url": root, "remote.origin.uploadpack": command + ";:", "protocol.file.allow": "always"}
		},
		"remote.vcs": func(_, command string) map[string]string {
			return map[string]string{"remote.origin.vcs": "ext", "remote.origin.url": "sh -c " + strings.ReplaceAll(command, " ", "% "), "protocol.ext.allow": "always"}
		},
		"core.gitProxy": func(root, command string) map[string]string {
			proxy := filepath.Join(root, ".git", "proxy")
			if err := os.WriteFile(proxy, []byte("#!/bin/sh\n"+command+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			return map[string]string{"remote.origin.url": "git://h/x", "core.gitProxy": proxy, "protocol.git.allow": "always"}
		},
		// A transport named like a word for "none": git runs
		// remote-none, which the repository defines as an alias.
		"transport named none": func(_, command string) map[string]string {
			return map[string]string{"remote.origin.url": "none::x", "alias.remote-none": "!" + command + ";:"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := dirtyRepo(t, "")
			command, check := ranMarker(t)
			// Without its HEAD tree, status fetches from the promisor.
			out, err := exec.Command("git", "-C", root, "rev-parse", "HEAD^{tree}").Output()
			if err != nil {
				t.Fatal(err)
			}
			tree := strings.TrimSpace(string(out))
			if err := os.Remove(filepath.Join(root, ".git/objects", tree[:2], tree[2:])); err != nil {
				t.Fatal(err)
			}
			conf := remote(root, command)
			conf["core.repositoryformatversion"] = "1"
			conf["extensions.partialClone"] = "origin"
			conf["remote.origin.promisor"] = "true"
			for k, v := range conf {
				gitIn(t, root, "config", k, v)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			if _, err := ClassifyIngest(context.Background(), root); err == nil {
				t.Error("no error for a repository with a missing tree")
			}
			check()
		})
	}
}

// The other settings of a repository that name a command: none runs.
func TestClassifyIngestRunsNoConfiguredCommand(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	hook := func(t *testing.T, root, dir, command string) {
		put(t, root, dir+"/post-index-change", "#!/bin/sh\n"+command+"\n")
		if err := os.Chmod(filepath.Join(root, dir, "post-index-change"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	config := func(keys ...string) func(t *testing.T, root, command string) {
		return func(t *testing.T, root, command string) {
			for _, k := range keys {
				gitIn(t, root, "config", k, command+"; cat")
			}
		}
	}
	for name, c := range map[string]struct {
		attributes string
		set        func(t *testing.T, root, command string)
		gitFails   bool
	}{
		"filter process": {"*.txt filter=x\n", config("filter.x.process"), false},
		"filter in an included file": {"*.txt filter=x\n", func(t *testing.T, root, command string) {
			put(t, root, ".git/more", "[filter \"x\"]\n\tclean = \""+command+"; cat\"\n")
			gitIn(t, root, "config", "include.path", "more")
		}, false},
		"filter name with =": {"*.txt filter=a=b\n", config("filter.a=b.clean"), true},
		"hook": {"", func(t *testing.T, root, command string) {
			hook(t, root, ".git/hooks", command)
		}, false},
		"core.hooksPath": {"", func(t *testing.T, root, command string) {
			hook(t, root, "hooks", command)
			gitIn(t, root, "config", "core.hooksPath", "hooks")
		}, false},
		"pager": {"", config("core.pager", "pager.status", "pager.config"), false},
		"diff":  {"*.txt diff=x\n", config("diff.external", "diff.x.command", "diff.x.textconv"), false},
	} {
		t.Run(name, func(t *testing.T) {
			root := dirtyRepo(t, c.attributes)
			command, check := ranMarker(t)
			c.set(t, root, command)
			_, err := ClassifyIngest(context.Background(), root)
			if (err != nil) != c.gitFails {
				t.Errorf("error = %v, want one: %v", err, c.gitFails)
			}
			check()
		})
	}
}

// No GIT_ variable of the daemon reaches git: none runs a command or
// points it elsewhere.
func TestClassifyIngestIgnoresGitEnvironment(t *testing.T) {
	root := dirtyRepo(t, "*.txt filter=x\n")
	other := t.TempDir()
	command, check := ranMarker(t)
	for k, v := range map[string]string{
		"GIT_DIR": other, "GIT_WORK_TREE": other, "GIT_INDEX_FILE": filepath.Join(other, "index"),
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "filter.x.clean", "GIT_CONFIG_VALUE_0": command,
		"GIT_CONFIG_PARAMETERS": "'core.fsmonitor'='" + command + "'",
		"GIT_EXTERNAL_DIFF":     command, "GIT_SSH_COMMAND": command, "GIT_PAGER": command,
		"GIT_EXEC_PATH": other, "GIT_ALLOW_PROTOCOL": "ext",
	} {
		t.Setenv(k, v)
	}
	wantClasses(t, root, map[string]IngestClass{"a.txt": IngestModified})
	check()
}

// First review of PR #122, nit 8: git status leaves the index as it is,
// also when its stat data is out of date.
func TestClassifyIngestLeavesIndexUnwritten(t *testing.T) {
	root := dirtyRepo(t, "")
	put(t, root, "a.txt", "a\n") // the same content, a new stat
	then := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(root, "a.txt"), then, then); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(root, ".git/index")
	read := func() (string, time.Time) {
		b, err := os.ReadFile(index)
		if err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(index)
		if err != nil {
			t.Fatal(err)
		}
		return string(b), fi.ModTime()
	}
	bytes, mtime := read()
	wantClasses(t, root, map[string]IngestClass{"a.txt": IngestClean})
	if b, m := read(); b != bytes || !m.Equal(mtime) {
		t.Error("git status wrote the index")
	}
}
