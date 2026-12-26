package restore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"pgregory.net/rapid"

	"github.com/henryng15/rewindspace/internal/store"
)

// stateAt is the state of what is at rel, as the checkpoint would see it.
func (e *env) stateAt(rel string) State {
	e.t.Helper()
	full := filepath.Join(e.root, rel)
	fi, err := os.Lstat(full)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
		return State{Absent: true}
	}
	e.must(err)
	var content []byte
	link := fi.Mode()&fs.ModeSymlink != 0
	if link {
		s, err := os.Readlink(full)
		e.must(err)
		content = []byte(s)
	} else {
		content, err = os.ReadFile(full)
		e.must(err)
	}
	id, err := e.objs.ObjectID(strings.NewReader(string(content)))
	e.must(err)
	return State{Symlink: link, Object: id}
}

// fake is the checkpoint and the journal of a test apply. Apply calls
// only the journal methods it defines; the others are those of a nil
// Journal.
type fake struct {
	Journal
	e        *env
	fail     map[string]Reason // paths the checkpoint cannot capture
	captured func()            // called once the checkpoint is taken
	id       int64
	batches  []int
	failed   *BatchError
	done     bool
}

func (f *fake) Snapshot(_ context.Context, paths []string) ([]Snapshot, error) {
	var out []Snapshot
	for _, p := range paths {
		if why := f.fail[p]; why != "" {
			out = append(out, Snapshot{Reason: why})
			continue
		}
		s := Snapshot{}
		if fs.ValidPath(p) {
			s.State = f.e.stateAt(p)
		}
		out = append(out, s)
	}
	if f.captured != nil {
		f.captured()
	}
	return out, nil
}

func (f *fake) Begin(context.Context, Plan, ConflictPolicy, []Snapshot) (int64, error) {
	f.id = 7
	return f.id, nil
}
func (f *fake) BatchDone(_ context.Context, _ int64, n int) error {
	f.batches = append(f.batches, n)
	return nil
}
func (f *fake) Failed(_ context.Context, _ int64, e *BatchError) error { f.failed = e; return nil }
func (f *fake) Committed(context.Context, int64) error                 { f.done = true; return nil }

func (e *env) applier() (*Applier, *fake) {
	f := &fake{e: e, fail: map[string]Reason{}}
	root, err := filepath.EvalSymlinks(e.root)
	e.must(err)
	return &Applier{Root: root, Objects: e.objs, Snapshots: f, Journal: f}, f
}

// target is a version with content, mode 0600 and mtime 9.
func (e *env) target(content string) *Version {
	return &Version{Object: e.id(content), Size: int64(len(content)), Mode: 0o100600, MtimeNS: 9}
}

// write is the item that replaces old ("" for no file) with content.
func (e *env) write(rel, old, content string) Item {
	it := Item{Path: rel, Target: e.target(content), Expected: State{Absent: true}}
	if old != "" {
		e.disk(rel, old)
		it.Expected = State{Object: e.id(old)}
	}
	return it
}

func (e *env) remove(rel, old string) Item {
	e.disk(rel, old)
	return Item{Path: rel, Expected: State{Object: e.id(old)}}
}

// read is the content at rel, "-" when there is nothing.
func (e *env) read(rel string) string {
	b, err := os.ReadFile(filepath.Join(e.root, rel))
	if errors.Is(err, fs.ErrNotExist) {
		return "-"
	}
	e.must(err)
	return string(b)
}

func (e *env) noTemps() {
	e.t.Helper()
	e.must(filepath.WalkDir(e.root, func(p string, _ fs.DirEntry, err error) error {
		if strings.Contains(filepath.Base(p), ".rws-tmp-") {
			e.t.Errorf("temporary file left: %s", p)
		}
		return err
	}))
}

// hook makes fn run at the n-th call of syncfs, whose error it returns.
func hook(t *testing.T, fn func(n int) error) *int {
	old, n := syncfs, new(int)
	t.Cleanup(func() { syncfs = old })
	syncfs = func(fd int) error {
		*n++
		if err := fn(*n); err != nil {
			return err
		}
		return old(fd)
	}
	return n
}

