package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// docSchema returns the schema of record, docs/02-architecture.md section
// 4.2: its first SQL block, the version 1 schema, followed by every
// migration block after it, in order.
func docSchema(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "02-architecture.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(b), "\n### 4.2 ")
	if !ok {
		t.Fatal("docs/02-architecture.md has no section 4.2")
	}
	section, _, _ := strings.Cut(rest, "\n## ")
	var blocks []string
	for {
		_, after, ok := strings.Cut(section, "```sql\n")
		if !ok {
			break
		}
		block, tail, ok := strings.Cut(after, "\n```")
		if !ok {
			t.Fatal("a section 4.2 sql block is not closed")
		}
		blocks = append(blocks, block)
		section = tail
	}
	if len(blocks) != SchemaVersion {
		t.Fatalf("section 4.2 has %d sql blocks (schema and migrations), want one per schema version (%d)", len(blocks), SchemaVersion)
	}
	return strings.Join(blocks, "\n")
}

// rawOpen opens a database file with no pragmas and no migrations, for
// inspecting what OpenMeta left on disk.
func rawOpen(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// docDB builds a database straight from the documented schema.
func docDB(t *testing.T) *sql.DB {
	t.Helper()
	db := rawOpen(t, filepath.Join(t.TempDir(), "doc.sqlite3"))
	if _, err := db.Exec(docSchema(t)); err != nil {
		t.Fatalf("documented schema does not run: %v", err)
	}
	return db
}

var (
	sqlComment = regexp.MustCompile(`--[^\n]*`)
	sqlSpace   = regexp.MustCompile(`\s+`)
	sqlPunct   = regexp.MustCompile(`\s*([(),])\s*`)
)

// normSQL drops comments and layout from a CREATE statement.
func normSQL(s string) string {
	s = sqlComment.ReplaceAllString(s, "")
	s = sqlSpace.ReplaceAllString(s, " ")
	s = sqlPunct.ReplaceAllString(s, "$1")
	return strings.TrimSpace(s)
}

// rowsText runs a query and formats each row as one line.
func rowsText(t *testing.T, q interface {
	Query(string, ...any) (*sql.Rows, error)
}, prefix, query string, args ...any) []string {
	t.Helper()
	rows, err := q.Query(query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		parts := make([]string, len(cols))
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			parts[i] = fmt.Sprintf("%s=%v", cols[i], v)
		}
		out = append(out, prefix+" "+strings.Join(parts, " "))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// describeSchema lists every table, index and constraint of a database: the
// CREATE text without comments, then table_xinfo, foreign_key_list,
// index_list and index_xinfo of every table.
func describeSchema(t *testing.T, db *sql.DB) []string {
	t.Helper()
	var out []string
	type object struct{ typ, name, sql string }
	var objs []object
	rows, err := db.Query(`SELECT type, name, coalesce(sql, '') FROM sqlite_master
		WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var o object
		if err := rows.Scan(&o.typ, &o.name, &o.sql); err != nil {
			t.Fatal(err)
		}
		objs = append(objs, o)
	}
	rows.Close()
	for _, o := range objs {
		out = append(out, fmt.Sprintf("%s %s: %s", o.typ, o.name, normSQL(o.sql)))
		if o.typ != "table" {
			continue
		}
		out = append(out, rowsText(t, db, o.name+" column", `SELECT * FROM pragma_table_xinfo(?)`, o.name)...)
		out = append(out, rowsText(t, db, o.name+" fk", `SELECT * FROM pragma_foreign_key_list(?)`, o.name)...)
		idx := rowsText(t, db, o.name+" index", `SELECT * FROM pragma_index_list(?) ORDER BY name`, o.name)
		out = append(out, idx...)
		var names []string
		r, err := db.Query(`SELECT name FROM pragma_index_list(?) ORDER BY name`, o.name)
		if err != nil {
			t.Fatal(err)
		}
		for r.Next() {
			var n string
			if err := r.Scan(&n); err != nil {
				t.Fatal(err)
			}
			names = append(names, n)
		}
		r.Close()
		for _, n := range names {
			out = append(out, rowsText(t, db, n+" key", `SELECT * FROM pragma_index_xinfo(?)`, n)...)
		}
	}
	return out
}

func assertSchemaMatchesDoc(t *testing.T, db *sql.DB) {
	t.Helper()
	got, want := describeSchema(t, db), describeSchema(t, docDB(t))
	if slices.Equal(got, want) {
		return
	}
	for _, l := range want {
		if !slices.Contains(got, l) {
			t.Errorf("missing: %s", l)
		}
	}
	for _, l := range got {
		if !slices.Contains(want, l) {
			t.Errorf("not in docs/02-architecture.md section 4.2: %s", l)
		}
	}
	if !t.Failed() {
		t.Errorf("schema order differs from the doc:\ngot  %q\nwant %q", got, want)
	}
}

type migrationRow struct {
	version   int
	appliedAt int64
}

func migrationRows(t *testing.T, db *sql.DB) []migrationRow {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		return nil
	}
	rows, err := db.Query(`SELECT version, applied_at_ms FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []migrationRow
	for rows.Next() {
		var r migrationRow
		if err := rows.Scan(&r.version, &r.appliedAt); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func tableNames(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func mustOpen(t *testing.T, dir string) *Meta {
	t.Helper()
	m, err := OpenMeta(context.Background(), dir)
	if err != nil {
		t.Fatalf("OpenMeta: %v", err)
	}
	return m
}

func mustClose(t *testing.T, m *Meta) {
	t.Helper()
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestOpenMetaFreshMatchesDocSchema(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "workspaces", "ws1")
	before := time.Now().UnixMilli()
	m := mustOpen(t, dir)
	after := time.Now().UnixMilli()
	mustClose(t, m)

	db := rawOpen(t, filepath.Join(dir, MetaFileName))
	assertSchemaMatchesDoc(t, db)
	rows := migrationRows(t, db)
	if len(rows) != SchemaVersion {
		t.Fatalf("schema_migrations = %+v, want one row per version up to %d", rows, SchemaVersion)
	}
	for i, r := range rows {
		if r.version != i+1 {
			t.Errorf("schema_migrations row %d = %+v, want version %d", i, r, i+1)
		}
		if r.appliedAt < before || r.appliedAt > after {
			t.Errorf("version %d applied_at_ms = %d, want within [%d, %d]", r.version, r.appliedAt, before, after)
		}
	}
}

func TestOpenMetaReopenIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	m := mustOpen(t, dir)
	mustClose(t, m)
	path := filepath.Join(dir, MetaFileName)
	first := migrationRows(t, rawOpen(t, path))

	db := rawOpen(t, path)
	if _, err := db.Exec(`INSERT INTO paths(id, rel_path, first_seen_seq) VALUES (1, 'a.txt', 1)`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	for range 2 {
		m = mustOpen(t, dir)
		mustClose(t, m)
	}
	db = rawOpen(t, path)
	if got := migrationRows(t, db); !slices.Equal(got, first) {
		t.Errorf("schema_migrations after reopen = %+v, want %+v", got, first)
	}
	var rel string
	if err := db.QueryRow(`SELECT rel_path FROM paths WHERE id = 1`).Scan(&rel); err != nil || rel != "a.txt" {
		t.Errorf("row written before reopen: %q, %v", rel, err)
	}
	assertSchemaMatchesDoc(t, db)
}

func TestOpenMetaPragmasOnEveryConnection(t *testing.T) {
	m := mustOpen(t, t.TempDir())
	defer mustClose(t, m)
	ctx := context.Background()

	// Hold several connections at once so the pool has to open new ones.
	const n = 4
	conns := make([]*sql.Conn, n)
	for i := range conns {
		c, err := m.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		conns[i] = c
	}
	for i, c := range conns {
		var journal string
		var syncMode, busy, fk int
		if err := c.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journal); err != nil {
			t.Fatal(err)
		}
		if err := c.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&syncMode); err != nil {
			t.Fatal(err)
		}
		if err := c.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busy); err != nil {
			t.Fatal(err)
		}
		if err := c.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
			t.Fatal(err)
		}
		if journal != "wal" || syncMode != 2 || busy != busyTimeoutMS || fk != 1 {
			t.Errorf("connection %d: journal_mode=%s synchronous=%d busy_timeout=%d foreign_keys=%d, want wal 2 %d 1",
				i, journal, syncMode, busy, fk, busyTimeoutMS)
		}
		_, err := c.ExecContext(ctx, `INSERT INTO versions(path_id, seq, kind, captured_at_ms) VALUES (99, 1, 1, 0)`)
		if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
			t.Errorf("connection %d: version with unknown path_id: err = %v, want a foreign key error", i, err)
		}
	}
}

func TestOpenMetaRefusesNewerSchema(t *testing.T) {
	dir := t.TempDir()
	mustClose(t, mustOpen(t, dir))
	path := filepath.Join(dir, MetaFileName)
	db := rawOpen(t, path)
	if _, err := db.Exec(`INSERT INTO schema_migrations(version, applied_at_ms) VALUES (?, 0)`, SchemaVersion+1); err != nil {
		t.Fatal(err)
	}
	db.Close()

	m, err := OpenMeta(context.Background(), dir)
	if err == nil {
		m.Close()
		t.Fatal("OpenMeta opened a database with a newer schema")
	}
	var tooNew *SchemaTooNewError
	if !errors.As(err, &tooNew) {
		t.Fatalf("err = %v (%T), want *SchemaTooNewError", err, err)
	}
	if tooNew.Version != SchemaVersion+1 || tooNew.Known != SchemaVersion || tooNew.Path != path {
		t.Errorf("SchemaTooNewError = %+v, want Version %d Known %d Path %s", tooNew, SchemaVersion+1, SchemaVersion, path)
	}
	if rows := migrationRows(t, rawOpen(t, path)); len(rows) != SchemaVersion+1 {
		t.Errorf("schema_migrations changed: %+v", rows)
	}
}

func TestOpenMetaFailingMigrationRollsBack(t *testing.T) {
	ctx := context.Background()
	bad := `CREATE TABLE extra(a INTEGER); INSERT INTO no_such_table VALUES (1);`

	t.Run("v2 fails after v1", func(t *testing.T) {
		dir := t.TempDir()
		m, err := openMeta(ctx, dir, []string{migrations[0], bad})
		if err == nil {
			m.Close()
			t.Fatal("openMeta succeeded with a failing migration")
		}
		db := rawOpen(t, filepath.Join(dir, MetaFileName))
		rows := migrationRows(t, db)
		if len(rows) != 1 || rows[0].version != 1 {
			t.Errorf("schema_migrations = %+v, want only version 1", rows)
		}
		if slices.Contains(tableNames(t, db), "extra") {
			t.Error("table of the failed migration was kept")
		}
		db.Close()
		mustClose(t, mustOpen(t, dir))
	})

	t.Run("v1 fails on a new database", func(t *testing.T) {
		dir := t.TempDir()
		m, err := openMeta(ctx, dir, []string{migrations[0] + bad})
		if err == nil {
			m.Close()
			t.Fatal("openMeta succeeded with a failing migration")
		}
		db := rawOpen(t, filepath.Join(dir, MetaFileName))
		if names := tableNames(t, db); len(names) != 0 {
			t.Errorf("tables after a failed first migration: %v", names)
		}
	})
}

// copyFixture puts testdata/meta_v1.sqlite3 into a fresh workspace dir.
func copyFixture(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "meta_v1.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, MetaFileName), b, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// fixtureCounts are the row counts of testdata/meta_v1.sql.
var fixtureCounts = map[string]int{
	"workspace": 1, "paths": 3, "objects": 3, "chunks": 1, "versions": 3, "events": 1,
	"actions": 1, "checkpoints": 1, "gaps": 1, "restores": 2, "packs": 1, "schema_migrations": 1, "paused_paths": 0,
}

func TestOpenMetaV1Fixture(t *testing.T) {
	dir := copyFixture(t)
	mustClose(t, mustOpen(t, dir))

	db := rawOpen(t, filepath.Join(dir, MetaFileName))
	rows := migrationRows(t, db)
	if len(rows) == 0 || rows[len(rows)-1].version != SchemaVersion || rows[0] != (migrationRow{1, 1766534400000}) {
		t.Errorf("schema_migrations = %+v, want version 1 from the fixture up to %d", rows, SchemaVersion)
	}
	assertSchemaMatchesDoc(t, db)
	var tables int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table'`).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if tables != len(fixtureCounts) {
		t.Errorf("fixture has %d tables, fixtureCounts lists %d", tables, len(fixtureCounts))
	}
	var redo sql.NullInt64
	if err := db.QueryRow(`SELECT redo_batch FROM restores WHERE id = 2`).Scan(&redo); err != nil {
		t.Fatal(err)
	}
	if !redo.Valid || redo.Int64 != 0 {
		t.Errorf("fixture restore 2 redo_batch = %+v, want 0", redo)
	}
	for table, want := range fixtureCounts {
		if table == "schema_migrations" {
			want = SchemaVersion
		}
		var got int
		if err := db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s has %d rows, want %d", table, got, want)
		}
	}
	var rel string
	var size int64
	err := db.QueryRow(`SELECT p.rel_path, v.size FROM versions v JOIN paths p ON p.id = v.path_id
		JOIN objects o ON o.id = v.object_id WHERE v.seq = 3`).Scan(&rel, &size)
	if err != nil || rel != "assets/big.bin" || size != 3145728 {
		t.Errorf("fixture version 3: %q %d %v", rel, size, err)
	}
	// Migration 2 keeps the workspace row: root NULL, protect_secrets 0.
	var paused, root sql.NullString
	var protect int
	err = db.QueryRow(`SELECT paused_at_ms, root, protect_secrets FROM workspace WHERE id = 1`).Scan(&paused, &root, &protect)
	if err != nil || paused.Valid || root.Valid || protect != 0 {
		t.Errorf("fixture workspace row after migration: paused %v root %v protect_secrets %d, %v; want NULL NULL 0", paused, root, protect, err)
	}
	m := mustOpen(t, dir)
	defer mustClose(t, m)
	if info, ok, err := m.Workspace(context.Background()); err != nil || ok {
		t.Errorf("Workspace on a migrated v1 database = %+v, %v, %v; want not ok (root NULL)", info, ok, err)
	}
	// Migration 3 (T1.2.15) gives the kept row the default settings.
	if got, err := m.Settings(context.Background()); err != nil || !reflect.DeepEqual(got, DefaultSettings()) {
		t.Errorf("Settings on a migrated v1 database = %+v, %v; want the defaults", got, err)
	}
}

