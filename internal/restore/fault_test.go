//go:build failpoint

// Fault tests of T1.4.3: a restore killed (SIGKILL) or failing at every
// restore failpoint ends, after daemon start (Recover) and, for a failed
// restore, the resume the user starts, in the state one uninterrupted run
// gives (invariant 6, docs/03-engineering-standards.md section 2.1). Run
// them with the build tag failpoint:
//
//	go test -tags failpoint ./internal/restore/

package restore

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/failpoint"
	"github.com/henryng15/rewindspace/internal/store"
)

// Workloads of the fault tests.
const (
	// wApply applies faultPlan.
	wApply = "apply"
	// wOne applies the first item of faultPlan alone: the one-item path.
	wOne = "one"
	// wFail applies faultPlan with the fourth syncfs failing, the second
	// of the second batch: the restore fails with a redo of that batch.
	wFail = "fail"
	// wRedo is wFail, then the resume the user starts: the redo.
	wRedo = "redo"
	// wStart is daemon start (Recover) after a crash of wApply at its
	// third restore.replace, in the second batch.
	wStart = "start"
	// wRecover is wStart with the first syncfs of the resume failing: the
	// restore is rolled back.
	wRecover = "recover"
)

// faultBatch is batchItems in the fault tests: faultPlan has four batches.
const faultBatch = 2

type fpCase struct {
	name     string
	workload string
	hits     []int
}

// restoreFailpoints is every restore failpoint, with the workloads that
// reach it and the hits a case stops at.
var restoreFailpoints = []fpCase{
	{"restore.begin", wApply, []int{1}},
	{"restore.temp", wApply, []int{1, 3}},
	{"restore.syncfs", wApply, []int{1, 2, 4, 7}},
	{"restore.replace", wApply, []int{1, 2, 4}},
	{"restore.batch-done", wApply, []int{1, 4}},
	{"restore.committed", wApply, []int{1}},
	{"restore.fsync", wOne, []int{1, 2}},
	{"restore.temp", wOne, []int{1}},
	{"restore.replace", wOne, []int{1}},
	{"restore.failed", wFail, []int{1}},
	{"restore.restart", wRedo, []int{1}},
	{"restore.temp", wRedo, []int{1}},
	{"restore.syncfs", wRedo, []int{1, 2}},
	{"restore.replace", wRedo, []int{1, 2}},
	{"restore.batch-done", wRedo, []int{1}},
	{"restore.syncfs", wStart, []int{1, 2}},
	{"restore.replace", wStart, []int{1}},
	{"restore.rollback", wRecover, []int{1}},
	{"restore.syncfs", wRecover, []int{2, 5}},
	{"restore.replace", wRecover, []int{1, 2}},
	{"restore.rolled-back", wRecover, []int{1}},
}

// faultSetup writes the workspace as it is before the restore.
func faultSetup(e *env) {
	e.disk("a", "old")
	e.disk("b", "old")
	e.disk("e", "new")
	e.disk("f", "mine")
	e.disk("g", "old")
	e.gitlink(".git/objects/ab/cd", "object") // T1.4.8 review, should-fix 3
}

// faultPlan is the plan of the workloads: a write, a delete, a new file in
// a new folder, a file that holds its target already, a conflict, another
// write, a new symlink and a Git object from its link (T1.4.8), so a
// resume and a rollback after a restart read Version.GitLink from the
// journal.
func faultPlan(e *env) Plan {
	old := State{Object: e.id("old")}
	link := e.target("a")
	link.Symlink = true
	return Plan{Items: []Item{
		{Path: "a", Target: e.target("new"), Expected: old},
		{Path: "b", Expected: old},
		{Path: "d/c", Target: e.target("new"), Expected: State{Absent: true}},
		{Path: "e", Target: e.target("new"), Expected: old},
		{Path: "f", Target: e.target("new"), Expected: old},
		{Path: "g", Target: e.target("new2"), Expected: old},
		{Path: "l", Target: link, Expected: State{Absent: true}},
		{Path: ".git/objects/ab/cd", Target: e.linkTarget(".git/objects/ab/cd"), Expected: State{Absent: true}},
	}}
}

