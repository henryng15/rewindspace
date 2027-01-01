package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	_ "modernc.org/sqlite" // registers the pure Go "sqlite" driver
)

// MetaFileName is the metadata database inside a workspace store directory
// (docs/02-architecture.md section 4).
const MetaFileName = "meta.sqlite3"

// migrations holds the forward-only schema migrations. migrations[i] moves
// the schema from version i to version i+1, so the index is the version and
// the list cannot be out of order.
var migrations = [...]string{
	schemaV1,
	migrationV2,
	migrationV3,
	migrationV4,
	migrationV5,
	migrationV6,
	migrationV7,
	migrationV8,
	migrationV9,
	migrationV10,
}

// SchemaVersion is the newest metadata schema version this binary knows.
const SchemaVersion = len(migrations)

// schemaV1 is the schema of record, docs/02-architecture.md section 4.2.
const schemaV1 = `
CREATE TABLE workspace(                   -- one row: this database belongs to one workspace
  id INTEGER PRIMARY KEY CHECK (id = 1),
  paused_at_ms INTEGER                   -- NULL unless paused (P1-FR-93); survives a restart
);

CREATE TABLE paths(
  id INTEGER PRIMARY KEY,
  rel_path TEXT NOT NULL UNIQUE,         -- workspace-relative, '/' separators, NFC
  first_seen_seq INTEGER NOT NULL
);

CREATE TABLE objects(
  id BLOB PRIMARY KEY,                   -- keyed BLAKE3, 32 bytes
  kind INTEGER NOT NULL,                 -- 0 blob, 1 chunked manifest, 2 chunk
  plain_len INTEGER NOT NULL,
  pack_id INTEGER, offset INTEGER, stored_len INTEGER,
  corrupt INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE chunks(                      -- for chunked objects
  object_id BLOB NOT NULL, idx INTEGER NOT NULL, chunk_id BLOB NOT NULL,
  PRIMARY KEY(object_id, idx)
);

CREATE TABLE versions(
  id INTEGER PRIMARY KEY,
  path_id INTEGER NOT NULL REFERENCES paths(id),
  seq INTEGER NOT NULL,                  -- workspace monotonic sequence
  kind INTEGER NOT NULL,                 -- 0 content, 1 tombstone, 2 symlink, 3 missed-marker
  object_id BLOB,                        -- NULL for tombstone and missed-marker
  size INTEGER, mode INTEGER, mtime_ns INTEGER,
  captured_at_ms INTEGER NOT NULL,       -- wall clock: display and retention (GC)
  event_id INTEGER,                      -- source event
  action_id INTEGER,
  UNIQUE(path_id, seq)                   -- one version per path and seq: a retried write is not a second row
);
CREATE INDEX versions_action ON versions(action_id);

CREATE TABLE events(
  id INTEGER PRIMARY KEY,
  seq INTEGER NOT NULL,
  source INTEGER NOT NULL,               -- fs, editor, terminal, git, agent, restore, system
  at_ms INTEGER NOT NULL,
  action_id INTEGER,
  payload BLOB                           -- encrypted CBOR
);

CREATE TABLE actions(
  id INTEGER PRIMARY KEY,
  kind INTEGER NOT NULL,                 -- terminal_command, git_op, editor_session, external_burst,
                                         -- restore, manual_checkpoint, agent_session, agent_turn, tool_call
  parent_id INTEGER REFERENCES actions(id),
  started_seq INTEGER NOT NULL, ended_seq INTEGER,
  started_at_ms INTEGER NOT NULL, ended_at_ms INTEGER,
  label TEXT,                            -- encrypted at rest when it may contain commands
  actor TEXT,                            -- user | agent:<kind>:<session> | unknown
  confidence INTEGER                     -- Phase 2: 3 certain, 2 likely, 1 possible, 0 unknown
);

CREATE TABLE checkpoints(
  id INTEGER PRIMARY KEY, seq INTEGER NOT NULL, at_ms INTEGER NOT NULL,
  reason TEXT NOT NULL, barrier_ok INTEGER NOT NULL
);

CREATE TABLE gaps(
  id INTEGER PRIMARY KEY, from_ms INTEGER NOT NULL, to_ms INTEGER,
  scope TEXT,                            -- NULL whole workspace, else subtree
  reason TEXT NOT NULL
);

CREATE TABLE restores(
  id INTEGER PRIMARY KEY, state INTEGER NOT NULL,  -- planned, applying, committed, rolled_back, failed
  plan BLOB NOT NULL, pre_checkpoint_id INTEGER, progress INTEGER NOT NULL DEFAULT 0,
  redo_batch INTEGER,                              -- batch to rewrite in full after a syncfs error; NULL once it is done
  created_at_ms INTEGER NOT NULL, finished_at_ms INTEGER
);

CREATE TABLE packs(
  id INTEGER PRIMARY KEY, path TEXT NOT NULL, size INTEGER NOT NULL,
  live_bytes INTEGER NOT NULL, sealed INTEGER NOT NULL, scrubbed_at_ms INTEGER
);

CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY, applied_at_ms INTEGER NOT NULL);
`

// migrationV2 adds the registration columns (T1.2.13), docs/02-architecture.md
// section 4.2 "Migration 2".
const migrationV2 = `
ALTER TABLE workspace ADD COLUMN root TEXT;   -- absolute real path of the workspace root; NULL only in a v1 database
ALTER TABLE workspace ADD COLUMN protect_secrets INTEGER NOT NULL DEFAULT 0;
`

