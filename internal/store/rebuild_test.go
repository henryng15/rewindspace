package store

// T1.2.8 part 1: migration 4 (the full stat tuple and the young mark) and
// the read of the latest version of every path for the start rebuild.

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Test (8): a database of the version before migration 4 keeps its rows.
func TestMigrateV3FixtureToV4(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "meta_v3.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, MetaFileName), b, 0o600); err != nil {
		t.Fatal(err)
	}
	m := mustOpen(t, dir)
	defer mustClose(t, m)
	assertSchemaMatchesDoc(t, m.db)
	if info, ok, err := m.Workspace(context.Background()); err != nil || !ok || info.Root != "/home/ana/app" {
		t.Errorf("workspace row = %+v, %v, %v", info, ok, err)
	}
	var n, stamped int
	if err := m.db.QueryRow(`SELECT count(*), count(ctime_ns) + count(inode) + sum(young) FROM versions`).Scan(&n, &stamped); err != nil {
		t.Fatal(err)
	}
	if n != 3 || stamped != 0 {
		t.Errorf("versions after migration 4: %d rows, %d new values set; want 3 rows with NULL ctime_ns and inode, not young", n, stamped)
	}
}

// A migration 4 that stops between its statements leaves nothing behind,
// and the next open applies it whole.
func TestMigrationV4Interrupted(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	migs := append(slices.Clone(migrations[:3]), migrationV4+"\nNOT SQL;")
	if m, err := openMeta(ctx, dir, migs); err == nil {
		mustClose(t, m)
		t.Fatal("openMeta with a failing migration 4 succeeded")
	}
	m := mustOpen(t, dir)
	defer mustClose(t, m)
	if rows := migrationRows(t, m.db); len(rows) != SchemaVersion {
		t.Fatalf("schema_migrations = %+v, want versions 1 to %d", rows, SchemaVersion)
	}
	if _, err := m.db.Exec(`SELECT ctime_ns, inode, young FROM versions`); err != nil {
		t.Error(err)
	}
}

func TestLatestVersions(t *testing.T) {
	ctx := context.Background()
	m := mustOpen(t, t.TempDir())
	defer mustClose(t, m)
	_, err := m.db.Exec(`
		INSERT INTO paths(id, rel_path, first_seen_seq) VALUES (1,'a',1), (2,'gone',1), (3,'missed',1), (4,'bad',1), (5,'none',1);
		INSERT INTO objects(id, kind, plain_len, corrupt) VALUES (zeroblob(32), 0, 1, 0);
		INSERT INTO versions(id, path_id, seq, kind, object_id, size, mode, mtime_ns, ctime_ns, inode, young, captured_at_ms) VALUES
		 (1, 1, 1, 0, zeroblob(32), 1, 33188, 2, NULL, NULL, 0, 0),
		 (2, 1, 2, 0, zeroblob(32), 1, 33188, 2, 3, 4, 1, 0),
		 (3, 2, 3, 1, NULL, NULL, NULL, NULL, NULL, NULL, 0, 0),
		 (4, 3, 4, 0, zeroblob(32), 1, 33188, 2, 3, 4, 0, 0),
		 (5, 3, 5, 3, NULL, NULL, NULL, NULL, NULL, NULL, 0, 0),
		 (6, 4, 6, 0, x'01', 'many', 33188, 2, 3, 4, 0, 0);`)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]LatestVersion{}
	if err := m.LatestVersions(ctx, func(v LatestVersion) { got[v.Path] = v }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d paths, want 4 (a path without a version has none): %+v", len(got), got)
	}
	n := func(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }
	want := LatestVersion{Path: "a", ID: 2, Kind: VersionContent, HasObject: true, Young: true,
		Size: n(1), Mode: n(33188), MtimeNS: n(2), CtimeNS: n(3), Inode: n(4)}
	if got["a"] != want {
		t.Errorf("a = %+v, want %+v", got["a"], want)
	}
	if v := got["gone"]; v.Kind != VersionTombstone || v.Damaged {
		t.Errorf("gone = %+v, want a tombstone", v)
	}
	if v := got["missed"]; v.Kind != VersionMissed || v.ID != 5 || v.LastObject != 4 {
		t.Errorf("missed = %+v, want the marker 5 with last object version 4", v)
	}
	if v := got["bad"]; !v.Damaged || v.ID != 6 {
		t.Errorf("bad = %+v, want damaged", v)
	}
	// A latest version whose object is marked corrupt is damaged too.
	if _, err := m.db.Exec(`UPDATE objects SET corrupt = 1`); err != nil {
		t.Fatal(err)
	}
	if err := m.LatestVersions(ctx, func(v LatestVersion) { got[v.Path] = v }); err != nil {
		t.Fatal(err)
	}
	if !got["a"].Damaged {
		t.Errorf("a with a corrupt object = %+v, want damaged", got["a"])
	}
}

// A write that confirms a young version clears its mark in its group.
func TestCommitterConfirmsYoungVersion(t *testing.T) {
	ctx := context.Background()
	s := openObjStore(t, t.TempDir(), testKeys(1))
	pid := newPath(t, s.meta, "a")
	c := newCommitter(t, s)
	p, err := c.Submit(ctx, Write{Content: []byte("x"), Version: &Version{PathID: pid, Seq: 1, Young: true,
		CtimeNS: sql.NullInt64{Int64: 5, Valid: true}, Inode: sql.NullInt64{Int64: 6, Valid: true}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}
	done, err := p.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	row := func() (young, ctime, inode int64) {
		if err := s.meta.db.QueryRow(`SELECT young, coalesce(ctime_ns, 0), coalesce(inode, 0) FROM versions WHERE id = ?`, done.VersionID).
			Scan(&young, &ctime, &inode); err != nil {
			t.Fatal(err)
		}
		return
	}
	if y, ct, ino := row(); y != 1 || ct != 5 || ino != 6 {
		t.Fatalf("row = young %d, ctime_ns %d, inode %d; want 1, 5, 6", y, ct, ino)
	}
	if _, err := c.Submit(ctx, Write{Confirm: done.VersionID}); err != nil {
		t.Fatal(err)
	}
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}
	if y, _, _ := row(); y != 0 {
		t.Errorf("young = %d after the confirm, want 0", y)
	}
}