func (e *env) apply(a *Applier, policy ConflictPolicy, items ...Item) map[string]string {
	e.t.Helper()
	res, err := a.Apply(context.Background(), Plan{Items: items}, policy)
	e.must(err)
	return outcomes(res)
}

func outcomes(res []Result) map[string]string {
	m := map[string]string{}
	for _, r := range res {
		m[r.Path] = strings.TrimSpace(string(r.Outcome) + " " + string(r.Reason))
	}
	return m
}

func wantOutcomes(t *testing.T, got, want map[string]string) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("outcomes = %v, want %v", got, want)
	}
}

func TestApplyWritesAndDeletes(t *testing.T) {
	e := newEnv(t)
	a, f := e.applier()
	link := Item{Path: "l", Target: e.target("a"), Expected: State{Absent: true}}
	link.Target.Symlink = true
	got := e.apply(a, PolicySkip, e.write("a", "old", "new"), e.write("d/e/new", "", "made"), e.remove("z", "bye"), link)
	wantOutcomes(t, got, map[string]string{"a": "applied", "d/e/new": "applied", "l": "applied", "z": "applied"})
	if e.read("a") != "new" || e.read("d/e/new") != "made" || e.read("z") != "-" {
		t.Errorf("content: %q %q %q", e.read("a"), e.read("d/e/new"), e.read("z"))
	}
	if to, err := os.Readlink(filepath.Join(e.root, "l")); err != nil || to != "a" {
		t.Errorf("link = %q, %v", to, err)
	}
	fi, err := os.Stat(filepath.Join(e.root, "a"))
	e.must(err)
	if fi.Mode().Perm() != 0o600 || fi.ModTime().UnixNano() != 9 {
		t.Errorf("mode %v, mtime %d", fi.Mode(), fi.ModTime().UnixNano())
	}
	if !f.done || !slices.Equal(f.batches, []int{4}) {
		t.Errorf("committed %v, batches %v", f.done, f.batches)
	}
	e.noTemps()
}

func TestApplyOneItemCallsNoSyncfs(t *testing.T) {
	e := newEnv(t)
	a, _ := e.applier()
	n := hook(t, func(int) error { return nil })
	syncs, old := 0, fsync
	t.Cleanup(func() { fsync = old })
	fsync = func(fd int) error { syncs++; return old(fd) }
	wantOutcomes(t, e.apply(a, PolicySkip, e.write("a", "old", "new")), map[string]string{"a": "applied"})
	if syncs != 2 { // the temporary file, then the directory
		t.Errorf("fsync calls = %d, want 2", syncs)
	}
	syncs = 0
	wantOutcomes(t, e.apply(a, PolicySkip, e.remove("z", "bye")), map[string]string{"z": "applied"})
	if *n != 0 || syncs != 1 || e.read("a") != "new" || e.read("z") != "-" {
		t.Errorf("syncfs %d, fsync %d, a %q, z %q", *n, syncs, e.read("a"), e.read("z"))
	}
}

func TestApplySkipsChangeAfterFirstSync(t *testing.T) {
	for _, policy := range []ConflictPolicy{PolicySkip, PolicyOverwrite} {
		t.Run(string(policy), func(t *testing.T) {
			e := newEnv(t)
			a, _ := e.applier()
			items := []Item{e.write("a", "old", "new"), e.write("b", "old", "new"), e.remove("c", "old"), e.write("d", "", "new")}
			hook(t, func(n int) error {
				if n == 1 {
					e.disk("a", "mine")
					e.disk("c", "mine")
					e.disk("d", "mine")
				}
				return nil
			})
			wantOutcomes(t, e.apply(a, policy, items...), map[string]string{
				"a": "skipped conflict", "b": "applied", "c": "skipped conflict", "d": "skipped conflict"})
			if e.read("a") != "mine" || e.read("c") != "mine" || e.read("d") != "mine" {
				t.Errorf("overwritten: %q %q %q", e.read("a"), e.read("c"), e.read("d"))
			}
			e.noTemps()
		})
	}
}