// migrationV3 adds the per-workspace settings (T1.2.15), docs/02-architecture.md
// section 4.2 "Migration 3".
const migrationV3 = `
ALTER TABLE workspace ADD COLUMN enabled INTEGER NOT NULL DEFAULT 1;
ALTER TABLE workspace ADD COLUMN max_file_size_mib INTEGER NOT NULL DEFAULT 32;
ALTER TABLE workspace ADD COLUMN quota_gib REAL;               -- NULL: the default, 5 GiB or 10% of free space
ALTER TABLE workspace ADD COLUMN retention_days INTEGER NOT NULL DEFAULT 7;
ALTER TABLE workspace ADD COLUMN exclude TEXT NOT NULL DEFAULT '[]';  -- JSON array of gitignore patterns, added to the defaults
ALTER TABLE workspace ADD COLUMN protect_git_dir INTEGER NOT NULL DEFAULT 1;
ALTER TABLE workspace ADD COLUMN risky_min_deleted_files INTEGER NOT NULL DEFAULT 20;
ALTER TABLE workspace ADD COLUMN risky_min_changed_mib INTEGER NOT NULL DEFAULT 50;
`

// migrationV4 adds the rest of the stat tuple and the young mark
// (T1.2.8), docs/02-architecture.md section 4.2 "Migration 4".
const migrationV4 = `
ALTER TABLE versions ADD COLUMN ctime_ns INTEGER;                  -- NULL: no stat taken (marker, rename, older row)
ALTER TABLE versions ADD COLUMN inode INTEGER;                     -- NULL as ctime_ns
ALTER TABLE versions ADD COLUMN young INTEGER NOT NULL DEFAULT 0;  -- 1: a young read that no later read confirmed
`

// migrationV5 adds the index of the Timeline order (T1.3.6),
// docs/02-architecture.md section 4.2 "Migration 5".
const migrationV5 = `
CREATE INDEX actions_started ON actions(started_seq);  -- timeline.list pages, newest first (P1-NFR-11)
`

// migrationV6 adds the unregister time (T1.2.17, P1-FR-08),
// docs/02-architecture.md section 4.2 "Migration 6".
const migrationV6 = `
ALTER TABLE workspace ADD COLUMN unregistered_at_ms INTEGER;  -- NULL: registered; set: unregistered with its history kept
`

// unregisteredVersion is the schema version that added
// workspace.unregistered_at_ms.
const unregisteredVersion = 6

// migrationV7 adds the indexes of the lookups by pack, by the object of a
// version and by the chunk of a manifest (T1.5.3), docs/02-architecture.md
// section 4.2 "Migration 7".
const migrationV7 = `
CREATE INDEX objects_pack ON objects(pack_id);       -- live bytes and compaction, per pack
CREATE INDEX versions_object ON versions(object_id); -- GC: does a version name this object
CREATE INDEX chunks_chunk ON chunks(chunk_id);       -- GC: does a manifest list this chunk
`

// migrationV8 adds the risky flag of an action and whether a version had
// an event of its own (T1.3.4), docs/02-architecture.md section 4.2
// "Migration 8".
const migrationV8 = `
ALTER TABLE actions ADD COLUMN risky INTEGER NOT NULL DEFAULT 0;     -- 1: the risky action detector found it risky
ALTER TABLE versions ADD COLUMN no_event INTEGER NOT NULL DEFAULT 0; -- 1: no event of its own reported it (ingest, reconcile scan, second read)
`

// migrationV9 is the restore id of a version (T1.4.5): which restore's
// pre-restore copy or own write it is, so the restore stays one action,
// docs/02-architecture.md section 4.2 "Migration 9".
const migrationV9 = `
ALTER TABLE versions ADD COLUMN restore_id INTEGER;  -- NULL: not a restore's; 0: a pre-restore copy of a restore not recorded
CREATE INDEX versions_restore ON versions(restore_id) WHERE restore_id IS NOT NULL;  -- the action of a restore
`

// migrationV10 stores the actions taken while paused (T1.3.8): an actions
// row marked paused, with no version, and the paths of each,
// docs/02-architecture.md section 4.2 "Migration 10".
const migrationV10 = `
ALTER TABLE actions ADD COLUMN paused INTEGER NOT NULL DEFAULT 0;  -- 1: taken while paused: no versions, its paths in paused_paths
ALTER TABLE actions ADD COLUMN resumed_seq INTEGER;                -- of a paused action: the seq when the first reconcile scan after the pause ended
CREATE TABLE paused_paths(
  action_id INTEGER NOT NULL REFERENCES actions(id),
  rel_path TEXT NOT NULL,                -- workspace-relative, as paths.rel_path
  change INTEGER NOT NULL,               -- its last change in the action: 0 deleted, 1 moved away, 2 created, 3 moved in
  existed INTEGER NOT NULL,              -- 1: its first change was a delete or a move away, so it existed before the action
  PRIMARY KEY(action_id, rel_path)
) WITHOUT ROWID;
`

// busyTimeoutMS is how long a connection waits for a lock before SQLITE_BUSY.
// A var so tests can shorten it.
var busyTimeoutMS = 5000

// SchemaTooNewError reports a metadata database written by a newer binary.
type SchemaTooNewError struct {
	Path    string
	Version int // schema version found in the database
	Known   int // newest version this binary knows
}