func TestOpenMetaMigratesV1FixtureForward(t *testing.T) {
	dir := copyFixture(t)
	next := `ALTER TABLE packs ADD COLUMN note TEXT; CREATE TABLE extra(a INTEGER);`
	migs := append(migrations[:len(migrations):len(migrations)], next)
	m, err := openMeta(context.Background(), dir, migs)
	if err != nil {
		t.Fatalf("openMeta with a version %d migration: %v", len(migs), err)
	}
	mustClose(t, m)
	db := rawOpen(t, filepath.Join(dir, MetaFileName))
	rows := migrationRows(t, db)
	if len(rows) != len(migs) || rows[0].version != 1 || rows[len(rows)-1].version != len(migs) {
		t.Fatalf("schema_migrations = %+v, want versions 1 to %d", rows, len(migs))
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM packs WHERE note IS NULL`).Scan(&n); err != nil || n != 1 {
		t.Errorf("packs after the new migration: %d rows, %v", n, err)
	}
	if !slices.Contains(tableNames(t, db), "extra") {
		t.Error("table of the new migration missing")
	}

	// This binary does not know the new version and refuses the database.
	_, err = OpenMeta(context.Background(), dir)
	var tooNew *SchemaTooNewError
	if !errors.As(err, &tooNew) {
		t.Errorf("OpenMeta on a version %d database: err = %v, want *SchemaTooNewError", len(migs), err)
	}
}

// Migration 2 (T1.2.13): registration writes root and protect_secrets
// into the one workspace row; a second write replaces both, and the
// values survive a reopen.
func TestWorkspaceRow(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	m := mustOpen(t, dir)
	if info, ok, err := m.Workspace(ctx); err != nil || ok {
		t.Fatalf("Workspace on a new database = %+v, %v, %v; want not ok", info, ok, err)
	}
	if err := m.SetWorkspace(ctx, "/home/ana/app", false); err != nil {
		t.Fatalf("SetWorkspace: %v", err)
	}
	if err := m.SetWorkspace(ctx, "/home/ana/app", true); err != nil {
		t.Fatalf("SetWorkspace again: %v", err)
	}
	mustClose(t, m)

	m = mustOpen(t, dir)
	defer mustClose(t, m)
	info, ok, err := m.Workspace(ctx)
	if want := (WorkspaceInfo{Root: "/home/ana/app", ProtectSecrets: true}); err != nil || !ok || info != want {
		t.Errorf("Workspace after reopen = %+v, %v, %v; want %+v", info, ok, err, want)
	}
	if err := m.SetWorkspace(ctx, "/home/ana/app", false); err != nil {
		t.Fatal(err)
	}
	if info, _, _ := m.Workspace(ctx); info.ProtectSecrets {
		t.Error("protect_secrets stayed true after it was turned off")
	}
	var rows int
	if err := m.db.QueryRow(`SELECT count(*) FROM workspace`).Scan(&rows); err != nil || rows != 1 {
		t.Errorf("workspace has %d rows, %v; want 1", rows, err)
	}
}

func mode(t *testing.T, path string) fs.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestOpenMetaFileModes(t *testing.T) {
	old := syscall.Umask(0) // so the modes come from the code, not the umask
	defer syscall.Umask(old)

	root := t.TempDir()
	// Odd characters must reach the file system unchanged, not be read as
	// URI syntax.
	dir := filepath.Join(root, "data dir?x=1#y%41", "ws")
	m := mustOpen(t, dir)
	if _, err := m.db.Exec(`INSERT INTO workspace(id) VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, MetaFileName)
	for _, p := range []string{dir, filepath.Dir(dir)} {
		if got := mode(t, p); got != 0o700 {
			t.Errorf("%s: mode %o, want 700", p, got)
		}
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if got := mode(t, p); got != 0o600 {
			t.Errorf("%s: mode %o, want 600", p, got)
		}
	}
	mustClose(t, m)
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "data dir?x=1#y%41" {
		t.Errorf("entries under root: %v", entries)
	}
}

