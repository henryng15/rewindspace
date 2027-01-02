# 02 - Architecture

![Architecture](diagrams/architecture.svg)

Source: [diagrams/architecture.d2](diagrams/architecture.d2) (render with `d2 --sketch --pad 20 architecture.d2 architecture.svg`).

## 1. Design principles

- **Local-first.** No network access in core paths. Nothing leaves the machine unless the user configures it.
- **The daemon owns the truth.** The extension is a client. Recovery MUST work with VS Code closed (`rws` CLI).
- **One storage core, many uses.** Timeline, step undo, change feed and draft workspaces all read the same journal and object store.
- **Honest over clever.** Every component reports what it could not do (gaps, missed versions, low-confidence attribution).
- **Boring technology where possible.** SQLite, append-only files, JSON-RPC. Novelty is spent only where the problem needs it.

## 2. Process model

| Process | Language | Lifetime | Role |
|---|---|---|---|
| `rewindspaced` | Go | One per OS user, outlives VS Code | Capture, store, restore, GC, trace, feed, drafts |
| VS Code extension | TypeScript | Per VS Code window | UI, VS Code event sources (saves, terminal shell integration, git), daemon launcher |
| `rws` | Go | Short-lived per call (except `rws mcp`) | CLI for recovery, hook handlers for agents, MCP stdio server |

### 2.1 Daemon lifecycle

- The extension checks for a running daemon via the socket. If none, it spawns `rewindspaced` **detached** (new session via `setsid`, stdio to log file), then connects.
- A lock file (`flock` on `$STATE_DIR/daemon.lock`) guarantees a single daemon per user.
- The daemon exits only on explicit `daemon.shutdown`, OS logout, or after 24 h with zero registered workspaces.
- Optional: a systemd user unit (`rws service install`) for users who want it to start at login. WSL distributions without systemd use the spawn path.

### 2.2 Paths

| Purpose | Linux default |
|---|---|
| Store (`$DATA_DIR`) | `$XDG_DATA_HOME/rewindspace` (`~/.local/share/rewindspace`) |
| State, lock, socket (`$STATE_DIR`); `tmp/` holds the temp files of `object.read` (T1.4.7), emptied at daemon start | `$XDG_RUNTIME_DIR/rewindspace` (fallback `~/.local/state/rewindspace/run`) |
| Config (`$CONFIG_DIR`) | `$XDG_CONFIG_HOME/rewindspace` |
| Logs | `$XDG_STATE_HOME/rewindspace/logs` |

The store is kept **outside** the workspace so that `rm -rf <workspace>` does not delete history.

## 3. Components

### 3.1 Data Infrastructure Engine

```
fs events ─┐
VS Code ───┼─► Event Router ─► Path State Table ─► Ingest Queue ─► Reader ─► Hasher ─► Compressor ─► Encryptor ─► Pack Writer ─► fsync
terminal ──┤                         ▲                                                                                    │
git ───────┘                         │                                                                                    ▼
                               Reconcile Scanner                                                         Metadata Journal (SQLite WAL)
                                                                                                                          │
                       Restore Engine ◄── Timeline / History queries ◄───────────────────────────────────────────────────┘
                       GC + Compactor + Scrubber (background; compaction at normal priority and rate-limited, spec 5, owner decision of 2026-12-26)
```

| Component | Responsibility | Key decisions |
|---|---|---|
| **Watcher** | OS notifications (inotify on Linux; FSEvents planned for macOS) | Per-system files, no interface ([ADR 0007](adr/0007-macos-port.md)). Linux: one watch per directory; handles `ENOSPC` and `IN_Q_OVERFLOW` by degrading to scans |
| **Reconcile Scanner** | Full or subtree stat scan comparing `(mode, size, mtime_ns, ctime_ns, inode)` with the Path State Table (phase 1 section 5.4) | Used for initial ingest, overflow recovery, unwatched subtrees (every 30 s, retrying their watches first), barriers |
| **Path State Table** | In-memory map path → last known stat, last durable version, capture state, settle deadline, time of the last event of the change that the last durable read went out for (phase 1 section 5.2) | Rebuilt from SQLite on start; bounded memory (paths interned as a component tree) |
| **Ingest Queue** | Priority queue of paths to capture (the scheduler, phase 1 section 5.4) | Priority: deletions-pending first (tombstones, renames and missed markers: none to read), then reconcile scans, then live changes (events and scan candidates), then during initial ingest untracked/ignored-but-in-scope files, modified tracked files and clean tracked files |
| **Reader + torn-read check** | Read file once, stat before and after | Retry 3 times with backoff; mark `unstable` |
| **Hasher** | Keyed BLAKE3 over plaintext | Object id; dedup lookup before compress/encrypt |
| **Chunker** | Content-defined chunking (FastCDC) for files ≥ 1 MiB | Small files stored whole; large files deduplicate across versions |
| **Compressor** | zstd level 3 | Skip when compression does not save ≥ 5% |
| **Encryptor** | XChaCha20-Poly1305 per record | Random 192-bit nonce per record; key from key manager |
| **Pack Writer** | Append records to the open pack (target 64 MiB), fsync on commit | Packs are immutable once sealed |
| **Metadata Journal** | SQLite WAL, `synchronous=FULL` for version commits | Group commit: batch many versions per transaction (target ≤ 20 ms batch window) |
| **Restore Engine** | Plan, conflict check, journaled apply, resume/rollback | Section 4 of the guarantee spec |
| **GC + Compactor** | Retention, mark-and-sweep of objects, rewrite packs with < 50% live bytes | Never touches the newest durable version of live paths |
| **Scrubber** | Re-read and authenticate packs | Every pack within 7 days, read rate limited, normal priority (T1.5.10) |
| **Key Manager** | Store key in OS keychain; fallback to `0600` key file | WSL usually has no Secret Service: fallback with warning |
| **Status Engine** | Computes Protected / Catching up / Degraded / Paused / Unprotected and gaps | Emits `status.changed` notifications |

### 3.2 AI Agent Runtime Engine (Phases 2-4)

| Component | Phase | Responsibility |
|---|---|---|
| **Agent Event Ingestion** | 2 | Receives hook events from `rws hook <agent>`; normalizes to a common event schema |
| **Trace Builder** | 2 | Builds session → turn → tool call trees; pairs pre/post events |
| **Attribution Engine** | 2 | Joins fs versions with tool calls and terminal commands; assigns actor and confidence |
| **Change Feed** | 3 | Cursor-based queries over durable events; diff rendering with byte budgets |
| **Read Receipt Store** | 3 | What content (hash + line range) each agent session received |
| **Stale Detector** | 3 | Compares receipts with current durable versions before writes |
| **Draft Manager** | 4 | Creates, lists, deletes draft workspaces from a checkpoint |
| **Sandbox Launcher** | 4 | Runs an agent or command confined to a draft (bubblewrap on Linux) |
| **Merge Engine** | 4 | 3-way merge base/live/draft; produces a restore plan |
| **Fork Runner** | 4 | Runs N drafts with a concurrency cap from available memory |

### 3.3 VS Code extension

| Part | VS Code API |
|---|---|
| Timeline tree | `TreeDataProvider` in an own view container (not the proposed Timeline API) |
| Diff | `vscode.diff` command with a `rewindspace:` virtual document `TextDocumentContentProvider` |
| Notifications | `window.showWarningMessage` with actions |
| Status bar | `StatusBarItem` |
| Terminal commands | `window.onDidStartTerminalShellExecution` / `onDidEndTerminalShellExecution` (shell integration) |
| Editor saves | `workspace.onDidSaveTextDocument`, `onWillSaveTextDocument` |
| Git operations | Built-in Git extension API (`vscode.git`), `Repository.state.onDidChange` |
| Settings | `contributes.configuration` |

Note: commands that Claude Code's Bash tool runs do **not** go through a VS Code terminal, so shell integration does not see them. They appear as "external changes" in Phase 1 and become attributed actions in Phase 2 through hooks.

## 4. Storage layout

```
$DATA_DIR/                      # 0700
  store.toml                    # format, store id, created_at_ms; written once at store initialisation
  keys/                         # 0700; master.key (0600) if no keychain, else a `keychain` marker (Phase 1 section 5.9)
  workspaces/<workspace_id>/
    meta.sqlite3                # metadata journal (WAL)
    meta.sqlite3-wal
    alive                       # empty; its modification time says when capture last ran (T1.2.12)
    ingested                    # empty; there once the initial ingest is done (T1.2.8, Phase 1 section 5.3)
    mounts.json                 # mount points inside the workspace, by filesystem id, and the newest version id when each was first seen (T1.2.16, spec 6.3)
    packs/
      00/0000000001.pack        # sealed, immutable
      00/0000000002.pack.open   # current pack, append-only
    gitlinks/                   # hard links to .git immutable objects (section 1.5 of spec), at their workspace paths
    drafts/<draft_id>/          # Phase 4
  workspaces/.new-<id>/         # a registration in progress, a store a purge replaced or is making, or a store being removed (purge, unregister); removed at daemon start
```