func (e *SchemaTooNewError) Error() string {
	return fmt.Sprintf("%s has schema version %d, newer than version %d that this binary knows", e.Path, e.Version, e.Known)
}

// Meta is an open workspace metadata database.
type Meta struct {
	db      *sql.DB
	version int // the schema version of the database
}

// OpenMeta opens or creates dir/meta.sqlite3 and migrates it to
// SchemaVersion. A missing dir is created with mode 0700 and a new database
// file with mode 0600; SQLite gives its -wal and -shm files the mode of the
// database file. A database with a newer schema is refused with
// *SchemaTooNewError and left unchanged.
func OpenMeta(ctx context.Context, dir string) (*Meta, error) {
	return openMeta(ctx, dir, migrations[:])
}

// OpenExistingMeta opens dir/meta.sqlite3 for writing and migrates it to
// SchemaVersion, as OpenMeta does, but never creates the directory or the
// file: a missing one is an error matching fs.ErrNotExist (PR #89 review).
func OpenExistingMeta(ctx context.Context, dir string) (*Meta, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve metadata directory: %w", err)
	}
	path := filepath.Join(dir, MetaFileName)
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	// metaDSN opens with mode=rw, so SQLite does not create the file
	// either if it goes away after the Stat.
	db, err := sql.Open("sqlite", metaDSN(path))
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if err := migrate(ctx, db, path, migrations[:]); err != nil {
		db.Close()
		return nil, err
	}
	return &Meta{db: db, version: SchemaVersion}, nil
}

func openMeta(ctx context.Context, dir string, migs []string) (*Meta, error) {
	// metaDSN needs an absolute path: in a relative file URI SQLite reads the
	// first segment as the authority.
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve metadata directory: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create metadata directory: %w", err)
	}
	path := filepath.Join(dir, MetaFileName)
	if err := createFile(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", metaDSN(path))
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if err := migrate(ctx, db, path, migs); err != nil {
		db.Close()
		return nil, err
	}
	return &Meta{db: db, version: len(migs)}, nil
}

// createFile creates path with mode 0600 unless it exists, and syncs the
// directory so the new entry is durable. SQLite would create the file with
// mode 0644 itself, and it syncs the directory only for journal files.
func createFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("sync metadata directory: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("sync metadata directory: %w", err)
	}
	return nil
}

// metaDSN is a SQLite URI for the absolute path. The driver applies the underscore
// parameters on every new connection of the pool: WAL and synchronous=FULL as
// the durability definition requires (docs/01-protection-guarantees.md
// section 3), a busy timeout, foreign keys (section 4.2 declares them) and
// BEGIN IMMEDIATE, so a write transaction takes the write lock when it starts
// instead of failing with SQLITE_BUSY when it first writes. mode=rw never
// creates the file, so it keeps the mode createFile gave it. fullSyncPragmas
// is per OS.
func metaDSN(path string) string {
	q := url.Values{}
	q.Set("mode", "rw")
	q.Set("_busy_timeout", strconv.Itoa(busyTimeoutMS))
	q.Set("_journal_mode", "WAL")
	q.Set("_synchronous", "FULL")
	q.Set("_foreign_keys", "1")
	q.Set("_txlock", "immediate")
	addFullSync(q)
	u := url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}
	return u.String()
}

func addFullSync(q url.Values) {
	for _, p := range fullSyncPragmas {
		q.Add("_pragma", p)
	}
}

// openMetaReadOnly opens dir/meta.sqlite3 for reading only: it never
// creates the file (a missing one is an error matching fs.ErrNotExist)
// and never migrates it. A schema older than minVersion is an error, and
// one newer than SchemaVersion is refused with *SchemaTooNewError.
func openMetaReadOnly(ctx context.Context, dir string, minVersion int) (*Meta, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve metadata directory: %w", err)
	}
	path := filepath.Join(dir, MetaFileName)
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Set("_busy_timeout", strconv.Itoa(busyTimeoutMS))
	addFullSync(q)
	u := url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	v, err := schemaVersion(ctx, db)
	switch {
	case err != nil:
		err = fmt.Errorf("read schema version of %s: %w", path, err)
	case v > SchemaVersion:
		err = &SchemaTooNewError{Path: path, Version: v, Known: SchemaVersion}
	case v < minVersion:
		err = fmt.Errorf("%s has schema version %d, older than version %d", path, v, minVersion)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Meta{db: db, version: v}, nil
}

// migrate applies migs[v:] to a database at version v, one transaction per
// migration, each recording its version in schema_migrations. The version is
// read again inside each transaction, so two openers never apply the same
// migration twice.
func migrate(ctx context.Context, db *sql.DB, path string, migs []string) error {
	v, err := schemaVersion(ctx, db)
	if err != nil {
		return fmt.Errorf("read schema version of %s: %w", path, err)
	}
	for v < len(migs) {
		next, err := migrateOne(ctx, db, migs)
		if err != nil {
			return fmt.Errorf("migrate %s from schema version %d: %w", path, v, err)
		}
		v = next
	}
	if v > len(migs) {
		return &SchemaTooNewError{Path: path, Version: v, Known: len(migs)}
	}
	return nil
}

