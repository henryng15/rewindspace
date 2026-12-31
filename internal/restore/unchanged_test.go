package restore

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/henryng15/rewindspace/internal/store"
)

// bothPlans builds the two plans that leave unchanged paths out (section
// 5.7.5): a checkpoint restore of the store as it is now, and the undo of a
// paused action that touched paths.
func (e *env) bothPlans(paths ...string) map[string]Plan {
	e.t.Helper()
	ctx := context.Background()
	cp, err := e.p.Checkpoint(ctx, e.checkpoint(true), CheckpointOptions{})
	e.must(err)
	paused, err := e.p.UndoPausedAction(ctx, PausedAction{Paths: paths, PausedSeq: e.seq, ResumedSeq: e.seq})
	e.must(err)
	return map[string]Plan{"checkpoint": cp, "paused": paused}
}

// Issue #154: an unchanged file that the pre-restore checkpoint cannot
// capture is left out without reading its content. Without an object store
// the planner cannot hash, so a try would give cannot_check.
func TestUnchangedUncoveredNotHashed(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	s := store.DefaultSettings()
	s.MaxFileSizeMiB, s.Exclude = 1, []string{"*.log"}
	e.must(e.meta.SetSettings(ctx, s))
	big := string(make([]byte, 1<<20+1))
	for rel, content := range map[string]string{"big": big, "x.log": "log", ".env": "secret"} {
		e.file(rel, content)
		e.disk(rel, content)
	}
	e.p.Objects = nil
	for kind, p := range e.bothPlans("big", "x.log", ".env") {
		if len(p.Items) != 0 || len(p.Uncovered) != 0 {
			t.Errorf("%s: items %v, uncovered %v, want none", kind, p.Items, p.Uncovered)
		}
		wantEntries(t, kind+": not restorable", p.NotRestorable)
	}
}

// Issue #154: a corrupt stored copy of what the disk already holds is
// nothing to restore; of a changed path it is still refused.
func TestUnchangedCorruptCopy(t *testing.T) {
	e := newEnv(t)
	same, changed := e.file("same", "kept"), e.file("changed", "old")
	e.disk("same", "kept")
	e.disk("changed", "newer")
	db, err := sql.Open("sqlite", filepath.Join(e.dir, store.MetaFileName))
	e.must(err)
	defer db.Close()
	for _, id := range []int64{same, changed} {
		obj := e.object(id)
		_, err = db.Exec(`UPDATE objects SET corrupt = 1 WHERE id = ?`, obj[:])
		e.must(err)
	}
	for kind, p := range e.bothPlans("same", "changed") {
		// The paused undo targets the newest version, so "changed" differs
		// from it on disk only.
		if len(p.Items) != 0 {
			t.Errorf("%s: items %v, want none", kind, p.Items)
		}
		wantEntries(t, kind+": not restorable", p.NotRestorable, Entry{"changed", Corrupt})
	}
}
