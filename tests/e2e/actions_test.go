package e2e

// Scenarios of phase 1 section 8.2 about actions and their undo: S-01 to
// S-06, S-10 and S-16 (T1.8.1).

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/restore"
)

// waitRisky waits for the first action.risky that match accepts.
func (e *env) waitRisky(match func(proto.ActionRiskyParams) bool) (note, proto.ActionRiskyParams) {
	e.t.Helper()
	var p proto.ActionRiskyParams
	n := e.c.waitNote(e.t, waitLong, proto.NotifyActionRisky, func(b json.RawMessage) bool {
		var q proto.ActionRiskyParams
		if json.Unmarshal(b, &q) != nil || q.WorkspaceID != e.id || !match(q) {
			return false
		}
		p = q
		return true
	})
	return n, p
}

// riskyActionID is the action a risky notification names: its own id, or
// for an action notified while open, the id of its update.
func (e *env) riskyActionID(p proto.ActionRiskyParams) int64 {
	e.t.Helper()
	if p.ActionID != 0 {
		return p.ActionID
	}
	_, u := e.waitRisky(func(q proto.ActionRiskyParams) bool { return q.Update && q.StartedSeq == p.StartedSeq })
	return u.ActionID
}

// actionFiles returns the paths of action id by change.
func (e *env) actionFiles(id int64) map[string][]string {
	e.t.Helper()
	out := map[string][]string{}
	for _, f := range e.action(id).Files {
		out[f.Change] = append(out[f.Change], f.Path)
	}
	return out
}

// wantFiles fails unless every file of names holds want(i).
func (e *env) wantFiles(names []string, want func(i int) []byte) {
	e.t.Helper()
	for i, n := range names {
		if got := e.read(n); !bytes.Equal(got, want(i)) {
			e.t.Fatalf("%s holds %q, want %q", n, short(got), short(want(i)))
		}
	}
}

// short cuts b for a message.
func short(b []byte) []byte {
	if len(b) > 60 {
		return append(b[:60:60], "..."...)
	}
	return b
}

// names returns n file names made by f.
func names(n int, f string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf(f, i)
	}
	return out
}

// S-01: an untracked data/ of 300 files and dist/ deleted by
// "rm -rf dist/ data/" in a VS Code terminal: the risky notification comes
// within 3 s, and the undo restores all 300 files byte for byte. The
// terminal command reaches the daemon as the extension sends it.
func TestS01RiskyDeleteUndo(t *testing.T) {
	e := newEnv(t, opts{})
	data, dist := names(300, "data/f%03d.csv"), names(5, "dist/b%d.js")
	for i, n := range data {
		e.write(n, content("data", i))
	}
	for i, n := range dist {
		e.write(n, content("dist", i))
	}
	e.settle()
	if n := e.c.notesOf(proto.NotifyActionRisky); len(n) != 0 {
		t.Fatalf("creating the files was notified as risky: %+v", n)
	}

	ended := e.command("s01.1", "rm -rf dist/ data/", func() { e.run("rm", "-rf", "dist/", "data/") })
	n, p := e.waitRisky(func(p proto.ActionRiskyParams) bool { return p.Label == "rm -rf dist/ data/" })
	if late := n.at.Sub(ended); late > 3*time.Second {
		t.Errorf("risky notification %v after the command ended, want within 3 s", late)
	}
	if p.Kind != "terminal_command" || p.Change != proto.RiskyDeleted || p.Files != 305 || p.Restorable != 305 || p.Paused {
		t.Fatalf("action.risky = %+v", p)
	}
	_, end, _ := e.undo(e.riskyActionID(p))
	if len(end.Skipped) != 0 {
		t.Errorf("undo skipped %+v", end.Skipped)
	}
	e.wantFiles(data, func(i int) []byte { return content("data", i) })
	e.wantFiles(dist, func(i int) []byte { return content("dist", i) })
}

// gitRepo makes a Git repository of the files with one commit.
func (e *env) gitRepo(files []string, tag string) {
	e.t.Helper()
	for i, n := range files {
		e.write(n, content(tag, i))
	}
	e.run("git", "init", "-q", "-b", "main")
	// A commit may start a detached git maintenance run, whose lock
	// files would change .git/ behind the test's back.
	e.run("git", "config", "maintenance.auto", "false")
	e.run("git", "config", "gc.auto", "0")
	e.run("git", "add", ".")
	e.run("git", "commit", "-q", "-m", "first")
}

// porcelain returns the paths `git status --porcelain` lists as modified
// in the worktree, sorted.
func (e *env) porcelain() []string {
	e.t.Helper()
	var out []string
	for _, l := range strings.Split(strings.TrimRight(e.run("git", "status", "--porcelain"), "\n"), "\n") {
		if strings.HasPrefix(l, " M ") {
			out = append(out, l[3:])
		}
	}
	sort.Strings(out)
	return out
}