func TestApplyConflictPolicy(t *testing.T) {
	e := newEnv(t)
	a, f := e.applier()
	items := []Item{e.write("a", "old", "new"), e.write("b", "old", "new"), e.write("c", "old", "new"), e.write("q", "old", "new")}
	for _, p := range []string{"a", "b", "c"} {
		e.disk(p, "mine")
	}
	f.fail["b"] = StoreFull
	f.fail["q"] = QuotaReached // covered, unchanged, not captured
	f.captured = func() { e.disk("c", "later") }
	wantOutcomes(t, e.apply(a, PolicyOverwrite, items...), map[string]string{
		"a": "applied", "b": "skipped store_disk_full", "c": "skipped conflict", "q": "skipped quota_reached"})
	if e.read("a") != "new" || e.read("b") != "mine" || e.read("c") != "later" || e.read("q") != "old" {
		t.Errorf("content: %q %q %q %q", e.read("a"), e.read("b"), e.read("c"), e.read("q"))
	}
	e.noTemps()
}

func TestApplyUncovered(t *testing.T) {
	e := newEnv(t)
	a, f := e.applier()
	items := []Item{e.write("a", "old", "new"), e.write("b", "old", "new")}
	e.disk("b", "mine")
	f.fail["a"], f.fail["b"] = OverSize, OverSize
	res, err := a.Apply(context.Background(), Plan{Items: items, Uncovered: []Entry{{"a", OverSize}, {"b", OverSize}}}, PolicyOverwrite)
	e.must(err)
	wantOutcomes(t, outcomes(res), map[string]string{"a": "applied", "b": "skipped conflict"})
	if e.read("a") != "new" || e.read("b") != "mine" {
		t.Errorf("content: %q %q", e.read("a"), e.read("b"))
	}
}

func TestApplyDoneItems(t *testing.T) {
	e := newEnv(t)
	a, _ := e.applier()
	items := []Item{e.write("a", "old", "new"), e.remove("z", "bye")}
	e.disk("a", "new")
	e.must(os.Remove(filepath.Join(e.root, "z")))
	wantOutcomes(t, e.apply(a, PolicySkip, items...), map[string]string{"a": "done", "z": "done"})
	fi, err := os.Stat(filepath.Join(e.root, "a"))
	e.must(err)
	if fi.Mode().Perm() != 0o600 || fi.ModTime().UnixNano() != 9 {
		t.Errorf("mode %v, mtime %d", fi.Mode(), fi.ModTime().UnixNano())
	}
	e.noTemps()
}

// outside is a directory with these files, which nothing may change.
func outside(t *testing.T, files ...string) (string, func()) {
	dir := t.TempDir()
	for _, name := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir, func() {
		t.Helper()
		names, _ := os.ReadDir(dir)
		if len(names) != len(files) {
			t.Errorf("outside the workspace: %d entries, want %d", len(names), len(files))
		}
		for _, name := range files {
			if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != "old" {
				t.Errorf("outside the workspace: %s: %q, %v", name, b, err)
			}
		}
	}
}

func TestApplyStaysInTheWorkspace(t *testing.T) {
	e := newEnv(t)
	a, _ := e.applier()
	out, check := outside(t, "f")
	e.must(os.Symlink(out, filepath.Join(e.root, "link")))
	old := State{Object: e.id("old")}
	rel, err := filepath.Rel(e.root, filepath.Join(out, "f"))
	e.must(err)
	got := e.apply(a, PolicyOverwrite,
		Item{Path: "link/f", Target: e.target("new"), Expected: old},
		Item{Path: "link/sub/g", Target: e.target("new"), Expected: State{Absent: true}},
		Item{Path: rel, Expected: old},
		Item{Path: filepath.Join(out, "f"), Expected: old})
	for p, o := range got {
		if !strings.HasPrefix(o, "skipped") {
			t.Errorf("%s: %s", p, o)
		}
	}
	check()
}

