-- Fixture of a version 3 metadata database (before migration 4, T1.2.8).
-- Built with: sqlite3 meta_v3.sqlite3 'PRAGMA journal_mode=WAL' '.read meta_v3.sql'
PRAGMA foreign_keys = ON;
BEGIN;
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
  kind INTEGER NOT NULL,                 -- 0 blob, 1 chunked manifest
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
  captured_at_ms INTEGER NOT NULL,       -- wall clock, display only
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

INSERT INTO workspace(id, paused_at_ms) VALUES (1, NULL);
INSERT INTO paths(id, rel_path, first_seen_seq) VALUES
  (1, 'src/main.go', 1),
  (2, 'README.md', 2),
  (3, 'assets/big.bin', 3);
INSERT INTO objects(id, kind, plain_len, pack_id, offset, stored_len, corrupt) VALUES
  (x'0101010101010101010101010101010101010101010101010101010101010101', 0, 12, 1, 16, 124, 0),
  (x'0202020202020202020202020202020202020202020202020202020202020202', 1, 3145728, 1, 140, 200, 0),
  (x'0303030303030303030303030303030303030303030303030303030303030303', 0, 1048576, 1, 340, 1048680, 0);
INSERT INTO chunks(object_id, idx, chunk_id) VALUES
  (x'0202020202020202020202020202020202020202020202020202020202020202', 0, x'0303030303030303030303030303030303030303030303030303030303030303');
INSERT INTO actions(id, kind, parent_id, started_seq, ended_seq, started_at_ms, ended_at_ms, label, actor, confidence) VALUES
  (1, 0, NULL, 1, 4, 1766534400000, 1766534401000, NULL, 'user', NULL);
INSERT INTO events(id, seq, source, at_ms, action_id, payload) VALUES
  (1, 1, 0, 1766534400000, 1, NULL);
INSERT INTO versions(id, path_id, seq, kind, object_id, size, mode, mtime_ns, captured_at_ms, event_id, action_id) VALUES
  (1, 1, 1, 0, x'0101010101010101010101010101010101010101010101010101010101010101', 12, 33188, 1766534400000000000, 1766534400010, 1, 1),
  (2, 3, 3, 0, x'0202020202020202020202020202020202020202020202020202020202020202', 3145728, 33188, 1766534400500000000, 1766534400510, 1, 1),
  (3, 2, 4, 1, NULL, NULL, NULL, NULL, 1766534401000, 1, 1);
INSERT INTO checkpoints(id, seq, at_ms, reason, barrier_ok) VALUES
  (1, 4, 1766534401000, 'manual', 1);
INSERT INTO gaps(id, from_ms, to_ms, scope, reason) VALUES
  (1, 1766534300000, 1766534400000, NULL, 'daemon_down');
INSERT INTO restores(id, state, plan, pre_checkpoint_id, progress, redo_batch, created_at_ms, finished_at_ms) VALUES
  (1, 2, x'a0', 1, 1, NULL, 1766534402000, 1766534403000),
  (2, 4, x'a1', 1, 0, 0, 1766534404000, NULL);
INSERT INTO packs(id, path, size, live_bytes, sealed, scrubbed_at_ms) VALUES
  (1, 'packs/00/0000000001.pack', 1049020, 1049020, 1, NULL);
INSERT INTO schema_migrations(version, applied_at_ms) VALUES (1, 1766534400000);
-- Migrations 2 and 3, then a registered workspace and its schema_migrations rows.
ALTER TABLE workspace ADD COLUMN root TEXT;   -- absolute real path of the workspace root; NULL only in a v1 database
ALTER TABLE workspace ADD COLUMN protect_secrets INTEGER NOT NULL DEFAULT 0;
ALTER TABLE workspace ADD COLUMN enabled INTEGER NOT NULL DEFAULT 1;
ALTER TABLE workspace ADD COLUMN max_file_size_mib INTEGER NOT NULL DEFAULT 32;
ALTER TABLE workspace ADD COLUMN quota_gib REAL;               -- NULL: the default, 5 GiB or 10% of free space
ALTER TABLE workspace ADD COLUMN retention_days INTEGER NOT NULL DEFAULT 7;
ALTER TABLE workspace ADD COLUMN exclude TEXT NOT NULL DEFAULT '[]';  -- JSON array of gitignore patterns, added to the defaults
ALTER TABLE workspace ADD COLUMN protect_git_dir INTEGER NOT NULL DEFAULT 1;
ALTER TABLE workspace ADD COLUMN risky_min_deleted_files INTEGER NOT NULL DEFAULT 20;
ALTER TABLE workspace ADD COLUMN risky_min_changed_mib INTEGER NOT NULL DEFAULT 50;
UPDATE workspace SET root = '/home/ana/app', protect_secrets = 1 WHERE id = 1;
INSERT INTO schema_migrations(version, applied_at_ms) VALUES (2, 1766534400000), (3, 1766534400000);
COMMIT;
