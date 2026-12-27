package restore

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/store"
)

type env struct {
	t         *testing.T
	root, dir string
	meta      *store.Meta
	commit    *store.Committer
	objs      *store.ObjectStore
	p         *Planner
	seq       int64
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := openEnv(t, t.TempDir(), t.TempDir())
	e.must(e.meta.SetWorkspace(context.Background(), e.root, false))
	return e
}

// openEnv opens the store in dir, for the workspace root.
func openEnv(t *testing.T, root, dir string) *env {
	t.Helper()
	ctx := context.Background()
	e := &env{t: t, root: root, dir: dir}
	meta, err := store.OpenMeta(ctx, e.dir)
	e.must(err)
	t.Cleanup(func() { meta.Close() })
	objs, err := store.OpenObjectStore(ctx, meta, store.PackDir(e.dir), [16]byte{1}, store.DeriveKeys([store.MasterKeySize]byte{2}))
	e.must(err)
	t.Cleanup(func() { objs.Close() })
	e.meta, e.commit = meta, store.NewCommitter(objs)
	t.Cleanup(func() { e.commit.Close() })
	e.objs, e.p = objs, &Planner{Meta: meta, Objects: objs}
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

// add stores the next version of rel, captured age ago.
func (e *env) add(rel string, kind int64, content string, age time.Duration) int64 {
	e.t.Helper()
	ctx := context.Background()
	e.seq++
	id, err := e.meta.PathID(ctx, rel, e.seq)
	e.must(err)
	n := func(v int) sql.NullInt64 { return sql.NullInt64{Int64: int64(v), Valid: true} }
	w := store.Write{Version: &store.Version{PathID: id, Seq: e.seq, Kind: kind,
		CapturedAtMS: time.Now().Add(-age).UnixMilli()}}
	if kind == store.VersionContent || kind == store.VersionSymlink {
		w.Content = []byte(content)
		w.Version.Size, w.Version.Mode, w.Version.MtimeNS = n(len(content)), n(0o100644), n(7)
	}
	p, err := e.commit.Submit(ctx, w)
	e.must(err)
	e.must(e.commit.Flush())
	done, err := p.Wait(ctx)
	e.must(err)
	return done.VersionID
}

func (e *env) file(rel, content string) int64 {
	return e.add(rel, store.VersionContent, content, 0)
}
func (e *env) gone(rel string) int64   { return e.add(rel, store.VersionTombstone, "", 0) }
func (e *env) missed(rel string) int64 { return e.add(rel, store.VersionMissed, "", 0) }

func (e *env) disk(rel, content string) {
	e.t.Helper()
	full := filepath.Join(e.root, rel)
	e.must(os.MkdirAll(filepath.Dir(full), 0o755))
	e.must(os.WriteFile(full, []byte(content), 0o644))
	e.must(os.Chmod(full, 0o644))
	// The mtime that add records.
	e.must(os.Chtimes(full, time.Unix(0, 7), time.Unix(0, 7)))
}

// id is the object id of content, taken by storing it.
func (e *env) id(content string) [32]byte {
	e.t.Helper()
	id, err := e.objs.Put(context.Background(), []byte(content))
	e.must(err)
	e.objs.Release(id)
	return id
}

func (e *env) object(id int64) [32]byte {
	e.t.Helper()
	v, ok, err := e.meta.Version(context.Background(), id)
	e.must(err)
	if !ok {
		e.t.Fatalf("no version %d", id)
	}
	return v.Object
}

func (e *env) checkpoint(ok bool, gaps ...string) int64 {
	e.t.Helper()
	at := time.Now().UnixMilli()
	var g []store.Gap
	for _, s := range gaps {
		g = append(g, store.Gap{FromMS: at, ToMS: at, Scope: s, Reason: "scan_failed"})
	}
	id, err := e.meta.AddCheckpoint(context.Background(), e.seq, at, "barrier", ok, g)
	e.must(err)
	return id
}

// targets maps each item to its target version id, 0 for a delete.
func (e *env) targets(p Plan) map[string]int64 {
	m := map[string]int64{}
	for _, it := range p.Items {
		if it.Target == nil {
			m[it.Path] = 0
		} else {
			m[it.Path] = it.Target.ID
		}
	}
	return m
}

func (e *env) wantTargets(p Plan, err error, want map[string]int64) {
	e.t.Helper()
	e.must(err)
	if got := e.targets(p); !reflect.DeepEqual(got, want) {
		e.t.Errorf("targets = %v, want %v (not restorable %v)", got, want, p.NotRestorable)
	}
}

func wantEntries(t *testing.T, what string, got []Entry, want ...Entry) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

func item(t *testing.T, p Plan, path string) Item {
	t.Helper()
	for _, it := range p.Items {
		if it.Path == path {
			return it
		}
	}
	t.Fatalf("no item %s in %v", path, p.Items)
	return Item{}
}

func TestFile(t *testing.T) {
	e := newEnv(t)
	old := e.file("a.txt", "one")
	cur := e.file("a.txt", "two")
	e.disk("a.txt", "two")
	p, err := e.p.File(context.Background(), old)
	e.wantTargets(p, err, map[string]int64{"a.txt": old})
	it := item(t, p, "a.txt")
	if it.Expected != (State{Object: e.object(cur)}) {
		t.Errorf("expected state = %+v", it.Expected)
	}
	if it.Target == nil || it.Target.Mode != 0o100644 || it.Target.MtimeNS != 7 || it.Target.Object != e.object(old) {
		t.Errorf("target = %+v", it.Target)
	}
	if p.Kind != KindFile || p.Files != 1 || p.Deletes != 0 || p.Bytes != 3 || len(p.Uncovered) != 0 {
		t.Errorf("plan = %+v", p)
	}
}

// T1.4.7 review, S2: a file plan refuses a version past retention (it and
// the next version of its path were captured before the cutoff) with
// history_expired, as file.history and object.read do; the newest version
// is kept however old.
func TestFileRefusesExpired(t *testing.T) {
	e := newEnv(t)
	old := e.add("x", store.VersionContent, "1", 30*24*time.Hour)
	newest := e.add("x", store.VersionContent, "2", 8*24*time.Hour)
	e.disk("x", "now")
	p, err := e.p.File(context.Background(), old)
	e.must(err)
	if len(p.Items) != 0 {
		t.Errorf("items %v, want none", p.Items)
	}
	wantEntries(t, "not restorable", p.NotRestorable, Entry{"x", HistoryExpired})
	p, err = e.p.File(context.Background(), newest)
	e.wantTargets(p, err, map[string]int64{"x": newest})
}

// An over-size target is still restored, and listed as not undoable.
func TestUncovered(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	s := store.DefaultSettings()
	s.MaxFileSizeMiB, s.Exclude = 1, []string{"*.log"}
	e.must(e.meta.SetSettings(ctx, s))
	var ids []int64
	for _, rel := range []string{"big.bin", "c.log", "k.pem", "ok.txt"} {
		ids = append(ids, e.file(rel, "v1"))
		e.gone(rel)
		e.disk(rel, "now")
	}
	big := string(make([]byte, 1<<20+1))
	e.disk("big.bin", big)
	for i, want := range []Reason{OverSize, Excluded, SecretFile, ""} {
		p, err := e.p.File(ctx, ids[i])
		e.must(err)
		if len(p.Items) != 1 {
			t.Fatalf("items = %v (%v)", p.Items, p.NotRestorable)
		}
		if want == "" {
			wantEntries(t, "uncovered", p.Uncovered)
		} else {
			wantEntries(t, "uncovered", p.Uncovered, Entry{p.Items[0].Path, want})
		}
		// What cannot be captured is expected as it is on disk; else the
		// newest durable version, here a deletion, is expected.
		expected := State{Absent: true}
		if want == OverSize {
			expected = State{Object: e.id(big)}
		} else if want != "" {
			expected = State{Object: e.id("now")}
		}
		if got := p.Items[0].Expected; got != expected {
			t.Errorf("%s expects %+v, want %+v", p.Items[0].Path, got, expected)
		}
	}
}

func TestPathsThatCannotBeWritten(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	outside := t.TempDir()
	e.must(os.Symlink(outside, filepath.Join(e.root, "link")))
	e.must(os.MkdirAll(filepath.Join(e.root, "dir"), 0o755))
	e.disk("plain", "x")
	e.p.Unsupported = []string{"mnt"}
	for rel, want := range map[string]Reason{
		"link/a": ParentNotDirectory, "plain/a": ParentNotDirectory, "dir": IsDirectory,
		"mnt/a": UnsupportedFilesystem, "../x": BadPath,
	} {
		p, err := e.p.File(ctx, e.file(rel, "v"))
		e.must(err)
		if len(p.Items) != 0 {
			t.Errorf("%s: items %v", rel, p.Items)
		}
		wantEntries(t, rel, p.NotRestorable, Entry{rel, want})
	}
}

func TestMissedAndCorruptTargets(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	miss := e.missed("m")
	bad := e.file("c", "broken")
	db, err := sql.Open("sqlite", filepath.Join(e.dir, store.MetaFileName))
	e.must(err)
	defer db.Close()
	obj := e.object(bad)
	_, err = db.Exec(`UPDATE objects SET corrupt = 1 WHERE id = ?`, obj[:])
	e.must(err)
	for id, want := range map[int64]Entry{miss: {"m", MissedVersion}, bad: {"c", Corrupt}} {
		p, err := e.p.File(ctx, id)
		e.must(err)
		wantEntries(t, "not restorable", p.NotRestorable, want)
	}
}

func TestUndoAction(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	mod := e.file("mod", "1")
	del := e.file("del", "1")
	e.missed("lost")
	e.p.CompleteSince = e.seq
	a := []int64{e.file("mod", "2")}
	after := e.file("mod", "3")
	a = append(a, after, e.gone("del"), e.file("new", "n"), e.file("lost", "l"))
	for _, rel := range []string{"mod", "new", "lost"} {
		e.disk(rel, "x")
	}

	p, err := e.p.UndoAction(ctx, a, nil)
	e.wantTargets(p, err, map[string]int64{"mod": mod, "del": del, "new": 0})
	wantEntries(t, "not restorable", p.NotRestorable, Entry{"lost", MissedVersion})
	if got := item(t, p, "mod").Expected; got != (State{Object: e.object(after)}) {
		t.Errorf("mod expects %+v", got)
	}
	if got := item(t, p, "del").Expected; got != (State{Absent: true}) {
		t.Errorf("del expects %+v", got)
	}
	if p.Kind != KindActionUndo || p.Files != 2 || p.Deletes != 1 || p.PausedAction {
		t.Errorf("plan = %+v", p)
	}

	p, err = e.p.UndoAction(ctx, a, []string{"del"})
	e.wantTargets(p, err, map[string]int64{"del": del})
	if p.Kind != KindSelection {
		t.Errorf("kind = %s", p.Kind)
	}
	if _, err := e.p.UndoAction(ctx, a, []string{"other"}); err == nil {
		t.Error("a path outside the action was accepted")
	}

	e.p.CompleteSince = 0
	p, err = e.p.UndoAction(ctx, a, []string{"new"})
	e.wantTargets(p, err, map[string]int64{})
	wantEntries(t, "not restorable", p.NotRestorable, Entry{"new", AbsenceUnknown})
}

// Issue #136: another source wrote a file of the action between its versions.
func TestUndoActionWithAnotherWriterBetween(t *testing.T) {
	e := newEnv(t)
	e.file("a", "0")
	e.file("b", "0")
	first := e.file("b", "burst")
	e.file("a", "command")
	second := e.file("a", "burst")
	p, err := e.p.UndoAction(context.Background(), []int64{first, second}, nil)
	e.must(err)
	wantEntries(t, "not restorable", p.NotRestorable, Entry{"a", OtherActionBetween})
	if len(p.Items) != 1 || p.Items[0].Path != "b" {
		t.Errorf("items = %v", p.Items)
	}
}

func TestUndoActionNeverDeletesWhatItCannotProveNew(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.file("seed", "s")
	e.p.CompleteSince = e.seq

	// A gap over the folder at the time of the action.
	at := time.Now().UnixMilli()
	_, err := e.meta.OpenGap(ctx, at-1000, 0, "d", "unwatched_dirs")
	e.must(err)
	p, err := e.p.UndoAction(ctx, []int64{e.file("d/f", "1")}, nil)
	e.must(err)
	wantEntries(t, "under a gap", p.NotRestorable, Entry{"d/f", AbsenceUnknown})

	// The earlier versions were removed by GC.
	_, err = e.meta.PathID(ctx, "pruned", 1)
	e.must(err)
	p, err = e.p.UndoAction(ctx, []int64{e.file("pruned", "1")}, nil)
	e.must(err)
	wantEntries(t, "pruned", p.NotRestorable, Entry{"pruned", AbsenceUnknown})

	// The action is older than retention: the version before it may be gone.
	e.add("old", store.VersionContent, "1", 30*24*time.Hour)
	p, err = e.p.UndoAction(ctx, []int64{e.add("old", store.VersionContent, "2", 8*24*time.Hour)}, nil)
	e.must(err)
	wantEntries(t, "expired", p.NotRestorable, Entry{"old", HistoryExpired})
}

func TestUndoPausedAction(t *testing.T) {
	e := newEnv(t)
	edited := e.file("edited", "before")
	removed := e.file("removed", "before")
	e.file("same", "before")
	paused := e.seq
	reconciled := e.file("edited", "after")
	e.gone("removed")
	e.file("made", "during")
	resumed := e.seq
	e.file("edited", "later")
	e.disk("edited", "later")
	e.disk("same", "before")

	p, err := e.p.UndoPausedAction(context.Background(), PausedAction{
		Paths: []string{"edited", "removed", "same", "made"}, PausedSeq: paused, ResumedSeq: resumed})
	e.wantTargets(p, err, map[string]int64{"edited": edited, "removed": removed})
	wantEntries(t, "not restorable", p.NotRestorable, Entry{"made", NoCopyBeforePause})
	if !p.PausedAction || p.Kind != KindActionUndo {
		t.Errorf("plan = %+v", p)
	}
	// PausedRestorable gives the rule of the plan from the store alone.
	got, _, _, err := e.p.PausedRestorable(context.Background(), PausedAction{
		Paths: []string{"edited", "removed", "same", "made"}, PausedSeq: paused, ResumedSeq: resumed})
	e.must(err)
	want := []Entry{{"edited", ""}, {"made", NoCopyBeforePause}, {"removed", ""}, {"same", ""}}
	if !slices.Equal(got, want) {
		t.Errorf("PausedRestorable = %v, want %v", got, want)
	}
	for path, want := range map[string]State{
		"edited": {Object: e.object(reconciled)}, "removed": {Absent: true},
	} {
		if got := item(t, p, path).Expected; got != want {
			t.Errorf("%s expects %+v, want %+v", path, got, want)
		}
	}
}

func TestCheckpoint(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.file("keep", "1")
	e.file("dz", "1")
	mod := e.file("d/mod", "1")
	del := e.file("del", "1")
	e.file("early", "1")
	e.gone("early")
	e.file("again", "1")
	e.gone("again")
	cp := e.checkpoint(true)
	e.file("d/mod", "2")
	e.gone("del")
	e.file("again", "2")
	e.file("d/new", "n")
	for _, rel := range []string{"d/mod", "again", "d/new"} {
		e.disk(rel, "x")
	}
	e.disk("keep", "1")
	e.disk("dz", "1")
	p, err := e.p.Checkpoint(ctx, cp, CheckpointOptions{Exact: true})
	e.wantTargets(p, err, map[string]int64{"d/mod": mod, "del": del})
	wantEntries(t, "completeness unknown", p.NotRestorable, Entry{"again", AbsenceUnknown}, Entry{"d/new", AbsenceUnknown})
	e.p.CompleteSince = 1

	p, err = e.p.Checkpoint(ctx, cp, CheckpointOptions{})
	e.wantTargets(p, err, map[string]int64{"d/mod": mod, "del": del})
	if p.Files != 2 || p.Bytes != 2 {
		t.Errorf("summary: %d files, %d bytes", p.Files, p.Bytes)
	}
	if p.Kind != KindCheckpoint || item(t, p, "del").Expected != (State{Absent: true}) {
		t.Errorf("plan = %+v", p)
	}
	p, err = e.p.Checkpoint(ctx, cp, CheckpointOptions{Exact: true})
	e.wantTargets(p, err, map[string]int64{"d/mod": mod, "del": del, "again": 0, "d/new": 0})
	p, err = e.p.Checkpoint(ctx, cp, CheckpointOptions{Exact: true, Subtree: "d"})
	e.wantTargets(p, err, map[string]int64{"d/mod": mod, "d/new": 0})
}

func TestCheckpointWithoutBarrier(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	ok := e.file("ok", "1")
	e.p.CompleteSince = 1
	e.file("d/stale", "1")
	cp := e.checkpoint(false, "d")
	e.file("new", "n")
	p, err := e.p.Checkpoint(ctx, cp, CheckpointOptions{Exact: true})
	e.wantTargets(p, err, map[string]int64{"ok": ok})
	wantEntries(t, "not restorable", p.NotRestorable, Entry{"d/stale", GapAtCheckpoint}, Entry{"new", AbsenceUnknown})

	old, err := e.meta.AddCheckpoint(ctx, e.seq, time.Now().Add(-31*24*time.Hour).UnixMilli(), "barrier", true, nil)
	e.must(err)
	if _, err := e.p.Checkpoint(ctx, old, CheckpointOptions{}); err == nil {
		t.Error("a checkpoint past its retention was planned")
	}
}

// T1.4.7: a to_copy plan refuses a version past retention with
// history_expired, as a file plan does (VersionReason); the newest version
// is copied however old.
func TestToCopyRefusesExpired(t *testing.T) {
	e := newEnv(t)
	old := e.add("x", store.VersionContent, "1", 30*24*time.Hour)
	newest := e.add("x", store.VersionContent, "2", 8*24*time.Hour)
	p, err := e.p.ToCopy(context.Background(), old, "copy")
	e.must(err)
	if len(p.Items) != 0 {
		t.Errorf("items %v, want none", p.Items)
	}
	wantEntries(t, "not restorable", p.NotRestorable, Entry{"x", HistoryExpired})
	p, err = e.p.ToCopy(context.Background(), newest, "copy")
	e.wantTargets(p, err, map[string]int64{"copy": newest})
}

func TestToCopy(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	v := e.file("a", "1")
	e.disk("a", "2")
	p, err := e.p.ToCopy(ctx, v, "copy/a")
	e.wantTargets(p, err, map[string]int64{"copy/a": v})
	if p.Kind != KindToCopy || p.Items[0].Expected != (State{Absent: true}) {
		t.Errorf("plan = %+v", p)
	}
	p, err = e.p.ToCopy(ctx, v, "a")
	e.wantTargets(p, err, map[string]int64{})
	wantEntries(t, "not restorable", p.NotRestorable, Entry{"a", DestinationExists})
}

func TestCheckpointFileRecreatedButNotCaptured(t *testing.T) {
	e := newEnv(t)
	e.p.CompleteSince = 1
	e.file("a", "1")
	e.gone("a")
	cp := e.checkpoint(true)
	e.missed("a")
	e.disk("a", "not captured")
	p, err := e.p.Checkpoint(context.Background(), cp, CheckpointOptions{Exact: true})
	e.wantTargets(p, err, map[string]int64{})
	wantEntries(t, "not restorable", p.NotRestorable, Entry{"a", MissedVersion})
}

func TestExpectedStateOfAnOverSizeFileAfterAMissedMarker(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	s := store.DefaultSettings()
	s.MaxFileSizeMiB = 1
	e.must(e.meta.SetSettings(ctx, s))
	v := e.file("a", "1")
	cp := e.checkpoint(true)
	e.missed("a")
	big := string(make([]byte, 1<<20+1))
	e.disk("a", big)
	want := State{Object: e.id(big)}
	for _, plan := range []func() (Plan, error){
		func() (Plan, error) { return e.p.File(ctx, v) },
		func() (Plan, error) { return e.p.Checkpoint(ctx, cp, CheckpointOptions{}) },
	} {
		p, err := plan()
		e.wantTargets(p, err, map[string]int64{"a": v})
		wantEntries(t, "uncovered", p.Uncovered, Entry{"a", OverSize})
		if got := item(t, p, "a").Expected; got != want {
			t.Errorf("expects %+v, want what is on disk", got)
		}
	}
}

// An undo keeps the state of the action as the expected one: a newer change
// that cannot be captured is never planned over.
func TestUndoOfAChangeThatCannotBeCaptured(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	s := store.DefaultSettings()
	s.MaxFileSizeMiB = 1
	e.must(e.meta.SetSettings(ctx, s))
	e.file("a", "1")
	v := e.file("a", "2")
	e.disk("a", string(make([]byte, 1<<20+1)))
	p, err := e.p.UndoAction(ctx, []int64{v}, nil)
	e.wantTargets(p, err, map[string]int64{})
	wantEntries(t, "not restorable", p.NotRestorable, Entry{"a", ChangedSince})
}

func TestUndoDeleteAfterATombstone(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.file("seed", "s")
	e.file("a", "1")
	e.gone("a")
	v := e.file("a", "2")
	p, err := e.p.UndoAction(ctx, []int64{v}, nil)
	e.must(err)
	wantEntries(t, "completeness unknown", p.NotRestorable, Entry{"a", AbsenceUnknown})

	e.p.CompleteSince = 1
	p, err = e.p.UndoAction(ctx, []int64{v}, nil)
	e.wantTargets(p, err, map[string]int64{"a": 0})

	_, err = e.meta.OpenGap(ctx, time.Now().UnixMilli()-1000, 0, "", "watcher_failed")
	e.must(err)
	p, err = e.p.UndoAction(ctx, []int64{v}, nil)
	e.wantTargets(p, err, map[string]int64{})
	wantEntries(t, "under a gap", p.NotRestorable, Entry{"a", AbsenceUnknown})
}

// A file replaced by a folder, and a folder by a file: the deletes that go
// with a path left as it is are left too.
func TestUndoFileFolderSwap(t *testing.T) {
	e := newEnv(t)
	e.file("d/x", "1")
	e.file("f", "1")
	e.p.CompleteSince = e.seq
	a := []int64{e.gone("d/x"), e.file("d", "file"), e.gone("f"), e.file("f/y", "n")}
	e.disk("d", "file")
	e.disk("f/y", "n")
	p, err := e.p.UndoAction(context.Background(), a, nil)
	e.wantTargets(p, err, map[string]int64{})
	wantEntries(t, "not restorable", p.NotRestorable,
		Entry{"d", FileFolderSwap}, Entry{"d/x", ParentNotDirectory},
		Entry{"f", IsDirectory}, Entry{"f/y", FileFolderSwap})
	if p.Files != 0 || p.Deletes != 0 || p.Bytes != 0 {
		t.Errorf("summary: %+v", p)
	}
}

func TestPausedActionPastRetention(t *testing.T) {
	e := newEnv(t)
	e.add("a", store.VersionContent, "1", 30*24*time.Hour)
	paused := e.seq
	e.add("a", store.VersionContent, "2", 8*24*time.Hour)
	p, err := e.p.UndoPausedAction(context.Background(), PausedAction{Paths: []string{"a"}, PausedSeq: paused, ResumedSeq: e.seq})
	e.must(err)
	wantEntries(t, "not restorable", p.NotRestorable, Entry{"a", HistoryExpired})
}

func TestWhatIsAtThePath(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	long := strings.Repeat("n", 300)
	e.must(unix.Mkfifo(filepath.Join(e.root, "pipe"), 0o644))
	e.disk("plain", "x")
	want := map[string]Reason{"pipe": NotAFile, long: CannotCheck}
	if os.Geteuid() != 0 {
		e.disk("locked", "x")
		e.must(os.Chmod(filepath.Join(e.root, "locked"), 0))
		want["locked"] = PermissionDenied
	}
	for rel, why := range want {
		p, err := e.p.File(ctx, e.file(rel, "v"))
		e.wantTargets(p, err, map[string]int64{})
		wantEntries(t, rel, p.NotRestorable, Entry{rel, why})
	}

	p, err := e.p.ToCopy(ctx, e.file("src", "v"), "plain/copy")
	e.wantTargets(p, err, map[string]int64{})
	wantEntries(t, "to copy", p.NotRestorable, Entry{"plain/copy", ParentNotDirectory})

	link := e.add("l", store.VersionSymlink, "target", 0)
	p, err = e.p.File(ctx, link)
	e.wantTargets(p, err, map[string]int64{"l": link})
	if it := p.Items[0]; !it.Target.Symlink || it.Expected != (State{Symlink: true, Object: e.id("target")}) {
		t.Errorf("symlink item = %+v", it)
	}
}

// T1.4.6 review 2 follow-up: RestorableMany reads the store once for many
// actions and gives what Restorable gives for each.
func TestRestorableMany(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.file("mod", "1")
	e.file("del", "1")
	e.missed("lost")
	e.file("seed", "s")
	e.p.CompleteSince = e.seq
	a1 := []int64{e.file("mod", "2"), e.file("mod", "3"), e.gone("del"), e.file("new", "n"), e.file("lost", "l")}
	e.file("b", "0")
	first := e.file("b", "burst")
	e.file("a", "command")
	a2 := []int64{first, e.file("a", "burst")}
	at := time.Now().UnixMilli()
	_, err := e.meta.OpenGap(ctx, at-1000, 0, "d", "unwatched_dirs")
	e.must(err)
	a3 := []int64{e.file("d/f", "1"), e.file("mod", "4")}
	e.add("old", store.VersionContent, "1", 30*24*time.Hour)
	a4 := []int64{e.add("old", store.VersionContent, "2", 8*24*time.Hour)}
	groups := [][]int64{a1, a2, nil, a3, a4}
	got, err := e.p.RestorableMany(ctx, groups)
	e.must(err)
	if len(got) != len(groups) {
		t.Fatalf("%d results for %d groups", len(got), len(groups))
	}
	for i, g := range groups {
		if len(g) == 0 {
			wantEntries(t, "empty group", got[i])
			continue
		}
		want, err := e.p.Restorable(ctx, g)
		e.must(err)
		wantEntries(t, fmt.Sprintf("group %d", i), got[i], want...)
	}
}
