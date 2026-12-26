package main

import (
	"bytes"
	"strings"
	"testing"
)

// purgeWith runs rws purge in this process against the daemon of e, with
// a terminal on stdin that types answer.
func purgeWith(t *testing.T, e env, answer string, args ...string) result {
	t.Helper()
	for _, kv := range []string{"XDG_RUNTIME_DIR=run", "XDG_STATE_HOME=state", "XDG_DATA_HOME=data", "HOME=home"} {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, e.root+"/"+v)
	}
	oldIn, oldTerm := stdin, isTerminal
	t.Cleanup(func() { stdin, isTerminal = oldIn, oldTerm })
	stdin, isTerminal = strings.NewReader(answer), func() bool { return true }
	var stdout, stderr bytes.Buffer
	code := run(append([]string{"purge"}, args...), &stdout, &stderr)
	return result{stdout: stdout.String(), stderr: stderr.String(), code: code}
}

// T1.6.3 (P1-FR-83): rws purge deletes only after an interactive yes.
func TestPurge(t *testing.T) {
	e := newEnv(t)
	startDaemon(t, e)
	root := fsckRoot(t)
	registerRoot(t, e, root)

	for _, args := range [][]string{{}, {"--all", "--workspace", root}, {"--workspace", root, "extra"}} {
		if r := purgeWith(t, e, "yes\n", args...); r.code != 2 {
			t.Errorf("rws purge %v: exit %d, want 2", args, r.code)
		}
	}
	// Not a terminal: a pipe cannot confirm.
	if r := rws(t, e, "", "purge", "--all"); r.code != 1 || !strings.Contains(r.stderr, "terminal") {
		t.Errorf("rws purge without a terminal: %+v", r)
	}
	for _, answer := range []string{"", "\n", "y\n", "no\n"} {
		r := purgeWith(t, e, answer, "--workspace", root)
		if r.code != 1 || !strings.Contains(r.stdout, "Nothing was deleted") {
			t.Errorf("answer %q: %+v", answer, r)
		}
	}
	r := purgeWith(t, e, "yes\n", "--workspace", root)
	if r.code != 0 || !strings.Contains(r.stdout, "This cannot be undone.") || !strings.Contains(r.stdout, "Deleted all history for "+root) {
		t.Errorf("rws purge --workspace: %+v", r)
	}
	r = purgeWith(t, e, "yes\n", "--all")
	if r.code != 0 || !strings.Contains(r.stdout, root) || !strings.Contains(r.stdout, "Deleted all history") {
		t.Errorf("rws purge --all: %+v", r)
	}
	r = purgeWith(t, e, "yes\n", "--workspace", t.TempDir())
	if r.code != 1 || !strings.Contains(r.stderr, "not a protected folder") {
		t.Errorf("rws purge of another folder: %+v", r)
	}
}
