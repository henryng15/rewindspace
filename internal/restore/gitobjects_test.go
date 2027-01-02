package restore

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/store"
)

// T1.4.8: restore of Git object files from the links of gitlinks/ (spec
// 1.5, section 5.7.5 "Git objects").

// gitlink puts content in gitlinks/rel, as the linker keeps an object
// file, read-only as Git writes it.
func (e *env) gitlink(rel, content string) {
	e.t.Helper()
	full := filepath.Join(e.dir, "gitlinks", rel)
	e.must(os.MkdirAll(filepath.Dir(full), 0o700))
	e.must(os.WriteFile(full, []byte(content), 0o444))
	e.must(os.Chmod(full, 0o444))
}

// gitlinked gives the planner and the applier the gitlinks folder of e.
func (e *env) gitlinked(a *Applier) {
	e.p.GitLinks = filepath.Join(e.dir, "gitlinks")
	if a != nil {
		a.GitLinks = e.p.GitLinks
	}
}

// linkTarget is the target that writes the Git object linked at rel.
func (e *env) linkTarget(rel string) *Version {
	e.t.Helper()
	full := filepath.Join(e.dir, "gitlinks", rel)
	b, err := os.ReadFile(full)
	e.must(err)
	var st unix.Stat_t
	e.must(unix.Lstat(full, &st))
	return &Version{GitLink: true, Object: e.id(string(b)), Size: st.Size, Mode: int64(st.Mode), MtimeNS: st.Mtim.Nano()}
}

func (e *env) linkInode(rel string) uint64 {
	e.t.Helper()
	var st unix.Stat_t
	e.must(unix.Lstat(filepath.Join(e.dir, "gitlinks", rel), &st))
	return st.Ino
}

// rmGit is a repository whose .git/ was deleted: HEAD had a version, and
// gitlinks/ holds its objects, Git and apply temporary files, and an
// object of a submodule Git directory.
func rmGit(e *env) (rm int64) {
	e.file(".git/HEAD", "ref: refs/heads/main\n")
	e.gitlink(".git/objects/ab/cdef", "loose")
	e.gitlink(".git/objects/pack/pack-1.pack", "pack one")
	e.gitlink(".git/objects/pack/pack-2.pack", "pack two")
	e.gitlink(".git/objects/ab/tmp_obj_1", "temporary")
	e.gitlink(".git/objects/pack/.pack-1.pack.rws-tmp-3", "pack one")
	e.gitlink(".git/modules/sub/objects/cd/ef", "submodule")
	return e.gone(".git/HEAD")
}

// gitItems are the Git object items of p, by path.
func gitItems(p Plan) map[string]Item {
	m := map[string]Item{}
	for _, it := range p.Items {
		if it.Target != nil && it.Target.GitLink {
			m[it.Path] = it
		}
	}
	return m
}

// A plan that writes a file of a Git directory adds every linked object of
// that directory missing from the workspace, from its link: not an object
// that exists, not a temporary name, not the objects
// of another Git directory.
func TestPlanAddsMissingGitObjects(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.gitlinked(nil)
	rm := rmGit(e)
	e.disk(".git/objects/pack/pack-2.pack", "pack two")

	p, err := e.p.UndoAction(ctx, []int64{rm}, nil)
	e.must(err)
	got := gitItems(p)
	if want := []string{".git/objects/ab/cdef", ".git/objects/pack/pack-1.pack"}; !slices.Equal(slices.Sorted(maps.Keys(got)), want) {
		t.Fatalf("Git object items %v, want %v (not restorable %v)", slices.Sorted(maps.Keys(got)), want, p.NotRestorable)
	}
	it := got[".git/objects/ab/cdef"]
	var st unix.Stat_t
	e.must(unix.Lstat(filepath.Join(e.p.GitLinks, ".git/objects/ab/cdef"), &st))
	if it.Expected != (State{Absent: true}) || it.Target.Object != e.id("loose") || it.Target.Size != 5 ||
		it.Target.Mode != int64(st.Mode) || it.Target.MtimeNS != st.Mtim.Nano() {
		t.Errorf("item %+v, target %+v", it, it.Target)
	}
	if p.Files != 3 || p.Bytes != int64(len("ref: refs/heads/main\n")+len("loose")+len("pack one")) {
		t.Errorf("plan counts files %d, bytes %d; want the objects counted", p.Files, p.Bytes)
	}
	if !slices.IsSortedFunc(p.Items, func(x, y Item) int { return strings.Compare(x.Path, y.Path) }) {
		t.Errorf("items not by path: %v", p.Items)
	}
	wantEntries(t, "not restorable", p.NotRestorable)

	// A checkpoint plan that writes .git/HEAD adds them too.
	e.file(".git/HEAD", "ref: refs/heads/main\n")
	cp := e.checkpoint(true)
	e.gone(".git/HEAD")
	p, err = e.p.Checkpoint(ctx, cp, CheckpointOptions{})
	e.must(err)
	if n := len(gitItems(p)); n != 2 {
		t.Errorf("checkpoint plan: %d Git object items, want 2: %v", n, p.Items)
	}

	// A plan that writes no file of a Git directory adds none, nor does a
	// file plan, whose scope is one file.
	e.file("src/a.c", "one")
	edit := e.file("src/a.c", "two")
	e.disk("src/a.c", "two")
	p, err = e.p.UndoAction(ctx, []int64{edit}, nil)
	e.must(err)
	if n := len(gitItems(p)); n != 0 || len(p.Items) != 1 {
		t.Errorf("undo of a source edit: items %v", p.Items)
	}
	head := e.file(".git/HEAD", "ref: refs/heads/other\n")
	e.disk(".git/HEAD", "ref: refs/heads/main\n")
	p, err = e.p.File(ctx, head)
	e.must(err)
	if n := len(gitItems(p)); n != 0 {
		t.Errorf("file plan of .git/HEAD: %d Git object items", n)
	}
}

