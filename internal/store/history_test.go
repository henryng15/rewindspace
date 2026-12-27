package store

// Tests of VersionHistories (T1.4.6, bounded by T1.3.9 review, S1).

import (
	"context"
	"slices"
	"testing"
)

// VersionHistories reads, for each path that holds one of the ids, only
// the rows the undo rule needs: from the newest row before the first of
// the ids (by seq) on. A path with no row before it is read whole.
func TestVersionHistoriesFromStart(t *testing.T) {
	d := newTimelineDB(t)
	for seq := int64(1); seq <= 5; seq++ {
		d.version("deep", seq, vContent, seq, 0) // seqs 1 to 5, before the action
	}
	d.version("other", 2, vContent, 1, 0)
	d.version("other", 11, vContent, 1, 0) // another action's, since the start
	d.version("deep", 10, vTombstone, 0, 0)
	d.version("other", 12, vTombstone, 0, 0)
	d.version("new", 13, vContent, 1, 0)
	d.version("deep", 20, vContent, 1, 0) // after the action
	ids := []int64{d.versionID("deep", 10), d.versionID("other", 12), d.versionID("new", 13)}
	hs, err := d.m.VersionHistories(context.Background(), ids)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]int64{}
	first := map[string]int64{}
	for _, h := range hs {
		for _, r := range h.Rows {
			got[h.Path] = append(got[h.Path], r.Seq)
		}
		first[h.Path] = h.FirstSeenSeq
	}
	want := map[string][]int64{"deep": {5, 10, 20}, "other": {2, 11, 12}, "new": {13}}
	for rel, seqs := range want {
		if !slices.Equal(got[rel], seqs) {
			t.Errorf("rows of %s: seqs %v, want %v", rel, got[rel], seqs)
		}
	}
	if len(got) != len(want) || first["deep"] != 1 || first["new"] != 13 {
		t.Errorf("histories %v, first seen %v", got, first)
	}
}

// T1.3.8 review, should-fix 2: PathHistories reads each path from its
// newest version up to the seq on, as VersionHistories does.
func TestPathHistoriesFromSeq(t *testing.T) {
	d := newTimelineDB(t)
	for seq := int64(1); seq <= 5; seq++ {
		d.version("deep", seq, vContent, seq, 0) // seqs 1 to 5, before the pause
	}
	d.version("deep", 10, vTombstone, 0, 0) // the reconcile after the resume
	d.version("new", 12, vContent, 1, 0)    // none up to the seq: all its rows
	d.version("other", 3, vContent, 1, 0)   // not asked for
	hs, err := d.m.PathHistories(context.Background(), []string{"deep", "missing", "new"}, 5)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]int64{}
	for _, h := range hs {
		for _, r := range h.Rows {
			got[h.Path] = append(got[h.Path], r.Seq)
		}
	}
	want := map[string][]int64{"deep": {5, 10}, "new": {12}}
	if len(got) != len(want) || !slices.Equal(got["deep"], want["deep"]) || !slices.Equal(got["new"], want["new"]) {
		t.Errorf("histories %v, want %v", got, want)
	}
}
