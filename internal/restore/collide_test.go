package restore

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// folds reports whether the filesystem of dir takes two cases of a name as
// one file, as the default APFS does.
func folds(t *testing.T, dir string) bool {
	t.Helper()
	probe := filepath.Join(dir, "rws-probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(probe)
	_, err := os.Lstat(filepath.Join(dir, "RWS-PROBE"))
	return err == nil
}

// names are the names in the folder rel, as they are stored.
func (e *env) names(rel string) []string {
	e.t.Helper()
	list, err := os.ReadDir(filepath.Join(e.root, rel))
	e.must(err)
	var out []string
	for _, d := range list {
		out = append(out, d.Name())
	}
	return out
}

// undoRename renames from to to, applies the undo of that rename and checks
// the one file that holds the content: on a filesystem that takes the two
// names as one it stays to, and both paths are reported.
func undoRename(t *testing.T, from, to string) {
	e := newEnv(t)
	e.file("other", "x")
	e.p.CompleteSince = e.seq
	e.file(from, "content")
	action := []int64{e.gone(from), e.file(to, "content")}
	e.disk(to, "content")

	plan, err := e.p.UndoAction(context.Background(), action, nil)
	e.must(err)
	a, _ := e.applier()
	results, err := a.Apply(context.Background(), plan, PolicySkip)
	e.must(err)

	want := from
	if folds(t, e.root) {
		want = to
		left := []Entry{{from, NameCollision}, {to, NameCollision}}
		slices.SortFunc(left, func(x, y Entry) int { return slices.Compare([]byte(x.Path), []byte(y.Path)) })
		wantEntries(t, "not restorable", plan.NotRestorable, left...)
		if len(plan.Items) != 0 {
			t.Errorf("items = %v, want none", plan.Items)
		}
	}
	if got := e.names("."); !slices.Equal(got, []string{want}) {
		t.Fatalf("files = %q, want %q (results %v)", got, want, results)
	}
	if got := e.read(want); got != "content" {
		t.Errorf("content = %q", got)
	}
}

// Items are applied in byte order, so both directions: the delete first, and
// the write first.
func TestUndoCaseRenameKeepsFile(t *testing.T) {
	t.Run("a to A", func(t *testing.T) { undoRename(t, "a.txt", "A.txt") })
	t.Run("A to a", func(t *testing.T) { undoRename(t, "A.txt", "a.txt") })
}

func TestUndoUnicodeRenameKeepsFile(t *testing.T) { undoRename(t, "\u00e9.txt", "e\u0301.txt") }

// A single target whose file is on disk under another case, of the file or of
// a folder above it, is not restorable, nor one whose folder is, when the
// file is not there.
func TestPlanOtherNameOnDisk(t *testing.T) {
	for _, c := range []struct{ rel, disk string }{{"a.txt", "A.txt"}, {"dir/x", "Dir/x"}, {"src/old.go", "Src/other.go"}} {
		e := newEnv(t)
		id := e.file(c.rel, "old")
		e.gone(c.rel)
		e.disk(c.disk, "new")
		p, err := e.p.File(context.Background(), id)
		e.must(err)
		if !folds(t, e.root) {
			e.wantTargets(p, nil, map[string]int64{c.rel: id})
			continue
		}
		e.wantTargets(p, nil, map[string]int64{})
		wantEntries(t, "not restorable", p.NotRestorable, Entry{c.rel, NameCollision})
	}
}

// Apply checks again: names that the disk got since the plan was made, and
// two targets of a plan that are one file.
func TestApplyNameCollision(t *testing.T) {
	e := newEnv(t)
	a, _ := e.applier()
	e.disk("A.txt", "mine")
	e.disk("Dir/x", "mine")
	e.disk("Src/other.go", "mine")
	write := func(rel, content string) Item { return e.write(rel, "", content) }
	over := func(rel string) Item {
		it := write(rel, "theirs")
		if folds(t, e.root) {
			it.Expected = State{Object: e.id("mine")}
		}
		return it
	}
	items := []Item{over("a.txt"), over("dir/x"), write("b.txt", "lower"), write("B.txt", "upper"),
		write("c", "made"), write("src/old.go", "deleted")}
	got := e.apply(a, PolicyOverwrite, items...)
	if !folds(t, e.root) {
		wantOutcomes(t, got, map[string]string{"B.txt": "applied", "a.txt": "applied", "b.txt": "applied",
			"c": "applied", "dir/x": "applied", "src/old.go": "applied"})
		return
	}
	wantOutcomes(t, got, map[string]string{"B.txt": "skipped name_collision", "a.txt": "skipped name_collision",
		"b.txt": "skipped name_collision", "c": "applied", "dir/x": "skipped name_collision",
		"src/old.go": "skipped name_collision"})
	if e.read("A.txt") != "mine" || e.read("Dir/x") != "mine" || e.read("b.txt") != "-" {
		t.Errorf("changed: %q %q %q", e.read("A.txt"), e.read("Dir/x"), e.read("b.txt"))
	}
	e.noTemps()
	// A restore of one item checks the disk too.
	wantOutcomes(t, e.apply(a, PolicyOverwrite, over("a.txt")), map[string]string{"a.txt": "skipped name_collision"})
	wantOutcomes(t, e.apply(a, PolicySkip, Item{Path: "a.txt", Expected: State{Object: e.id("mine")}}),
		map[string]string{"a.txt": "skipped name_collision"})
	if e.read("A.txt") != "mine" {
		t.Errorf("A.txt = %q", e.read("A.txt"))
	}
}