// The objects of a submodule Git directory come with a plan that writes a
// file of that directory, without those of the root.
func TestPlanAddsSubmoduleGitObjects(t *testing.T) {
	e := newEnv(t)
	e.gitlinked(nil)
	rmGit(e)
	e.file(".git/modules/sub/HEAD", "ref: refs/heads/main\n")
	rm := e.gone(".git/modules/sub/HEAD")
	p, err := e.p.UndoAction(context.Background(), []int64{rm}, nil)
	e.must(err)
	if got := slices.Sorted(maps.Keys(gitItems(p))); !slices.Equal(got, []string{".git/modules/sub/objects/cd/ef"}) {
		t.Errorf("Git object items %v, want the submodule's only", got)
	}
}

// Without links (Git objects unprotected) the objects folder is listed as
// not restorable.
func TestPlanGitObjectsUnprotected(t *testing.T) {
	e := newEnv(t)
	e.gitlinked(nil)
	e.p.GitObjectsUnprotected = true
	e.file(".git/HEAD", "ref: refs/heads/main\n")
	rm := e.gone(".git/HEAD")
	p, err := e.p.UndoAction(context.Background(), []int64{rm}, nil)
	e.must(err)
	e.wantTargets(p, nil, map[string]int64{".git/HEAD": p.Items[0].Target.ID})
	wantEntries(t, "not restorable", p.NotRestorable, Entry{".git/objects", GitObjectsUnprotected})
}

