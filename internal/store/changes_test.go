package store

// Tests of FileChanges, FilesBefore and VersionAction (T1.3.4).

import (
	"context"
	"math"
	"slices"
	"testing"
	"time"
)

// object adds an objects row of id, marked corrupt when corrupt is set,
// and points the version of rel at seq to it.
func (d *timelineDB) object(rel string, seq int64, id byte, corrupt bool) {
	d.t.Helper()
	obj := make([]byte, 32)
	obj[0] = id
	c := 0
	if corrupt {
		c = 1
	}
	d.exec(`INSERT OR IGNORE INTO objects(id, kind, plain_len, corrupt) VALUES (?, 0, 1, ?)`, obj, c)
	d.exec(`UPDATE versions SET object_id = ? WHERE seq = ? AND path_id = ?`, obj, seq, d.path(rel, seq))
}

// FileChanges compares each path's newest version among the given ones
// with its newest version before startedSeq.
func TestFileChanges(t *testing.T) {
	d := newTimelineDB(t)
	// Before the group (seq < 10).
	d.version("deleted", 1, vContent, 100, 0)
	d.object("deleted", 1, 1, false)
	d.version("modified", 2, vContent, 200, 0)
	d.object("modified", 2, 2, false)
	d.version("corrupt", 3, vContent, 300, 0)
	d.object("corrupt", 3, 3, true)
	d.version("missed", 4, vMissed, 0, 0)
	d.version("gone", 5, vTombstone, 0, 0)
	d.version("link", 6, vSymlink, 6, 0)
	d.object("link", 6, 6, false)
	d.path("expired", 7) // first seen before the group, rows removed by GC
	d.version("old", 8, vContent, 80, 0)
	d.object("old", 8, 8, false)
	// The group.
	var ids []int64
	add := func(rel string, seq int64, kind int, size int64) {
		d.version(rel, seq, kind, size, 0)
		ids = append(ids, d.versionID(rel, seq))
	}
	add("deleted", 10, vTombstone, 0)
	add("modified", 11, vContent, 250)
	add("modified", 12, vContent, 260) // the newest of the group counts
	add("corrupt", 13, vTombstone, 0)
	add("missed", 14, vTombstone, 0)
	add("gone", 15, vContent, 50) // recreated
	add("created", 16, vContent, 70)
	add("link", 17, vTombstone, 0)
	add("expired", 18, vTombstone, 0)
	add("brief", 19, vContent, 1)
	add("brief", 20, vTombstone, 0) // created and deleted in the group
	add("old", 21, vTombstone, 0)   // renamed to "new"
	add("new", 21, vContent, 80)
	d.object("new", 21, 8, false)
	// A version after the group is not counted.
	d.version("deleted", 30, vContent, 999, 0)

	got, err := d.m.FileChanges(context.Background(), 10, ids)
	if err != nil {
		t.Fatal(err)
	}
	want := []FileChange{
		{Path: "brief", AfterSize: 0},
		{Path: "corrupt", Before: true, BeforeSize: 300},
		{Path: "created", After: true, AfterSize: 70},
		{Path: "deleted", Before: true, Copy: true, BeforeSize: 100},
		{Path: "expired", Before: true},
		{Path: "gone", After: true, AfterSize: 50},
		{Path: "link", Before: true, Copy: true, BeforeSize: 6},
		{Path: "missed", Before: true},
		{Path: "modified", Before: true, After: true, Copy: true, BeforeSize: 200, AfterSize: 260},
		{Path: "new", After: true, AfterSize: 80},
		{Path: "old", Before: true, Copy: true, BeforeSize: 80, Moved: true},
	}
	if !slices.Equal(got, want) {
		t.Errorf("FileChanges:\n got %+v\nwant %+v", got, want)
	}

	none, err := d.m.FileChanges(context.Background(), 10, nil)
	if err != nil || len(none) != 0 {
		t.Errorf("FileChanges of no version = %+v, %v", none, err)
	}
}