// TestOpenMetaConcurrentMigration opens one v1 database from several
// goroutines that all know a v2 migration: each must succeed and v2 must run
// once. The database exists before, as it does after workspace registration;
// a first open of a new file is done by one opener (the daemon is single
// instance), because two connections switching a new file to WAL at once can
// deadlock and SQLite then fails one with SQLITE_BUSY without waiting.
func TestOpenMetaConcurrentMigration(t *testing.T) {
	dir := t.TempDir()
	m, err := openMeta(context.Background(), dir, migrations[:1])
	if err != nil {
		t.Fatal(err)
	}
	mustClose(t, m)
	migs := []string{migrations[0], `CREATE TABLE extra(a INTEGER);`}
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Go(func() {
			m, err := openMeta(context.Background(), dir, migs)
			if err == nil {
				err = m.Close()
			}
			errs[i] = err
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("open %d: %v", i, err)
		}
	}
	rows := migrationRows(t, rawOpen(t, filepath.Join(dir, MetaFileName)))
	if len(rows) != 2 || rows[1].version != 2 {
		t.Errorf("schema_migrations = %+v, want versions 1 and 2", rows)
	}
}

func TestOpenMetaErrors(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenMeta(ctx, filepath.Join(file, "ws")); err == nil {
		t.Error("OpenMeta under a regular file succeeded")
	}

	garbage := filepath.Join(root, "garbage")
	if err := os.MkdirAll(garbage, 0o700); err != nil {
		t.Fatal(err)
	}
	junk := []byte(strings.Repeat("not a database ", 512))
	if err := os.WriteFile(filepath.Join(garbage, MetaFileName), junk, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenMeta(ctx, garbage); err == nil {
		t.Error("OpenMeta on a file that is not SQLite succeeded")
	}
	if b, _ := os.ReadFile(filepath.Join(garbage, MetaFileName)); string(b) != string(junk) {
		t.Error("OpenMeta changed a file that is not SQLite")
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := OpenMeta(cancelled, t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Errorf("OpenMeta with a cancelled context: err = %v, want context.Canceled", err)
	}
}

// TestOpenMetaRelativeDir is a regression test: a relative dir used to give a
// file URI whose first path segment SQLite read as the authority, after the
// directory and an empty file were already created.
func TestOpenMetaRelativeDir(t *testing.T) {
	for _, dir := range []string{filepath.Join("rel", "ws"), "ws2"} {
		t.Run(dir, func(t *testing.T) {
			cwd := t.TempDir()
			t.Chdir(cwd)
			m, err := OpenMeta(context.Background(), dir)
			if err != nil {
				t.Fatalf("OpenMeta(%q): %v", dir, err)
			}
			mustClose(t, m)
			db := rawOpen(t, filepath.Join(cwd, dir, MetaFileName))
			if rows := migrationRows(t, db); len(rows) != SchemaVersion || rows[len(rows)-1].version != SchemaVersion {
				t.Errorf("schema_migrations = %+v, want versions 1 to %d", rows, SchemaVersion)
			}
			// Nothing was created anywhere else under the working directory.
			var got []string
			err = filepath.WalkDir(cwd, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				rel, _ := filepath.Rel(cwd, p)
				if d.IsDir() && rel != "." && !strings.HasPrefix(dir+string(filepath.Separator), rel+string(filepath.Separator)) {
					got = append(got, rel)
				}
				if !d.IsDir() && filepath.Dir(rel) != dir {
					got = append(got, rel)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 0 {
				t.Errorf("unexpected entries under the working directory: %v", got)
			}
		})
	}
}

// TestMetaDSN checks every connection parameter. The pragma test alone cannot
// see a missing _synchronous: SQLite's compiled default is already FULL.
func TestMetaDSN(t *testing.T) {
	path := "/data dir/ws?#%/meta.sqlite3"
	u, err := url.Parse(metaDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "file" || u.Host != "" || u.Path != path {
		t.Errorf("URI %s: scheme %q host %q path %q, want file, empty, %q", u, u.Scheme, u.Host, u.Path, path)
	}
	want := url.Values{
		"mode":          {"rw"},
		"_busy_timeout": {"5000"},
		"_journal_mode": {"WAL"},
		"_synchronous":  {"FULL"},
		"_foreign_keys": {"1"},
		"_txlock":       {"immediate"},
	}
	if runtime.GOOS == "darwin" {
		want["_pragma"] = []string{"fullfsync(1)", "checkpoint_fullfsync(1)"}
	}
	got := u.Query()
	if !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("DSN parameters = %v, want %v", got, want)
	}
}

// ReadWorkspace reads the row without creating or migrating anything, and
// tells a database that gives no root apart from one that gives a root
// (issue #82).
func TestReadWorkspace(t *testing.T) {
	ctx := context.Background()

	if _, _, err := ReadWorkspace(ctx, t.TempDir()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("no database: err = %v, want fs.ErrNotExist", err)
	}

	withRoot := t.TempDir()
	m := mustOpen(t, withRoot)
	if err := m.SetWorkspace(ctx, "/home/ana/app", true); err != nil {
		t.Fatal(err)
	}
	mustClose(t, m)
	info, ok, err := ReadWorkspace(ctx, withRoot)
	if want := (WorkspaceInfo{Root: "/home/ana/app", ProtectSecrets: true}); err != nil || !ok || info != want {
		t.Errorf("database with a root = %+v, %v, %v; want %+v", info, ok, err, want)
	}

	noRow := t.TempDir()
	mustClose(t, mustOpen(t, noRow))
	if info, ok, err := ReadWorkspace(ctx, noRow); err != nil || ok {
		t.Errorf("database without a row = %+v, %v, %v; want not ok", info, ok, err)
	}

	// Registration writes only absolute clean roots, so any other root is
	// damage, as a NULL root is.
	for _, root := range []string{"", "app", "/home/ana/app/", "/home/ana/../app"} {
		dir := t.TempDir()
		m := mustOpen(t, dir)
		if err := m.SetWorkspace(ctx, root, false); err != nil {
			t.Fatal(err)
		}
		mustClose(t, m)
		if info, ok, err := ReadWorkspace(ctx, dir); err != nil || ok {
			t.Errorf("root %q = %+v, %v, %v; want not ok", root, info, ok, err)
		}
	}

	newer := t.TempDir()
	mustClose(t, mustOpen(t, newer))
	db := rawOpen(t, filepath.Join(newer, MetaFileName))
	if _, err := db.Exec(`INSERT INTO schema_migrations(version, applied_at_ms) VALUES (?, 0)`, SchemaVersion+1); err != nil {
		t.Fatal(err)
	}
	db.Close()
	var tooNew *SchemaTooNewError
	if _, _, err := ReadWorkspace(ctx, newer); !errors.As(err, &tooNew) {
		t.Errorf("newer schema: err = %v, want *SchemaTooNewError", err)
	}

	empty := t.TempDir()
	if err := os.WriteFile(filepath.Join(empty, MetaFileName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{"empty file": empty, "schema v1": copyFixture(t)} {
		path := filepath.Join(dir, MetaFileName)
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if info, ok, err := ReadWorkspace(ctx, dir); err == nil {
			t.Errorf("%s: ReadWorkspace = %+v, %v, nil; want an error", name, info, ok)
		}
		if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
			t.Errorf("%s: ReadWorkspace changed the database (%d to %d bytes, %v)", name, len(before), len(after), err)
		}
	}
}

func TestSchemaVersionIsTen(t *testing.T) {
	if SchemaVersion != 10 {
		t.Fatalf("SchemaVersion = %d, want 10", SchemaVersion)
	}
}

// T1.2.17: Unregister sets unregistered_at_ms, ends the gaps open then
// (a pause's among them), and opens the unregistered gap, which a later
// CloseOpenGaps leaves open. ReadWorkspace and Workspace both give the
// time.
func TestUnregisterRow(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	m := mustOpen(t, dir)
	if err := m.SetWorkspace(ctx, "/home/ana/app", true); err != nil {
		t.Fatal(err)
	}
	if err := m.Pause(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	stopped, err := m.OpenGap(ctx, 1100, 0, "", "daemon_stopped")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Unregister(ctx, 2000); err != nil {
		t.Fatalf("Unregister: %v", err)
	}
	if n, err := m.CloseOpenGaps(ctx, 3000); err != nil || n != 0 {
		t.Errorf("CloseOpenGaps after Unregister = %d, %v; want 0", n, err)
	}
	gaps, err := m.Gaps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var open []Gap
	for _, g := range gaps {
		if g.ToMS == 0 {
			open = append(open, g)
		}
		if g.ID == stopped && g.ToMS != 2000 {
			t.Errorf("daemon_stopped gap = %+v, want it ended at 2000", g)
		}
	}
	if len(open) != 1 || open[0].Reason != GapUnregistered || open[0].FromMS != 2000 || open[0].Scope != "" {
		t.Errorf("open gaps = %+v, want one unregistered gap from 2000", open)
	}
	want := WorkspaceInfo{Root: "/home/ana/app", ProtectSecrets: true, UnregisteredAtMS: 2000}
	if info, ok, err := m.Workspace(ctx); err != nil || !ok || info != want {
		t.Errorf("Workspace = %+v, %v, %v; want %+v", info, ok, err, want)
	}
	mustClose(t, m)
	if info, ok, err := ReadWorkspace(ctx, dir); err != nil || !ok || info != want {
		t.Errorf("ReadWorkspace = %+v, %v, %v; want %+v", info, ok, err, want)
	}
}

// Migration 6 keeps a v5 row, which is registered. ReadWorkspace reads a
// v5 database, which has no unregistered_at_ms, without migrating it.
func TestMigrateV5RowToV6(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	m, err := openMeta(ctx, dir, migrations[:5])
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetWorkspace(ctx, "/home/ana/app", true); err != nil {
		t.Fatal(err)
	}
	mustClose(t, m)
	want := WorkspaceInfo{Root: "/home/ana/app", ProtectSecrets: true}
	if info, ok, err := ReadWorkspace(ctx, dir); err != nil || !ok || info != want {
		t.Errorf("ReadWorkspace of a v5 database = %+v, %v, %v; want %+v", info, ok, err, want)
	}

	m = mustOpen(t, dir)
	defer mustClose(t, m)
	if rows := migrationRows(t, m.db); len(rows) != SchemaVersion || rows[5].version != 6 {
		t.Fatalf("schema_migrations = %+v, want versions 1 to %d", rows, SchemaVersion)
	}
	if info, ok, err := m.Workspace(ctx); err != nil || !ok || info != want {
		t.Errorf("workspace row after migration 6 = %+v, %v, %v; want %+v", info, ok, err, want)
	}
}

// T1.2.15: a workspace row has the section 8 defaults until settings are
// written, and written settings survive a reopen.
func TestSettingsRow(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	m := mustOpen(t, dir)
	if err := m.SetWorkspace(ctx, "/home/ana/app", true); err != nil {
		t.Fatal(err)
	}
	got, err := m.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := Settings{Enabled: true, MaxFileSizeMiB: 32, RetentionDays: 7, Exclude: []string{},
		ProtectGitDir: true, RiskyMinDeletedFiles: 20, RiskyMinChangedMiB: 50}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(DefaultSettings(), want) {
		t.Fatalf("Settings of a new row = %+v, DefaultSettings = %+v; want %+v", got, DefaultSettings(), want)
	}
	quota := 2.5
	set := Settings{Enabled: false, MaxFileSizeMiB: 8, QuotaGiB: &quota, RetentionDays: 30,
		Exclude: []string{"dist/", "*.log"}, ProtectGitDir: false, RiskyMinDeletedFiles: 5, RiskyMinChangedMiB: 1}
	if err := m.SetSettings(ctx, set); err != nil {
		t.Fatal(err)
	}
	mustClose(t, m)

	m = mustOpen(t, dir)
	defer mustClose(t, m)
	if got, err := m.Settings(ctx); err != nil || !reflect.DeepEqual(got, set) {
		t.Errorf("Settings after reopen = %+v, %v; want %+v", got, err, set)
	}
	if info, ok, err := m.Workspace(ctx); err != nil || !ok || info != (WorkspaceInfo{Root: "/home/ana/app", ProtectSecrets: true}) {
		t.Errorf("SetSettings changed the workspace row: %+v, %v, %v", info, ok, err)
	}
	set.QuotaGiB = nil
	if err := m.SetSettings(ctx, set); err != nil {
		t.Fatal(err)
	}
	if got, err := m.Settings(ctx); err != nil || got.QuotaGiB != nil {
		t.Errorf("Settings after a nil quota = %+v, %v; want the default quota (nil)", got, err)
	}
}

// Migration 3 keeps a v2 row (a registered workspace) and gives it the
// default settings.
func TestMigrateV2RowToV3(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	m, err := openMeta(ctx, dir, migrations[:2])
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetWorkspace(ctx, "/home/ana/app", true); err != nil {
		t.Fatal(err)
	}
	mustClose(t, m)

	m = mustOpen(t, dir)
	defer mustClose(t, m)
	if rows := migrationRows(t, m.db); len(rows) != SchemaVersion || rows[2].version != 3 {
		t.Fatalf("schema_migrations = %+v, want versions 1 to %d", rows, SchemaVersion)
	}
	if info, ok, err := m.Workspace(ctx); err != nil || !ok || info != (WorkspaceInfo{Root: "/home/ana/app", ProtectSecrets: true}) {
		t.Errorf("workspace row after migration 3 = %+v, %v, %v", info, ok, err)
	}
	if got, err := m.Settings(ctx); err != nil || !reflect.DeepEqual(got, DefaultSettings()) {
		t.Errorf("Settings after migration 3 = %+v, %v; want the defaults", got, err)
	}
}

// PR #89 review: OpenExistingMeta never creates the directory or the
// database, and migrates one that exists.
func TestOpenExistingMeta(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	missing := filepath.Join(parent, "gone")
	if _, err := OpenExistingMeta(ctx, missing); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("OpenExistingMeta of a missing directory: %v, want fs.ErrNotExist", err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("OpenExistingMeta created %s: %v", missing, err)
	}
	empty := t.TempDir()
	if _, err := OpenExistingMeta(ctx, empty); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("OpenExistingMeta of a directory without a database: %v, want fs.ErrNotExist", err)
	}
	if entries, err := os.ReadDir(empty); err != nil || len(entries) != 0 {
		t.Errorf("OpenExistingMeta wrote into %s: %v, %v", empty, entries, err)
	}

	dir := t.TempDir()
	m, err := openMeta(ctx, dir, migrations[:2])
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetWorkspace(ctx, "/home/ana/app", true); err != nil {
		t.Fatal(err)
	}
	mustClose(t, m)
	m, err = OpenExistingMeta(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer mustClose(t, m)
	if rows := migrationRows(t, m.db); len(rows) != SchemaVersion {
		t.Errorf("schema_migrations = %+v, want versions 1 to %d", rows, SchemaVersion)
	}
	if got, err := m.Settings(ctx); err != nil || !reflect.DeepEqual(got, DefaultSettings()) {
		t.Errorf("Settings after OpenExistingMeta = %+v, %v; want the defaults", got, err)
	}
}

// T1.2.12: gap records. An open gap has no end until it is closed; a
// closed gap keeps its end; at start the gaps left open end at the start
// time; the recent count takes the open ones and those that ended since.
func TestGapRows(t *testing.T) {
	ctx := context.Background()
	m := mustOpen(t, t.TempDir())
	defer mustClose(t, m)
	a, err := m.OpenGap(ctx, 1000, 0, "", "reconcile")
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.OpenGap(ctx, 1500, 0, "src/gen", "backpressure")
	if err != nil {
		t.Fatal(err)
	}
	c, err := m.OpenGap(ctx, 1600, 1600, "a.txt", "unrecorded")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.CloseGaps(ctx, []int64{a}, 2000); err != nil {
		t.Fatal(err)
	}
	if err := m.CloseGaps(ctx, []int64{a}, 9000); err != nil { // already closed: kept
		t.Fatal(err)
	}
	if n, err := m.RecentGaps(ctx, 1700); err != nil || n != 2 {
		t.Errorf("RecentGaps(1700) = %d, %v; want 2 (one ended at 2000, one open)", n, err)
	}
	if n, err := m.CloseOpenGaps(ctx, 3000); err != nil || n != 1 {
		t.Errorf("CloseOpenGaps = %d, %v; want 1", n, err)
	}
	got, err := m.Gaps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []Gap{
		{ID: a, FromMS: 1000, ToMS: 2000, Reason: "reconcile"},
		{ID: b, FromMS: 1500, ToMS: 3000, Scope: "src/gen", Reason: "backpressure"},
		{ID: c, FromMS: 1600, ToMS: 1600, Scope: "a.txt", Reason: "unrecorded"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("gaps = %+v, want %+v", got, want)
	}
	var nulls int
	if err := m.db.QueryRowContext(ctx, `SELECT count(*) FROM gaps WHERE scope IS NULL`).Scan(&nulls); err != nil || nulls != 1 {
		t.Errorf("gaps with a NULL scope: %d, %v; want 1 (the whole workspace)", nulls, err)
	}
}

// T1.2.12: the scrub_corrupt count is the objects rows marked corrupt.
func TestCorruptObjects(t *testing.T) {
	ctx := context.Background()
	m := mustOpen(t, t.TempDir())
	defer mustClose(t, m)
	for i, corrupt := range []int{0, 1, 1} {
		if _, err := m.db.ExecContext(ctx, `INSERT INTO objects(id, kind, plain_len, corrupt) VALUES (?, 0, 1, ?)`,
			[]byte{byte(i)}, corrupt); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := m.CorruptObjects(ctx); err != nil || n != 2 {
		t.Errorf("CorruptObjects = %d, %v; want 2", n, err)
	}
}

// T1.2.12: the time of the last captured version bounds the downtime gap
// after a crash; 0 while nothing was captured.
func TestLastCaptureMS(t *testing.T) {
	ctx := context.Background()
	m := mustOpen(t, t.TempDir())
	defer mustClose(t, m)
	if n, err := m.LastCaptureMS(ctx); err != nil || n != 0 {
		t.Errorf("LastCaptureMS of an empty database = %d, %v; want 0", n, err)
	}
	id, err := m.PathID(ctx, "a", 1)
	if err != nil {
		t.Fatal(err)
	}
	for seq, at := range []int64{500, 900, 700} {
		if _, err := m.db.ExecContext(ctx, `INSERT INTO versions(path_id, seq, kind, captured_at_ms) VALUES (?, ?, 1, ?)`, id, seq+1, at); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := m.LastCaptureMS(ctx); err != nil || n != 900 {
		t.Errorf("LastCaptureMS = %d, %v; want 900", n, err)
	}
}

// Review of T1.5.3, finding 7: the newest capture time of the rows added
// since an id, read without a scan of the whole table.
func TestNewestCaptureSince(t *testing.T) {
	ctx := context.Background()
	m := mustOpen(t, t.TempDir())
	defer mustClose(t, m)
	if last, newest, err := m.NewestCaptureSince(ctx, 0); err != nil || last != 0 || newest != 0 {
		t.Errorf("NewestCaptureSince of an empty database = %d, %d, %v; want 0, 0", last, newest, err)
	}
	id, err := m.PathID(ctx, "a", 1)
	if err != nil {
		t.Fatal(err)
	}
	add := func(seq, at int64) {
		t.Helper()
		if _, err := m.db.ExecContext(ctx, `INSERT INTO versions(path_id, seq, kind, captured_at_ms) VALUES (?, ?, 1, ?)`, id, seq, at); err != nil {
			t.Fatal(err)
		}
	}
	add(1, 500)
	add(2, 900)
	add(3, 700)
	last, newest, err := m.NewestCaptureSince(ctx, 0)
	if err != nil || newest != 900 || last == 0 {
		t.Fatalf("NewestCaptureSince(0) = %d, %d, %v; want 900 and the last id", last, newest, err)
	}
	if l, n, err := m.NewestCaptureSince(ctx, last); err != nil || l != last || n != 0 {
		t.Errorf("NewestCaptureSince(%d) with nothing new = %d, %d, %v; want %d, 0", last, l, n, err, last)
	}
	add(4, 600)
	if l, n, err := m.NewestCaptureSince(ctx, last); err != nil || l <= last || n != 600 {
		t.Errorf("NewestCaptureSince(%d) after one row = %d, %d, %v; want a higher id and 600", last, l, n, err)
	}
	var plan string
	if err := m.db.QueryRowContext(ctx, `EXPLAIN QUERY PLAN `+newestSinceQuery, last).Scan(new(int), new(int), new(int), &plan); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "INTEGER PRIMARY KEY") {
		t.Errorf("query plan %q, want a search by the primary key", plan)
	}
}

// Issue #107: OpenGaps returns the ids in the order of its gaps, so that
// the caller ends the gap of the right file, and writes all of them or
// none.
func TestOpenGaps(t *testing.T) {
	ctx := context.Background()
	m := mustOpen(t, t.TempDir())
	defer mustClose(t, m)
	in := []Gap{
		{FromMS: 1000, Scope: "c", Reason: "read_denied"},
		{FromMS: 1100, ToMS: 1200, Scope: "a", Reason: "unrecorded"},
		{FromMS: 1300, Reason: "reconcile"},
	}
	want := slices.Clone(in)
	ids, err := m.OpenGaps(ctx, in)
	if err != nil || len(ids) != len(in) {
		t.Fatalf("OpenGaps = %v, %v; want %d ids", ids, err, len(in))
	}
	for i := range want {
		want[i].ID = ids[i]
	}
	if got, err := m.Gaps(ctx); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("gaps = %+v, %v; want %+v", got, err, want)
	}

	if _, err := m.db.ExecContext(ctx, `CREATE TRIGGER refuse BEFORE INSERT ON gaps WHEN NEW.scope = 'refused'
		BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	_, err = m.OpenGaps(ctx, []Gap{{FromMS: 1, Scope: "d", Reason: "read_denied"}, {FromMS: 2, Scope: "refused", Reason: "read_denied"}})
	if err == nil {
		t.Fatal("OpenGaps of a refused row: no error")
	}
	if got, err := m.Gaps(ctx); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("gaps after a failed OpenGaps = %+v, %v; want %+v", got, err, want)
	}
}

// Issue #107: CloseGaps ends exactly the gaps of its ids, and leaves one
// closed already as it is.
func TestCloseGaps(t *testing.T) {
	ctx := context.Background()
	m := mustOpen(t, t.TempDir())
	defer mustClose(t, m)
	ids, err := m.OpenGaps(ctx, []Gap{
		{FromMS: 1000, ToMS: 1500, Scope: "closed", Reason: "read_denied"},
		{FromMS: 1000, Scope: "a", Reason: "read_denied"},
		{FromMS: 1000, Scope: "kept", Reason: "read_denied"},
		{FromMS: 1000, Scope: "b", Reason: "read_denied"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.CloseGaps(ctx, []int64{ids[0], ids[1], ids[3]}, 2000); err != nil {
		t.Fatal(err)
	}
	got, err := m.Gaps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []Gap{
		{ID: ids[0], FromMS: 1000, ToMS: 1500, Scope: "closed", Reason: "read_denied"},
		{ID: ids[1], FromMS: 1000, ToMS: 2000, Scope: "a", Reason: "read_denied"},
		{ID: ids[2], FromMS: 1000, Scope: "kept", Reason: "read_denied"},
		{ID: ids[3], FromMS: 1000, ToMS: 2000, Scope: "b", Reason: "read_denied"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("gaps = %+v, want %+v", got, want)
	}
}
