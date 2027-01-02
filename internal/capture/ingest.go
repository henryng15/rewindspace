//go:build linux

// This file holds the Git classification of the initial ingest (T1.2.8,
// phase 1 section 5.3): which in-scope files Git cannot recover, so they
// are captured first.

package capture

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// gitTimeout bounds each git command of the classification (provisional).
// A repository that takes longer is ingested in path order.
const gitTimeout = 2 * time.Minute

// ClassifyIngest returns the ingest class of each in-scope path of the
// workspace at root, from one `git status` when root holds a .git entry.
// The returned function is never nil and is not safe for concurrent use.
//
// Without a repository every path is IngestUntracked, so the ingest goes
// in path order. The same holds when Git fails, with the error: a corrupt
// index, a repository of another user, no git program or gitTimeout.
//
// What the repository at root cannot tell about is IngestUntracked too:
// the files of .git/, and everything in a nested repository or a
// submodule, which `git status` does not enter.
//
// git runs without writing the index, without the file system monitor,
// content filters, hooks, bundle URI, credential helpers and askpass
// program a repository's configuration can name, and with every transport
// refused, so nothing is fetched and no remote helper, ssh command or
// proxy runs, since the daemon runs it unasked.
func ClassifyIngest(ctx context.Context, root string) (func(rel string) IngestClass, error) {
	all := func(string) IngestClass { return IngestUntracked }
	if _, err := os.Lstat(filepath.Join(root, ".git")); errors.Is(err, fs.ErrNotExist) {
		return all, nil
	} else if err != nil {
		return all, err
	}
	out, err := gitStatus(ctx, root)
	if err != nil {
		return all, err
	}
	// The entries Git reports; a folder ends with a slash. Every other
	// file is a clean tracked one.
	other := map[string]IngestClass{}
	for rec := range bytes.SplitSeq(out, []byte{0}) {
		s := string(rec)
		switch {
		case strings.HasPrefix(s, "? "), strings.HasPrefix(s, "! "):
			other[s[2:]] = IngestUntracked
		case strings.HasPrefix(s, "1 "): // 8 fields, then the path
			if f := strings.SplitN(s, " ", 9); len(f) == 9 {
				other[f[8]] = IngestModified
			}
		case strings.HasPrefix(s, "u "): // unmerged: 10 fields
			if f := strings.SplitN(s, " ", 11); len(f) == 11 {
				other[f[10]] = IngestModified
			}
		}
	}
	repos := map[string]bool{} // whether a folder holds a .git entry
	return func(rel string) IngestClass {
		if c, ok := other[rel]; ok {
			return c
		}
		if rel == ".git" || strings.HasPrefix(rel, ".git/") {
			return IngestUntracked
		}
		for d := path.Dir(rel); d != "."; d = path.Dir(d) {
			repo, seen := repos[d]
			if !seen {
				_, err := os.Lstat(filepath.Join(root, d, ".git"))
				repo = err == nil
				repos[d] = repo
			}
			if repo || other[d+"/"] == IngestUntracked {
				return IngestUntracked
			}
		}
		return IngestClean
	}, nil
}

// gitStatus returns the porcelain v2 status of the repository at root,
// with NUL-terminated records.
func gitStatus(ctx context.Context, root string) ([]byte, error) {
	// The content filters the configuration names are emptied. Reading
	// the names runs nothing.
	names, err := runGit(ctx, root, nil, "config", "--null", "--name-only", "--get-regexp", `^filter\..*\.(clean|process)$`)
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) { // 1: none
		return nil, err
	}
	off := []string{"core.fsmonitor=false", "core.untrackedCache=false"}
	for _, n := range slices.Compact(strings.Split(string(names), "\x00")) {
		if n == "" {
			continue
		}
		// -c splits at the first "=", so such a name cannot be emptied.
		if strings.Contains(n, "=") {
			return nil, fmt.Errorf("capture: cannot turn off the Git filter %q", n)
		}
		off = append(off, n+"=", n[:strings.LastIndexByte(n, '.')]+".required=false")
	}
	return runGit(ctx, root, off, "status", "--porcelain=v2", "-z", "--ignored=matching",
		"--untracked-files=all", "--ignore-submodules=all", "--no-renames")
}

// runGit runs a git command on the repository at root with the
// configuration overrides conf, and returns its output.
func runGit(ctx context.Context, root string, conf []string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	all := []string{"--no-optional-locks", "--work-tree=."}
	// A lazy fetch, with a git that does not know GIT_NO_LAZY_FETCH, reads
	// fetch.bundleURI before it opens a transport: that can ask a proxy
	// password of a helper or askpass program, and run hooks.
	safe := []string{"core.hooksPath=/dev/null", "fetch.bundleURI=", "credential.helper=", "core.askPass="}
	for _, c := range append(safe, conf...) {
		all = append(all, "-c", c)
	}
	cmd := exec.CommandContext(ctx, "git", append(all, args...)...)
	cmd.Dir = root
	cmd.WaitDelay = time.Second
	// No GIT_ variable of the daemon's own points git elsewhere, and a
	// .git that is no repository does not borrow one above root. The list
	// of allowed transports overrides every protocol.* key, so a partial
	// clone fetches nothing. Its one name is random for each command: a
	// repository can define a transport of any name it can predict,
	// the empty one included, as an alias "remote-<name>".
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(e string) bool { return strings.HasPrefix(e, "GIT_") }),
		"GIT_CEILING_DIRECTORIES="+filepath.Dir(root), "GIT_ALLOW_PROTOCOL="+rand.Text(), "GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("capture: git %s: %w: %.200s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}
