//go:build failpoint

package e2e

// S-11 of phase 1 section 8.2 (T1.8.1): the daemon killed (SIGKILL) at each
// restore failpoint that the apply of an undo reaches. Run it with the
// build tag failpoint:
//
//	go test -tags failpoint -run TestS11 ./tests/e2e/
//
// The other workloads and hits of the failpoint table are in
// TestRestoreCrashAtEveryFailpoint (internal/restore, T1.4.3).

import (
	"bytes"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// S-11: after the kill, the next start and the resume of a restore that
// failed, the workspace holds the full intended state, or the state before
// the restore when it never began or was rolled back, and no temporary
// file of a restore is left.
func TestS11KillAtRestoreFailpoints(t *testing.T) {
	multi := []string{"restore.begin", "restore.temp", "restore.syncfs", "restore.replace", "restore.batch-done", "restore.committed"}
	one := []string{"restore.fsync", "restore.temp", "restore.replace"}
	for _, name := range multi {
		t.Run("multi/"+name, func(t *testing.T) { t.Parallel(); killAtRestore(t, name, false) })
	}
	for _, name := range one {
		t.Run("one/"+name, func(t *testing.T) { t.Parallel(); killAtRestore(t, name, true) })
	}
}

func killAtRestore(t *testing.T, failpoint string, single bool) {
	e := newEnv(t, opts{tags: "failpoint", env: []string{"RWS_FAILPOINT=" + failpoint + ":crash:1"}})
	before := map[string]string{"a.txt": "a1", "b.txt": "b1", "c.txt": "c1", "gone.txt": "g1"}
	after := map[string]string{"a.txt": "a2", "b.txt": "b2", "c.txt": "c2", "sub/new.txt": "n2"}
	if single {
		before, after = map[string]string{"solo.txt": "s1"}, map[string]string{"solo.txt": "s2"}
	}
	for p, c := range before {
		e.write(p, []byte(c))
	}
	e.settle()
	for p, c := range after {
		e.write(p, []byte(c))
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			e.must(os.Remove(e.path(p)))
		}
	}
	a := e.waitAction("the action to undo", func(proto.TimelineAction) bool { return true })
	e.barrier()
	plan := e.plan(proto.RestorePlanParams{Kind: proto.RestoreKindActionUndo, ActionID: a.ActionID})
	// The daemon kills itself at the failpoint, so the reply may not come.
	go e.c.call(proto.MethodRestoreApply, proto.RestoreApplyParams{PlanID: plan.PlanID, ConflictPolicy: "skip"}, nil)
	select {
	case err := <-e.done:
		e.proc = nil
		// Only the failpoint's crash counts: the daemon killed by SIGKILL.
		var exit *exec.ExitError
		if !errors.As(err, &exit) || !exit.Sys().(syscall.WaitStatus).Signaled() ||
			exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			t.Fatalf("the daemon exited with %v, not killed at %s:\n%s", err, failpoint, e.stderr)
		}
	case <-time.After(waitLong):
		t.Fatalf("the daemon was not killed at %s:\n%s", failpoint, e.stderr)
	}
	if strings.Contains(e.stderr.String(), "WARNING: DATA RACE") {
		t.Fatalf("the daemon found a data race:\n%s", e.stderr)
	}
	e.c.close()
	e.o.env = nil
	e.start()
	e.barrier()

	var id int64
	var state store.RestoreState
	err := e.db().QueryRow(`SELECT id, state FROM restores ORDER BY id DESC LIMIT 1`).Scan(&id, &state)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	switch {
	case err != nil || state == store.RestoreRolledBack:
		// Never recorded, or rolled back: the workspace is as before the
		// restore (invariant 6, engineering standards section 2.1), and
		// the user's next Undo plans it again.
		t.Logf("restore %d, state %d (%v): the workspace is as before", id, state, err)
		e.wantTree(after, before)
		e.noTemps()
		return
	case state == store.RestoreFailed:
		res := e.plan(proto.RestorePlanParams{Kind: proto.RestoreKindResume, RestoreID: id})
		if end := e.apply(res.PlanID); end.State != proto.RestoreCommitted {
			t.Fatalf("the resume ended %+v", end)
		}
		t.Logf("restore %d failed: resumed", id)
	case state != store.RestoreCommitted:
		t.Fatalf("restore %d is in state %d after the start", id, state)
	}
	e.wantTree(before, after)
	e.noTemps()
}

// noTemps fails if a temporary file of a restore is left in the workspace.
func (e *env) noTemps() {
	e.t.Helper()
	var temps []string
	filepath.WalkDir(e.root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.Contains(d.Name(), ".rws-tmp-") {
			temps = append(temps, p)
		}
		return nil
	})
	if len(temps) != 0 {
		e.t.Errorf("temporary files left: %q", temps)
	}
}

// wantTree fails unless the workspace holds the files of want, and none
// of the files of other that want does not name.
func (e *env) wantTree(want, other map[string]string) {
	e.t.Helper()
	for p, c := range want {
		if got := e.read(p); !bytes.Equal(got, []byte(c)) {
			e.t.Fatalf("%s holds %q, want %q", p, got, c)
		}
	}
	for p := range other {
		if _, ok := want[p]; !ok && e.read(p) != nil {
			e.t.Fatalf("%s exists, want it absent", p)
		}
	}
}