// S-02: uncommitted edits to 12 tracked files, then git reset --hard: a
// git_op action, whose undo restores the 12 edits.
func TestS02GitResetHard(t *testing.T) {
	lookPath(t, "git")
	e := newEnv(t, opts{})
	files := names(12, "src/m%02d.go")
	e.gitRepo(files, "orig")
	for i, n := range files {
		e.write(n, content("edit", i))
	}
	e.settle()
	e.run("git", "reset", "--hard", "-q")
	e.wantFiles(files, func(i int) []byte { return content("orig", i) })

	a := e.waitAction("the git_op of the reset", func(a proto.TimelineAction) bool { return a.Kind == "git_op" })
	if !strings.HasPrefix(a.Label, "reset: moving to HEAD") {
		t.Errorf("git_op label %q", a.Label)
	}
	got := e.actionFiles(a.ActionID)
	if mod := slices.DeleteFunc(slices.Clone(got["modified"]), func(p string) bool { return strings.HasPrefix(p, ".git/") }); !slices.Equal(mod, files) {
		t.Fatalf("the git_op modified %q, want %q (files %v)", mod, files, got)
	}
	e.undo(a.ActionID)
	e.wantFiles(files, func(i int) []byte { return content("edit", i) })
	if got := e.porcelain(); !slices.Equal(got, files) {
		t.Errorf("git status lists %q as modified, want %q", got, files)
	}
}

// S-03: git checkout . with 5 modified files. Section 5.6 groups a Git
// run that moves no ref by the other sources, so outside VS Code it is an
// external_burst (owner decision of 2026-12-28 in the T1.8.1 row);
// its undo restores the 5 edits.
func TestS03GitCheckoutDot(t *testing.T) {
	lookPath(t, "git")
	e := newEnv(t, opts{})
	files := names(5, "lib/f%d.py")
	e.gitRepo(append(slices.Clone(files), "README"), "orig")
	for i, n := range files {
		e.write(n, content("edit", i))
	}
	e.settle()
	e.run("git", "checkout", ".")
	e.wantFiles(files, func(i int) []byte { return content("orig", i) })

	a := e.waitAction("the action of the checkout", func(a proto.TimelineAction) bool {
		return slices.Contains(e.actionFiles(a.ActionID)["modified"], "lib/f0.py")
	})
	if a.Kind != "external_burst" {
		t.Errorf("git checkout . is a %s action, want external_burst", a.Kind)
	}
	got := e.actionFiles(a.ActionID)
	if mod := slices.DeleteFunc(slices.Clone(got["modified"]), func(p string) bool { return strings.HasPrefix(p, ".git/") }); !slices.Equal(mod, files) {
		t.Fatalf("the action modified %q, want %q (files %v)", mod, files, got)
	}
	e.undo(a.ActionID)
	e.wantFiles(files, func(i int) []byte { return content("edit", i) })
	if got := e.porcelain(); !slices.Equal(got, files) {
		t.Errorf("git status lists %q as modified, want %q", got, files)
	}
}

// S-04: sed -i 's/foo/bar/g' across 50 files from a terminal outside VS
// Code: one external_burst action of 50 files, whose undo restores them.
func TestS04SedBurst(t *testing.T) {
	lookPath(t, "sed")
	e := newEnv(t, opts{})
	files := names(50, "doc/p%02d.txt")
	foo := func(i int) []byte { return []byte(fmt.Sprintf("line %d: foo and foo\nfoo again\n", i)) }
	for i, n := range files {
		e.write(n, foo(i))
	}
	e.settle()
	inPlace := []string{"-i"}
	if runtime.GOOS == "darwin" {
		inPlace = []string{"-i", ""} // BSD sed takes the backup suffix
	}
	e.run("sed", append(append(inPlace, "s/foo/bar/g"), files...)...)
	e.wantFiles(files, func(i int) []byte { return bytes.ReplaceAll(foo(i), []byte("foo"), []byte("bar")) })

	a := e.waitAction("the burst of sed", func(a proto.TimelineAction) bool { return a.Modified > 0 })
	if a.Kind != "external_burst" || a.Files != 50 || a.Modified != 50 || a.Created != 0 || a.Deleted != 0 {
		t.Fatalf("sed made %+v, want one external_burst of 50 modified files", a)
	}
	if got := e.actionFiles(a.ActionID)["modified"]; !slices.Equal(got, files) {
		t.Fatalf("the burst modified %q", got)
	}
	e.undo(a.ActionID)
	e.wantFiles(files, foo)
}