func TestApplyParentChangesAfterFirstSync(t *testing.T) {
	for _, how := range []string{"symlink", "moved"} {
		t.Run(how, func(t *testing.T) {
			e := newEnv(t)
			a, _ := e.applier()
			out, check := outside(t, "f", "g")
			items := []Item{e.write("d/f", "old", "new"), e.remove("d/g", "old")}
			hook(t, func(n int) error {
				if n == 1 {
					e.must(os.Rename(filepath.Join(e.root, "d"), filepath.Join(e.root, "moved")))
					if how == "symlink" {
						e.must(os.Symlink(out, filepath.Join(e.root, "d")))
					}
				}
				return nil
			})
			got := e.apply(a, PolicySkip, items...)
			if !strings.HasPrefix(got["d/f"], "skipped") {
				t.Errorf("d/f: %s", got["d/f"])
			}
			if e.read("moved/f") != "old" || e.read("moved/g") != "old" {
				t.Errorf("changed in the moved folder: %q %q", e.read("moved/f"), e.read("moved/g"))
			}
			check()
		})
	}
}

func TestApplySyncfsError(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		t.Run(fmt.Sprint(failAt), func(t *testing.T) {
			e := newEnv(t)
			a, f := e.applier()
			items := []Item{e.write("a", "old", "new"), e.write("b", "old", "new")}
			hook(t, func(n int) error {
				if n == failAt {
					return unix.EIO
				}
				return nil
			})
			_, err := a.Apply(context.Background(), Plan{Items: items}, PolicySkip)
			var be *BatchError
			if !errors.As(err, &be) || !be.Redo || be.Start != 0 || be.End != 2 || f.failed != be || f.done || len(f.batches) != 0 {
				t.Fatalf("err %v, journal %+v", err, f)
			}
			want := map[int]string{1: "old", 2: "new"}[failAt]
			if e.read("a") != want || e.read("b") != want {
				t.Errorf("content: %q %q, want %q", e.read("a"), e.read("b"), want)
			}
			e.noTemps()
		})
	}
}

func TestApplyBatches(t *testing.T) {
	e := newEnv(t)
	a, f := e.applier()
	v := e.target("x")
	var items []Item
	for i := range batchItems + 1 {
		items = append(items, Item{Path: fmt.Sprintf("f%04d", i), Target: v, Expected: State{Absent: true}})
	}
	n := hook(t, func(int) error { return nil })
	if got := e.apply(a, PolicySkip, items...); len(got) != batchItems+1 {
		t.Fatalf("%d results", len(got))
	}
	if !slices.Equal(f.batches, []int{batchItems, batchItems + 1}) || *n != 4 {
		t.Errorf("batches %v, syncfs %d", f.batches, *n)
	}
}

func TestApplyLongNameAndCorruptObject(t *testing.T) {
	e := newEnv(t)
	a, _ := e.applier()
	long := strings.Repeat("n", 255)
	gone := e.write("gone", "old", "new")
	gone.Target = &Version{Object: [32]byte{9}, Mode: 0o100644}
	wantOutcomes(t, e.apply(a, PolicySkip, gone, e.write(long, "old", "new")),
		map[string]string{"gone": "skipped corrupt", long: "applied"})
	if e.read("gone") != "old" || e.read(long) != "new" {
		t.Error("wrong content")
	}
	e.noTemps()
}