// The apply links each missing object from gitlinks/, keeping its mode,
// never writes an object file that exists, and Undo restore removes only
// the objects the restore added.
func TestApplyGitObjects(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, j := e.journaled()
	e.gitlinked(a)
	rm := rmGit(e)
	p, err := e.p.UndoAction(ctx, []int64{rm}, nil)
	e.must(err)
	if len(gitItems(p)) != 3 {
		t.Fatalf("Git object items %v", p.Items)
	}
	// Made after the plan: the same object, by Git, and another content
	// at an object path. The checkpoint captures neither (it stores no
	// Git object), as the daemon's.
	e.disk(".git/objects/ab/cdef", "loose")
	e.disk(".git/objects/pack/pack-2.pack", "not pack two")
	snap := a.Snapshots.(*storing)
	snap.fail = map[string]Reason{".git/objects/ab/cdef": Excluded, ".git/objects/pack/pack-2.pack": Excluded}
	ino, mtime := e.inode(".git/objects/ab/cdef"), mtimeOf(t, filepath.Join(e.root, ".git/objects/ab/cdef"))

	res, err := a.Apply(ctx, p, PolicySkip)
	e.must(err)
	wantOutcomes(t, outcomes(res), map[string]string{
		".git/HEAD": "applied", ".git/objects/ab/cdef": "done", ".git/objects/pack/pack-1.pack": "applied",
		".git/objects/pack/pack-2.pack": "skipped conflict",
	})
	if e.inode(".git/objects/ab/cdef") != ino || mtimeOf(t, filepath.Join(e.root, ".git/objects/ab/cdef")) != mtime {
		t.Errorf("an object file that existed was written")
	}
	if got := e.read(".git/objects/pack/pack-2.pack"); got != "not pack two" {
		t.Errorf("pack-2.pack = %q, want it left", got)
	}
	if e.inode(".git/objects/pack/pack-1.pack") != e.linkInode(".git/objects/pack/pack-1.pack") {
		t.Errorf("pack-1.pack is not a hard link of its link")
	}
	if fi, err := os.Lstat(filepath.Join(e.root, ".git/objects/pack/pack-1.pack")); err != nil || fi.Mode().Perm() != 0o444 {
		t.Errorf("pack-1.pack: %v, %v; want mode 0444", fi, err)
	}
	e.noTemps()

	undo, err := e.p.UndoRestore(ctx, j.id)
	e.must(err)
	if got := e.targets(undo); len(got) != 2 || got[".git/HEAD"] != 0 || got[".git/objects/pack/pack-1.pack"] != 0 {
		t.Errorf("undo targets %v, want the deletes of HEAD and pack-1.pack (not restorable %v)", got, undo.NotRestorable)
	}
	wantEntries(t, "undo not restorable", undo.NotRestorable)
	snap.fail[".git/objects/pack/pack-1.pack"] = Excluded
	_, err = a.Apply(ctx, undo, PolicySkip)
	e.must(err)
	for rel, want := range map[string]string{
		".git/HEAD": "-", ".git/objects/pack/pack-1.pack": "-", ".git/objects/ab/cdef": "loose",
		".git/objects/pack/pack-2.pack": "not pack two",
	} {
		if got := e.read(rel); got != want {
			t.Errorf("after the undo, %s = %q, want %q", rel, got, want)
		}
	}
	if e.inode(".git/objects/ab/cdef") != ino {
		t.Errorf("the undo touched an object the restore did not add")
	}
	if _, err := os.Stat(filepath.Join(e.p.GitLinks, ".git/objects/pack/pack-1.pack")); err != nil {
		t.Errorf("the link is gone: %v", err)
	}
}

// When the hard link fails the object is copied, with its mode; a link
// gone since the plan skips the object as corrupt.
func TestApplyGitObjectCopyAndGoneLink(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, _ := e.journaled()
	e.gitlinked(a)
	rm := rmGit(e)
	p, err := e.p.UndoAction(ctx, []int64{rm}, nil)
	e.must(err)
	old := link
	t.Cleanup(func() { link = old })
	link = func(int, int, string, int, string) error { return unix.EXDEV }
	e.must(os.Remove(filepath.Join(e.p.GitLinks, ".git/objects/pack/pack-2.pack")))

	res, err := a.Apply(ctx, p, PolicySkip)
	e.must(err)
	wantOutcomes(t, outcomes(res), map[string]string{
		".git/HEAD": "applied", ".git/objects/ab/cdef": "applied", ".git/objects/pack/pack-1.pack": "applied",
		".git/objects/pack/pack-2.pack": "skipped corrupt",
	})
	if got := e.read(".git/objects/pack/pack-1.pack"); got != "pack one" {
		t.Errorf("pack-1.pack = %q", got)
	}
	if e.inode(".git/objects/pack/pack-1.pack") == e.linkInode(".git/objects/pack/pack-1.pack") {
		t.Errorf("pack-1.pack is a hard link, want a copy")
	}
	if fi, err := os.Lstat(filepath.Join(e.root, ".git/objects/pack/pack-1.pack")); err != nil || fi.Mode().Perm() != 0o444 {
		t.Errorf("pack-1.pack: %v, %v; want mode 0444", fi, err)
	}
	e.noTemps()
}

func mtimeOf(t *testing.T, p string) int64 {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		t.Fatal(err)
	}
	return st.Mtim.Nano()
}

