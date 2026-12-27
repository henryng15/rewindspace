package store

// Tests of the restore's action (T1.4.5, phase 1 section 5.7.10): the
// restore id of a version, the join of AddActions and the copies a
// restore claims.

import (
	"context"
	"database/sql"
	"maps"
	"math"
	"slices"
	"testing"
)

// restoreOf sets the restore_id of the version id; -1 stores NULL.
func (d *timelineDB) restoreOf(id, restore int64) {
	d.t.Helper()
	var v any
	if restore >= 0 {
		v = restore
	}
	d.exec(`UPDATE versions SET restore_id = ? WHERE id = ?`, v, id)
}

// restoreIDs reads the restore_id of each version row, by version id; -1
// for NULL.
func (d *timelineDB) restoreIDs() map[int64]int64 {
	d.t.Helper()
	rows, err := d.m.db.Query(`SELECT id, coalesce(restore_id, -1) FROM versions`)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var id, r int64
		if err := rows.Scan(&id, &r); err != nil {
			d.t.Fatal(err)
		}
		out[id] = r
	}
	return out
}

// T1.4.5: a restore action written later, with the same restore id, adds
// its versions to the action row that holds the restore's versions
// already and extends its end, so the restore stays one action however
// late its writes come. Another restore gets its own row, and writing
// the same actions again changes nothing.
func TestAddActionsJoinsTheRestore(t *testing.T) {
	ctx := context.Background()
	d := newTimelineDB(t)
	d.version("a", 1, vContent, 1, 0)
	d.version("b", 2, vContent, 1, 0)
	d.version("c", 3, vContent, 1, 0)
	a, b, c := d.versionID("a", 1), d.versionID("b", 2), d.versionID("c", 3)
	d.restoreOf(a, 5)
	d.restoreOf(b, 5)
	d.restoreOf(c, 6)
	first := Action{Kind: ActionRestore, RestoreID: 5, StartedSeq: 1, EndedSeq: 1, StartedAtMS: 10, EndedAtMS: 10, VersionIDs: []int64{a}}
	later := []Action{
		{Kind: ActionRestore, RestoreID: 5, StartedSeq: 2, EndedSeq: 2, StartedAtMS: 2010, EndedAtMS: 2010, VersionIDs: []int64{b}},
		{Kind: ActionRestore, RestoreID: 6, StartedSeq: 3, EndedSeq: 3, StartedAtMS: 2020, EndedAtMS: 2020, VersionIDs: []int64{c}},
	}
	if err := d.m.AddActions(ctx, d.labels, []Action{first}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := d.m.AddActions(ctx, d.labels, later); err != nil {
			t.Fatal(err)
		}
	}
	page, _ := d.list(TimelineQuery{Before: math.MaxInt64, Limit: 10})
	if len(page) != 2 {
		t.Fatalf("page = %+v, want one action per restore", page)
	}
	six, five := page[0], page[1]
	if five.StartedSeq != 1 || five.EndedSeq != 2 || five.StartedAtMS != 10 || five.EndedAtMS != 2010 || five.Files != 2 {
		t.Errorf("restore 5 = %+v, want seqs 1 to 2, 10 to 2010 ms, 2 files", five)
	}
	if six.StartedSeq != 3 || six.Files != 1 {
		t.Errorf("restore 6 = %+v", six)
	}
	if want := map[int64]int64{a: five.ID, b: five.ID, c: six.ID}; !maps.Equal(d.actionOf(), want) {
		t.Errorf("action_id = %v, want %v", d.actionOf(), want)
	}
}

// T1.4.5: Ungrouped gives the restore id of a version in no action, so the
// next start groups it in the restore's action; a pre-restore copy whose
// restore was never recorded (restore_id 0) stays out: that restore
// changed nothing.
func TestUngroupedRestoreID(t *testing.T) {
	ctx := context.Background()
	d := newTimelineDB(t)
	d.version("a", 1, vContent, 1, 0)
	d.version("b", 2, vContent, 1, 0)
	d.version("c", 3, vContent, 1, 0)
	a, b, c := d.versionID("a", 1), d.versionID("b", 2), d.versionID("c", 3)
	d.restoreOf(a, 4)
	d.restoreOf(b, 0)
	got, err := d.m.Ungrouped(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []Change{{VersionID: a, Seq: 1, Path: "a", RestoreID: 4}, {VersionID: c, Seq: 3, Path: "c"}}; !slices.Equal(got, want) {
		t.Errorf("Ungrouped = %+v, want %+v", got, want)
	}
}

// T1.4.5: Begin's insert of the restores row claims the pre-restore copies
// in the same transaction, setting their restore_id, for AddRestore and
// AddUndoRestore; an undo that is refused claims nothing.
func TestAddRestoreClaimsCopies(t *testing.T) {
	ctx := context.Background()
	d := newTimelineDB(t)
	for i, rel := range []string{"a", "b", "c", "d"} {
		d.version(rel, int64(i+1), vContent, 1, 0)
	}
	a, b, c, dd := d.versionID("a", 1), d.versionID("b", 2), d.versionID("c", 3), d.versionID("d", 4)
	for _, id := range []int64{a, b, c, dd} {
		d.restoreOf(id, 0)
	}
	r1, err := d.m.AddRestore(ctx, []byte("plan"), 100, a, b)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.m.FinishRestore(ctx, r1, RestoreCommitted, 200); err != nil {
		t.Fatal(err)
	}
	r2, err := d.m.AddUndoRestore(ctx, []byte("undo"), 300, r1, 0, -1, c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.m.AddUndoRestore(ctx, []byte("undo"), 400, r2, 0, -1, dd); err == nil {
		t.Error("undo of an applying restore: no error")
	}
	if want := map[int64]int64{a: r1, b: r1, c: r2, dd: 0}; !maps.Equal(d.restoreIDs(), want) {
		t.Errorf("restore_id = %v, want %v", d.restoreIDs(), want)
	}
}

// T1.4.5: Group gives each restore action its restore id.
func TestGroupRestoreID(t *testing.T) {
	got := Group([]Change{
		{VersionID: 1, Seq: 1, Path: "a", AtMS: 10, RestoreID: 7},
		{VersionID: 2, Seq: 2, Path: "b", AtMS: 20},
	}, nil, nil)
	if len(got) != 2 || got[0].Kind != ActionRestore || got[0].RestoreID != 7 || got[1].RestoreID != 0 {
		t.Errorf("Group = %+v, want the restore action with restore id 7, then a burst with none", got)
	}
}

// T1.4.5: migration 9 adds versions.restore_id, NULL for the rows of a v8
// database, which Ungrouped lists with no restore.
func TestMigrateV8ToV9(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	m, err := openMeta(ctx, dir, migrations[:8])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.db.Exec(`INSERT INTO paths(rel_path, first_seen_seq) VALUES ('a', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := m.db.Exec(`INSERT INTO versions(path_id, seq, kind, captured_at_ms) VALUES (1, 1, 1, 0)`); err != nil {
		t.Fatal(err)
	}
	mustClose(t, m)
	m = mustOpen(t, dir)
	defer m.Close()
	var restore sql.NullInt64
	if err := m.db.QueryRow(`SELECT restore_id FROM versions`).Scan(&restore); err != nil || restore.Valid {
		t.Errorf("restore_id of a v8 row = %v, %v; want NULL", restore, err)
	}
	if got, err := m.Ungrouped(ctx); err != nil || len(got) != 1 || got[0].RestoreID != 0 {
		t.Errorf("Ungrouped = %+v, %v; want the v8 row with no restore", got, err)
	}
}