// Invariant 3: a path is changed only when it holds what the checkpoint
// captured and, unless the policy is overwrite, what the plan expected.
func TestApplyInvariantConflictSafety(t *testing.T) {
	e := newEnv(t)
	root := e.root
	states := []string{"-", "old", "mine", "new"}
	set := func(rel, content string) {
		if content == "-" {
			_ = os.Remove(filepath.Join(e.root, rel))
		} else {
			e.disk(rel, content)
		}
	}
	rapid.Check(t, func(rt *rapid.T) {
		e.root = filepath.Join(root, "w")
		e.must(os.RemoveAll(e.root))
		e.must(os.MkdirAll(e.root, 0o755))
		a, f := e.applier()
		policy := rapid.SampledFrom([]ConflictPolicy{PolicySkip, PolicyOverwrite}).Draw(rt, "policy")
		type path struct{ expected, target, captured, now string }
		var plan Plan
		paths := map[string]*path{}
		for i := range rapid.IntRange(1, 5).Draw(rt, "n") {
			rel := fmt.Sprintf("d%d/f%d", i%2, i)
			draw := func(label string) string { return rapid.SampledFrom(states).Draw(rt, rel+label) }
			p := &path{expected: draw("expected"), target: draw("target"), captured: draw("captured"), now: draw("now")}
			paths[rel] = p
			it := Item{Path: rel, Expected: State{Absent: true}}
			if p.expected != "-" {
				it.Expected = State{Object: e.id(p.expected)}
			}
			if p.target != "-" {
				it.Target = e.target(p.target)
			}
			plan.Items = append(plan.Items, it)
			switch rapid.IntRange(0, 3).Draw(rt, rel+"cover") {
			case 0:
				f.fail[rel] = QuotaReached
			case 1:
				f.fail[rel] = OverSize
				plan.Uncovered = append(plan.Uncovered, Entry{rel, OverSize})
			}
			set(rel, p.captured)
		}
		f.captured = func() {
			for rel, p := range paths {
				set(rel, p.now)
			}
		}
		res, err := a.Apply(context.Background(), plan, policy)
		e.must(err)
		for _, r := range res {
			p, got := paths[r.Path], e.read(r.Path)
			uncovered := f.fail[r.Path] == OverSize
			captured := f.fail[r.Path] == ""
			mayChange := f.fail[r.Path] != QuotaReached &&
				(!captured || p.now == p.captured) &&
				(captured && policy == PolicyOverwrite || p.now == p.expected) &&
				(captured || uncovered)
			want, outcome := p.now, Skipped
			switch {
			case p.now == p.target:
				outcome = Done
			case mayChange:
				want, outcome = p.target, Applied
			}
			if got != want || r.Outcome != outcome {
				rt.Fatalf("%s %+v policy %s fail %q: %s %s, content %q, want %s %q",
					r.Path, *p, policy, f.fail[r.Path], r.Outcome, r.Reason, got, outcome, want)
			}
		}
		e.noTemps()
	})
}

// A selection of one side of a file and folder swap removes neither.
func TestUndoSelectionOfOneSideOfASwap(t *testing.T) {
	e := newEnv(t)
	e.file("a", "file")
	e.p.CompleteSince = e.seq
	ids := []int64{e.gone("a"), e.file("a/b", "inner")}
	e.disk("a/b", "inner")
	p, err := e.p.UndoAction(context.Background(), ids, []string{"a/b"})
	e.must(err)
	if len(p.Items) != 0 || !slices.Contains(p.NotRestorable, Entry{"a/b", FileFolderSwap}) {
		t.Errorf("items %v, not restorable %v", p.Items, p.NotRestorable)
	}
}

func TestApplySyncErrorSurvivesCancel(t *testing.T) {
	e := newEnv(t)
	a, f := e.applier()
	items := []Item{e.write("a", "old", "new"), e.write("b", "old", "new")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hook(t, func(n int) error {
		if n == 2 {
			cancel()
			return unix.EIO
		}
		return nil
	})
	_, err := a.Apply(ctx, Plan{Items: items}, PolicySkip)
	var be *BatchError
	if !errors.As(err, &be) || !be.Redo || f.failed != be {
		t.Fatalf("err %v, journal failure %v", err, f.failed)
	}
}

func TestApplyCancelRecordsNothing(t *testing.T) {
	e := newEnv(t)
	a, f := e.applier()
	items := []Item{e.write("a", "old", "new"), e.write("b", "old", "new")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.captured = cancel
	_, err := a.Apply(ctx, Plan{Items: items}, PolicySkip)
	if !errors.Is(err, context.Canceled) || f.failed != nil || f.done || len(f.batches) != 0 {
		t.Errorf("err %v, journal %+v", err, f)
	}
	e.noTemps()
}

func TestApplyCancelStopsTheHash(t *testing.T) {
	e := newEnv(t)
	a, _ := e.applier()
	e.disk("a", "old")
	dir, err := os.Open(e.root)
	e.must(err)
	defer dir.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, why, err := (&run{a: a}).current(ctx, int(dir.Fd()), "a"); !errors.Is(err, context.Canceled) {
		t.Errorf("reason %q, err %v, want canceled", why, err)
	}
}

func TestApplyUnreadableStoreFailsTheBatch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file of mode 0")
	}
	e := newEnv(t)
	a, f := e.applier()
	items := []Item{e.write("a", "old", "new"), e.write("b", "old", "new")}
	packs, err := filepath.Glob(filepath.Join(store.PackDir(e.dir), "*"))
	e.must(err)
	for _, p := range packs {
		e.must(os.Chmod(p, 0))
		t.Cleanup(func() { _ = os.Chmod(p, 0o600) })
	}
	res, err := a.Apply(context.Background(), Plan{Items: items}, PolicySkip)
	var be *BatchError
	if !errors.As(err, &be) || be.Redo || !errors.Is(err, fs.ErrPermission) || f.done || f.failed == nil || len(res) != 0 {
		t.Fatalf("err %v, results %v, journal %+v", err, res, f)
	}
	e.noTemps()
}