// migrateOne applies the next migration, if any, and returns the version the
// database is at afterwards.
func migrateOne(ctx context.Context, db *sql.DB, migs []string) (int, error) {
	tx, err := db.BeginTx(ctx, nil) // BEGIN IMMEDIATE, see metaDSN
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	v, err := schemaVersion(ctx, tx)
	if err != nil || v >= len(migs) {
		return v, err
	}
	if _, err := tx.ExecContext(ctx, migs[v]); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at_ms) VALUES (?, ?)`,
		v+1, time.Now().UnixMilli()); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return v + 1, nil
}

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// schemaVersion is the highest version in schema_migrations, or 0 when the
// table does not exist yet.
func schemaVersion(ctx context.Context, q queryer) (int, error) {
	var n int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master
		WHERE type = 'table' AND name = 'schema_migrations'`).Scan(&n); err != nil || n == 0 {
		return 0, err
	}
	var v sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT max(version) FROM schema_migrations`).Scan(&v); err != nil {
		return 0, err
	}
	return int(v.Int64), nil
}

// Close closes the database.
func (m *Meta) Close() error {
	return m.db.Close()
}

// WorkspaceInfo is the workspace row of a workspace database
// (docs/02-architecture.md section 4.2, migration 2).
type WorkspaceInfo struct {
	Root           string // absolute real path of the workspace root
	ProtectSecrets bool
	// UnregisteredAtMS is when the workspace was unregistered with its
	// history kept (migration 6, T1.2.17), 0 while it is registered.
	UnregisteredAtMS int64
}

// Workspace returns the workspace row. ok is false when there is no row or
// its root is NULL (a schema v1 database).
func (m *Meta) Workspace(ctx context.Context) (info WorkspaceInfo, ok bool, err error) {
	var root sql.NullString
	var unregistered sql.NullInt64
	q := `SELECT root, protect_secrets, NULL FROM workspace WHERE id = 1`
	if m.version >= unregisteredVersion {
		q = `SELECT root, protect_secrets, unregistered_at_ms FROM workspace WHERE id = 1`
	}
	err = m.db.QueryRowContext(ctx, q).Scan(&root, &info.ProtectSecrets, &unregistered)
	if errors.Is(err, sql.ErrNoRows) {
		return WorkspaceInfo{}, false, nil
	}
	if err != nil {
		return WorkspaceInfo{}, false, fmt.Errorf("read workspace row: %w", err)
	}
	if !root.Valid {
		return WorkspaceInfo{}, false, nil
	}
	info.Root, info.UnregisteredAtMS = root.String, unregistered.Int64
	return info, true, nil
}

// rootVersion is the schema version that added workspace.root.
const rootVersion = 2

// ReadWorkspace reads the workspace row of dir/meta.sqlite3 without
// creating or migrating anything: it opens the database read-only, and the
// main file is never written (SQLite may still create the -shm file and an
// empty -wal file of a WAL database). A missing database is an error
// matching fs.ErrNotExist. A database too old to hold a root (an empty
// file is version 0) is an error, and one newer than SchemaVersion is
// refused with *SchemaTooNewError. ok is false when there is no row or its
// root is not an absolute clean path (NULL, empty, relative or not clean):
// registration writes only resolved roots, so any other root is damage.
func ReadWorkspace(ctx context.Context, dir string) (info WorkspaceInfo, ok bool, err error) {
	m, err := openMetaReadOnly(ctx, dir, rootVersion)
	if err != nil {
		return WorkspaceInfo{}, false, err
	}
	defer m.Close()
	info, ok, err = m.Workspace(ctx)
	if err != nil || !ok {
		return WorkspaceInfo{}, false, err
	}
	if !filepath.IsAbs(info.Root) || filepath.Clean(info.Root) != info.Root {
		return WorkspaceInfo{}, false, nil
	}
	return info, true, nil
}

// SetWorkspace writes root and protectSecrets into the one workspace row,
// inserting it when there is none. The row's other columns are kept.
func (m *Meta) SetWorkspace(ctx context.Context, root string, protectSecrets bool) error {
	_, err := m.db.ExecContext(ctx, `INSERT INTO workspace(id, root, protect_secrets) VALUES (1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET root = excluded.root, protect_secrets = excluded.protect_secrets`,
		root, protectSecrets)
	if err != nil {
		return fmt.Errorf("write workspace row: %w", err)
	}
	return nil
}

// Settings are the per-workspace settings of docs/02-architecture.md
// section 8 that the daemon stores (migration 3, T1.2.15). protectSecrets
// is not here: it is the protect_secrets column of migration 2
// (WorkspaceInfo).
type Settings struct {
	Enabled        bool
	MaxFileSizeMiB int64
	// QuotaGiB is nil for the default: 5 GiB or 10% of the free space.
	QuotaGiB             *float64
	RetentionDays        int64
	Exclude              []string // gitignore patterns, added to the defaults
	ProtectGitDir        bool
	RiskyMinDeletedFiles int64
	RiskyMinChangedMiB   int64
}

// DefaultSettings are the section 8 defaults, the values of a workspace
// row that no settings.set has changed.
func DefaultSettings() Settings {
	return Settings{Enabled: true, MaxFileSizeMiB: 32, RetentionDays: 7, Exclude: []string{},
		ProtectGitDir: true, RiskyMinDeletedFiles: 20, RiskyMinChangedMiB: 50}
}

// Settings returns the settings of the workspace row. A database without
// the row is an error.
func (m *Meta) Settings(ctx context.Context) (Settings, error) {
	var s Settings
	var quota sql.NullFloat64
	var exclude string
	err := m.db.QueryRowContext(ctx, `SELECT enabled, max_file_size_mib, quota_gib, retention_days, exclude,
		protect_git_dir, risky_min_deleted_files, risky_min_changed_mib FROM workspace WHERE id = 1`).
		Scan(&s.Enabled, &s.MaxFileSizeMiB, &quota, &s.RetentionDays, &exclude,
			&s.ProtectGitDir, &s.RiskyMinDeletedFiles, &s.RiskyMinChangedMiB)
	if err != nil {
		return Settings{}, fmt.Errorf("read workspace settings: %w", err)
	}
	if quota.Valid {
		s.QuotaGiB = &quota.Float64
	}
	// settings.set accepted up to 2147483647 before T1.2.23: a value
	// stored then is applied as the highest limit (spec 1.1).
	s.MaxFileSizeMiB = min(s.MaxFileSizeMiB, MaxFileSizeMiB)
	if err := json.Unmarshal([]byte(exclude), &s.Exclude); err != nil || s.Exclude == nil {
		return Settings{}, fmt.Errorf("read workspace settings: exclude %q is not a JSON array of strings", exclude)
	}
	return s, nil
}

// MaxFileSizeMiB is the highest per-file limit, 1 GiB (spec 1.1).
const MaxFileSizeMiB = 1024

// SetSettings writes s into the workspace row, which must exist. The
// row's other columns are kept.
func (m *Meta) SetSettings(ctx context.Context, s Settings) error {
	exclude := s.Exclude
	if exclude == nil {
		exclude = []string{}
	}
	ex, err := json.Marshal(exclude)
	if err != nil {
		return fmt.Errorf("write workspace settings: %w", err)
	}
	res, err := m.db.ExecContext(ctx, `UPDATE workspace SET enabled = ?, max_file_size_mib = ?, quota_gib = ?,
		retention_days = ?, exclude = ?, protect_git_dir = ?, risky_min_deleted_files = ?, risky_min_changed_mib = ?
		WHERE id = 1`,
		s.Enabled, s.MaxFileSizeMiB, s.QuotaGiB, s.RetentionDays, string(ex),
		s.ProtectGitDir, s.RiskyMinDeletedFiles, s.RiskyMinChangedMiB)
	if err != nil {
		return fmt.Errorf("write workspace settings: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("write workspace settings: no workspace row")
	}
	return nil
}

// PathID returns the id of the paths row of rel, a workspace-relative
// path, inserting the row with first_seen_seq seq when there is none
// (T1.2.12: capture gives the paths rows, docs/02-architecture.md section
// 4.2).
func (m *Meta) PathID(ctx context.Context, rel string, seq int64) (int64, error) {
	return pathID(ctx, m.db, rel, seq)
}

// pathID is Meta.PathID on db, or within the transaction of a group commit
// (Version.Rel).
func pathID(ctx context.Context, db interface {
	execer
	queryer
}, rel string, seq int64) (int64, error) {
	if _, err := db.ExecContext(ctx, `INSERT INTO paths(rel_path, first_seen_seq) VALUES (?, ?)
		ON CONFLICT(rel_path) DO NOTHING`, rel, seq); err != nil {
		return 0, fmt.Errorf("insert paths row: %w", err)
	}
	var id int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM paths WHERE rel_path = ?`, rel).Scan(&id); err != nil {
		return 0, fmt.Errorf("read paths row: %w", err)
	}
	return id, nil
}

