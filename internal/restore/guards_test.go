package restore

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/henryng15/rewindspace/internal/store"
)

// Pins the size, mtime and permission checks of unchanged (issue #154): a
// file whose disk state differs from the newest row in one of them stays a
// plan item, although the row holds the target's content.
func TestUnchangedComparesTheDisk(t *testing.T) {
	for name, c := range map[string]struct {
		change func(full string) error
		item   bool
	}{
		"same": {func(string) error { return nil }, false},
		"size": {func(full string) error {
			if err := os.WriteFile(full, []byte("22"), 0o644); err != nil {
				return err
			}
			return os.Chtimes(full, time.Unix(0, 7), time.Unix(0, 7))
		}, true},
		"mtime": {func(full string) error { return os.Chtimes(full, time.Unix(0, 8), time.Unix(0, 8)) }, true},
		"mode":  {func(full string) error { return os.Chmod(full, 0o600) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			v := e.file("a", "1")
			cp := e.checkpoint(true)
			e.disk("a", "1")
			e.must(c.change(filepath.Join(e.root, "a")))
			want := map[string]int64{}
			if c.item {
				want["a"] = v
			}
			p, err := e.p.Checkpoint(context.Background(), cp, CheckpointOptions{})
			e.wantTargets(p, err, want)
		})
	}
}

// Pins the row mode check of unchanged (issue #154): the newest row has the
// target's content and matches the disk, but its mode is not the target's.
func TestUnchangedComparesTheModeOfTheTarget(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	v := e.file("a", "1")
	cp := e.checkpoint(true)
	e.seq++
	id, err := e.meta.PathID(ctx, "a", e.seq)
	e.must(err)
	n := func(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }
	pending, err := e.commit.Submit(ctx, store.Write{Content: []byte("1"), Version: &store.Version{
		PathID: id, Seq: e.seq, Kind: store.VersionContent, CapturedAtMS: time.Now().UnixMilli(),
		Size: n(1), Mode: n(0o100600), MtimeNS: n(7)}})
	e.must(err)
	e.must(e.commit.Flush())
	_, err = pending.Wait(ctx)
	e.must(err)
	e.disk("a", "1")
	e.must(os.Chmod(filepath.Join(e.root, "a"), 0o600))
	p, err := e.p.Checkpoint(ctx, cp, CheckpointOptions{})
	e.wantTargets(p, err, map[string]int64{"a": v})
}

// Pins the CompleteSince boundary of the undo builder (issue #154, section
// 5.7.5): only an action that started after that seq deletes a file.
func TestUndoCompleteSinceBoundary(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.file("seed", "s")
	v := e.file("new", "n")
	start := e.seq
	e.disk("new", "n")

	e.p.CompleteSince = start
	p, err := e.p.UndoAction(ctx, []int64{v}, nil)
	e.wantTargets(p, err, map[string]int64{})
	wantEntries(t, "started at CompleteSince", p.NotRestorable, Entry{"new", AbsenceUnknown})

	e.p.CompleteSince = start - 1
	p, err = e.p.UndoAction(ctx, []int64{v}, nil)
	e.wantTargets(p, err, map[string]int64{"new": 0})
}

// Pins the CompleteSince boundary of exact restore (issue #154, section
// 5.7.5): a checkpoint taken at or after that seq deletes, an earlier one
// does not.
func TestExactRestoreCompleteSinceBoundary(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.file("seed", "s")
	e.disk("seed", "s")
	cp, at := e.checkpoint(true), e.seq
	e.file("new", "n")
	e.disk("new", "n")

	e.p.CompleteSince = at + 1
	p, err := e.p.Checkpoint(ctx, cp, CheckpointOptions{Exact: true})
	e.wantTargets(p, err, map[string]int64{})
	wantEntries(t, "checkpoint before CompleteSince", p.NotRestorable, Entry{"new", AbsenceUnknown})

	e.p.CompleteSince = at
	p, err = e.p.Checkpoint(ctx, cp, CheckpointOptions{Exact: true})
	e.wantTargets(p, err, map[string]int64{"new": 0})
}

// Pins !intact(h) in exact restore (issue #154, section 5.7.5): a path first
// seen before the checkpoint whose earlier versions are gone may have existed
// then, so it is absence_unknown and never deleted.
func TestExactRestoreNeverDeletesAPrunedHistory(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.file("seed", "s")
	e.disk("seed", "s")
	_, err := e.meta.PathID(ctx, "pruned", e.seq)
	e.must(err)
	e.p.CompleteSince = e.seq
	cp := e.checkpoint(true)
	e.file("pruned", "p")
	e.disk("pruned", "p")
	p, err := e.p.Checkpoint(ctx, cp, CheckpointOptions{Exact: true})
	e.wantTargets(p, err, map[string]int64{})
	wantEntries(t, "not restorable", p.NotRestorable, Entry{"pruned", AbsenceUnknown})
}

// Pins the removal of the Uncovered entry in finish (issue #154): a delete
// dropped as a file/folder swap is no item, so it is not listed as one whose
// restore cannot be undone. "g", a delete that stays, keeps its entry.
func TestSwapDropsTheUncoveredEntry(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	s := store.DefaultSettings()
	s.MaxFileSizeMiB = 1
	e.must(e.meta.SetSettings(ctx, s))
	big := string(make([]byte, 1<<20+1))
	e.file("d/x", "1")
	e.p.CompleteSince = e.seq
	a := []int64{e.gone("d/x"), e.file("d", big), e.file("g", big)}
	e.disk("d", big)
	e.disk("g", big)
	p, err := e.p.UndoAction(ctx, a, nil)
	e.wantTargets(p, err, map[string]int64{"g": 0})
	wantEntries(t, "not restorable", p.NotRestorable,
		Entry{"d", FileFolderSwap}, Entry{"d/x", ParentNotDirectory})
	wantEntries(t, "uncovered", p.Uncovered, Entry{"g", OverSize})
}