func TestApplyWorkspaceErrorFailsTheBatch(t *testing.T) {
	for _, errno := range []unix.Errno{unix.ENOSPC, unix.EDQUOT, unix.EIO, unix.EROFS} {
		t.Run(errno.Error(), func(t *testing.T) {
			e := newEnv(t)
			a, f := e.applier()
			old := renameat
			t.Cleanup(func() { renameat = old })
			renameat = func(int, string, int, string) error { return errno }
			_, err := a.Apply(context.Background(), Plan{Items: []Item{e.write("a", "old", "new")}}, PolicySkip)
			var be *BatchError
			if !errors.As(err, &be) || !errors.Is(err, errno) || f.failed != be || f.done {
				t.Fatalf("err %v, journal %+v", err, f)
			}
			e.noTemps()
		})
	}
}

// The temporary file of a skipped item is gone before the sync that makes
// the batch durable.
func TestApplyRemovesSkippedTempBeforeSync(t *testing.T) {
	temps := func(e *env) []string {
		m, err := filepath.Glob(filepath.Join(e.root, ".*.rws-tmp-*"))
		e.must(err)
		return m
	}
	t.Run("batch", func(t *testing.T) {
		e := newEnv(t)
		a, f := e.applier()
		items := []Item{e.write("a", "old", "new"), e.write("b", "old", "new")}
		f.captured = func() { e.disk("a", "mine") }
		var left []string
		hook(t, func(n int) error {
			if n == 2 {
				left = temps(e)
			}
			return nil
		})
		e.apply(a, PolicySkip, items...)
		if len(left) != 0 {
			t.Errorf("at the second syncfs: %v", left)
		}
	})
	for name, now := range map[string]string{"conflict": "mine", "done": "new"} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			a, f := e.applier()
			item := e.write("a", "old", "new")
			f.captured = func() { e.disk("a", now) }
			var left []string
			old := fsync
			t.Cleanup(func() { fsync = old })
			fsync = func(fd int) error {
				left = temps(e) // of the last call, the directory
				return old(fd)
			}
			e.apply(a, PolicySkip, item)
			if len(left) != 0 {
				t.Errorf("at the last fsync: %v", left)
			}
		})
	}
}

func TestApplyUnsupportedSubtree(t *testing.T) {
	e := newEnv(t)
	a, _ := e.applier()
	a.Unsupported = []string{"u"}
	wantOutcomes(t, e.apply(a, PolicyOverwrite, e.write("u/f", "old", "new")),
		map[string]string{"u/f": "skipped unsupported_filesystem"})
	if e.read("u/f") != "old" {
		t.Error("written into an unsupported subtree")
	}
}

func TestApplyBatchByteLimit(t *testing.T) {
	e := newEnv(t)
	a, f := e.applier()
	var items []Item
	// The declared sizes make the batches; the content is small.
	for i, size := range []int64{batchBytes + 1, 1, batchBytes - 1, 1} {
		it := e.write(fmt.Sprintf("f%d", i), "", "x")
		it.Target.Size = size
		items = append(items, it)
	}
	e.apply(a, PolicySkip, items...)
	if !slices.Equal(f.batches, []int{1, 3, 4}) {
		t.Errorf("batches %v", f.batches)
	}
}

