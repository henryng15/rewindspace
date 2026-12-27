package store

// Tests of the actions taken while paused (T1.3.8).

import (
	"context"
	"math"
	"slices"
	"testing"
)

// T1.3.8: AddPausedActions stores each action as a paused actions row with
// its paths and no version. Timeline and Action give it with Paused, its
// counts by how each path changed and the size before of the deleted
// files. PausedFiles gives the paths with their newest version below its
// started_seq when it is content or a symlink, and SetResumedSeq sets
// resumed_seq once.
func TestPausedActions(t *testing.T) {
	ctx := context.Background()
	d := newTimelineDB(t)
	// Before the pause: the paused actions start at seq 10.
	d.version("d/kept", 1, vContent, 100, 0)
	d.object("d/kept", 1, 1, false)
	d.version("d/corrupt", 2, vContent, 200, 0)
	d.object("d/corrupt", 2, 2, true)
	d.version("d/missed", 3, vMissed, 0, 0)
	d.version("m/old", 4, vContent, 40, 0)
	d.object("m/old", 4, 4, false)
	d.version("d/link", 5, vSymlink, 5, 0)
	d.object("d/link", 5, 5, false)
	d.version("d/again", 6, vTombstone, 0, 0)
	git := d.action(ActionGitOp, "", 7, 7, 900, 900)
	d.version("g", 7, vContent, 1, git)
	d.object("g", 7, 7, false)
	// After the resume: not a copy from before the pause.
	d.version("d/new", 20, vContent, 9, 0)
	d.object("d/new", 20, 9, false)

	ids, err := d.m.AddPausedActions(ctx, d.labels, []PausedAction{
		{Kind: ActionTerminalCommand, Label: "rm -rf d m/old", Seq: 10, StartedAtMS: 2000, EndedAtMS: 2500, Paths: []PausedPath{
			{Path: "d/kept", Change: PausedDeleted, Existed: true},
			{Path: "d/corrupt", Change: PausedDeleted, Existed: true},
			{Path: "d/missed", Change: PausedDeleted, Existed: true},
			{Path: "d/link", Change: PausedDeleted, Existed: true},
			{Path: "m/old", Change: PausedMovedAway, Existed: true},
			{Path: "m/new", Change: PausedMovedIn},
			{Path: "d/new", Change: PausedCreated},
			{Path: "d/tmp", Change: PausedDeleted},                  // created and deleted
			{Path: "d/again", Change: PausedCreated, Existed: true}, // deleted, then made again
		}},
		{Kind: ActionExternalBurst, Seq: 10, StartedAtMS: 3000, EndedAtMS: 3000, Paths: []PausedPath{
			{Path: "x", Change: PausedCreated},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[0] <= git || ids[1] <= ids[0] {
		t.Fatalf("ids %v, want two after %d", ids, git)
	}
	if n := queryCount(t, d, `SELECT count(*) FROM versions WHERE action_id IN (?, ?)`, ids[0], ids[1]); n != 0 {
		t.Errorf("%d versions in the paused actions, want none", n)
	}

	page, _ := d.list(TimelineQuery{Before: math.MaxInt64, Limit: 10})
	if got := actionIDs(page); !slices.Equal(got, []int64{ids[1], ids[0], git}) {
		t.Fatalf("timeline %v, want the paused actions after the git op, newest first", got)
	}
	want := TimelineAction{ID: ids[0], Kind: ActionTerminalCommand, Label: "rm -rf d m/old", StartedSeq: 10, EndedSeq: 10,
		StartedAtMS: 2000, EndedAtMS: 2500, Files: 9, Created: 2, Modified: 1, Deleted: 5, BytesChanged: 345,
		Paused: true, PausedRow: true}
	if page[1] != want {
		t.Errorf("paused action\n got %+v\nwant %+v", page[1], want)
	}
	if a := page[0]; a.Files != 1 || a.Path != "x" || a.Created != 1 || !a.PausedRow || !a.Paused {
		t.Errorf("second paused action %+v", a)
	}
	if a := page[2]; a.PausedRow || a.Paused || a.Files != 1 {
		t.Errorf("git op %+v, want no paused row", a)
	}
	if got, ok, err := d.m.Action(ctx, d.labels, ids[0]); err != nil || !ok || got != want {
		t.Errorf("Action = %+v, %v, %v; want %+v", got, ok, err, want)
	}

	// The path filter matches the paths of a paused action too.
	if page, _ := d.list(TimelineQuery{Before: math.MaxInt64, Limit: 10, Path: "m/*"}); !slices.Equal(actionIDs(page), []int64{ids[0]}) {
		t.Errorf("path m/*: %v, want %d", actionIDs(page), ids[0])
	}

	files, err := d.m.PausedFiles(ctx, ids[0], 10)
	if err != nil {
		t.Fatal(err)
	}
	v := func(rel string, seq int64) int64 { return d.versionID(rel, seq) }
	wantFiles := []PausedFile{
		{PausedPath: PausedPath{Path: "d/again", Change: PausedCreated, Existed: true}},
		{PausedPath: PausedPath{Path: "d/corrupt", Change: PausedDeleted, Existed: true}, Before: v("d/corrupt", 2)},
		{PausedPath: PausedPath{Path: "d/kept", Change: PausedDeleted, Existed: true}, Before: v("d/kept", 1)},
		{PausedPath: PausedPath{Path: "d/link", Change: PausedDeleted, Existed: true}, Before: v("d/link", 5)},
		{PausedPath: PausedPath{Path: "d/missed", Change: PausedDeleted, Existed: true}},
		{PausedPath: PausedPath{Path: "d/new", Change: PausedCreated}},
		{PausedPath: PausedPath{Path: "d/tmp", Change: PausedDeleted}},
		{PausedPath: PausedPath{Path: "m/new", Change: PausedMovedIn}},
		{PausedPath: PausedPath{Path: "m/old", Change: PausedMovedAway, Existed: true}, Before: v("m/old", 4)},
	}
	if !slices.Equal(files, wantFiles) {
		t.Errorf("PausedFiles\n got %+v\nwant %+v", files, wantFiles)
	}

	if err := d.m.SetResumedSeq(ctx, 21); err != nil {
		t.Fatal(err)
	}
	if err := d.m.SetResumedSeq(ctx, 30); err != nil {
		t.Fatal(err)
	}
	page, _ = d.list(TimelineQuery{Before: math.MaxInt64, Limit: 10})
	if page[0].ResumedSeq != 21 || page[1].ResumedSeq != 21 || page[2].ResumedSeq != 0 {
		t.Errorf("resumed seqs %d %d %d, want 21 21 0: set once, only on paused rows",
			page[0].ResumedSeq, page[1].ResumedSeq, page[2].ResumedSeq)
	}
}

func queryCount(t *testing.T, d *timelineDB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := d.m.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}