// VersionRow is a versions row as capture reads it back.
type VersionRow struct {
	PathID, Seq, Kind int64
	Object            [32]byte // zero when HasObject is false
	HasObject         bool
	Size, Mode        sql.NullInt64
	MtimeNS           sql.NullInt64
	CtimeNS, Inode    sql.NullInt64
}

// Version returns the versions row id. ok is false when there is none.
func (m *Meta) Version(ctx context.Context, id int64) (v VersionRow, ok bool, err error) {
	var obj []byte
	err = m.db.QueryRowContext(ctx, `SELECT path_id, seq, kind, object_id, size, mode, mtime_ns, ctime_ns, inode FROM versions WHERE id = ?`, id).
		Scan(&v.PathID, &v.Seq, &v.Kind, &obj, &v.Size, &v.Mode, &v.MtimeNS, &v.CtimeNS, &v.Inode)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return VersionRow{}, false, nil
	case err != nil:
		return VersionRow{}, false, fmt.Errorf("read versions row %d: %w", id, err)
	case obj == nil:
	case len(obj) != len(v.Object):
		return VersionRow{}, false, fmt.Errorf("read versions row %d: object id of %d bytes", id, len(obj))
	default:
		v.Object, v.HasObject = [32]byte(obj), true
	}
	return v, true, nil
}