func TestApplyDoneWithoutCopyKeepsMetadata(t *testing.T) {
	e := newEnv(t)
	a, f := e.applier()
	item := e.write("a", "old", "new")
	e.disk("a", "new") // mode 0644, mtime 7; the target has 0600 and 9
	f.fail["a"] = QuotaReached
	wantOutcomes(t, e.apply(a, PolicySkip, item), map[string]string{"a": "done"})
	fi, err := os.Stat(filepath.Join(e.root, "a"))
	e.must(err)
	if fi.Mode().Perm() != 0o644 || fi.ModTime().UnixNano() != 7 {
		t.Errorf("mode %v, mtime %d", fi.Mode(), fi.ModTime().UnixNano())
	}
}

func TestApplyOneItemSyncsNewFolders(t *testing.T) {
	e := newEnv(t)
	a, _ := e.applier()
	syncs, old := 0, fsync
	t.Cleanup(func() { fsync = old })
	fsync = func(fd int) error { syncs++; return old(fd) }
	e.apply(a, PolicySkip, e.write("d/e/f", "", "new"))
	// The parent of each new folder, the temporary file, its folder.
	if syncs != 4 {
		t.Errorf("fsync calls = %d, want 4", syncs)
	}
}

// cancelAfter is a context canceled from the n-th call of Err on.
type cancelAfter struct {
	context.Context
	calls, n int
}

func (c *cancelAfter) Err() error {
	if c.calls++; c.calls >= c.n {
		return context.Canceled
	}
	return nil
}

// rchar is the number of bytes this process has read so far.
func rchar(t *testing.T) int64 {
	t.Helper()
	b, err := os.ReadFile("/proc/self/io")
	if err != nil {
		t.Skip(err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "rchar: "); ok {
			var n int64
			fmt.Sscan(v, &n)
			return n
		}
	}
	t.Skip("no rchar in /proc/self/io")
	return 0
}

// T1.4.2 review: a cancel during the hash of the current content stops
// the read of the file, not only the check after it.
func TestApplyCancelDuringTheHashStopsTheRead(t *testing.T) {
	e := newEnv(t)
	a, _ := e.applier()
	const size = 64 << 20
	f, err := os.Create(filepath.Join(e.root, "big"))
	e.must(err)
	e.must(f.Truncate(size))
	e.must(f.Close())
	time.Sleep(50 * time.Millisecond) // past the racy tick of the change
	dir, err := os.Open(e.root)
	e.must(err)
	defer dir.Close()
	ctx := &cancelAfter{Context: context.Background(), n: 2} // the first read passes
	before := rchar(t)
	_, why, err := (&run{a: a}).current(ctx, int(dir.Fd()), "big")
	read := rchar(t) - before
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("reason %q, err %v, want canceled", why, err)
	}
	if read >= size/2 {
		t.Errorf("read %d bytes of %d after the cancel", read, size)
	}
}

// T1.4.2 review: in a one-item restore whose stored copy is gone, a failed
// folder sync in the cleanup of the temporary file fails the batch; it is
// not lost behind the skip of the item as corrupt.
func TestApplyOneItemFolderSyncFailsWithMissingObject(t *testing.T) {
	e := newEnv(t)
	a, f := e.applier()
	it := e.write("gone", "old", "new")
	it.Target = &Version{Object: [32]byte{9}, Mode: 0o100644}
	old := fsync
	t.Cleanup(func() { fsync = old })
	fsync = func(int) error { return unix.EIO }
	_, err := a.Apply(context.Background(), Plan{Items: []Item{it}}, PolicySkip)
	var be *BatchError
	if !errors.As(err, &be) || !be.Redo || !errors.Is(err, unix.EIO) || f.failed != be || f.done {
		t.Fatalf("err %v, journal %+v", err, f)
	}
	if e.read("gone") != "old" {
		t.Errorf("gone = %q", e.read("gone"))
	}
	e.noTemps()
}