var (
	faultBefore = map[string]string{"a": "old", "b": "old", "d/c": "-", "e": "new", "f": "mine", "g": "old", "l": "-",
		".git/objects/ab/cd": "-"}
	faultAfter = map[string]string{"a": "new", "b": "-", "d/c": "new", "e": "new", "f": "mine", "g": "new2", "l": "->a",
		".git/objects/ab/cd": "object"}
	oneAfter = map[string]string{"a": "new", "b": "old", "d/c": "-", "e": "new", "f": "mine", "g": "old", "l": "-",
		".git/objects/ab/cd": "-"}
)

// look is what is at rel: its content, "->target" for a symlink, "-" for
// nothing.
func (e *env) look(rel string) string {
	e.t.Helper()
	if to, err := os.Readlink(filepath.Join(e.root, rel)); err == nil {
		return "->" + to
	}
	return e.read(rel)
}

func (e *env) looks() map[string]string {
	m := map[string]string{}
	for p := range faultBefore {
		m[p] = e.look(p)
	}
	return m
}

func (e *env) close() {
	e.commit.Close()
	e.objs.Close()
	e.meta.Close()
}

// workload runs workload w on e; arm arms the failpoint of the case at the
// step where its hits count from.
func workload(e *env, w string, arm func()) error {
	a, j := e.journaled()
	ctx := context.Background()
	switch w {
	case wApply, wOne:
		plan := faultPlan(e)
		if w == wOne {
			plan.Items = plan.Items[:1]
		}
		arm()
		_, err := a.Apply(ctx, plan, PolicySkip)
		return err
	case wFail, wRedo:
		plan := faultPlan(e)
		undo := failSyncfsAt(4)
		if w == wFail {
			arm()
		}
		_, err := a.Apply(ctx, plan, PolicySkip)
		undo()
		if w == wFail {
			return err
		}
		if !errors.Is(err, unix.EIO) {
			return fmt.Errorf("apply: %v, want the syncfs error", err)
		}
		arm()
		_, err = a.Resume(ctx, j.id, PolicySkip)
		return err
	case wStart, wRecover:
		if w == wRecover {
			defer failSyncfsAt(1)()
		}
		arm()
		got, err := a.Recover(ctx)
		if err == nil && len(got) == 1 && got[0].Err != nil {
			err = got[0].Err
		}
		return err
	}
	return fmt.Errorf("unknown workload %q", w)
}

const childEnv = "RWS_RESTORE_FAULT_CHILD"

// TestRestoreFaultChild is the helper process of the crash tests: it runs
// the workload childEnv names with its failpoint armed to crash, and
// prints "done" or "error" if it was not killed.
func TestRestoreFaultChild(t *testing.T) {
	v := os.Getenv(childEnv)
	if v == "" {
		t.Skip("helper process for the crash tests")
	}
	f := strings.Split(v, "\n")
	hit, err := strconv.Atoi(f[4])
	if err != nil {
		t.Fatal(err)
	}
	batchItems = faultBatch
	e := openEnv(t, f[1], f[2])
	err = workload(e, f[0], func() {
		if err := failpoint.Set(f[3], failpoint.Crash, hit); err != nil {
			t.Fatal(err)
		}
	})
	if err != nil {
		fmt.Println("error", err)
		return
	}
	fmt.Println("done")
}

// child runs workload w on the workspace root and store dir in a child
// process, with failpoint name armed to kill it on its hit-th call, and
// returns its last line: "" when it was killed. Unless finish, it must be
// killed.
func child(t *testing.T, w, root, dir, name string, hit int, finish bool) string {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestRestoreFaultChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), childEnv+"="+strings.Join([]string{w, root, dir, name, strconv.Itoa(hit)}, "\n"))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var last string
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if l := sc.Text(); l == "done" || strings.HasPrefix(l, "error") {
			last = l
		}
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		ws, ok := ee.Sys().(syscall.WaitStatus)
		if ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL {
			return ""
		}
	}
	if !finish || err != nil || last != "done" {
		t.Fatalf("child %s with %s at hit %d: %v, last line %q, output %s %s", w, name, hit, err, last, out, stderr.String())
	}
	return last
}