// FileChanges takes more version ids than one SQLite statement may bind.
func TestFileChangesManyVersions(t *testing.T) {
	d := newTimelineDB(t)
	var ids []int64
	for i := range int64(700) {
		rel := "f" + string(rune('a'+i%26)) + string(rune('a'+i/26%26)) + string(rune('a'+i/676))
		d.version(rel, i+1, vContent, 1, 0)
		ids = append(ids, d.versionID(rel, i+1))
	}
	got, err := d.m.FileChanges(context.Background(), 1, ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 700 {
		t.Errorf("FileChanges returned %d paths, want 700", len(got))
	}
}

// FilesBefore gives each path's state before seq, in the order asked.
func TestFilesBefore(t *testing.T) {
	d := newTimelineDB(t)
	d.version("copy", 1, vContent, 10, 0)
	d.object("copy", 1, 1, false)
	d.version("copy", 5, vContent, 20, 0) // after seq 4
	d.object("copy", 5, 2, false)
	d.version("gone", 2, vTombstone, 0, 0)
	d.version("missed", 3, vMissed, 0, 0)
	got, err := d.m.FilesBefore(context.Background(), []string{"missed", "copy", "never", "gone"}, 4)
	if err != nil {
		t.Fatal(err)
	}
	want := []FileChange{
		{Path: "missed", Before: true},
		{Path: "copy", Before: true, Copy: true, BeforeSize: 10},
		{Path: "never"},
		{Path: "gone"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("FilesBefore(4):\n got %+v\nwant %+v", got, want)
	}
	got, err = d.m.FilesBefore(context.Background(), []string{"copy"}, math.MaxInt64)
	if err != nil || len(got) != 1 || got[0].BeforeSize != 20 {
		t.Errorf("FilesBefore(newest) = %+v, %v", got, err)
	}
}

// VersionAction finds the action a version belongs to.
func TestVersionAction(t *testing.T) {
	d := newTimelineDB(t)
	a := d.action(ActionTerminalCommand, "", 1, 2, 1, 2)
	d.version("in", 1, vContent, 1, a)
	d.version("out", 2, vContent, 1, 0)
	for _, c := range []struct {
		id   int64
		want int64
	}{{d.versionID("in", 1), a}, {d.versionID("out", 2), 0}, {999, 0}} {
		got, err := d.m.VersionAction(context.Background(), c.id)
		if err != nil || got != c.want {
			t.Errorf("VersionAction(%d) = %d, %v, want %d", c.id, got, err, c.want)
		}
	}
}

// A version keeps NoEvent (versions.no_event), and Ungrouped gives it back,
// so the versions a stop left in no action are checked after a restart as
// before it (review of T1.3.4, item 8).
func TestNoEventKept(t *testing.T) {
	setGroupLimits(t, time.Hour, 256)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	c := newCommitter(t, s)
	found := mustSubmit(t, c, Write{Version: &Version{Rel: "found", Seq: 1, Kind: VersionTombstone, CapturedAtMS: 1, NoEvent: true}})
	seen := mustSubmit(t, c, Write{Version: &Version{Rel: "seen", Seq: 2, Kind: VersionTombstone, CapturedAtMS: 2}})
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}
	f, n := mustWait(t, found), mustWait(t, seen)
	got, err := s.meta.Ungrouped(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Change{{VersionID: f.VersionID, Seq: 1, Path: "found", AtMS: 1, NoEvent: true}, {VersionID: n.VersionID, Seq: 2, Path: "seen", AtMS: 2}}
	if !slices.Equal(got, want) {
		t.Errorf("Ungrouped = %+v, want %+v", got, want)
	}
}

// MarkRisky sets the risky flag that Timeline returns (T1.3.4, review
// item 4).
func TestTimelineRisky(t *testing.T) {
	d := newTimelineDB(t)
	a := d.action(ActionTerminalCommand, "", 1, 1, 1, 1)
	d.version("a", 1, vTombstone, 0, a)
	b := d.action(ActionExternalBurst, "", 2, 2, 2, 2)
	d.version("b", 2, vTombstone, 0, b)
	if err := d.m.MarkRisky(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	page, _ := d.list(TimelineQuery{Before: math.MaxInt64, Limit: 10})
	risky := map[int64]bool{}
	for _, x := range page {
		risky[x.ID] = x.Risky
	}
	if !risky[a] || risky[b] || len(page) != 2 {
		t.Errorf("risky = %v, want only action %d", risky, a)
	}
}