// Review of T1.4.8, should-fix 1: a link moved to gitlinks/.gone (its file
// had another name outside gitlinks/, as after a local clone, when a
// release pass ran) is not released, so it is offered under its path when
// that path has no main link: the newest of several, by mtime.
func TestPlanOffersGoneLinks(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, _ := e.journaled()
	e.gitlinked(a)
	e.file(".git/HEAD", "ref: refs/heads/main\n")
	rm := e.gone(".git/HEAD")
	e.gitlink(".gone/.git/objects/pack/pack-1.pack~11", "pack one")
	e.gitlink(".gone/.git/objects/ab/cdef~12", "old")
	e.gitlink(".gone/.git/objects/ab/cdef~13", "new")
	older := time.Now().Add(-time.Hour)
	e.must(os.Chtimes(filepath.Join(e.p.GitLinks, ".gone/.git/objects/ab/cdef~12"), older, older))
	e.gitlink(".git/objects/cd/ef", "main")
	e.gitlink(".gone/.git/objects/cd/ef~14", "other")

	p, err := e.p.UndoAction(ctx, []int64{rm}, nil)
	e.must(err)
	got := gitItems(p)
	for rel, want := range map[string]string{
		".git/objects/pack/pack-1.pack": "pack one", ".git/objects/ab/cdef": "new", ".git/objects/cd/ef": "main",
	} {
		if it, ok := got[rel]; !ok || it.Target.Object != e.id(want) {
			t.Errorf("%s: item %+v, want the link of %q (items %v)", rel, got[rel].Target, want, p.Items)
		}
	}
	if len(got) != 3 {
		t.Errorf("Git object items %v, want 3", slices.Sorted(maps.Keys(got)))
	}
	res, err := a.Apply(ctx, p, PolicySkip)
	e.must(err)
	for _, r := range res {
		if r.Outcome != Applied {
			t.Errorf("%s: %s %s", r.Path, r.Outcome, r.Reason)
		}
	}
	if e.inode(".git/objects/pack/pack-1.pack") != e.linkInode(".gone/.git/objects/pack/pack-1.pack~11") {
		t.Errorf("pack-1.pack is not a hard link of its link in .gone")
	}
	if got := e.read(".git/objects/ab/cdef"); got != "new" {
		t.Errorf("ab/cdef = %q, want the newest link's", got)
	}
	e.noTemps()
}

// Review of T1.4.8, should-fix 3: the resume of a batch with a Git object
// item, written again in full after a syncfs error, renames a new link of
// the same file onto it, which rename(2) does not do: the temporary name
// is removed anyway, and the object stays the link's file.
func TestResumeRedoesAGitObjectItem(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, j := e.journaled()
	e.gitlinked(a)
	e.gitlink(".git/objects/ab/cd", "object")
	items := []Item{
		{Path: ".git/objects/ab/cd", Target: e.linkTarget(".git/objects/ab/cd"), Expected: State{Absent: true}},
		e.write("a", "old", "new"),
	}
	after := 2 // the first syncfs after the renames
	if noSyncfs {
		after = 3 // each sync point calls it for both folders
	}
	undo := failSyncfsAt(after)
	_, err := a.Apply(ctx, Plan{Items: items}, PolicySkip)
	undo()
	var be *BatchError
	if !errors.As(err, &be) || !be.Redo || be.Start != 0 {
		t.Fatalf("apply: %v, want a redo of the first batch", err)
	}
	if e.inode(".git/objects/ab/cd") != e.linkInode(".git/objects/ab/cd") {
		t.Fatalf("the object is not the link's file before the resume")
	}
	res, err := a.Resume(ctx, j.id, PolicySkip)
	e.must(err)
	wantOutcomes(t, outcomes(res), map[string]string{".git/objects/ab/cd": "applied", "a": "applied"})
	if e.inode(".git/objects/ab/cd") != e.linkInode(".git/objects/ab/cd") || e.read(".git/objects/ab/cd") != "object" {
		t.Errorf("the object after the resume is not the link's file")
	}
	if rec := e.load(j, j.id); rec.State != store.RestoreCommitted {
		t.Errorf("record %+v", rec)
	}
	e.noTemps()
}

// Review of T1.4.8, should-fix 3: a link replaced since the plan (another
// mtime, as when Git rewrote the commit-graph) skips the item as corrupt.
func TestApplyGitObjectLinkChanged(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a, _ := e.journaled()
	e.gitlinked(a)
	rm := rmGit(e)
	p, err := e.p.UndoAction(ctx, []int64{rm}, nil)
	e.must(err)
	later := time.Now().Add(time.Hour)
	e.must(os.Chtimes(filepath.Join(e.p.GitLinks, ".git/objects/pack/pack-1.pack"), later, later))
	res, err := a.Apply(ctx, p, PolicySkip)
	e.must(err)
	if got := outcomes(res)[".git/objects/pack/pack-1.pack"]; got != "skipped corrupt" {
		t.Errorf("pack-1.pack: %q, want skipped corrupt", got)
	}
	if got := e.read(".git/objects/pack/pack-1.pack"); got != "-" {
		t.Errorf("pack-1.pack = %q, want nothing written", got)
	}
	e.noTemps()
}