// prepare makes a workspace and a store for workload w and returns their
// directories, closed: for wStart and wRecover, a child killed in wApply
// at its third restore.replace left them.
func prepare(t *testing.T, w string) (root, dir string) {
	t.Helper()
	root, dir = t.TempDir(), t.TempDir()
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	e := openEnv(t, root, dir)
	e.must(e.meta.SetWorkspace(context.Background(), root, false))
	faultSetup(e)
	faultPlan(e)
	e.id("mine")
	e.close()
	if w == wStart || w == wRecover {
		child(t, wApply, root, dir, "restore.replace", 3, false)
	}
	return root, dir
}

// finish is what follows the fault: daemon start, then, for a failed
// restore, the resume the user starts. It checks invariant 6: the
// workspace ends as after one uninterrupted run, or as before the restore
// when it never began or was rolled back. A failed restore is not resumed
// at daemon start.
func finish(t *testing.T, e *env, w string) {
	t.Helper()
	ctx := context.Background()
	a, j := e.journaled()
	before := e.looks()
	got := e.recover(a)
	rec, err := j.Load(ctx, 1)
	want := faultAfter
	if w == wOne {
		want = oneAfter
	}
	switch {
	case errors.Is(err, store.ErrNoRestore):
		want = faultBefore
	case err != nil:
		t.Fatal(err)
	case rec.State == store.RestoreFailed:
		if now := e.looks(); fmt.Sprint(now) != fmt.Sprint(before) {
			t.Fatalf("a failed restore changed at daemon start: %v, was %v", now, before)
		}
		if _, err := a.Resume(ctx, 1, PolicySkip); err != nil {
			t.Fatalf("resume: %v", err)
		}
	case rec.State == store.RestoreRolledBack:
		want = faultBefore
	case rec.State != store.RestoreCommitted:
		t.Fatalf("state %v after daemon start: %+v", rec.State, got)
	}
	if now := e.looks(); fmt.Sprint(now) != fmt.Sprint(want) {
		t.Errorf("workspace %v, want %v (daemon start %+v)", now, want, got)
	}
	if ids, err := j.Unfinished(ctx); err != nil || len(ids) != 0 {
		t.Errorf("unfinished restores %v, %v", ids, err)
	}
	e.noTemps()
}

// T1.4.3: invariant 6 after a SIGKILL at every restore failpoint.
func TestRestoreCrashAtEveryFailpoint(t *testing.T) {
	setBatch(t, faultBatch)
	for _, fp := range restoreFailpoints {
		for _, hit := range fp.hits {
			t.Run(fmt.Sprintf("%s/%s/%d", fp.workload, fp.name, hit), func(t *testing.T) {
				root, dir := prepare(t, fp.workload)
				child(t, fp.workload, root, dir, fp.name, hit, false)
				finish(t, openEnv(t, root, dir), fp.workload)
			})
		}
	}
}

// T1.4.3: invariant 6 when the step at every restore failpoint fails as
// its system call would, in the process.
func TestRestoreErrorAtEveryFailpoint(t *testing.T) {
	setBatch(t, faultBatch)
	t.Cleanup(failpoint.Reset)
	for _, fp := range restoreFailpoints {
		for _, hit := range fp.hits {
			t.Run(fmt.Sprintf("%s/%s/%d", fp.workload, fp.name, hit), func(t *testing.T) {
				root, dir := prepare(t, fp.workload)
				e := openEnv(t, root, dir)
				err := workload(e, fp.workload, func() {
					if err := failpoint.Set(fp.name, failpoint.Error, hit); err != nil {
						t.Fatal(err)
					}
				})
				hits := failpoint.Hits()[fp.name]
				failpoint.Reset()
				if hits < hit || !errors.Is(err, failpoint.ErrInjected) {
					t.Fatalf("%s called %d times, want %d; workload error %v", fp.name, hits, hit, err)
				}
				finish(t, e, fp.workload)
			})
		}
	}
}