// S-05: a folder of 1,000 files renamed, then deleted: the rename stores
// no new object, and the undo of the delete restores the files under the
// new name.
func TestS05RenameThenDelete(t *testing.T) {
	e := newEnv(t, opts{})
	old := names(1000, "old/f%04d.txt")
	for i, n := range old {
		e.write(n, content("five", i))
	}
	e.settle()
	objects := e.queryInt(`SELECT count(*) FROM objects`)
	e.must(os.Rename(e.path("old"), e.path("new")))
	e.settle()
	if got := e.queryInt(`SELECT count(*) FROM objects`); got != objects {
		t.Errorf("the rename stored %d new objects", got-objects)
	}
	// Each new path's latest version holds the object of its old path.
	same := e.queryInt(`SELECT count(*) FROM paths np JOIN paths op ON op.rel_path = 'old/' || substr(np.rel_path, 5)
		WHERE np.rel_path GLOB 'new/*'
		AND (SELECT object_id FROM versions WHERE path_id = np.id ORDER BY seq DESC LIMIT 1) =
		    (SELECT object_id FROM versions WHERE path_id = op.id AND kind = 0 ORDER BY seq DESC LIMIT 1)`)
	if same != 1000 {
		t.Errorf("%d of 1000 renamed files hold their old object", same)
	}

	e.run("rm", "-rf", "new")
	a := e.waitAction("the delete", func(a proto.TimelineAction) bool { return a.Deleted > 0 })
	if a.Deleted != 1000 {
		t.Fatalf("the delete is %+v, want 1000 deleted files", a)
	}
	e.undo(a.ActionID)
	e.wantFiles(names(1000, "new/f%04d.txt"), func(i int) []byte { return content("five", i) })
	if _, err := os.Stat(e.path("old")); !os.IsNotExist(err) {
		t.Errorf("the undo made old/ again: %v", err)
	}
}

// S-06: editor saves and a terminal command that touch different files at
// the same time: each saved file is an editor_session of its own and the
// command's files are its terminal_command. The pause writes the open
// sessions, which would otherwise close 5 minutes after their last save.
func TestS06EditorAndTerminalSplit(t *testing.T) {
	e := newEnv(t, opts{})
	edited := []string{"src/a.ts", "src/b.ts"}
	built := names(4, "out/o%d.js")
	for i, n := range edited {
		e.write(n, content("v0", i))
	}
	e.settle()

	e.command("s06.1", "npm run build", func() {
		for i := range built {
			e.write(built[i], content("build", i))
			if i < len(edited) {
				e.write(edited[i], content("v1", i))
				save := proto.EditorSaveEvent{AtMS: time.Now().UnixMilli(), Path: edited[i]}
				e.call(proto.MethodEventsIngest, proto.EventsIngestParams{Root: e.root, Saves: []proto.EditorSaveEvent{save}}, nil)
			}
		}
	})
	e.barrier()
	var paused proto.WorkspacePauseResult
	e.call(proto.MethodWorkspacePause, proto.WorkspacePauseParams{WorkspaceID: e.id}, &paused)

	byKind := map[string][][]string{}
	for _, a := range e.timeline() {
		if a.ActionID <= e.after {
			continue // the files made before
		}
		var paths []string
		for _, f := range e.action(a.ActionID).Files {
			paths = append(paths, f.Path)
		}
		byKind[a.Kind] = append(byKind[a.Kind], paths)
	}
	want := map[string][][]string{
		"terminal_command": {built},
		"editor_session":   {{edited[1]}, {edited[0]}},
	}
	if fmt.Sprint(byKind) != fmt.Sprint(want) {
		t.Fatalf("actions by kind %v, want %v", byKind, want)
	}
	var resumed proto.WorkspaceResumeResult
	e.call(proto.MethodWorkspaceResume, proto.WorkspaceResumeParams{WorkspaceID: e.id}, &resumed)
}