// NewerVersion reports whether the path of the versions row id has a row
// with a later seq, such as a missed marker stored after it.
func (m *Meta) NewerVersion(ctx context.Context, id int64) (bool, error) {
	var n int64
	err := m.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM versions v JOIN versions n ON n.path_id = v.path_id AND n.seq > v.seq WHERE v.id = ?)`, id).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("read the rows after versions row %d: %w", id, err)
	}
	return n != 0, nil
}

// LastVersionID returns the id of the newest versions row, 0 when there
// is none. The daemon keeps it for each mount point inside the workspace
// when it first sees the mount (T1.2.16).
func (m *Meta) LastVersionID(ctx context.Context) (int64, error) {
	var n int64
	if err := m.db.QueryRowContext(ctx, `SELECT coalesce(max(id), 0) FROM versions`).Scan(&n); err != nil {
		return 0, fmt.Errorf("read the last version id: %w", err)
	}
	return n, nil
}

// HasPathUnder reports whether a paths row is below the workspace folder
// dir (not dir itself). The daemon asks it for a mount point inside the
// workspace when it lost what it knew of the mount (T1.2.16).
func (m *Meta) HasPathUnder(ctx context.Context, dir string) (bool, error) {
	var ok bool
	// '0' follows '/': the range holds every path that starts with dir/.
	if err := m.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM paths WHERE rel_path > ? AND rel_path < ?)`,
		dir+"/", dir+"0").Scan(&ok); err != nil {
		return false, fmt.Errorf("look for paths under %s: %w", dir, err)
	}
	return ok, nil
}

// LastSeq returns the highest seq stored in the versions, checkpoints,
// events and paths rows, 0 when there are none: capture's workspace
// sequence goes on after it at start, so no later version shares the seq
// of a checkpoint or an event. The paths rows count for stores written
// before a new path's row joined its first version's group commit: such a
// store can hold a row whose first version failed (invariant 4 of
// docs/03-engineering-standards.md section 2.1).
func (m *Meta) LastSeq(ctx context.Context) (int64, error) {
	var n int64
	if err := m.db.QueryRowContext(ctx, `SELECT max(
		(SELECT coalesce(max(seq), 0) FROM versions),
		(SELECT coalesce(max(seq), 0) FROM checkpoints),
		(SELECT coalesce(max(seq), 0) FROM events),
		(SELECT coalesce(max(first_seen_seq), 0) FROM paths))`).Scan(&n); err != nil {
		return 0, fmt.Errorf("read the last seq: %w", err)
	}
	return n, nil
}

// Missed is a missed-version marker to add (spec 2.1).
type Missed struct {
	Path      string // workspace-relative
	Seq, AtMS int64
}

// AddMissed adds the markers in one transaction.
func (m *Meta) AddMissed(ctx context.Context, rows []Missed) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record missed versions: %w", err)
	}
	defer tx.Rollback()
	path, err := tx.PrepareContext(ctx, `INSERT INTO paths(rel_path, first_seen_seq) VALUES (?, ?)
		ON CONFLICT(rel_path) DO NOTHING`)
	if err != nil {
		return fmt.Errorf("record missed versions: %w", err)
	}
	version, err := tx.PrepareContext(ctx, `INSERT INTO versions(path_id, seq, kind, captured_at_ms)
		SELECT id, ?, ?, ? FROM paths WHERE rel_path = ?`)
	if err != nil {
		return fmt.Errorf("record missed versions: %w", err)
	}
	for _, r := range rows {
		if _, err := path.ExecContext(ctx, r.Path, r.Seq); err != nil {
			return fmt.Errorf("record missed versions: %w", err)
		}
		if _, err := version.ExecContext(ctx, r.Seq, VersionMissed, r.AtMS, r.Path); err != nil {
			return fmt.Errorf("record missed versions: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record missed versions: %w", err)
	}
	return nil
}

// Gap is a gaps row (docs/01-protection-guarantees.md section 7): a period
// that was not protected. ToMS is 0 while the gap is open; Scope is empty
// for the whole workspace, else a workspace-relative path.
type Gap struct {
	ID           int64
	FromMS, ToMS int64
	Scope        string
	Reason       string
}

// OpenGap inserts a gap from fromMS with no end yet and returns its id.
// toMS other than 0 inserts a closed gap. An empty scope is the whole
// workspace (NULL).
func (m *Meta) OpenGap(ctx context.Context, fromMS, toMS int64, scope, reason string) (int64, error) {
	res, err := m.db.ExecContext(ctx, `INSERT INTO gaps(from_ms, to_ms, scope, reason) VALUES (?, ?, ?, ?)`,
		fromMS, sql.NullInt64{Int64: toMS, Valid: toMS != 0}, sql.NullString{String: scope, Valid: scope != ""}, reason)
	if err != nil {
		return 0, fmt.Errorf("record gap: %w", err)
	}
	return res.LastInsertId()
}

// AddCheckpoint inserts a checkpoint and the gaps of what it does not
// cover in one transaction, and returns its id.
func (m *Meta) AddCheckpoint(ctx context.Context, seq, atMS int64, reason string, barrierOK bool, gaps []Gap) (int64, error) {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("record checkpoint: %w", err)
	}
	defer tx.Rollback()
	id, err := insertCheckpoint(ctx, tx, seq, atMS, reason, barrierOK, gaps)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("record checkpoint: %w", err)
	}
	return id, nil
}