// Every restore failpoint the code calls is in the table, and every one in
// the table is reached by its workload.
func TestRestoreFailpointTableIsComplete(t *testing.T) {
	setBatch(t, faultBatch)
	t.Cleanup(failpoint.Reset)
	reached := map[string]bool{}
	for _, w := range []string{wApply, wOne, wFail, wRedo, wStart, wRecover} {
		root, dir := prepare(t, w)
		e := openEnv(t, root, dir)
		err := workload(e, w, failpoint.Reset)
		if w == wFail && errors.Is(err, unix.EIO) {
			err = nil
		}
		if w == wRecover && errors.Is(err, unix.EIO) {
			err = nil
		}
		if err != nil {
			t.Fatalf("workload %s without a fault: %v", w, err)
		}
		for name := range failpoint.Hits() {
			reached[name] = true
		}
		for _, fp := range restoreFailpoints {
			if fp.workload == w && failpoint.Hits()[fp.name] < slices.Max(fp.hits) {
				t.Errorf("workload %s calls %s %d times, the table stops at hit %d", w, fp.name, failpoint.Hits()[fp.name], slices.Max(fp.hits))
			}
		}
	}
	for name := range reached {
		if strings.HasPrefix(name, "restore.") && !slices.ContainsFunc(restoreFailpoints, func(fp fpCase) bool { return fp.name == name }) {
			t.Errorf("failpoint %s is not in the table", name)
		}
	}
}

// T1.4.3: at the syncfs error failpoint the restore fails, and the resume
// rewrites from the store the items of the batch that were renamed.
func TestRestoreSyncfsErrorFailpointRedoesTheBatch(t *testing.T) {
	setBatch(t, faultBatch)
	t.Cleanup(failpoint.Reset)
	root, dir := prepare(t, wApply)
	e := openEnv(t, root, dir)
	if err := workload(e, wApply, func() { e.must(failpoint.Set("restore.syncfs", failpoint.Error, 4)) }); !errors.Is(err, failpoint.ErrInjected) {
		t.Fatalf("apply: %v", err)
	}
	failpoint.Reset()
	a, j := e.journaled()
	if rec := e.load(j, 1); rec.State != store.RestoreFailed || rec.Redo != 2 {
		t.Fatalf("record %+v", rec)
	}
	c, ea := e.inode("d/c"), e.inode("a")
	res, err := a.Resume(context.Background(), 1, PolicySkip)
	e.must(err)
	if o := outcomes(res); o["d/c"] != "applied" || o["e"] != "applied" || e.inode("d/c") == c || e.inode("a") != ea {
		t.Errorf("outcomes %v; d/c rewritten %v, a rewritten %v", o, e.inode("d/c") != c, e.inode("a") != ea)
	}
	if fmt.Sprint(e.looks()) != fmt.Sprint(faultAfter) {
		t.Errorf("workspace %v", e.looks())
	}
}

// T1.4.3: a daemon kill during the redo leads to a second full redo at the
// next resume: the item the killed redo had rewritten already is written
// again too.
func TestRestoreKillDuringRedo(t *testing.T) {
	setBatch(t, faultBatch)
	root, dir := prepare(t, wRedo)
	child(t, wRedo, root, dir, "restore.replace", 2, false)
	e := openEnv(t, root, dir)
	a, j := e.journaled()
	if rec := e.load(j, 1); rec.State != store.RestoreApplying || rec.Redo != 2 {
		t.Fatalf("record %+v", rec)
	}
	c, ee := e.inode("d/c"), e.inode("e")
	got := e.recover(a)
	if len(got) != 1 || got[0].State != store.RestoreCommitted {
		t.Fatalf("recovered %+v", got)
	}
	if o := outcomes(got[0].Results); o["d/c"] != "applied" || o["e"] != "applied" || e.inode("d/c") == c || e.inode("e") == ee {
		t.Errorf("outcomes %v; d/c rewritten %v, e rewritten %v", o, e.inode("d/c") != c, e.inode("e") != ee)
	}
	if fmt.Sprint(e.looks()) != fmt.Sprint(faultAfter) {
		t.Errorf("workspace %v", e.looks())
	}
	e.noTemps()
}

// Invariant 6: daemon starts killed again and again during the resume
// still end as one uninterrupted run.
func TestRestoreRepeatedCrashes(t *testing.T) {
	setBatch(t, faultBatch)
	root, dir := prepare(t, wStart)
	for _, fp := range []struct {
		name string
		hit  int
	}{{"restore.replace", 1}, {"restore.syncfs", 2}, {"restore.replace", 1}, {"restore.temp", 2}} {
		child(t, wStart, root, dir, fp.name, fp.hit, true)
	}
	finish(t, openEnv(t, root, dir), wStart)
}