**Git links** (`internal/capture/gitlinks.go`, T1.2.14, spec section 1.5): `gitlinks/<rel>` is a hard link to the Git object file at the workspace path `<rel>`, for example `gitlinks/.git/objects/pack/pack-<hash>.pack`. Its directories are created with mode `0700`. The links keep the object's own mode. The daemon makes them (T1.2.19, Phase 1 section 5.4), and `store_bytes` counts a linked file only once no name of it is left outside `gitlinks/`. The quota policy's GC releases the link of an object gone from `.git/` once it left before the retention period began (T1.5.7, Phase 1 section 5.8 step 5): a file with no name left outside `gitlinks/` is judged in place by its change time, which the removal of its last other name set; the link of a file that still has another name (a renamed folder holds it) moves to `gitlinks/.gone/<rel>~<inode>` at the first release that finds it gone, which sets its change time, and a later one removes it once that time is past retention, or moves it back if the file is at its path again.

- **Making a link:** the object is opened below the workspace root with `openat2` (`O_PATH`, `RESOLVE_BENEATH`, `RESOLVE_NO_SYMLINKS`), so no link is followed and only a regular file is linked. It is linked from that descriptor (`linkat` of `/proc/self/fd/<fd>` with `AT_SYMLINK_FOLLOW`), then the directory of the link is `fsync`ed.
- **Same path, new file:** most object names are content hashes, so a link that already points to the same file is kept, and its directory is `fsync`ed again, since the call that made it may have died before its sync. Git rewrites the commit-graph files and `multi-pack-index` through a new file and a rename; the newer file then replaces the link, through a temporary name and a rename, so the link always holds the latest file at that path.
- **Another filesystem:** when the nearest existing directory of the link is on another device than the object, or `linkat` fails with `EXDEV`, nothing is linked or copied and no directory is made, and the object is L0 with the status cause `git_objects_unprotected` (EXPERIENCE status reasons).
- Calling it for each object is the wiring of T1.2.12; restoring from the links is M1.4 and releasing them is retention (M1.5).