// insertCheckpoint inserts the checkpoints row and its gaps in tx and
// returns the row's id.
func insertCheckpoint(ctx context.Context, tx *sql.Tx, seq, atMS int64, reason string, barrierOK bool, gaps []Gap) (int64, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO checkpoints(seq, at_ms, reason, barrier_ok) VALUES (?, ?, ?, ?)`,
		seq, atMS, reason, barrierOK)
	if err != nil {
		return 0, fmt.Errorf("record checkpoint: %w", err)
	}
	for _, g := range gaps {
		if _, err := tx.ExecContext(ctx, `INSERT INTO gaps(from_ms, to_ms, scope, reason) VALUES (?, ?, ?, ?)`,
			g.FromMS, g.ToMS, sql.NullString{String: g.Scope, Valid: g.Scope != ""}, g.Reason); err != nil {
			return 0, fmt.Errorf("record checkpoint gap: %w", err)
		}
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("record checkpoint: %w", err)
	}
	return id, nil
}

// OpenGaps inserts gaps as OpenGap does, in one transaction, and returns
// their ids in order.
func (m *Meta) OpenGaps(ctx context.Context, gaps []Gap) ([]int64, error) {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("record gaps: %w", err)
	}
	defer tx.Rollback()
	insert, err := tx.PrepareContext(ctx, `INSERT INTO gaps(from_ms, to_ms, scope, reason) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return nil, fmt.Errorf("record gaps: %w", err)
	}
	ids := make([]int64, len(gaps))
	for i, g := range gaps {
		res, err := insert.ExecContext(ctx, g.FromMS, sql.NullInt64{Int64: g.ToMS, Valid: g.ToMS != 0},
			sql.NullString{String: g.Scope, Valid: g.Scope != ""}, g.Reason)
		if err == nil {
			ids[i], err = res.LastInsertId()
		}
		if err != nil {
			return nil, fmt.Errorf("record gaps: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("record gaps: %w", err)
	}
	return ids, nil
}

// CloseGaps ends the open gaps ids at toMS, in one transaction. A gap
// already closed is left as it is.
func (m *Meta) CloseGaps(ctx context.Context, ids []int64, toMS int64) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("close gaps: %w", err)
	}
	defer tx.Rollback()
	update, err := tx.PrepareContext(ctx, `UPDATE gaps SET to_ms = ? WHERE id = ? AND to_ms IS NULL`)
	if err != nil {
		return fmt.Errorf("close gaps: %w", err)
	}
	for _, id := range ids {
		if _, err := update.ExecContext(ctx, toMS, id); err != nil {
			return fmt.Errorf("close gaps: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("close gaps: %w", err)
	}
	return nil
}

// CloseOpenGaps ends every open gap but that of a pause, an unregister or
// a disabled workspace at toMS and returns how many it ended: at capture start, the gaps a stop
// or a crash left open end there.
func (m *Meta) CloseOpenGaps(ctx context.Context, toMS int64) (int64, error) {
	res, err := m.db.ExecContext(ctx, `UPDATE gaps SET to_ms = ? WHERE to_ms IS NULL AND reason NOT IN (?, ?, ?)`, toMS, GapPaused, GapUnregistered, GapDisabled)
	if err != nil {
		return 0, fmt.Errorf("close gaps: %w", err)
	}
	return res.RowsAffected()
}

// Gaps returns every gaps row, by id.
func (m *Meta) Gaps(ctx context.Context) ([]Gap, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT id, from_ms, to_ms, scope, reason FROM gaps ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("read gaps: %w", err)
	}
	defer rows.Close()
	var out []Gap
	for rows.Next() {
		var g Gap
		var to sql.NullInt64
		var scope sql.NullString
		if err := rows.Scan(&g.ID, &g.FromMS, &to, &scope, &g.Reason); err != nil {
			return nil, fmt.Errorf("read gaps: %w", err)
		}
		g.ToMS, g.Scope = to.Int64, scope.String
		out = append(out, g)
	}
	return out, rows.Err()
}

// RecentGaps counts the gaps open now or ended at or after sinceMS.
func (m *Meta) RecentGaps(ctx context.Context, sinceMS int64) (int64, error) {
	return m.count(ctx, `SELECT count(*) FROM gaps WHERE to_ms IS NULL OR to_ms >= ?`, sinceMS)
}

// GapUnregistered is the reason of the gap of a workspace unregistered
// with its history kept (T1.2.17). It stays open for good.
const GapUnregistered = "unregistered"

