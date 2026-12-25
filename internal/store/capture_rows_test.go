package store

import (
	"bytes"
	"testing"
	"time"
)

// T1.2.12: a version of an object stored with PutReader references that
// object without staging anything, and a Write with an Object is refused
// with content or with a version kind that has no object.
func TestCommitStoredObject(t *testing.T) {
	setGroupLimits(t, time.Hour, 256)
	dir := t.TempDir()
	s := openObjStore(t, dir, testKeys(1))
	pid := newPath(t, s.meta, "big.bin")
	c := newCommitter(t, s)

	content := bytes.Repeat([]byte("streamed "), 1000)
	id, err := s.PutReader(t.Context(), bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	records := packRecords(t, dir)
	v := contentVersion(pid, 3, content)
	p := mustSubmit(t, c, Write{Object: &id, Version: v})
	if _, err := c.Submit(t.Context(), Write{Object: &id, Content: []byte("x"), Version: contentVersion(pid, 4, nil)}); err == nil {
		t.Error("Submit accepted an Object with content")
	}
	if _, err := c.Submit(t.Context(), Write{Object: &id, Version: &Version{PathID: pid, Seq: 5, Kind: VersionTombstone}}); err == nil {
		t.Error("Submit accepted an Object for a tombstone")
	}
	if _, err := c.Submit(t.Context(), Write{Object: &id}); err == nil {
		t.Error("Submit accepted an Object without a version")
	}
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}
	r := mustWait(t, p)
	if r.ObjectID != id || r.VersionID == 0 {
		t.Fatalf("committed %+v, want object %x and a version row", r, id[:4])
	}
	if n := packRecords(t, dir); n != records {
		t.Errorf("%d pack records after the version, want %d: nothing staged", n, records)
	}
	got, ok, err := s.meta.Version(t.Context(), r.VersionID)
	if err != nil || !ok {
		t.Fatalf("Version(%d): %v, %v", r.VersionID, ok, err)
	}
	want := VersionRow{PathID: pid, Seq: 3, Kind: VersionContent, Object: id, HasObject: true, Size: v.Size, Mode: v.Mode, MtimeNS: v.MtimeNS}
	if got != want {
		t.Errorf("Version = %+v, want %+v", got, want)
	}
	mustGet(t, s, id, content)
}

// T1.2.12: PathID inserts a paths row once, with the seq it first got, and
// Version and LastSeq read the versions rows back.
func TestMetaPathIDVersionLastSeq(t *testing.T) {
	setGroupLimits(t, time.Hour, 256)
	s := openObjStore(t, t.TempDir(), testKeys(1))
	ctx := t.Context()
	if n, err := s.meta.LastSeq(ctx); err != nil || n != 0 {
		t.Fatalf("LastSeq of an empty store = %d, %v; want 0", n, err)
	}
	a, err := s.meta.PathID(ctx, "dir/a.txt", 7)
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.meta.PathID(ctx, "dir/a.txt", 9)
	if err != nil || again != a {
		t.Fatalf("second PathID = %d, %v; want %d", again, err, a)
	}
	b, err := s.meta.PathID(ctx, "b.txt", 9)
	if err != nil || b == a {
		t.Fatalf("PathID of another path = %d, %v", b, err)
	}
	var first int64
	if err := s.meta.db.QueryRowContext(ctx, `SELECT first_seen_seq FROM paths WHERE id = ?`, a).Scan(&first); err != nil || first != 7 {
		t.Errorf("first_seen_seq = %d, %v; want 7", first, err)
	}

	c := newCommitter(t, s)
	p1 := mustSubmit(t, c, Write{Version: &Version{PathID: a, Seq: 12, Kind: VersionTombstone, CapturedAtMS: 1}})
	p2 := mustSubmit(t, c, Write{Content: []byte("link/target"), Version: &Version{PathID: b, Seq: 11, Kind: VersionSymlink, CapturedAtMS: 2}})
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}
	r1, r2 := mustWait(t, p1), mustWait(t, p2)
	if n, err := s.meta.LastSeq(ctx); err != nil || n != 12 {
		t.Errorf("LastSeq = %d, %v; want 12", n, err)
	}
	if v, ok, err := s.meta.Version(ctx, r1.VersionID); err != nil || !ok || v != (VersionRow{PathID: a, Seq: 12, Kind: VersionTombstone}) {
		t.Errorf("tombstone row = %+v, %v, %v", v, ok, err)
	}
	if v, ok, err := s.meta.Version(ctx, r2.VersionID); err != nil || !ok || v.Kind != VersionSymlink || !v.HasObject || v.Object != r2.ObjectID {
		t.Errorf("symlink row = %+v, %v, %v; want its object %x", v, ok, err, r2.ObjectID[:4])
	}
	if _, ok, err := s.meta.Version(ctx, r2.VersionID+100); err != nil || ok {
		t.Errorf("Version of an unknown id: %v, %v; want not found", ok, err)
	}
}