// S-10: the undo of an action after the user changed one of its files
// again: that file is a conflict and is skipped, the others are restored.
func TestS10UndoConflict(t *testing.T) {
	e := newEnv(t, opts{})
	files := []string{"a.txt", "b.txt", "c.txt"}
	for i, n := range files {
		e.write(n, content("v0", i))
	}
	e.settle()
	for i, n := range files {
		e.write(n, content("v1", i))
	}
	a := e.waitAction("the action that changed the files", func(a proto.TimelineAction) bool { return a.Modified == 3 })
	e.write("b.txt", []byte("the user's newer edit\n"))

	e.barrier()
	plan := e.plan(proto.RestorePlanParams{Kind: proto.RestoreKindActionUndo, ActionID: a.ActionID})
	end := e.apply(plan.PlanID)
	if end.State != proto.RestoreCommitted {
		t.Fatalf("undo ended %+v", end)
	}
	// b.txt is left alone as a conflict, found either by the plan or by
	// the apply.
	conflict := proto.RestorePath{Path: "b.txt", Reason: string(restore.Conflict)}
	if !slices.Contains(append(slices.Clone(end.Skipped), plan.NotRestorable...), conflict) ||
		len(end.Skipped)+len(plan.NotRestorable) != 1 {
		t.Errorf("skipped %+v, not restorable %+v; want only b.txt as a conflict", end.Skipped, plan.NotRestorable)
	}
	t.Logf("skipped %+v, not restorable %+v", end.Skipped, plan.NotRestorable)
	e.wantFiles([]string{"a.txt", "c.txt"}, func(i int) []byte { return content("v0", 2*i) })
	if got := string(e.read("b.txt")); got != "the user's newer edit\n" {
		t.Errorf("b.txt = %q, want the user's newer edit kept", got)
	}
}

// gitDirFiles returns the regular files under the workspace's .git/, by
// workspace-relative path, each with the SHA-256 of its content.
func (e *env) gitDirFiles() map[string][32]byte {
	e.t.Helper()
	files := map[string][32]byte{}
	err := filepath.WalkDir(e.path(".git"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(e.root, p)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = sha256.Sum256(data)
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return files
}

// S-16: rm -rf .git is risky, and its undo restores .git: git log and git
// status work.
func TestS16RmGitUndo(t *testing.T) {
	lookPath(t, "git")
	e := newEnv(t, opts{})
	files := names(4, "pkg/f%d.c")
	e.gitRepo(files, "one")
	e.write("pkg/f0.c", []byte("second\n"))
	e.run("git", "commit", "-q", "-am", "second")
	e.settle()
	e.waitStatus("protected, Git objects linked", func(st proto.WorkspaceStatusResult) bool {
		return st.State == proto.StateProtected && !hasCause(st, "git_objects_unprotected")
	})
	log := e.run("git", "log", "--format=%H %s")
	before := e.gitDirFiles()

	e.run("rm", "-rf", ".git")
	_, p := e.waitRisky(func(p proto.ActionRiskyParams) bool { return p.Change == proto.RiskyDeleted })
	risky := e.riskyActionID(p)
	gitFiles := e.queryInt(`SELECT count(*) FROM paths WHERE rel_path GLOB '.git/*'`)
	// Review of T1.4.8, blocking 1: the deletes of one rm -rf .git are one
	// action (section 5.6, Git op detector: a run of ref deletes alone is
	// not a git_op), so the undo of the risky action alone restores .git.
	after := e.after
	e.settle()
	var gitActions []string
	for _, a := range e.timeline() {
		if a.ActionID > after && slices.ContainsFunc(e.actionFiles(a.ActionID)["deleted"], func(f string) bool {
			return strings.HasPrefix(f, ".git/")
		}) {
			gitActions = append(gitActions, fmt.Sprintf("action %d (%s) deleted %v", a.ActionID, a.Kind, e.actionFiles(a.ActionID)["deleted"]))
		}
	}
	if len(gitActions) != 1 {
		t.Errorf("rm -rf .git went to %d actions (risky: %d), want one: %s", len(gitActions), risky, strings.Join(gitActions, "; "))
	}
	plan, end, _ := e.undo(risky)
	if len(plan.NotRestorable) != 0 || len(end.Skipped) != 0 {
		t.Errorf("undo: not restorable %+v, skipped %+v", plan.NotRestorable, end.Skipped)
	}
	if got := e.gitDirFiles(); !maps.Equal(got, before) {
		var diff []string
		for f, sum := range before {
			if got[f] != sum {
				diff = append(diff, f)
			}
		}
		for f := range got {
			if _, ok := before[f]; !ok {
				diff = append(diff, "+"+f)
			}
		}
		slices.Sort(diff)
		t.Errorf("files under .git/ after the undo differ from before the rm (missing or changed, + for new): %v", diff)
	}
	objects := 0
	filepath.WalkDir(e.path(".git/objects"), func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			objects++
		}
		return nil
	})
	if objects == 0 {
		t.Fatalf("the undo of rm -rf .git restored %d of %d items, but no file under .git/objects (the store knows %d paths under .git/)", end.Done, end.Total, gitFiles)
	}
	if got := e.run("git", "log", "--format=%H %s"); got != log {
		t.Errorf("git log after the undo:\n%s\nwant:\n%s", got, log)
	}
	if st := e.run("git", "status", "--porcelain"); st != "" {
		t.Errorf("git status after the undo: %q, want clean", st)
	}
	e.run("git", "fsck", "--no-progress")
}