// Unregister records that the workspace was unregistered at atMS with its
// history kept (T1.2.17): it sets workspace.unregistered_at_ms, ends every
// open gap there, and opens the unregistered gap, in one transaction.
func (m *Meta) Unregister(ctx context.Context, atMS int64) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record the unregister: %w", err)
	}
	defer tx.Rollback()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE gaps SET to_ms = ? WHERE to_ms IS NULL`, []any{atMS}},
		{`UPDATE workspace SET unregistered_at_ms = ? WHERE id = 1`, []any{atMS}},
		{`INSERT INTO gaps(from_ms, reason) VALUES (?, ?)`, []any{atMS, GapUnregistered}},
	} {
		if _, err := tx.ExecContext(ctx, q.sql, q.args...); err != nil {
			return fmt.Errorf("record the unregister: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record the unregister: %w", err)
	}
	return nil
}

// GapPaused is the reason of the gap of a paused workspace. Unlike the
// other gaps it stays open across daemon restarts, until EndPauseGap.
const GapPaused = "paused"

// GapDisabled is the reason of the gap of a workspace whose setting
// enabled is false (T1.2.23). Like GapPaused it stays open across daemon
// restarts, until EndDisabledGap.
const GapDisabled = "disabled"

// OpenDisabledGap opens the disabled gap at atMS, unless one is open, and
// returns the start of the open one.
func (m *Meta) OpenDisabledGap(ctx context.Context, atMS int64) (int64, error) {
	if _, err := m.db.ExecContext(ctx, `INSERT INTO gaps(from_ms, reason) SELECT ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM gaps WHERE reason = ? AND to_ms IS NULL)`, atMS, GapDisabled, GapDisabled); err != nil {
		return 0, fmt.Errorf("record the disabled gap: %w", err)
	}
	var from int64
	if err := m.db.QueryRowContext(ctx, `SELECT min(from_ms) FROM gaps WHERE reason = ? AND to_ms IS NULL`, GapDisabled).Scan(&from); err != nil {
		return 0, fmt.Errorf("read the disabled gap: %w", err)
	}
	return from, nil
}

// EndDisabledGap ends the open disabled gap, if there is one, at toMS. It
// leaves the gap of a workspace that is still disabled.
func (m *Meta) EndDisabledGap(ctx context.Context, toMS int64) error {
	if _, err := m.db.ExecContext(ctx, `UPDATE gaps SET to_ms = ? WHERE reason = ? AND to_ms IS NULL
		AND EXISTS (SELECT 1 FROM workspace WHERE id = 1 AND enabled <> 0)`, toMS, GapDisabled); err != nil {
		return fmt.Errorf("close the disabled gap: %w", err)
	}
	return nil
}

// PausedAt returns when the workspace was paused in Unix milliseconds, 0
// when it is not paused (P1-FR-93).
func (m *Meta) PausedAt(ctx context.Context) (int64, error) {
	var at sql.NullInt64
	err := m.db.QueryRowContext(ctx, `SELECT paused_at_ms FROM workspace WHERE id = 1`).Scan(&at)
	if err != nil {
		return 0, fmt.Errorf("read the pause: %w", err)
	}
	return at.Int64, nil
}

// Pause records the pause at atMS and opens its gap, in one transaction.
// A pause gap still open, after a resume whose capture did not start, is
// kept instead of a second one.
func (m *Meta) Pause(ctx context.Context, atMS int64) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record the pause: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE workspace SET paused_at_ms = ? WHERE id = 1`, atMS); err != nil {
		return fmt.Errorf("record the pause: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO gaps(from_ms, reason) SELECT ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM gaps WHERE reason = ? AND to_ms IS NULL)`, atMS, GapPaused, GapPaused); err != nil {
		return fmt.Errorf("record the pause gap: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record the pause: %w", err)
	}
	return nil
}

// Resume clears the pause. Its gap stays open until EndPauseGap.
func (m *Meta) Resume(ctx context.Context) error {
	if _, err := m.db.ExecContext(ctx, `UPDATE workspace SET paused_at_ms = NULL WHERE id = 1`); err != nil {
		return fmt.Errorf("clear the pause: %w", err)
	}
	return nil
}

// EndPauseGap ends the open gap of a pause, if there is one, at toMS. It
// leaves the gap of a workspace that is paused.
func (m *Meta) EndPauseGap(ctx context.Context, toMS int64) error {
	if _, err := m.db.ExecContext(ctx, `UPDATE gaps SET to_ms = ? WHERE reason = ? AND to_ms IS NULL
		AND EXISTS (SELECT 1 FROM workspace WHERE id = 1 AND paused_at_ms IS NULL)`, toMS, GapPaused); err != nil {
		return fmt.Errorf("close the pause gap: %w", err)
	}
	return nil
}

// ApplyingRestore returns the id of a restore that is being applied.
func (m *Meta) ApplyingRestore(ctx context.Context) (id int64, ok bool, err error) {
	err = m.db.QueryRowContext(ctx, `SELECT id FROM restores WHERE state = ? ORDER BY id LIMIT 1`, RestoreApplying).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read restores: %w", err)
	}
	return id, true, nil
}

// CorruptObjects counts the objects rows marked corrupt: the stored copies
// that failed verification (status cause scrub_corrupt).
func (m *Meta) CorruptObjects(ctx context.Context) (int64, error) {
	return m.count(ctx, `SELECT count(*) FROM objects WHERE corrupt <> 0`)
}

// LastCaptureMS is the captured_at_ms of the newest version, or 0 when
// there is none.
func (m *Meta) LastCaptureMS(ctx context.Context) (int64, error) {
	return m.count(ctx, `SELECT coalesce(max(captured_at_ms), 0) FROM versions`)
}

// newestSinceQuery is the query of NewestCaptureSince: a range of the
// primary key, not a scan of the table.
const newestSinceQuery = `SELECT coalesce(max(id), ?1), coalesce(max(captured_at_ms), 0) FROM versions WHERE id > ?1`

// NewestCaptureSince returns the newest captured_at_ms of the versions rows
// whose id is above afterID, 0 when there are none, and the highest id of
// them, afterID when there are none. Ids are never used again (GC keeps the
// row with the highest id), so a caller that passes the id it got last
// reads only the rows added since.
func (m *Meta) NewestCaptureSince(ctx context.Context, afterID int64) (lastID, newestMS int64, err error) {
	if err := m.db.QueryRowContext(ctx, newestSinceQuery, afterID).Scan(&lastID, &newestMS); err != nil {
		return 0, 0, fmt.Errorf("newest capture: %w", err)
	}
	return lastID, newestMS, nil
}

// count runs a query that returns one number.
func (m *Meta) count(ctx context.Context, query string, args ...any) (int64, error) {
	var n int64
	if err := m.db.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("count: %w", err)
	}
	return n, nil
}