**Identifiers and initialisation** (`internal/daemon/register.go`, T1.2.13, issue #23):

- **Store id:** 16 bytes from `crypto/rand`, written as 32 lowercase hex digits. The same 16 bytes are the `store_id` of every pack header (section 4.1.1), and the hex form is the keychain account (Phase 1 section 5.9).
- **Workspace id:** 16 bytes from `crypto/rand`, written as 32 lowercase hex digits. It is the directory name under `workspaces/` and the protocol's `workspace_id`.
- **`store.toml`** holds `format = 1`, `store_id = "<hex>"` and `created_at_ms`, mode `0600`. It is **valid** when `format` is `1` and `store_id` is 32 lowercase hex digits. A file that is not valid is refused and never rewritten: registration fails with `store_damaged`, reason `store_toml_invalid`, also when the store holds no data yet (issue #80).
- **Store initialisation** runs in a `workspace.register` that finds no `store.toml`, and only when the store holds no data yet. The store holds data when `workspaces/` has any entry other than a `.new-*` one (an `<id>` directory, or anything else: the conservative reading), or when `keys/` exists and there is no valid `store.toml.new`. Then a lost `store.toml` is damage, not a new store: registration fails with `store_damaged`, reason `store_toml_missing` (Phase 1 section 6), and nothing is written, because a new store id would not match the old packs and the old key may be unreadable under it (spec section 8, "Store directory deleted"). The steps:
  1. Create `$DATA_DIR` (`0700`) if it is missing, and every missing parent of it (`0700`), one level at a time, and `fsync` the parent of each directory created.
  2. Remove a leftover temp file `store.toml.new.tmp`. Write a new store id to `store.toml.new` through that temp file, `fsync` it, rename it, then `fsync` `$DATA_DIR`, so the id is durable before any key exists. If a valid `store.toml.new` is already there, reuse its id. A torn or invalid one is replaced. Without this, a crash after step 3 would leave a key under an id that nothing names, and the keychain marker would make every retry fail with `ErrKeyUnavailable`.
  3. `CreateMasterKey` with that id.
  4. Rename `store.toml.new` to `store.toml`, then `fsync` `$DATA_DIR`.

  `CreateMasterKey` therefore runs only before `store.toml` exists, and a retry after a crash at any step ends with one store id and one key.
- **Store check** (issue #80): every `workspace.register` checks `store.toml` first, before the lookup in the map from root to id, so a registered root on a damaged store gets `store_damaged` too. The store is **damaged** when `store.toml` is not valid, or is missing while the store holds data. The `reason` of the error is `store_toml_invalid` or `store_toml_missing`. The third reason, `workspace_unreadable`, does **not** mean a damaged store: it is a refusal of new roots while a workspace database cannot be read (Lookup below). The store stays open, registered roots keep working, and the rules of daemon start on a damaged store below do not apply to it (issue #82).
- **Daemon start on a damaged store:** the daemon does not open the store. It serves as usual, writes nothing under `$DATA_DIR` (no `.new-*` cleanup, no migration) and builds no map; every `workspace.register` fails with `store_damaged`, and status (T1.2.12) shows Unprotected with the cause `store_damaged` (EXPERIENCE). It is not `store_deleted`, whose copy says the history is gone: here the packs and databases may be intact and only `store.toml` is lost or unreadable. A registration that later finds a valid `store.toml` opens the store as daemon start does, and so captures every registered workspace (T1.6.1).
- **Permission check** (P1-FR-81, `internal/daemon/permissions.go`, T1.6.1): at daemon start, before the store check, and at every `workspace.register`, the daemon walks `$DATA_DIR` without following links (a `$DATA_DIR` that is itself a symlink is followed). Every directory and file must be owned by the user and have no group or other bits, so directories are at most `0700` and files at most `0600` (a sealed pack is `0400`); a symbolic link is refused, and so is a folder that cannot be read (`0000`, `0300`) or entered (`0600`, `0400`), since it cannot be checked, and a `$DATA_DIR` that is not a directory. The files under `workspaces/<id>/gitlinks/` share the inode and the mode of the user's Git objects (normally `0444`) and are not checked; the directories there are. The check changes nothing: no mode is tightened, and the files under `gitlinks/` are never `chmod`ed. A store that fails it is **refused**. At start the daemon does not open it and writes nothing under `$DATA_DIR`, as on a damaged store. At a registration every running capture stops, as at a daemon stop (with its `daemon_stopped` gap), and each workspace that had one gets a `status.changed`. While the store is refused, status shows Unprotected with the cause `store_permissions` for every workspace, and `workspace.register`, `settings.set`, `workspace.pause`, `workspace.resume`, `timeline.list`, `history.purge.prepare` and `history.purge` fail with `store_permissions` (`-32006`), whose data names the first entry found; the daemon log names it too. No method loads a refused store (loading removes `.new-*` folders), purge hands out no token and deletes nothing. The first registration that finds the store fixed opens it as daemon start does, and captures every registered workspace, also when the store was loaded before it was refused. The check does not run on a timer: a store made wider while the daemon runs is found at the next registration or start. A walk that fails for another reason (`EIO`) refuses the store at start in the same way, with the same cause; at a registration it fails that registration with an internal error and changes nothing else.
- **Workspace creation** is atomic. Its steps:
  1. Create `workspaces/.new-<id>/` (`0700`). When `workspaces/` itself is new, `fsync` `$DATA_DIR` after creating it.
  2. Open its `meta.sqlite3` with `OpenMeta`, which migrates it to the newest schema.
  3. Insert the `workspace` row with `root` and `protect_secrets`, then close the database.
  4. Rename the directory to `workspaces/<id>/`, then `fsync` `workspaces/`.

  A registration that fails with an error removes its own `.new-<id>` directory. A crash leaves at most one, which daemon start removes, and the client's retry registers again.
- **Lookup:** at start, on a store that is not damaged, the daemon removes every `workspaces/.new-*` entry (one it cannot remove is logged and left for the next start, and the store still opens: T1.6.3), then reads `workspace.root` from every `workspaces/<id>/meta.sqlite3` and keeps a map from root to id. Each database is opened **read-only** (issue #82), so start creates no schema and migrates nothing in it; SQLite may still create the `-shm` file and an empty `-wal` file of a WAL database, but the main file is not written. A workspace database is migrated when the daemon opens it to write, at a registration of its root and, from T1.2.12, by capture. A directory without `meta.sqlite3` is skipped with a log line and left as it is. Every other database that does not give a root is **unreadable**: one that does not open, an empty (0-byte) file, a schema older than version 2 (no `root` column), no `workspace` row, a root that is not an absolute clean path (NULL, empty, relative, or changed by cleaning, as `filepath.Clean` does), a row that cannot be read (a corrupt file, `EACCES`, `EIO`, a lock held past the busy timeout) and a schema newer than the binary. Registration always writes the row before the rename that makes a workspace directory, so none of these is a state the daemon leaves behind: each is damage, and its root is unknown. It is not skipped, because a registration of that root would otherwise get a second id (PR #81 review, issue #82), and nothing is written into it. The store stays loaded for the workspaces that open. While an unreadable workspace exists, `workspace.register` of a root that is not in the map fails with `store_damaged`, reason `workspace_unreadable`, and writes nothing; a root that is in the map registers as usual. Each registration first opens the unreadable workspaces again, so one that opens later joins the map, and the error stops once none is left. A registered root whose `workspaces/<id>/meta.sqlite3` is gone while the daemon runs is registered again under a new id, as the next start would do; the old directory is not recreated. Only the write paths migrate a workspace database: a re-register (its `protect_secrets`), and `settings.set` together with the first load of a workspace's state (T1.2.15). Each opens the database with `store.OpenExistingMeta`, which never creates a missing directory or file: a database that is gone makes `settings.set` reject the id with `-32602` and drop the cached state (PR #89 review). Every `settings.set` runs the store check first, also when the state is cached, so a store that lost its `store.toml` gets `store_damaged`. Registrations run one at a time, so two calls for the same root get one id. Identity is by path (spec section 8): a new folder created at a registered root's path is that workspace, and its history is offered for restore. Unregistering takes a workspace out of the map for good (below).

- **Unregister** (`internal/daemon/unregister.go`, T1.2.17, P1-FR-08, issue #79): `workspace.unregister` stops the capture of the workspace. With `keep_history = true` it sets `workspace.unregistered_at_ms` (migration 6), ends the open gaps and opens a gap with reason `unregistered` that stays open, in one transaction. Lookup reads `unregistered_at_ms` with the root (a database older than migration 6 is registered) and keeps an unregistered workspace out of the map, in a list of its own: its root registers again under a new id, its history stays readable by id, and it is never captured. With `keep_history = false` its store is removed as a purge removes the store of no protected folder: renamed to `workspaces/.new-<x>/`, `workspaces/` `fsync`ed, then removed; a crash after the rename leaves the `.new-<x>`, which the next start on a store that is not damaged removes.

- **Purge** (`internal/daemon/purge.go`, T1.6.3, [Phase 1 section 5.12](phases/phase-1-workspace-protection.md#512-purge-t163-p1-fr-83)): the history of a workspace is replaced by an empty store that keeps its workspace row, through `workspaces/.new-<x>/` and one `renameat2(RENAME_EXCHANGE)` (macOS: `renameatx_np(RENAME_SWAP)`, `ENOTSUP` on an unsupported volume) with `workspaces/<id>/`; the old store, then named `.new-<x>`, is removed, by the next start if the purge cannot. A purge of all also removes every other workspace folder that no registered root uses (database unreadable or missing, also while the daemon runs, or a duplicated root), and the store of every workspace unregistered with its history kept, which a purge of its id removes too (T1.2.17).

### 4.1 Pack record format (version 1)

```
record := magic(u32 "RWSR") | version(u8) | kind(u8: blob|chunk|manifest)
          | object_id(32 bytes) | plain_len(u64) | stored_len(u32)
          | flags(u8: zstd|encrypted) | nonce(24 bytes) | payload(stored_len) | tag(16 bytes)
```

Byte layout (codec: `internal/store/pack_record.go`, golden records: `internal/store/testdata/pack_record_v1_*.hex`):

| Offset | Size | Field | Encoding |
|---|---|---|---|
| 0 | 4 | `magic` | ASCII `RWSR` |
| 4 | 1 | `version` | `1` |
| 5 | 1 | `kind` | `0` blob, `1` chunk, `2` manifest |
| 6 | 32 | `object_id` | keyed BLAKE3 of the plaintext, as given by the caller |
| 38 | 8 | `plain_len` | little-endian; at most 2^32 - 1 |
| 46 | 4 | `stored_len` | little-endian; payload length without the tag |
| 50 | 1 | `flags` | bit 0 `zstd`, bit 1 `encrypted`; other bits MUST be 0 |
| 51 | 24 | `nonce` | random per record (XChaCha20-Poly1305) |
| 75 | `stored_len` | `payload` | ciphertext of the (compressed) plaintext |
| 75 + `stored_len` | 16 | `tag` | Poly1305 tag |

- **Associated data** is bytes 0-50 (every header field before the nonce), so a change to any header byte, including both lengths and the flags, fails authentication.
- **Every record is encrypted** (P1-FR-34): a record with the `encrypted` bit clear is rejected, never read as plaintext.
- **Compression:** zstd level 3 with a window of at most 4 MiB (frames with an 8 MiB window, written before T1.5.11, still decode), exactly one frame, used only when it saves at least 5% (P1-FR-33). Decode rejects a payload that is not exactly one frame (a second frame, a skippable frame or trailing bytes) as malformed. Without `zstd`, `plain_len` MUST equal `stored_len`.
- **Decode order:** structural header checks, exact record length, AEAD open, then zstd. Decompression runs only on authenticated bytes and stops at `plain_len` bytes; output of another length is rejected.
- **Errors:** truncated, bad magic, unsupported version, malformed (kind, flags, lengths, zstd) and authentication failed (tampering or wrong key).
- Record `kind` values are not `objects.kind` values (section 4.2); the object store maps one to the other: record kind `0` blob is `objects.kind` `0`, record kind `2` manifest is `objects.kind` `1` and record kind `1` chunk is `objects.kind` `2`.
- Records are self-describing so a pack can be **re-indexed without SQLite** (disaster recovery tool `rws fsck --reindex`).
- A pack header holds `store_id` and pack sequence; a pack footer (written on seal) holds a record count and a BLAKE3 of the file.

### 4.1.1 Pack file format (version 1)

```
pack := header | record* | footer?        # footer only in a sealed pack
```

Byte layout (writer, reader and recovery: `internal/store/pack.go`). All integers are little-endian.

| Part | Offset | Size | Field | Encoding |
|---|---|---|---|---|
| header | 0 | 4 | `magic` | ASCII `RWSP` |
| header | 4 | 1 | `version` | `1` |
| header | 5 | 16 | `store_id` | the store id of `store.toml` |
| header | 21 | 8 | `seq` | pack sequence; MUST equal the sequence in the file name |
| records | 29 | | `record*` | records of section 4.1, back to back |
| footer | size - 44 | 4 | `magic` | ASCII `RWSF` |
| footer | size - 40 | 8 | `record_count` | number of records |
| footer | size - 32 | 32 | `hash` | unkeyed BLAKE3-256 of every file byte before this field |

- **File names:** `<seq>.pack.open` while the pack takes appends, `<seq>.pack` once sealed, `<seq>.pack.damaged` for an open pack set aside with a hole in the middle or a record that fails authentication (below), `seq` in at least 10 decimal digits, zero-padded to 10 and no further. Any other spelling of the same sequence (`1.pack.open`, `01.pack.open`) is refused, so each sequence has exactly one name of each kind. A damaged pack is read like an open pack (no footer), takes no appends and is never the newest open pack; it keeps every byte until compaction (T1.5.2) removes it. The caller picks the directory (`packs/00/` in the layout above). New directories are `0700`, new pack files `0600`, sealed packs `0400`.
- **Append** writes one complete record at the end and returns its offset and length; it does not `fsync`. The caller calls `Sync` (spec section 3, step 1) before it commits metadata that references the record. Creating a pack `fsync`s its header and its directory (step 2), and the directory's parent, also when the directory exists, since an earlier attempt may have created it and failed to sync that parent; the object store does this once per open (issue #42).
- **Seal** at `MaxPackSize` = 64 MiB, footer included (P1-FR-31): a record that would not fit seals the pack and is refused, so the caller appends it to the next pack. An empty pack takes one record of any size. Seal order: write the footer, `fsync`, `chmod 0400`, `fsync`, link `.pack` to the file, remove `.pack.open`, `fsync` the directory. Link then unlink is a rename that never replaces an existing `.pack`; a crash between the two leaves both names on one file, and recovery removes the open name. A sealed pack is never written or replaced: creating or sealing a pack whose `.pack` name exists fails.
- **Open-pack recovery** (on reopen after a crash): scan records from the header and stop at the first truncated or malformed record (structure only, no key needed, so a wrong key cannot truncate anything). Only a **torn tail** is cut: if no structurally valid record header starts anywhere after the stop point, truncate the file to the valid prefix, `fsync` it and report the number of bytes cut. A bad record with a record header after it is a **hole**, corruption and not a torn write: recovery reports it as corrupt (`ErrPackCorrupt`) and cuts nothing. The object store then sets the pack aside (T1.1.9, issue #35): it `fsync`s the file once, renames it to `<seq>.pack.damaged` (never over an existing file) and `fsync`s the directory. A read-only mode would not do as the mark, since a read-only `.pack.open` means a seal stopped before its rename (below). A crash during the set-aside leaves the pack under its open name, so the next open finds the same damage and sets it aside again, or under its damaged name with a `packs` row that still has the open name, which the next open records (section 4.2, Open). A header cut short by a crash during create is rewritten if it is a prefix of the expected header. Recovery also `fsync`s the directory, since the crash may have come before create did. A read-only `.pack.open` means a seal stopped before its rename: its footer is verified and the rename is finished. A bad header, another `store_id` or a sequence that differs from the file name is an error and the file is left alone.
- **Authentication at reopen** (issue #88, owner decision of 2026-12-25): recovery checks structure only, since the pack layer has no key. So when the object store reopens its newest writable open pack, after recovery cut any torn tail, it reads every record of the pack once more and authenticates it with the store's AEAD key (the AEAD open of `Decode`, without decompression or the id check that `Fsck` adds). A record that authenticates was written with the key, so accidental damage cannot pass, and the cost is bounded by the pack size, not by the plaintext, which compression can make much larger. A record that fails sets the pack aside as `<seq>.pack.damaged` exactly as a hole does (same steps, same crash rules, same marks in section 4.2, Open), and new records go to a new open pack. Without this pass, a record damaged while no writer held the pack (a bad sector, a stray write) would be folded into the footer hash at the next seal, and `Verify` would pass on it from then on. A permission or other I/O error during the pass is not damage: the open fails and nothing is changed. The pass costs one read and one decrypt of at most one pack (64 MiB) per open: measured on REF-WSL over a full open pack, `OpenObjectStore` takes about 50 ms more with 16,027 random 4 KiB blobs (91 ms instead of 41 ms), 29 ms more with 63 random 1 MiB blobs and 96 ms more with 101,220 compressible 4 KiB blobs. A torn tail is still only cut and never sets a pack aside: it holds no whole record, so the pass never sees it. A record that a power loss left whole in length but not in content, which was never `fsync`ed and so is not referenced, fails the pass and sets the pack aside: that loses no byte, and `Fsck` reports the same record as damage anyway (issue #86). A read-only `.pack.open` (a seal that stopped before its rename) is not checked again: its footer is verified, and its records were checked when their writer opened the pack or were appended by that writer. Damage that comes while a writer holds the pack, between an append and the seal, is not found by this pass: `Fsck` and the scrubber (T1.5.5) find it. A wrong key would fail every record, set the pack aside and mark every object in it corrupt, but it changes no byte of the pack, and a `Fsck` or `Reindex` with the right key clears the marks, and a store key is refused at load when it is damaged (Phase 1 section 5.9), so only a valid key of another store could do this.
- **Sealed packs** are verified (records fill the space up to the footer, `record_count` matches, `hash` matches) by `Verify`, which `fsck` and the scrubber use. A sealed pack that fails is reported as corrupt and never truncated.

### 4.1.2 Chunking and manifests (version 1)

Content of at least 1 MiB is cut into chunks by FastCDC (P1-FR-35, `internal/store/chunk.go`, T1.1.5). The parameters and the gear table fix every boundary, so they never change: other values would cut the same content into other chunks and lose the dedup with everything stored before. A golden test pins the table and the boundaries of a seeded input.

| Parameter | Value |
|---|---|
| Threshold | content of 1 MiB (2^20 bytes) or more is chunked; shorter content is one blob record |
| Minimum chunk | 256 KiB: no cut point is tested before it (cut-point skipping) |
| Normal chunk | 1 MiB: below it the hash must match `maskS`, from it on `maskL` (normalized chunking, level 2) |
| Maximum chunk | 4 MiB: the chunk is cut there at the latest |
| `maskS`, `maskL` | the top 22 and the top 18 bits of the 64-bit hash |
| Hash | gear hash `fp = (fp << 1) + gear[byte]` (mod 2^64), reset to 0 at each chunk start, first byte at the minimum offset; a cut follows the byte where `fp & mask == 0` |
| Gear table | 256 `uint64`: the first 2048 bytes of the unkeyed BLAKE3 extended output of the ASCII seed `rewindspace fastcdc gear v1`, entry `i` little-endian at bytes `8i` to `8i+7` |

- **Records:** each chunk is a `chunk` record whose `object_id` is the keyed BLAKE3 of the chunk; a chunk already stored, as a chunk or as a blob with the same bytes, is not written again (chunk-level dedup, also inside one file). Then one `manifest` record whose `object_id` is the keyed BLAKE3 of the whole content.
- **Manifest plaintext:** `(chunk_id(32 bytes) | chunk_len(u32 little-endian))*`, one entry per chunk in content order, at least two entries, none with length 0 and none longer than the 4 MiB maximum chunk. The content length is the sum of `chunk_len`. Manifests are self-describing like every record, so `--reindex` can rebuild the `objects` and `chunks` rows from the packs.
- **One chunk is a blob:** content of 1 MiB or more that FastCDC cuts into one chunk (no cut point before its end or 4 MiB) is a blob record, since a one-chunk manifest would share its chunk's id.
- **A chunk is never a manifest:** cutting starts afresh at every boundary, so content that FastCDC cuts into several chunks is cut at the same points inside any larger content, and no chunk equals it. `Get` treats a chunk whose row says manifest as corrupt.
- **Memory:** `Put` and `Get` hold the whole content in memory, so they are for small content only; the per-file size limit (P1-FR-05) is configurable up to 1 GiB, so it does not bound their memory to the chunk size. Capture and restore use the streaming `PutReader` and `GetWriter` (T1.2.7, [issue #34](https://github.com/henryng15/rewindspace/issues/34)), which hold one chunk (at most 4 MiB) and its record at a time, so capture and restore stay under the RSS ceiling (P1-FR-73) for files of any size. `Fsck` still reads whole content with `get`; the scrubber verifies through `GetWriter` (T1.5.5, issue #39).
- **Measured** ([stream memory](spikes/stream-memory.md), REF-WSL, every condition and figure there): with the zstd codec made first and the default GC, the peak heap growth levelled off with the file size (about 52 to 56 MiB in `PutReader` and 42 to 45 MiB in `GetWriter` from 100 MiB to 400 MiB). Those default-GC figures are a measurement, not a checked property: the T1.2.7 test checks the trend with the file size (owner decision of 2026-12-25 in PR #72) with the pacer off and a collection forced every 4 MiB of content, so that the check does not depend on how busy the machine is (issue #121). Most of that figure is the collector's headroom over the live heap, which is mostly the process's one zstd codec, made on first use with one encoder per CPU (36.7 MiB on 16 CPUs). At a GC percent of 10 the growth is about 11 to 14 MiB in `PutReader` (the 4 MiB read buffer, the zstd attempt and the record of one chunk) and 7 to 9 MiB in `GetWriter` (one record and its plaintext), a supplementary figure. Heap is not RSS: the daemon RSS, the codec cost and concurrent throughput are measured in T1.5.4 ([bench/results/T1.5.4-resources.md](../bench/results/T1.5.4-resources.md)): the peak RSS of the real daemon capturing 400 MiB and four 100 MiB files at once is about 110 MiB with the default codec, under the 256 MiB ceiling.

### 4.2 Metadata schema (SQLite, version 1 and migrations)

```sql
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
```

Migration 2 (registration, T1.2.13, issue #23 item 1):

```sql
ALTER TABLE workspace ADD COLUMN root TEXT;   -- absolute real path of the workspace root; NULL only in a v1 database
ALTER TABLE workspace ADD COLUMN protect_secrets INTEGER NOT NULL DEFAULT 0;
```

Registration inserts the one `workspace` row. A second `workspace.register` of the same root writes its `protect_secrets` over the stored value. Capture applies the value: T1.2.12, which wires capture into the daemon, passes it to the scope at start and rebuilds the scope with a rescan when a re-register changes it.

Migration 3 (per-workspace settings, T1.2.15, issues #49 and #63):

```sql
ALTER TABLE workspace ADD COLUMN enabled INTEGER NOT NULL DEFAULT 1;
ALTER TABLE workspace ADD COLUMN max_file_size_mib INTEGER NOT NULL DEFAULT 32;
ALTER TABLE workspace ADD COLUMN quota_gib REAL;               -- NULL: the default, 5 GiB or 10% of free space
ALTER TABLE workspace ADD COLUMN retention_days INTEGER NOT NULL DEFAULT 7;
ALTER TABLE workspace ADD COLUMN exclude TEXT NOT NULL DEFAULT '[]';  -- JSON array of gitignore patterns, added to the defaults
ALTER TABLE workspace ADD COLUMN protect_git_dir INTEGER NOT NULL DEFAULT 1;
ALTER TABLE workspace ADD COLUMN risky_min_deleted_files INTEGER NOT NULL DEFAULT 20;
ALTER TABLE workspace ADD COLUMN risky_min_changed_mib INTEGER NOT NULL DEFAULT 50;
```

The columns hold the Phase 1 settings of section 8, one per key, with the section 8 default; `protectSecrets` stays in `protect_secrets` (migration 2), so `settings.set protectSecrets` and `workspace.register` write the same column. A database migrated from version 2 gets the defaults. `settings.set` (`internal/daemon/settings.go`) validates the key and value first (section 8), then writes the row in one transaction, then replaces the workspace's in-memory state: the settings and the scope, rebuilt from `exclude` and `protect_secrets`. A rejected call changes neither. The daemon loads that state from the row the first time a workspace needs it, so a value survives a restart. Capture (T1.2.12) starts with this state and takes every new scope: a changed `exclude`, `protectSecrets` or `protectGitDir` is applied to the running capture, which scans the subtrees it brings into scope (phase 1 section 5.4, "Capture wiring").

**Event payloads** (`internal/store/payload.go`, T1.6.2, P1-FR-82): every `events.payload` value is encrypted with XChaCha20-Poly1305 under the `payload` derived key (Phase 1 section 5.9).

- **Layout:** `version(u8 = 1) | nonce(24) | ciphertext | tag(16)`, with a random 192-bit nonce per value. The plaintext is not compressed.
- **Associated data:** `"RWSE" | version(u8) | workspace_id(16) | seq | source | at_ms`, the last three as little-endian u64. A payload copied to another workspace, or to a row that differs in `seq`, `source` or `at_ms`, fails authentication, and so does one whose row had one of these columns changed. The daemon gives every row it writes its own `seq` (`events.ingest`), but the schema does not make `seq` unique, so a copy onto a row with the same three values would still authenticate. These columns are never updated after the insert. `id` and `action_id` are not bound.
- **Errors:** a value that is too short or has another version is malformed; any other change, or a wrong key, fails authentication. Neither is ever returned as plaintext.

**Event rows** (`internal/store/events.go`, T1.3.1; provisional decision of 2026-12-26, the owner can override it):

- One row per event. `seq` takes the next number of the workspace sequence, which `versions.seq` uses too; at start the sequence goes on after the highest seq stored (`Meta.LastSeq`, which counts `events.seq` with the columns of the "Group commit" bullet below). `source` is numbered in the order the schema lists the sources: 0 fs, 1 editor, 2 terminal, 3 git, 4 agent, 5 restore, 6 system. `at_ms` is when the event happened, in Unix milliseconds: the save time of an editor row; in a terminal row the start time in the row of a command's start and the end time in the row of its end; the time VS Code reported a HEAD change; the first change (`first_ms`) of a Git op detector row. `action_id` is not set in Phase 1: the timeline writer (T1.3.7) matches rows to versions by time and path. `Meta.AddEvents` inserts the rows of one call in one transaction; `Meta.Events` reads them back by `id` with their payloads opened, and fails naming the row whose payload does not open.
- **Payload plaintext:** a CBOR map (RFC 8949) with text-string keys, each value a text string or an integer (major types 3, 0 and 1), all lengths definite. A field that is empty or 0 is left out, except `exit_code`, which is written whenever it is known, 0 included. The writer puts the keys in the order of the table below, each head in its shortest form. A reader accepts any order and longer forms, and skips a key it does not know, whose value must still be a text string or an integer; anything else is malformed (`ErrPayloadMalformed`): another major type (a map, an array, bytes, a tag, a float), an indefinite length, a key given twice, text that is not UTF-8, an integer outside int64, bytes after the map.

| Source | Key | Value |
|---|---|---|
| editor (1) | `path` | text: the saved file, workspace-relative |
| terminal (2) | `id` | text: the command's id, the same in the rows of its start and its end |
| | `line` | text: the command line as VS Code reported it, at most 16 KiB; absent when unknown |
| | `cwd` | text: the working folder, workspace-relative, `.` the root; absent when outside the root or unknown |
| | `start_ms` | integer: when the command started |
| | `end_ms` | integer: when it ended; absent in the row of its start |
| | `exit_code` | integer: absent in the row of its start and when the shell reported none |
| git (3), from VS Code | `repo` | text: the repository root, workspace-relative, `.` the root; absent when it is above the root |
| | `branch` | text: the branch HEAD names; absent when detached or unknown |
| | `commit` | text: the commit HEAD points to, 40 or 64 hex digits; absent when unknown |
| git (3), from the Git op detector | `first_ms`, `last_ms` | integers: the first and the last `.git` change of the run (Phase 1 section 5.6, "Git op detector") |
| | `label` | text: the newest reflog line; absent when the run has none |

- `events.ingest` (Phase 1 section 5.6, "Event sources") writes the editor, terminal and VS Code git rows. The Git op detector's keys are kept for the daemon, which writes none in Phase 1 (the timeline writer, T1.3.7, keeps the operations in memory until it writes their action), and a git row holds the keys of one origin.

**Action labels** (`internal/store/payload.go`, T1.3.7): every non-NULL `actions.label` value is encrypted, since a label can hold a command line or a commit message (Phase 1 section 5.6). `LabelCipher` uses the layout and errors of event payloads under its own derived key, `label` (Phase 1 section 5.9).

- **Layout:** `version(u8 = 1) | nonce(24) | ciphertext | tag(16)`, stored as a BLOB, with a random 192-bit nonce per value. The plaintext is the UTF-8 label, not compressed. An empty label is stored as NULL, not encrypted.
- **Associated data:** `"RWSA" | version(u8) | workspace_id(16) | id | kind | started_seq | started_at_ms`, the last four as little-endian u64. A label copied to another row or workspace, or whose row had one of these columns changed, fails authentication. The writer inserts the row first and then seals the label with its `id`, in the same transaction (`Meta.AddActions`); these columns are never updated after that.
- **Errors:** `ErrLabelMalformed` and `ErrLabelAuth`, as for payloads. `Meta.Timeline` returns a label that fails as empty, with the error, and never the stored bytes.

Phase 2-4 tables (`sessions`, `tool_calls`, `read_receipts`, `drafts`) are specified in their phase documents.

**Connection setup and migrations** (`internal/store/meta.go`, T1.1.3):

- Every connection runs `journal_mode=WAL`, `synchronous=FULL`, `busy_timeout=5000` and `foreign_keys=ON`, and on macOS also `fullfsync=1` and `checkpoint_fullfsync=1` (T1.9.8); write transactions start with `BEGIN IMMEDIATE`.
- A new `meta.sqlite3` gets mode `0600` (SQLite gives `-wal` and `-shm` the same mode), and a directory that `OpenMeta` creates gets `0700`. Existing modes are checked by P1-FR-81.
- Migrations are forward-only (P1-FR-38): migration N moves the schema from version N-1 to N in one transaction and records N in `schema_migrations`. A database with a newer version than the binary knows is refused and left unchanged.
- A test builds a database from the SQL block above plus every migration block after it and compares it with a new one, so code and this section cannot drift. A committed v1 fixture (`internal/store/testdata/meta_v1.sqlite3`) must keep opening and migrating.

**Object store** (`internal/store/object.go`, T1.1.4; chunking in `internal/store/chunk.go`, T1.1.5):

- **Object id** = keyed BLAKE3-256 of the plaintext with the `object-id` derived key (Phase 1 section 5.9), so the same content has another id in a store with another key (P1-FR-30).
- **Dedup:** `Put` looks the id up first, in a bloom filter and then in `objects`, and writes nothing when it is there. A row with `corrupt = 1` is not a dedup hit: `Put` stores the content again and points the row at the new record, clearing the flag (issue #35), and the old record no longer counts in its pack's `live_bytes`. A manifest marked because of a chunk keeps its mark when another manifest's `Put` stores that chunk again: it is cleared by the next `Put` of its own content, `Fsck`, scrub or `Reindex`, so the count can only overstate until then. A bloom filter false positive costs one SQLite lookup; there are no false negatives. A chunked object's chunks are looked up the same way, each one (section 4.1.2).
- **Bloom filter:** built from `objects` when the store opens, sized for twice the object count (at least 1024 ids, 10 bits and 7 probes per id, about 0.8% false positives at capacity). When more ids were added than it is sized for, it is rebuilt from `objects` at twice the size. New ids go into the filter before their transaction commits, because a commit that returns an error may still have committed; an id whose commit failed is only a false positive.
- **PutReader** stores content of any size as `Put` would, with the same id, records and rows (T1.2.7). It reads, hashes and cuts the content one chunk at a time (FastCDC as above: a buffer of 4 MiB and one byte tells a one-chunk blob from a longer content), looks each chunk up and appends it if it is new, and puts the manifest last; the content id is known only at the end, so dedup is per chunk, and content already stored costs no record. Reading, hashing, cutting and encoding run outside the store lock, which it takes only for each lookup, each append and its commit, so a large capture does not stall `Put` or group commit (issue #39); a chunk another writer stores between the lookup and the append stays an unreferenced duplicate, as after a bloom filter miss. It commits once, after the reader's `io.EOF`, through the same sync and transaction as `Put`: a reader error, or any error before, leaves no row, and the records appended so far stay unreferenced.
- **GetWriter** checks an object as `Get` does and writes it to an `io.Writer`: a blob once it is checked, a manifest chunk by chunk, each once it is read and checked; the whole content is checked against the id after the last chunk. After an error the bytes already written are not the object, and the caller discards them. `Get` is the same walk into one buffer.
- **Put order** (spec section 3): encode the new records (one blob, or the new chunks and a manifest), append them to the open pack, `fsync` the pack (a new pack's header and directory were synced when it was created, and a pack sealed by a rollover was synced by its seal), then one transaction inserts their `objects` rows, the manifest's `chunks` rows and updates the packs' `packs` rows. A failed transaction leaves the records in the pack unreferenced: `Get` does not see them and a later `Put` of the same content appends them again. An id that already has a row (one the bloom filter did not know) keeps its row, and its new record stays unreferenced and does not count in `live_bytes`. A `Put` is a group of one: it commits at once, with its own `fsync` and transaction, through the same steps as group commit.
- **Failpoints** (`internal/failpoint`, T1.1.9): every durability step of `pack.go` and `object.go`, recovery and directory creation included, the pack sync and transactions of `Reindex` in `fsck.go`, and the commit, removal and directory sync of `compact.go` call `failpoint.Inject` with its name (for example `pack-sync` before the pack `fsync`, `object-commit` before the transaction's COMMIT). Without the build tag `failpoint` it is an empty function that the compiler removes; with it, the environment variable `RWS_FAILPOINT=<name>:<crash|error>:<hit>` makes the given hit kill the process with `SIGKILL` or fail the step as its system call would. The fault tests (`tests/fault`) crash at every failpoint and check invariants 1 and 2 after the restart. `Reindex`'s last step, the `UPDATE` that recomputes `live_bytes`, has no failpoint: no row it writes points at pack bytes, so a crash or error there cannot break either invariant, and the next `Reindex` recomputes it. Nor has its removal of `packs` rows whose file is gone (T1.5.6): it removes only rows that no `objects` row names, and the next `Reindex` removes any it left.
- **Fail-stop:** a failed pack `fsync`, or a failed seal step, breaks the pack writer for good (the page cache state is unknown), so every later `Put` fails until the store is closed and opened again; opening recovers the open pack.
- **Rows:** `objects.pack_id` is the pack sequence, `offset` the record offset in the pack file and `stored_len` the record's `stored_len` field. `objects.plain_len` is the content length: for a manifest the whole content's, not the manifest record's. `chunks` has one row per manifest entry: `object_id` the manifest's id, `idx` the entry index from 0 and `chunk_id` the chunk's id; every chunk has its own `objects` row. `packs.id` is the pack sequence, `packs.path` the file name inside the workspace's pack directory (which the caller picks), `size` the file size when the row was last written, `live_bytes` the bytes of the whole records that `objects` rows reference, and `sealed` 1 once the pack is sealed.
- **Rollover:** a record that does not fit seals the open pack; its row is updated to the sealed name before the next pack is created.
- **Get** reads the record its `objects` row points to, authenticates and decodes it, and checks the record kind, id and lengths against the row and the keyed BLAKE3 of the plaintext against the id. A manifest is reassembled from its chunks, each read and checked the same way, and the whole content is checked against the id and the row's length. Any failure to open the pack or to read or decode a record, a missing chunk and any mismatch is `ErrObjectCorrupt`; the cause stays matchable (`fs.ErrNotExist`, `ErrPackHeader`, `ErrRecordAuth`). Only an unknown id is `ErrObjectNotFound`: a missing chunk of a known manifest is corruption and does not match it.
- **Open** reconciles `packs` with the pack files: the newest open pack is recovered (section 4.1.1) and takes the next appends, a pack file without a row gets one (with `live_bytes` 0), and a row that still says open for a pack sealed on disk is updated. A row whose file is missing, and a writable open pack that is not the newest pack, are errors, found before any pack is changed (recovery does not run on them). A newest open pack with a hole, or with a record that fails authentication at reopen (issue #88), is renamed to `<seq>.pack.damaged` (section 4.1.1); no pack takes appends until the first `Put` creates the next one, after every existing sequence, damaged packs included. In one transaction its `packs` row gets the damaged name, and every `objects` row that points into it and whose record does not read back as `Get` reads it gets `corrupt = 1`, and so does every manifest that lists one of them as a chunk, so a later `Put` of that content stores it again (dedup above); status counts these with `scrub_corrupt` (EXPERIENCE). A damaged pack whose row does not have the damaged name yet, after a crash between the rename and that transaction, is checked the same way at the next open.
- **GC** (`internal/store/gc.go`, T1.5.1, rules in Phase 1 section 5.8): retention, liveness and sweep. It reads what it may remove outside the store lock and any transaction, then removes it in short transactions under the store lock, each applying the rules again to the rows as they are then, with a pause between them (T1.5.3, migration 7). It changes no pack file; `Compact` (T1.5.2, Phase 1 section 5.8 step 4) frees the disk space. `restores.state` is numbered in the order the schema lists the states (0 planned to 4 failed); `committed` and `rolled_back` are finished.
- **Restore journal** (`internal/store/restores.go`, T1.4.3, Phase 1 section 5.7.7): `restores.plan` holds the plan, the conflict policy and the pre-restore checkpoint states, gob-encoded by `internal/restore/journal.go`. `progress` counts the items done with, the end of the last batch recorded done; `redo_batch` is the first item of the lowest batch whose sync failed: every resume writes the batch that holds that item and every later one again in full, and only the end of the restore clears it (Phase 1 section 5.7.7). `pre_checkpoint_id` stays NULL (T1.4.4, Phase 1 section 5.7.8): the pre-restore copies are named in `restores.plan`, and their `checkpoints` row (reason `pre_restore`) keeps them from GC. The undo of a failed restore inserts its row and closes the failed one as `rolled_back` in one transaction; when that undo itself ends `rolled_back`, the same transaction reopens the restore it closed as `failed` (Phase 1 section 5.7.8).
- **Concurrency:** one process owns a workspace's store. `Put` calls and group commit steps run one at a time; `PutReader` takes the store lock only for its lookups, appends and commit, so it runs alongside them; `Compact` holds the store lock for one pack at a time. `Get` and `GetWriter` do not take the store lock and run alongside all of them, but each record read holds a shared lock that `Compact` takes exclusively while it commits, removes a retired pack and syncs the directory, so a read can wait for that step.

**Group commit** (`internal/store/commit.go`, T1.1.6, P1-FR-32; limits from spike S3):

- A write is content to store as an object plus, optionally, its `versions` row. The caller gives every field of the row except `id` (SQLite assigns it) and `object_id` (the content's id); a tombstone or missed marker has no object and `object_id` NULL. `paths` rows and `seq` come from the caller (capture, T1.2.12: a path's row is inserted with the first version that names it, and the sequence goes on after `Meta.LastSeq`, the highest of `versions.seq`, `checkpoints.seq`, `events.seq` and `paths.first_seen_seq`). A version of a path whose row capture does not know yet names it by `Version.Rel`: the group's transaction finds or inserts the row, so writes of new paths, such as the missed markers of many temporary files, share the group's commit instead of taking a transaction each (`Meta.PathID` does the same outside a group). Content captured as a stream is stored first with `PutReader`; its write then names that object (`Write.Object`) with no content, nothing is staged for it, and only its `versions` row joins the group.
- `Submit` stages the write at once: dedup as for `Put` (also against the writes already in the group), then its new records are appended to the open pack without a sync. The content is not kept: a pending write holds only its record locations and its row.
- A group commits when **20 ms** have passed since its first write or when it holds **256** writes, whichever comes first, and at once on `Flush` (barrier, spec section 2.2) or `Close` (shutdown). Capture also flushes right after it submits the version of an initial ingest read (P1-NFR-02): at most two of them wait for a commit at a time, one per thread of the low-priority pool, so their group would never fill and each file would wait out the whole window. Commit order is spec section 3: every pack the group's records went to is `fsync`ed once, then one transaction inserts the `objects`, `chunks`, `packs` and `versions` rows of all its writes. Only then does each write's `Wait` return it durable (L3).
- **Failure:** a write that fails to stage fails alone and never joins the group. If the sync or the transaction fails, every write of the group gets the error and none of its rows commits, so nothing references unsynced bytes; its records stay unreferenced like a failed `Put`'s. Later groups are not affected, except that a failed sync breaks the pack writer for good (fail-stop above). A COMMIT that returns an error may still have committed; its writes are reported failed. Submitting such a write again is safe: the content is a dedup hit, and the versions row is not inserted twice, since `versions` is keyed by `UNIQUE(path_id, seq)`; the retry gets the id of the row already there. A row with the same path and seq but other fields is a caller error and fails its group.
- **Throughput** on REF-WSL (`TestCommitThroughput`, 4 KiB of fresh content per version, one submitter): about 26k versions/s, 0.7 times S3's 37.7k, since S3 timed only the append, `fsync` and transaction and this also hashes, compresses and encrypts every version.

**Fsck and reindex** (`internal/store/fsck.go`, T1.1.8, P1-FR-36). Both need the store's keys and id, run only on a store no daemon writes, and never change a pack file, so a damaged open pack keeps every byte (T1.1.9).

- **Scan:** `PackReader.Scan` reads the records of a pack in order like `Records`, but does not stop at a bad record: it reports the bad bytes up to the next structurally valid record header and goes on from there, so the records after a hole in the middle of a pack are found (issue #35). A bad region with a record header after it, and any bad region of a sealed pack, is `ErrPackCorrupt`; a torn tail of an open pack is not.
- **Fsck:** checks that every `packs` row has its file, verifies every sealed pack (`Verify`), scans every pack, and reads every `objects` row back as `Get` does (authenticate, check against the row and the keyed BLAKE3, reassemble a manifest). Rows that fail are corrupt. A permission or other I/O error is not damage: fsck stops with that error and writes nothing, so no intact object is marked corrupt. After the rows, every record that no row references is read back and authenticated and checked as `Reindex` checks it (a blob or chunk must hash to its id and a manifest must decode), in every pack, sealed or not. `Verify` cannot stand in for this: the footer hash only proves the bytes did not change after the seal. A record damaged while the open pack had no writer was folded into it at the next seal before the object store authenticated an open pack at reopen (PR #87 review, issue #88), so a pack sealed by an older binary can hold one, and damage that comes while a writer holds the pack is still sealed in. An unreferenced record that fails is a damaged pack in the report, not an orphan (issue #86). A record that a row references is checked once, through its row. A sealed pack that fails `Verify` is reported, and its unreferenced records are still checked one by one: each one that fails is reported with its offset and is not counted as an orphan (issue #88). Unreferenced records that pass are orphans: harmless records of failed commits, counted but not corruption, reclaimed by compaction. Pack files without a `packs` row are listed too, also not corruption: a crash can leave one, and the next open or `--reindex` adds the row. At the end one transaction sets `objects.corrupt` to the result of every row (a stale mark is cleared) and `packs.scrubbed_at_ms` for every pack read.
- **Reindex:** rebuilds the `objects`, `chunks` and `packs` rows from the packs alone. Each record is authenticated, a blob or chunk must hash to its id and a manifest must decode; a record that fails is skipped and reported, and the scan resumes at the next record header after its start, since a damaged length that still parses can span intact records. Rows are added (the first record of an id wins); an existing row is kept unless its own record is damaged and an intact copy of the same id is found, which it is then repointed to. A stale `corrupt = 1` on a row whose own record reindex has just authenticated is cleared (issue #39), for a manifest only when none of its chunks is missing or marked. A row that points at an authenticated record but disagrees with it on `kind`, `plain_len` or `stored_len`, which `Get` rejects, is first set from the record (PR #41 review), so a cleared mark always means `Get` reads the object back. A manifest that no `versions` row names and whose chunks are not all indexed gets no row: it is left over from swept content whose chunks compaction removed (T1.5.2). Every pack file gets its `packs` row and `live_bytes` is recomputed. A `packs` row whose file is gone is removed when no `objects` row names its pack, as in a copy of `meta.sqlite3` older than a compaction, and kept when one does, for `Fsck` to report (T1.5.6). Each pack is `fsync`ed before the transaction that indexes it (spec section 3).
- **`rws fsck [--reindex]`** (`cmd/rws/fsck.go`, T1.2.13 part 2): checks every workspace store of `$DATA_DIR`; there is no flag to pick one.
  1. It takes `$STATE_DIR/daemon.lock` as the daemon does and holds it to the end, so no daemon writes the store during the run and none starts (a daemon started meanwhile exits as already running). While another process holds the lock (the daemon, or a second `rws fsck`) it is refused with `the store is in use by pid N`.
  2. It runs the store check above. No `store.toml` and no data prints `no store yet` and exits 0. A `store.toml` that is not valid, or missing while the store holds data, is `the store is damaged` and exits 1. Neither writes anything.
  3. It opens the key with `OpenMasterKey` and never creates one. A key it cannot open stops the run.
  4. For each `workspaces/<id>/` (32 lowercase hex digits; `.new-*` and other entries are skipped), it first reads the database as Lookup does. A database that Lookup calls unreadable is reported, left as it is and fails the run; a directory without `meta.sqlite3` is reported and skipped. Otherwise it opens the database with `OpenMeta` and, with `--reindex`, runs `Reindex` on `packs/00/` first, then `Fsck`.
  5. It prints one line per workspace with its id and root: `clean` with its counts, or the damage, followed by one indented line per corrupt object and damaged pack, naming the pack and the offset. The verdict and the damage lines come from the `Fsck` that runs last: it checks every record of every pack (a referenced one through its row), so a record that `Reindex` could not restore fails the run (PR #85 review) and is printed once, as `Fsck` reports it (issue #86, PR #87 review). The `reindexed` line counts what `Reindex` skipped: damaged records and holes, not a torn tail of an open pack, which is harmless. Exit codes are those of `rws doctor`: 0 when every workspace is clean, 1 when one is not or the run fails, 2 for a usage error.
  6. `Fsck` authenticates every record of every pack, orphans included, so a damaged record fails a plain `rws fsck` too, also after its row is lost and also in a sealed pack, whether or not the pack passes `Verify` (issue #86, PR #87 review, issue #88, P1-FR-36). Since issue #88 the object store authenticates the records of its open pack when it reopens it (section 4.1.1), so a record damaged while no writer held the pack is set aside with its pack, not sealed in. This step still finds damage in a pack sealed before that change, and damage that came while a writer held the pack.
- **Integrity summary** (`rws doctor`, issue #23): built from `objects.corrupt` and `packs.scrubbed_at_ms` of every workspace store, opened read-only (no database is created or migrated; SQLite may create the `-shm` file of a WAL database): how many stored copies failed verification, the newest check time and how many packs were never checked. The scrubber (T1.5.5) writes the same two columns, so no table records fsck runs.
- **Scrubber** (`ObjectStore.Scrub`, `internal/store/scrub.go`, T1.5.5, P1-FR-37): runs alongside writes, GC and compaction over the packs that are due (never checked, checked longer ago than the given age, or checked after the current time), longest unchecked first. It verifies each sealed pack (`Verify`) and streams every object whose row names the pack through `GetWriter` into `io.Discard`. An object is marked corrupt, with the manifests that list it, only when what failed (its own record, or one chunk) also fails a second read made holding the store lock; one that verifies loses a stale mark. A pack that compaction retired during the run is skipped. On a permission or other I/O error the pack gets no check time, so it stays due, and the run goes on and reports the error at the end. If the pack itself cannot be read, none of its marks change; if one object cannot be read, its mark stays and the marks proved for the others are written. This is a provisional choice for issue #39 item 3, which the owner can override. A cancelled or failed run keeps the packs already finished. Unlike `Fsck`, it does not check unreferenced records one by one. The daemon runs it on the schedule of section 2 (T1.5.10, `internal/daemon/scrub.go`, phase 1 section 5.8, **Scrub schedule**) through `ScrubPaced`, which paces each pack file `Verify` reads and each piece of content it streams to the read rate limit of T1.5.4 (phase 1 section 5.3, **Resource limits**). It runs at the normal priority, as compaction, since it takes the store lock to read a failure again and to write what it found.

Migration 4 (the stat tuple of a version and the young mark, T1.2.8, issues #54 and #95):

```sql
ALTER TABLE versions ADD COLUMN ctime_ns INTEGER;                  -- NULL: no stat taken (marker, rename, older row)
ALTER TABLE versions ADD COLUMN inode INTEGER;                     -- NULL as ctime_ns
ALTER TABLE versions ADD COLUMN young INTEGER NOT NULL DEFAULT 0;  -- 1: a young read that no later read confirmed
```

A content or symlink version read from disk stores the full stat tuple `(mode, size, mtime_ns, ctime_ns, inode)` of the read. Tombstones, missed markers and rename rows have NULL `ctime_ns` and `inode`, since no stat of them is taken. At daemon start the Path State Table is rebuilt from the latest version (highest `seq`) of each path: a path whose latest version is a tombstone gets no entry; every other path gets a clean entry. An entry has no full stat tuple, so it matches no file, when its latest version has NULL `ctime_ns`, is a missed marker, is still marked `young`, or cannot be used (a column of the wrong type, no object id, or an object that is missing or marked `corrupt`). The reconcile scan of the start then reads that file once, or gives it a tombstone if it is gone. `young` is set for a content version read while its file was young (Phase 1 section 5.4) and cleared, in a group commit of its own or with other writes, by a later read that finds the same content.

Migration 5 (the Timeline order, T1.3.6):

```sql
CREATE INDEX actions_started ON actions(started_seq);  -- timeline.list pages, newest first (P1-NFR-11)
```

`timeline.list` reads actions by `started_seq`, then `id`, newest first, a page at a time (Phase 1 section 5.6, "Timeline queries"). The index holds the rowid `id` after `started_seq`, so a page reads only its own rows: without it every page sorted all the actions that started before it (78 ms for the first page of 100k actions on REF-WSL, a median of 2.5 ms with it, `BenchmarkTimeline100k`).

Migration 6 (the unregister time, T1.2.17, P1-FR-08):

```sql
ALTER TABLE workspace ADD COLUMN unregistered_at_ms INTEGER;  -- NULL: registered; set: unregistered with its history kept
```

`workspace.unregister` with `keep_history = true` sets it (section 4, Unregister). A database whose `unregistered_at_ms` is set never joins the map from root to id.

Migration 7 (the lookups of GC and compaction, T1.5.3):

```sql
CREATE INDEX objects_pack ON objects(pack_id);       -- live bytes and compaction, per pack
CREATE INDEX versions_object ON versions(object_id); -- GC: does a version name this object
CREATE INDEX chunks_chunk ON chunks(chunk_id);       -- GC: does a manifest list this chunk
```

GC finds what to remove with reads outside the store lock and removes it in short transactions, each of which checks again that a version or manifest does not need the object it removes (Phase 1 section 5.8 step 3). These indexes make that check and the read of one pack's objects by compaction cost the rows they need instead of a scan of the table. Without them one GC on a store of 500k versions held the write lock for 7 s, past the 5 s busy timeout of the other writers (review of T1.5.3).

Migration 8 (the risky flag and the event mark, T1.3.4):

```sql
ALTER TABLE actions ADD COLUMN risky INTEGER NOT NULL DEFAULT 0;     -- 1: the risky action detector found it risky
ALTER TABLE versions ADD COLUMN no_event INTEGER NOT NULL DEFAULT 0; -- 1: no event of its own reported it (ingest, reconcile scan, second read)
```

`actions.risky` is set by the timeline writer when the risky action detector finds a written action risky (Phase 1 section 5.6, "Risky action detector"), with the thresholds in force then; `timeline.list` returns it as `risky`. `versions.no_event` is the `NoEvent` of the version (Phase 1 section 5.6, "Command scope"), so after a restart the versions a stop left in no action still claim no command and are still left out of the risky check; the detector's in-memory exception for the deletes of a reconcile scan is not stored, so those are left out too. Before migration 8 every version reads 0.

Migration 9 (the restore of a version, T1.4.5):

```sql
ALTER TABLE versions ADD COLUMN restore_id INTEGER;  -- NULL: not a restore's; 0: a pre-restore copy of a restore not recorded
CREATE INDEX versions_restore ON versions(restore_id) WHERE restore_id IS NOT NULL;  -- the action of a restore
```

`restore_id` names the restore whose pre-restore copy or own write a version is (Phase 1 section 5.7.10). The pre-restore checkpoint stores its copies with 0, since the restore has no id yet, and the restore's `Begin` sets its id on them in the transaction that inserts its `restores` row; the capture stores a version that holds what the restore wrote with its id. `Meta.Ungrouped` gives the id, so a version left in no action by a crash joins its restore's action at the next start, and leaves out the copies of a restore that was never recorded. `AddActions` finds the action of a restore through this index, so writes captured after the restore's action was written join it.

Migration 10 (the actions taken while paused, T1.3.8):

```sql
ALTER TABLE actions ADD COLUMN paused INTEGER NOT NULL DEFAULT 0;  -- 1: taken while paused: no versions, its paths in paused_paths
ALTER TABLE actions ADD COLUMN resumed_seq INTEGER;                -- of a paused action: the seq when the first reconcile scan after the pause ended
CREATE TABLE paused_paths(
  action_id INTEGER NOT NULL REFERENCES actions(id),
  rel_path TEXT NOT NULL,                -- workspace-relative, as paths.rel_path
  change INTEGER NOT NULL,               -- its last change in the action: 0 deleted, 1 moved away, 2 created, 3 moved in
  existed INTEGER NOT NULL,              -- 1: its first change was a delete or a move away, so it existed before the action
  PRIMARY KEY(action_id, rel_path)
) WITHOUT ROWID;
```

Nothing is read or stored while paused, so the paused writer (Phase 1 section 5.6, "While paused") stores each action it closes as an `actions` row with `paused` 1, no version, `started_seq` and `ended_seq` the seq after the last one stored before the pause, and a `paused_paths` row for each path the watcher reported (owner decision of 2026-12-27). A path's copy from before the pause is its newest version below that seq, as the "before" of any action. `paths` gets no row for a path seen only while paused. When the first reconcile scan of a capture ends, the capture takes a seq above every version it wrote and, once the tombstones it wrote are stored, sets it as `resumed_seq` on every paused row that has none, so `resumed_seq` marks the end of the first reconcile scan after the pause: the undo plan of the action needs it (Phase 1 section 5.7.2). Before migration 10 no action is paused.

## 5. IPC protocol

- **Transport:** JSON-RPC 2.0, newline-delimited, over a Unix domain socket at `$STATE_DIR/daemon.sock` with mode `0600`. Windows later: named pipe with an ACL for the current user.
- **Framing limits:** one request per line, at most 1 MiB. A longer line gets `-32600` and the daemon closes the connection; malformed JSON gets `-32700` and the connection stays open. Requests on one connection are answered in order; batches are not supported (`-32600`).
- **Handshake:** `daemon.hello {client, client_version, protocol: 1}` → `{daemon_version, protocol, capabilities[]}`. Mismatched major protocol MUST fail clearly.
- **Large payloads:** file contents for diffs are fetched through `object.read` inline in base64, at most 512 KiB of content a call so the response line stays under 1 MiB, or written to a `0600` temp file and the path returned (faster for large files).
- **Notifications** (daemon → client): `status.changed`, `action.risky`, `restore.progress`, `ingest.progress`.
- **Protocol types:** written by hand in Go (`internal/proto`) and TypeScript (`extension/src/protocol.ts`). Golden JSON files in `testdata/protocol/` are checked on both sides as described in [Phase 0 section 4.2](phases/phase-0-foundation.md#42-protocol-types): strict decoding and field coverage in Go, typed samples compared with the golden files in TypeScript. Code generation is added only if the method count makes hand-written types a burden (revisit at the end of Phase 1).

Method list per phase lives in the phase documents.

## 6. Repository layout (target)

```
rewindspace/
  README.md
  go.mod                        # one Go module
  cmd/
    rewindspaced/               # daemon binary
    rws/                        # CLI binary (incl. hooks, mcp)
  internal/                     # a package is created by the first task that needs it
    proto/                      # IPC types (Phase 0)
    daemon/                     # lock, socket, JSON-RPC server (Phase 0)
    doctor/                     # environment checks (Phase 0)
    mounts/                     # /proc/self/mounts and mountinfo parser, filesystem classifier (Phase 1)
    store/                      # packs, objects, metadata, GC, scrub (Phase 1)
    capture/                    # watcher, scanner, ingest pipeline (Phase 1)
    restore/                    # plan, conflict, journal (Phase 1)
    trace/                      # Phase 2
    feed/                       # Phase 3
    sandbox/                    # Phase 4
  testdata/protocol/            # golden JSON shared by Go and TypeScript tests
  extension/                    # VS Code extension (TypeScript, esbuild)
    test/e2e/                   # VS Code integration tests (@vscode/test-electron, T1.7.0)
  tests/
    e2e/                        # end-to-end scenario suite (Phase 1 section 8.2)
    fault/                      # fault injection harness
    scenarios/                  # labelled agent scenarios (Phase 2-3)
  bench/
    harness/                    # benchmark runner
    results/                    # committed result JSON + reports
  docs/
  _bmad/                        # BMAD Method install (scripts need `uv`); generated by `bmad setup`
```

## 7. Technology choices

| Need | Choice | Why | ADR |
|---|---|---|---|
| Daemon language | Go (pure Go, static binaries on Linux; on macOS cgo only in `internal/macos` for FSEvents) | Fast iteration for a solo part-time build, meets the memory and latency budgets | [0006](adr/0006-go-daemon-and-cli.md), process split in [0001](adr/0001-rust-daemon-typescript-extension.md), macOS in [0007](adr/0007-macos-port.md) |
| Core storage | Own content-addressed packs | Works on every filesystem incl. ext4 in WSL; reflink is an optimization | [0002](adr/0002-content-addressed-store-as-core.md) |
| Metadata | SQLite WAL | Crash-safe, queryable, zero-ops | [0003](adr/0003-sqlite-wal-metadata-journal.md) |
| First platform | Linux + WSL2 | Owner's machine, inotify semantics well documented | [0004](adr/0004-linux-wsl2-first.md) |
| Sandbox | Reuse OS sandboxes (bubblewrap) | Isolation is not where the product adds value | [0005](adr/0005-reuse-os-sandboxes.md) |
| Hash | BLAKE3 (keyed) | Fast, keyed mode hides content equality from store readers | - |
| AEAD | XChaCha20-Poly1305 | Random nonces are safe at this scale | - |
| Compression | zstd | Speed/ratio balance | - |
| Chunking | FastCDC | Dedup across versions of large files | - |
| Concurrency | goroutines, bounded worker pool for filesystem work | Blocking syscalls are cheap in Go; the pool bounds IO and memory | - |
| Watcher | inotify directly (via `golang.org/x/sys/unix`); FSEvents through cgo planned for macOS; per-system files, no interface | Need exact control over overflow and `ENOSPC`; `fsnotify` hides some of it | [0007](adr/0007-macos-port.md) |
| Extension bundling | esbuild | Fast, standard for VS Code extensions | - |

## 8. Configuration

User settings (VS Code `rewindspace.*`, mirrored to the daemon per workspace):

| Setting | Default | Phase |
|---|---|---|
| `rewindspace.enabled` | `true` | 1 |
| `rewindspace.maxFileSizeMiB` | `32` | 1 |
| `rewindspace.quotaGiB` | `5` (or 10% of free space) | 1 |
| `rewindspace.retentionDays` | `7` | 1 |
| `rewindspace.exclude` | `[]` (added to defaults) | 1 |
| `rewindspace.protectSecrets` | `null` (ask) | 1 |
| `rewindspace.protectGitDir` | `true` | 1 |
| `rewindspace.riskyAction.minDeletedFiles` | `20` | 1 |
| `rewindspace.riskyAction.minChangedMiB` | `50` | 1 |
| `rewindspace.barrier.timeoutMs` | `5000` | 2 |
| `rewindspace.barrier.onTimeout` | `proceed` | 2 |
| `rewindspace.staleContext.mode` | `warn` | 3 |
| `rewindspace.drafts.maxConcurrent` | computed from free RAM | 4 |

**`settings.set {workspace_id, key, value}`** (T1.2.15) sets one setting of one registered workspace; Phase 1 has no global settings. `key` is the setting name without the `rewindspace.` prefix (`exclude`, `riskyAction.minDeletedFiles`), and only the Phase 1 keys above are accepted. A missing, malformed or unregistered `workspace_id`, any other key, a missing value and an invalid value are rejected with `-32602` and change nothing. Valid values:

- `enabled`, `protectGitDir`: `true` or `false`.
- `maxFileSizeMiB`: a whole number from 1 to 1024 (1 GiB, spec 1.1; T1.2.23). A larger value stored before that bound is read as 1024.
- `enabled` `false` is refused with `restore_applying` or `restore_in_progress` while a restore of the workspace applies, as `workspace.pause` is (T1.2.23).
- `retentionDays`, `riskyAction.minDeletedFiles`, `riskyAction.minChangedMiB`: a whole number from 1 to 2147483647.
- `quotaGiB`: a positive number, or `null` for the default.
- `exclude`: an array of strings, each a valid gitignore pattern for the scope engine.
- `protectSecrets`: `true` or `false`; `null` (not answered yet) is accepted and keeps the stored value.

The stored values are in the `workspace` row (section 4.2, migration 3).
