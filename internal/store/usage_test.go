package store

import (
	"context"
	"testing"
)

// T1.5.9: CompactAllPaced also compacts a sealed pack that is more than
// half live, and leaves a pack that is all live.
func TestCompactAllPaced(t *testing.T) {
	smallPacks(t)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	ids := putBlobs(t, s, 11) // packs 1 and 2 sealed, pack 3 open
	sweptRows(t, s, ids[0])   // pack 1 keeps four of five
	if r := compact(t, s.ObjectStore); r != (CompactReport{}) {
		t.Fatalf("Compact = %+v, want a pack four fifths live kept", r)
	}
	var paced int64
	r, err := s.CompactAllPaced(t.Context(), func(_ context.Context, n int64) error {
		paced += n
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.Packs != 1 || r.Moved != 4 || r.Kept != 0 || paced < r.Bytes {
		t.Fatalf("CompactAllPaced = %+v, paced %d; want pack 1 removed, its four live objects moved, its reads paced", r, paced)
	}
	if packExists(s, 1, SealedPackExt) || !packExists(s, 2, SealedPackExt) {
		t.Error("want pack 1 removed and pack 2, all live, kept")
	}
	for i := 1; i < 11; i++ {
		mustGet(t, s, ids[i], blob(i))
	}
	checkLiveBytes(t, s.meta)
	if r, err := s.CompactAllPaced(t.Context(), nil); err != nil || r != (CompactReport{}) {
		t.Fatalf("second CompactAllPaced = %+v, %v; want nothing to do", r, err)
	}
}

// T1.5.9: TopPaths counts each object of a path once, a chunk two versions
// share too, counts an object two paths share for both, and orders by
// bytes; ObjectBytes adds up to the live bytes of the packs.
func TestTopPaths(t *testing.T) {
	g := newGCStore(t)
	big := detBytes(9, 3<<20)
	g.content(t, "big", big, ago(3))
	g.content(t, "big", append(big[:len(big):len(big)], detBytes(10, 1000)...), ago(2))
	g.content(t, "a", detBytes(1, 5000), ago(3))
	g.content(t, "a", detBytes(2, 5000), ago(2))
	g.content(t, "b", detBytes(1, 5000), ago(1)) // the object of a's first version
	g.write(t, "a", VersionTombstone, nil, ago(1))

	top, err := g.meta.TopPaths(t.Context(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(top) != 2 || top[0].Path != "big" || top[1].Path != "a" || top[0].Versions != 2 || top[1].Versions != 3 {
		t.Fatalf("TopPaths = %+v, want big (2 versions) then a (3 versions)", top)
	}
	one := queryInt(t, g.meta, `SELECT stored_len + ? FROM objects WHERE kind = 0 AND plain_len = 5000 LIMIT 1`, RecordHeaderSize+RecordTagSize)
	if top[1].Bytes != 2*one {
		t.Errorf("a has %d bytes, want %d, two records of %d", top[1].Bytes, 2*one, one)
	}
	if top[0].Bytes <= 3<<20 || top[0].Bytes >= 4<<20 {
		t.Errorf("big has %d bytes, want its shared chunks counted once (a little over 3 MiB)", top[0].Bytes)
	}
	all, err := g.meta.TopPaths(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[2].Path != "b" || all[2].Bytes != one {
		t.Errorf("TopPaths = %+v, want b last with the record it shares with a", all)
	}

	ob, err := g.meta.ObjectBytes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	live := queryInt(t, g.meta, `SELECT sum(live_bytes) FROM packs`)
	if ob.Content <= 0 || ob.Chunk <= 3<<20 || ob.Manifest <= 0 || ob.Content+ob.Chunk+ob.Manifest != live {
		t.Errorf("ObjectBytes = %+v, want each kind and a sum of %d", ob, live)
	}
}

// T1.5.9: GapsSince lists the gaps open or ended since a time, newest
// first, up to a limit, with their count; LastVersionMS is the newest
// version's capture time.
func TestGapsSinceAndLastVersion(t *testing.T) {
	g := newGCStore(t)
	if ms, err := g.meta.LastVersionMS(t.Context()); err != nil || ms != 0 {
		t.Fatalf("LastVersionMS of an empty store = %d, %v", ms, err)
	}
	g.content(t, "a", []byte("one"), ago(2))
	g.content(t, "a", []byte("two"), ago(1))
	if ms, err := g.meta.LastVersionMS(t.Context()); err != nil || ms != ago(1) {
		t.Fatalf("LastVersionMS = %d, %v; want %d", ms, err, ago(1))
	}
	for _, gp := range []Gap{
		{FromMS: ago(10), ToMS: ago(9), Reason: "old"},
		{FromMS: ago(3), ToMS: ago(3) + 5, Scope: "src", Reason: "overflow"},
		{FromMS: ago(2), Reason: "open"},
		{FromMS: ago(9), ToMS: ago(1), Reason: "long"},
	} {
		if _, err := g.meta.OpenGap(t.Context(), gp.FromMS, gp.ToMS, gp.Scope, gp.Reason); err != nil {
			t.Fatal(err)
		}
	}
	gaps, n, err := g.meta.GapsSince(t.Context(), ago(7), 2)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 || len(gaps) != 2 || gaps[0].Reason != "open" || gaps[1].Reason != "overflow" || gaps[1].Scope != "src" {
		t.Fatalf("GapsSince = %+v of %d, want open then overflow of 3", gaps, n)
	}
}

// BenchmarkUsage100k is what storage.usage and workspace.report ask the
// database of a workspace of 100k paths with two versions each (T1.5.9).
func BenchmarkUsage100k(b *testing.B) {
	m, err := OpenMeta(b.Context(), b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { m.Close() })
	fillGCStore(b, m, 100_000)
	b.ResetTimer()
	for b.Loop() {
		top, err := m.TopPaths(b.Context(), 20)
		if err != nil || len(top) != 20 {
			b.Fatalf("TopPaths = %d paths, %v", len(top), err)
		}
		if _, err := m.ObjectBytes(b.Context()); err != nil {
			b.Fatal(err)
		}
		if _, err := m.LastVersionMS(b.Context()); err != nil {
			b.Fatal(err)
		}
		if _, _, err := m.GapsSince(b.Context(), 0, 50); err != nil {
			b.Fatal(err)
		}
	}
}
