# Phase 1 - Workspace Protection & Recovery

| | |
|---|---|
| **Goal** | Any in-scope file version that was captured durably can be found on a Timeline, compared, and restored safely, whatever changed it |
| **Engine** | Data Infrastructure Engine |
| **Skills shown** | Storage engine design, crash consistency, journaled recovery, incremental capture, resource management, benchmarking |
| **Release** | **Public beta** on VS Code Marketplace and Open VSX (`linux-x64`, WSL2) |
| **Estimate** | 10-14 weeks part-time |
| **Contract** | [01-protection-guarantees.md](../01-protection-guarantees.md) (L1, L3 levels; L2 barrier API is built here, wired to agents in Phase 2) |

## 1. User stories

| Id | As a... | I want... | So that... |
|---|---|---|---|
| US-1.1 | developer | my untracked and ignored files to be protected without doing anything | an agent's `rm -rf` does not cost me my data |
| US-1.2 | developer | to see what changed, grouped into understandable actions | I can find "the thing that broke it" quickly |
| US-1.3 | developer | to diff any captured version with the current file | I can check before restoring |
| US-1.4 | developer | to undo one file, a set of files, or a whole action | I fix exactly what went wrong |
| US-1.5 | developer | to restore the workspace to a point in time | I can recover from a large mistake |
| US-1.6 | developer | restores to never overwrite work I did afterwards | restoring is not a new risk |
| US-1.7 | developer | a notification when something deletes or rewrites many files | I notice the damage while it is fresh |
| US-1.8 | developer | to know honestly what is and is not protected | I am never falsely reassured |
| US-1.9 | developer on a small machine | Rewindspace to stay light | VS Code and my tools stay fast |
| US-1.10 | developer | my secrets to stay private and history deletable | I can trust a tool that copies my files |
| US-1.11 | developer | to recover even when VS Code is closed or broken | recovery does not depend on the editor |

## 2. Scope

In scope: everything in Group 1 of the product overview, for Linux and WSL2.

Out of scope (later phases): agent hooks and attribution (Phase 2), MCP (Phase 3), drafts (Phase 4), macOS and Windows (ports after beta), remote copy.

## 3. Functional requirements

Priority: **MUST** blocks the beta. **SHOULD** is planned for the beta but can slip to a beta update. **MAY** is optional.

### 3.1 Registration and scope

| Id | Pri | Requirement | Acceptance |
|---|---|---|---|
| P1-FR-01 | MUST | Opening a folder in VS Code offers to protect it (one prompt per folder, remembered). Multi-root workspaces register each root | Integration test |
| P1-FR-02 | MUST | Registration refuses every filesystem that is not on the allow-list of spec section 6.1 (ext4, btrfs, xfs) with a specific explanation: drvfs `/mnt/<x>`, NFS, SMB, SSHFS and FUSE with the copy of their class, every other type as untested (issue #48) | Unit test on mount classification; manual on REF-WSL |
| P1-FR-03 | MUST | Default excludes exactly as spec section 1.3; user excludes via `rewindspace.exclude` (gitignore syntax) | Unit tests per rule |
| P1-FR-04 | MUST | Secret-file policy as spec section 1.4: ask once, excluded until opted in | Integration test |
| P1-FR-05 | MUST | Per-file size limit (default 32 MiB); over-limit files listed in status as unprotected | Test with 33 MiB file |
| P1-FR-06 | MUST | The store lives outside the workspace; deleting the workspace does not delete history | Test: `rm -rf` workspace root, history still listed via `rws` |
| P1-FR-07 | SHOULD | `.git/` protection as spec section 1.5 (mutable files versioned, immutable objects hard-linked) | Scenario S-16 |
| P1-FR-08 | SHOULD | Unregister a workspace keeps or deletes history (user choice) | Integration test |

### 3.2 Capture

| Id | Pri | Requirement | Acceptance |
|---|---|---|---|
| P1-FR-10 | MUST | Initial ingest captures every in-scope file, with priority order (section 5.3), at low IO priority, resumable after restart | Kill daemon at 50% ingest, restart, ingest completes without re-reading finished files |
| P1-FR-11 | MUST | Continuous capture via inotify for creates, modifies, deletes, renames, attribute changes | Model-based test |
| P1-FR-12 | MUST | Settle delay per path (default 150 ms) before reading | Unit test on scheduler |
| P1-FR-13 | MUST | Torn-read detection and retry (spec section 8) | Test with a writer appending during reads |
| P1-FR-14 | MUST | Deletion produces a tombstone version that points back to the last durable content version | Unit test |
| P1-FR-15 | MUST | When content changed or vanished before it could be read, record a missed-version marker with the time of the last seen event | Churn test produces markers, never silent loss |
| P1-FR-16 | MUST | Renames (`IN_MOVED_FROM`/`IN_MOVED_TO` with cookie) recorded as a pair; content is not re-stored | Test: rename 1 GiB file, store grows by metadata only |
| P1-FR-17 | MUST | Directory moves and recursive deletes handled: watches updated for moved subtrees; recursive delete yields one tombstone per known file | Test with 10k-file tree |
| P1-FR-18 | MUST | Watch limit (`ENOSPC`) and queue overflow (`IN_Q_OVERFLOW`) handled as spec section 6.2, with gaps recorded | Fault tests with lowered limits in a container |
| P1-FR-19 | MUST | Reconcile scan on daemon start and after overflow detects changes made while the daemon was down; downtime recorded as a gap | Test: stop daemon, change files, start, versions appear with `source=reconcile` |
| P1-FR-20 | MUST | `checkpoint.barrier` API exactly as spec section 2.2 | Unit + integration; latency in benchmarks |
| P1-FR-21 | MUST | Symlinks recorded as link targets, never followed | Test with a symlink loop |
| P1-FR-22 | SHOULD | Editor-originated saves (from the extension) are tagged so the Timeline can say "edited in VS Code" | Integration test |

### 3.3 Store

| Id | Pri | Requirement | Acceptance |
|---|---|---|---|
| P1-FR-30 | MUST | Content-addressed objects with keyed BLAKE3 id; identical content stored once per workspace | Test: two copies of a file cost one object |
| P1-FR-31 | MUST | Pack format v1 as architecture section 4.1; packs sealed at 64 MiB; sealed packs immutable | Unit tests; file-mode check |
| P1-FR-32 | MUST | Durability order exactly as spec section 3; group commit | Fault + LazyFS tests |
| P1-FR-33 | MUST | zstd compression when it saves ≥ 5% | Unit test |
| P1-FR-34 | MUST | XChaCha20-Poly1305 encryption of every record; tampered record fails authentication | Unit test flips one byte |
| P1-FR-35 | MUST | FastCDC chunking for files ≥ 1 MiB; chunk-level dedup | Test: append 1 KiB to a 100 MiB file stores ≈ 1 chunk |
| P1-FR-36 | MUST | `rws fsck`: verify every pack record, cross-check SQLite, report orphans and corruption; `--reindex` rebuilds the object index from packs | Test: delete `objects` rows, reindex restores them |
| P1-FR-37 | MUST | Background scrubber as spec section 3 | Test with injected corruption |
| P1-FR-38 | MUST | Forward-only schema migrations with a version table | Migration test from v1 fixture |

### 3.4 Timeline

| Id | Pri | Requirement | Acceptance |
|---|---|---|---|
| P1-FR-40 | MUST | Group versions into actions using the rules of section 5.6 | Unit tests per rule; scenario tests |
| P1-FR-41 | MUST | Each action shows: time, kind, label, counts (created / modified / deleted), bytes changed, protection summary (how many affected files have restorable versions; for an action taken while paused, how many have a copy from before the pause, never "restorable") | Integration test on tree items |
| P1-FR-42 | MUST | Gaps shown inline on the Timeline | Integration test |
| P1-FR-43 | MUST | Filter by path (glob), kind, time range | Integration test |
| P1-FR-44 | MUST | File history view: all versions of one path, including tombstones and missed markers | Integration test |
| P1-FR-45 | MUST | Manual checkpoint with a label (`Rewindspace: Create Checkpoint`) | Integration test |
| P1-FR-46 | MUST | Risky-action notification (thresholds in settings) with **Restore** and **Show** buttons, at most once per action and at most 3 per workspace in any 60 s (sliding window over the notifications shown); after that, further risky actions only raise the Timeline view badge count, which clears when the Timeline view is opened | Scenario S-01; test `extension/src/notify/risky.test.ts`: 5 risky actions within 60 s give 3 notifications and a badge of 2, a risky action 61 s after the first notifies again, opening the Timeline view clears the badge |
| P1-FR-47 | SHOULD | Timeline paging handles 100k actions without UI lag (virtualized tree, page size 200) | Benchmark |

### 3.5 Diff

| Id | Pri | Requirement | Acceptance |
|---|---|---|---|
| P1-FR-50 | MUST | Open any version vs current file, vs previous version, or vs any other version in the native diff editor | Integration test |
| P1-FR-51 | MUST | Action diff: list of files with per-file diff | Integration test |
| P1-FR-52 | MUST | Binary files: show size and hash summary, offer "Restore to a copy" instead of diff | Test with PNG |
| P1-FR-53 | MUST | Secret files: diff hidden behind an explicit "Reveal" click | Test |

### 3.6 Restore

| Id | Pri | Requirement | Acceptance |
|---|---|---|---|
| P1-FR-60 | MUST | Restore one file to a version | Scenario tests |
| P1-FR-61 | MUST | Undo an action (section 5.7.2) | Scenario S-01, S-04 |
| P1-FR-62 | MUST | Restore selected files from an action | Integration test |
| P1-FR-63 | MUST | Restore workspace (or a subtree) to a checkpoint or time; files created after the point are **kept** unless "exact" is chosen | Scenario test both modes |
| P1-FR-64 | MUST | "Restore to a copy": write a version to a chosen path without touching the original | Test |
| P1-FR-65 | MUST | Conflict rule as spec section 4.2, checked for each item right before its `rename` or `unlink`, with a conflict list in the UI | Property test invariant 3; test: a target changed after the batch's first `syncfs` is skipped as a conflict |
| P1-FR-66 | MUST | Journaled multi-file restore with resume/rollback as spec section 4.3; a one-item restore follows spec section 4.1 and is journaled like a batch of one | Fault tests at every restore failpoint, including a `syncfs` error; one-item restore (replace and delete) with a crash at each failpoint (after temp `fsync`, after `rename` or `unlink`, after directory `fsync`): the path holds its old or its new content, never a partial file, and no temp file survives the next daemon start |
| P1-FR-67 | MUST | Every restore is itself undoable ("Undo restore") for the paths its pre-restore checkpoint covers; uncovered paths are listed in the preview with the reason (spec section 4.3). A covered target that cannot be captured at apply time, or a conflict to overwrite whose current content cannot be captured, is skipped and reported with its reason. Undo restore also works on a Failed restore (spec section 4.3 step 6) | Test, including an over-size target shown as not undoable; test with the quota reached at apply time: the covered target is skipped, not overwritten; test: a batch fails after half its renames, Undo restore reverts those items too, and a Failed restore is never resumed on daemon start |
| P1-FR-68 | MUST | Preview before apply: number of files, conflicts, bytes; user confirms | Integration test |
| P1-FR-69 | MUST | CLI recovery: `rws timeline`, `rws history`, `rws restore` work with VS Code closed | CLI tests |

### 3.7 Resources

| Id | Pri | Requirement | Acceptance |
|---|---|---|---|
| P1-FR-70 | MUST | Disk quota, retention and GC rules exactly as spec section 5 | GC property test invariant 5 |
| P1-FR-71 | MUST | Compaction of packs with < 50% live bytes, crash-safe (section 5.8) | Fault tests |
| P1-FR-72 | MUST | Initial ingest and compaction at low CPU and IO priority, read rate limit | Measure with `pidstat` in benchmark |
| P1-FR-73 | MUST | RSS ceiling (default 256 MiB): caches shrink before the ceiling; if still exceeded, ingest pauses and status is Degraded | Test with tiny ceiling |
| P1-FR-74 | MUST | Storage usage view: per workspace bytes, top paths by history size, "free space now" action | Integration test |

### 3.8 Security

| Id | Pri | Requirement | Acceptance |
|---|---|---|---|
| P1-FR-80 | MUST | Master key in OS keychain (Secret Service) when available, else `0600` key file with a visible warning | Test both paths |
| P1-FR-81 | MUST | Store directories `0700`, files `0600`; daemon refuses a store with wider permissions and explains. Exception: the files under `workspaces/<id>/gitlinks/` are hard links to the user's Git objects, share their inode and keep their mode (normally `0444`); they are not checked and their mode is never changed. The directories there are `0700` and are checked | Test |
| P1-FR-82 | MUST | Event payloads that may contain commands are encrypted | Unit test: payload bytes not plaintext |
| P1-FR-83 | MUST | `rws purge` (workspace or all) with interactive confirmation; extension command with modal confirmation | Test |
| P1-FR-84 | MUST | No network calls (enforced by a test that runs the daemon in a network namespace with no interfaces and checks nothing fails) | CI test |

### 3.9 Status

| Id | Pri | Requirement | Acceptance |
|---|---|---|---|
| P1-FR-90 | MUST | Status states and gap recording exactly as spec section 7 | Unit tests on state machine |
| P1-FR-91 | MUST | Status bar shows state + lag; tooltip shows last durable time, store usage, unprotected counts by reason | Integration test |
| P1-FR-92 | MUST | `Rewindspace: Show Protection Report`: in-scope count, protected count, excluded count by rule, over-size list, unwatched subtrees | Integration test |
| P1-FR-93 | MUST | Pause and resume protection per workspace (`Rewindspace: Pause Protection`, `Rewindspace: Resume Protection`) as spec section 7 (Pause, provisional). While paused, capture stops for that workspace, status is Paused (never Protected) with `paused_at`, and the paused interval is recorded as a gap. The pause survives a daemon restart. Risky actions are still detected and notified with the note that changes after the pause were not saved, and the count of affected files that have a copy from before the pause (no claim that it is the latest content). `checkpoint.create`, `checkpoint.barrier`, `restore.plan`, `restore.apply` and `restore.undo` fail with `workspace_paused`. `workspace.pause` fails with `restore_applying` while a restore of the workspace is Applying; it is allowed while one is Failed. On resume, a reconcile scan runs (status Catching up) before the status can return to Protected. The commands act on the workspace folder of the active editor; in a multi-root workspace with no active editor in a registered folder, they ask with a QuickPick | Daemon integration test: pause, change files, restart the daemon (still Paused), `checkpoint.barrier` and `restore.plan` return `workspace_paused`, delete 20 files of which 8 were captured before the pause (`action.risky` with no new versions and 8 with a pre-pause copy), resume; pausing during an Applying restore returns `restore_applying`; check the gap record covers the pause and the reconcile scan captures the changes. Extension test `extension/test/e2e/pause.test.ts` (T1.7.8) |

## 4. Non-functional requirements

Targets are **initial**. They are validated in M1.8 and may be revised with evidence (record the change in this file).

| Id | Metric (see engineering standards section 3.3) | Corpus | Target on REF-WSL |
|---|---|---|---|
| P1-NFR-01 | `ingest_time_s` | C-MEDIUM | ≤ 120 s |
| P1-NFR-02 | `ingest_time_s` | C-LARGE | ≤ 15 min |
| P1-NFR-03 | `capture_latency_ms` p99 | C-CHURN 100 changes/s, 4 KiB-1 MiB files | ≤ 1000 ms |
| P1-NFR-04 | `missed_versions` | C-CHURN where each file is rewritten no faster than every 500 ms | 0 |
| P1-NFR-05 | `barrier_latency_ms` p95 / p99 | C-LARGE idle | ≤ 150 / 1000 |
| P1-NFR-06 | `idle_cpu_pct` | C-LARGE | < 1% |
| P1-NFR-07 | `idle_rss_mib` | C-LARGE | ≤ 150 |
| P1-NFR-08 | `busy_rss_mib` | C-CHURN | ≤ 256 |
| P1-NFR-09 | `restore_time_s` (all files after `rm -rf`) | C-MEDIUM | ≤ 30 |
| P1-NFR-10 | `store_ratio` after ingest | C-MEDIUM (text heavy) | ≤ 0.5 |
| P1-NFR-11 | Timeline first page load | 100k actions | ≤ 300 ms |
| P1-NFR-12 | Extension activation (with daemon running) | - | < 200 ms |

## 5. Design

### 5.1 Registration flow

```mermaid
sequenceDiagram
  participant U as User
  participant E as Extension
  participant D as Daemon
  E->>D: workspace.probe {root}
  D-->>E: {fs_type, supported, reason?, estimate?: files, bytes, dirs, partial}
  alt unsupported
    E->>U: explain (e.g. "/mnt/c is not supported, move the project to ~/")
  else supported
    E->>U: "Protect this folder? About N files, X MiB" (cut walk: "More than N files, X MiB so far") [Protect] [Not now] [Never]
    U->>E: Protect
    E->>U: "Protect secret files? (encrypted, local only)" [Yes] [No]
    E->>D: workspace.register {root, protect_secrets}
    D-->>E: {workspace_id}
    D-->>E: notifications ingest.progress ... status.changed(Protected)
  end
```

### 5.2 Per-path capture state machine

```mermaid
stateDiagram-v2
  [*] --> Clean
  Clean --> Dirty: fs event or scan mismatch
  Dirty --> Dirty: new event (settle deadline reset)
  Dirty --> Reading: settle deadline reached and dequeued
  Reading --> Durable: stat unchanged before/after read and commit done
  Reading --> Dirty: stat changed during read (retry < 3)
  Reading --> Unstable: changed during 3 reads
  Unstable --> Dirty: quiet for 2 s
  Reading --> Missed: file vanished or replaced before read
  Missed --> Clean: marker recorded (and tombstone if absent)
  Durable --> Clean
```

- The **Path State Table** stores per path: interned path id, last stat tuple, last durable version id, state, settle deadline.
- **Memory budget:** ~100 bytes per path target, so 100k paths ≈ 10 MiB. Paths are interned in a single arena with parent-pointer encoding to avoid repeating prefixes.

**Path State Table contract** (T1.2.5, `internal/capture/state.go`):

- `capture.Table` holds an `Entry` per path: the stat tuple `(mode, size, mtime_ns, ctime_ns, inode)`, the id of the last durable `versions` row (0 when none), the state of the diagram above (`clean`, `dirty`, `reading`, `unstable`, `missed`, `durable`) and the settle deadline in nanoseconds on the caller's clock. The interned path id is the table's own node index and is not exposed. The table stores states; the scheduler (T1.2.6) owns the transitions.
- **Interning:** every path component is a node with its parent's index, its first child and siblings, and its name in one byte arena; a hash index (open addressing, linear probing) maps (parent, name) to the child. A directory node holds no entry and is freed with its last entry, so deletes do not leave nodes behind. Nodes live in fixed blocks of 1024 (80 KiB), so the array grows without copying; freed nodes are reused and the arena is compacted once freed names are half of it and at least 4096 bytes, so churn (editor temp files) keeps memory bounded.
- **Memory** (`TestTableMemory100k`, 100k paths shaped like a JS monorepo and a vendored Go module, mean path 76 bytes, about 118k nodes): 12.2 MiB of heap, 127 bytes per path, against 19.0 MiB for a plain `map[string]Entry` of the same paths. `Table.Bytes` reports the heap the table holds (node blocks, arena and index at their capacity), within 5% of the measured heap (in practice within 0.1%), for the RSS ceiling (P1-FR-73). The table cannot shrink: it has nothing to drop, so caches elsewhere shrink first. The remaining gap to the 100-byte target is mostly the names (17 bytes per node in the test); deduplicating repeated names (`index.ts`, `client.go`) is the next step if a measurement needs it.
- **Operations:** `Lookup`, `Upsert(path, fn)` (fn edits the entry in place, sees the zero entry for a new path, and leaving its state zero stores nothing, so an update of known paths only is one call), `Delete`, `Subtree(dir)` and `DeleteSubtree(dir, fn)` (one atomic call that reports each removed entry, for the tombstones of a recursive delete or a directory moved away). A path must be clean and relative with components of at most 255 bytes, else `ErrInvalidPath`. A directory move is a `DeleteSubtree` of the old path and an `Upsert` per new path; a cheaper in-place move of the subtree waits until T1.2.6 needs it.
- **Scanner baseline:** the table implements `capture.Known` (`LookupStat`, `SubtreeStats`), so `Scan` reads it directly instead of a copy into a map; `capture.KnownMap` adapts a map. A nil `*Table` is the empty state, as a nil `Known` is (issue #56).
- **Concurrency:** one `sync.RWMutex`; every operation is atomic, so the event router, scans, readers and the commit coordinator (section 5.5) may share one table. Callbacks and the loop body of `Subtree` run with the table locked and must not call it. Lookup is about 0.4 µs and an update about 0.6 µs on REF-WSL (Intel Core Ultra 7 255H; `BenchmarkTableLookup`, `BenchmarkTableUpsert`, 100k paths), with no allocation.
- **Not in T1.2.5:** rebuilding the table from SQLite at daemon start (architecture section 3.1) belongs to T1.2.8 (owner decision of 2026-12-25, [issue #95](https://github.com/henryng15/rewindspace/issues/95)), which adds `ctime_ns` and `inode` to `versions`. The time of the last seen event that a missed-version marker records (P1-FR-15) is not an entry field; the scheduler (T1.2.6) keeps it with the pending change.

### 5.3 Initial ingest

1. **Walk** the tree, applying excludes; record `(mode, size, mtime_ns, ctime_ns, inode)` per file. The walk is the reconcile scan of the start (`capture.Scan`, one thread, within the bound of 2 on REF-WSL) and starts after the watcher (T1.2.3) has watched every in-scope directory in `NewWatcher`, so changes during ingest are not missed (see the watcher contract in section 5.4).
2. **Classify** with Git when the root holds `.git`: one `git status --porcelain=v2 -z --ignored=matching --untracked-files=all --ignore-submodules=all --no-renames` call (`capture.ClassifyIngest`). The daemon runs it unasked, so git is run with `--no-optional-locks` (the index is not written), without the file system monitor and the content filters the configuration names (read with `git config`, which runs nothing), without hooks, `fetch.bundleURI`, credential helpers or an askpass program, with every transport refused (`GIT_ALLOW_PROTOCOL` set to one random name per command, which no configuration key overrides or predicts, so nothing is fetched and no remote helper, ssh command or proxy runs) and without inherited `GIT_*` variables, and with a 2 min bound (provisional). Priority is all that depends on the answer: without a repository, or when Git fails (no `git` program, a corrupt index, a repository of another user, the bound), every file is in the first class, so the ingest goes in path order, and the failure is logged.
3. **Queue** files by priority:
   1. untracked and ignored (in-scope) files: Git cannot recover them. Also what the repository at the root cannot tell about: the files of `.git/`, and everything in a nested repository or a submodule;
   2. modified tracked files: Git has an older version only;
   3. clean tracked files: Git can recover them while `.git` exists.
4. **Persist progress:** the cursor is the `versions` rows themselves, committed with each batch. After a restart the Path State Table is rebuilt from them, so the walk finds a stored file unchanged and it is not read again, and the files left are classified and queued again. Until the ingest is done, the workspace store has no `ingested` file ([architecture section 4](../02-architecture.md#4-storage-layout)).
5. Status is **Catching up**, and `workspace.status` carries `ingest: {files_total, files_protected, untracked_done}`, from which the client writes "N of M files protected; untracked files done", so the user sees the important part finish first. `untracked_done` is true only when every untracked or ignored file of the ingest has a version. A file renamed before its read stays in the ingest, in its class, under its new name. A file that back-pressure drops (section 5.5) stays in the ingest until the scan of its folder ends. A file whose reads ran out of tries no longer holds the ingest up and is not counted as protected.

The daemon keeps at most a few ingest reads waiting for its workers, and the scheduler pauses them above the low bound of section 5.5, so live changes do not wait behind the ingest. **Not in this task:** low IO priority and the read rate limit (P1-FR-72, tracked in [issue #124](https://github.com/henryng15/rewindspace/issues/124)), and the `ingest.progress` notification of sections 5.1 and 6 (a client asks `workspace.status`).

### 5.4 Event handling details (inotify)

| Event | Handling |
|---|---|
| `IN_CREATE` (dir) | Add watch, then scan the new directory (files may have been created before the watch existed) |
| `IN_CREATE`, `IN_CLOSE_WRITE`, `IN_MODIFY` (file) | Mark Dirty; `IN_CLOSE_WRITE` shortens settle to 50 ms |
| `IN_ATTRIB` | Mark Dirty only if mode changed (stat compare). On a directory: scan it, since a `chmod` may have made it unreadable (T1.2.9) |
| `IN_DELETE` | If last durable version exists: tombstone; if Dirty with no durable version: missed marker |
| `IN_DELETE_SELF` / `IN_IGNORED` (dir) | Drop watch; descendants without explicit delete events get tombstones after a 200 ms grace scan |
| `IN_MOVED_FROM` + `IN_MOVED_TO` (same cookie, ≤ 100 ms) | Rename: new path gets a content version pointing to the same object; old path gets a tombstone with `renamed_to` |
| `IN_MOVED_FROM` without pair | Treated as delete (moved out of scope) |
| `IN_MOVED_TO` without pair | Treated as create (moved into scope) and read |
| `IN_Q_OVERFLOW` | Gap start for this workspace only; full reconcile scan of it; gap end when scan completes |

Atomic-save editors (write temp, rename over target) show up as `IN_MOVED_TO` onto an existing path: treated as a modify of the target.

**Watch budget** (spike S2: REF-WSL allows 524288 watches, VS Code already holds about 14k, C-LARGE needs about 6.3k):

- One inotify instance per workspace (provisional decision of 2026-12-24; the owner can override it). The queue limit and `IN_Q_OVERFLOW` are per instance, so an overflow gaps and rescans only its own workspace. Instances stay far below `max_user_instances` (S2: 15 of 128 in use). Every in-scope directory is watched; unwatched subtrees appear only after a real `ENOSPC` (spec section 6.2).
- `rws doctor` and the registration probe count all inotify watches of the user (from `/proc/*/fdinfo`), not only the daemon's, and warn when the workspace's directories plus the watches in use exceed 80% of `max_user_watches`, printing the `sysctl` command to raise it. Each watch is counted once: for a workspace the daemon already watches, its directories are part of the in-use count and are not added again.
- Raising `max_queued_events` (16384 on REF-WSL) is suggested only after an `IN_Q_OVERFLOW` gap was recorded.

**Watcher contract** (T1.2.3, `internal/capture/inotify.go`):

- Before it delivers any event, the watcher watches every in-scope directory (`capture.WalkDirs` with the scope of T1.2.1; no watch at or below an excluded directory, links never followed). Initial ingest (T1.2.8) walks after that, so no change during ingest is missed.
- It delivers a typed stream: create, modify, close-write, attrib, delete, moved-from and moved-to with a path relative to the root and the rename cookie, plus `overflow` and `root_gone`. Paths may be excluded (a secret file, a `node_modules` created in a watched directory): the caller applies the scope. Rename pairing for versions is the scheduler's (T1.2.6).
- A directory `IN_CREATE` or `IN_MOVED_TO` reaches the caller only after that directory and every in-scope directory below it are watched, so the caller's scan of the subtree misses nothing.
- A directory `IN_MOVED_FROM` waits up to 100 ms for its `IN_MOVED_TO`. With the pair, the subtree keeps its watches under the new path (they go if the new name is excluded); without it, the directory left the workspace and the watches of its subtree are removed.
- `ENOSPC` on a directory leaves it and its subtree without watches; other directories are still tried. `Watcher.UnwatchedDirs` lists every directory without a live watch, for the `unwatched_dirs` status cause and the periodic stat scan of spec 6.2. A directory that cannot be watched for another reason (for example `EACCES`) is listed too. The periodic scan of those directories, which also retries their watches, is the issue #52 extension of T1.2.4 ([issue #52](https://github.com/henryng15/rewindspace/issues/52), owner decision of 2026-12-25). `Watcher.RetryWatches` is the retry: it walks again each directory without a watch whose parent has one, as at start, so its subtree is watched as far as the limit now allows, directories made in it meanwhile are added and those removed meanwhile are dropped (no event reported either). A directory watched again this way reports nothing for what changed while it had no watch: the caller scans it after the retry.
- On `IN_Q_OVERFLOW` the watcher first walks the workspace again, so the registry matches the disk (new directories watched, vanished ones dropped, directories without a watch tried again), then delivers `overflow`: the gap signal of this workspace for the status engine (T1.2.12) and its reconcile scan (T1.2.4).
- No watcher interface yet: architecture section 7 puts the watcher behind an interface, but inotify is the only implementation in Phase 1. The interface comes with the second watcher (macOS FSEvents, spec 6.4).
- Fault tests: a real `ENOSPC` from the kernel in a user namespace whose own limit (`/proc/sys/user/max_inotify_watches`) is lowered, skipped where unprivileged user namespaces are refused, plus an injected add-watch budget; a real `IN_Q_OVERFLOW` from flooding one of two workspaces whose events are not read.

**Reconcile scanner contract** (T1.2.4, `internal/capture/scan.go`):

- `capture.Scan(root, scope, dir, known)` stats every in-scope file and symlink at or below `dir` (`.` for the whole workspace) and compares each with `known`, the last known state given by the caller (a `capture.Known`: the Path State Table of T1.2.5, or a `capture.KnownMap`). The tuple is `(mode, size, mtime_ns, ctime_ns, inode)`, compared field by field. It returns the change candidates for the scheduler (created, modified, deleted, sorted by path), the new state of the subtree and the directories it could not read. It reads no content and stores nothing.
- A content change that keeps the size and sets the mtime back still changes `ctime`, and an atomic save gets a new inode, so both are modified candidates. Renames are not paired: a scan sees the old path deleted and the new one created, and dedup keeps the content from being stored again.
- Links are never followed: directories are opened with `openat` and `O_NOFOLLOW`, also the ancestors of `dir`, so a subtree whose ancestor became a link has nothing on disk. Excluded directories are not entered, and a known path that the scope now excludes is neither changed nor deleted. A directory that cannot be read (`EACCES`) is listed and its known paths are kept, never deleted. A missing root is an error, not the deletion of every file.
- Run alongside writes, a scan sees each directory at some moment during the scan; later changes come as watcher events or with the next scan.
- **Caller's duty** (issue #56): `Scan` reads `known` after its walk, and the table is live, so a file created and recorded after its directory was listed comes out deleted, and one deleted after it was stat'ed comes out created. The caller checks every candidate before it acts on it; the scheduler (T1.2.6) gives a deleted candidate its tombstone only if `lstat` no longer finds the path or finds something that is neither a regular file nor a symlink there (a directory, a FIFO, a socket), and reads a created or modified one only if the path is still there and the table holds no equal tuple, and no later ctime unless the file is still as the scan saw it.
- `Event.ScanDir` says which scan an event calls for: the whole workspace after `overflow`, the directory itself after a directory create or moved-to. A directory delete also ends in a subtree scan of that directory, which the scheduler (T1.2.6) starts after the 200 ms grace above. A directory moved-from without its pair needs no scan: the scheduler took its known paths out of the table at the moved-from and gives each a tombstone. The daemon wiring (gap, status, scheduler) comes with T1.2.12 and the daemon. The subtree scan is the one the periodic scan of unwatched directories runs (the issue #52 extension of T1.2.4).
- **Unwatched folders** (issue #52 extension, spec 6.2, S-13): `capture.UnwatchedLoop` runs a pass every 30 s (`Run(ctx)`, or `Tick` for one pass). A pass lists `Watcher.UnwatchedDirs`, calls `Watcher.RetryWatches`, then scans every listed directory that has no listed ancestor and hands each result to `Scheduler.Scanned` as a scan the caller ran, so its candidates are checked and read as reconcile changes, and a failed or partial scan keeps its gap open in scan mode like any other. Retry before scan: a directory watched again by the pass is still scanned by it, so a change from before its watch is found and a later one comes as an event. A change in an unwatched folder is so offered within 30 s plus the scan time; a pass with nothing unwatched does nothing, and passes never overlap. Tests replace the ticker and the add-watch call (a raisable budget), and a child process in a user namespace lowers and raises the kernel's own limit. The owner of the workspace starts `Run` and stops it with its context before it closes the watcher and the scheduler; that wiring comes with T1.2.12 and the daemon.
- A `versions` row read from disk stores the whole tuple `(mode, size, mtime_ns, ctime_ns, inode)` since migration 4, so the table rebuilt from SQLite at daemon start (architecture section 4.2) is a complete baseline for the reconcile scan (T1.2.8, [issue #95](https://github.com/henryng15/rewindspace/issues/95)).

**Scheduler contract** (T1.2.6, `internal/capture/sched.go`):

- `capture.Scheduler` takes watcher events (`Event`), scan results (`Scanned`) and ingest paths (`Ingest`, for T1.2.8), applies the scope to every event, drives the states of section 5.2 in the Path State Table and offers work items to a `capture.Worker`: `read`, `tombstone`, `rename`, `missed` and `scan`. It writes nothing to the store. The reader (T1.2.7) and the write path carry the items out and report reads and renames back with `Complete`: durable (with the new version id and the stat read), changed during the read, or vanished. `Offer` may refuse an item when the worker is busy; the scheduler keeps it and offers it again on its next call, and while refused work waits `NextDeadline` is at most 10 ms away, so the work comes back without a new event.
- **States:** dirty with a settle deadline 150 ms after the last event (50 ms after `IN_CLOSE_WRITE`), reset by every event; reading once dequeued; clean once committed, or dirty again if an event came during the read. A read whose stat changed is retried after the settle delay; the third makes the path unstable until it has been quiet for 2 s. Durable and missed are passed through within one call. A missed marker carries the wall time of the last event before the loss (P1-FR-15).
- **Priority** (architecture section 3.1): pending deletions (tombstones, renames and missed markers, which read nothing) first, then scans, then second reads of young files, then the reads a barrier waits for ("Barrier" below), then live changes (events and scan candidates), then the three ingest classes of section 5.3. Within a queue, the earliest deadline first.
- **Deletes:** a tombstone if the path has a durable version, preceded by a missed marker if it had a change not read yet. A read that finds the path is not a file in scope (`OutcomeNotFile`: a FIFO, a socket, a device or a directory, spec 1.1) forgets the path, and gives it a tombstone if it had a durable version, since the file it held was replaced. It records no missed marker for the non-file itself, but a change of the file it replaced that was never read is lost and gets one (P1-FR-15): when the file was deleted or renamed over during the read, and, as for any target that a rename replaces, when the rename came before the read. A delete during a read ends in a tombstone of the version just read. A scan candidate on a path being read is not dropped: a deleted one makes the read end in a tombstone, a created or modified one in another read, since the read may have taken its last stat before the change and its event may be lost (an overflow). An event during a read counts even in a folder in scan mode.
- **Renames:** a moved-from takes its paths out of the table at once and waits 100 ms for the moved-to with the same cookie, in either order. A pair gives a `rename` item: the new path gets a version with the object of the old path's last durable version, the old path a tombstone with `renamed_to`. The new path is read after that if the old one had an unread change, or if its mode, size, mtime or inode on disk differ. An unread change of a target that is replaced gets a missed marker, whether the old path was known or not (a FIFO, or a path out of scope). With nothing durable at the old path, the target is read as a modify (atomic save), with no marker or tombstone for the temp file. Unpaired, a moved-from is a delete and a moved-to a create, read 150 ms after its event. A directory pair renames every known file below it, then scans the new path; a directory moved out (unpaired, or to an excluded name) gives a tombstone per known file. When either side of a file rename is being read, the old path gets a plain tombstone and the new one is read; a source being read that pairs with an in-scope target gets no missed marker (an atomic save's temp file). **One ordering rule** (second review of PR 57, issue #58): tombstone, rename and missed-marker work on a path goes out in event order, and an item that names a path, as source or target, waits until every earlier uncommitted rename on that path has committed; a read of the path waits too, so its version comes after the rename's. Until a rename commits, its target holds a placeholder version, which `Complete` replaces with the rename's own version in the table and in every waiting item, so the version id an item carries when it is offered is the last version of the path it names. Every rename must be reported with `Complete`; one reported with an outcome other than durable was not stored, so its target is read again as new content and the source's tombstone is queued again. `TestSchedRenameModel` checks this against a model of the write path (`pgregory.net/rapid`, 1000 random sequences of writes, deletes and renames over 4 files with commits delayed and reordered).
- **Scans:** after a directory create and after `overflow` at once, after a directory delete when the 200 ms grace has passed. The worker runs `Scan` and passes the work item, the result and the error of `Scan` to `Scanned`, which checks each candidate as the scanner contract asks; every scan the worker takes must be reported. A scan that fails or cannot read a directory keeps its gap open and is retried (issue #62): see the failed-scan rows of the scan-mode table below. **`Close`** stops the scheduler at daemon stop (issue #62): events, scan results and ingest paths that follow are ignored and no read or scan is offered, but tombstones, renames and missed markers still are: those queued, those a later `Complete` makes, and those of a rename half still waiting for its pair (a moved-from ends as a delete of what it held). A queued missed marker is the only record of a lost version (P1-FR-15), so the daemon stops in this order: `Close`, wait until every read and rename it took is reported with `Complete`, then run `Advance` at `NextDeadline` until `NextDeadline` returns `ok = false`. Changes not read yet, and the folders `Close` returns, are left to the reconcile scan of the next start.
- **Back-pressure** (section 5.5, spec 5; provisional decision of 2026-12-24 for the folder choice, the owner can override it): the live queue (events and scan candidates; the ingest does not count, or it would pause itself) has a low bound of 10k paths or 256 MiB of pending bytes (the last known size of each path) and a high bound of 50k paths. Above the low bound the ingest pauses. Above the high bound, folders switch to scan mode: the parent directories of the pending paths, most pending paths first, until the queue is back at the low bound. Scan candidates do not count toward the high bound and are never dropped, so a scan that finds more changes than the bound does not put its folder back in scan mode, which would repeat forever. A folder in scan mode loses its pending reads (its paths are clean again with their last durable stat), its events queue no reads (deletes and renames still count), and a scan of its subtree, with a scan id in the work item's `Version`, is offered once the live queue is at the low bound. From that offer on the folder is scanning: its events queue reads again, since the scan runs after them, but it stays in scan mode. `Scheduler.BackpressureDirs` lists the folders in scan mode, those of back-pressure and those of a failed scan, for the `backpressure` cause (EXPERIENCE, whose copy covers both), each with its gap still open; the gap record is the status engine's (T1.2.12).
- **Scan-mode exit** (the owner asked on 2026-12-25, on PR 57, for a conservative and tested exit; the 1 s and 30 s figures are a provisional choice the owner can override): a folder leaves scan mode only when `Scanned` reports, for a scan of that folder offered since it last lost its reads, the whole subtree: no error and no unreadable directory at or above the folder. A shorter queue never ends scan mode, nor does any other scan, even one of a directory above. The other outcomes, with their limits:

  | Outcome | Folder | Next scan |
  | --- | --- | --- |
  | Scan succeeds | leaves scan mode | none |
  | `Scanned` with an error (root missing, open failed) | stays | after 1 s, doubling per failure in a row, at most 30 s (the period of the unwatched-subtree scan, spec 6.2) |
  | Unreadable directory at or above the folder | stays | as for an error |
  | Unreadable directory below the folder | leaves; each unreadable directory below switches to scan mode in its place, scanning, so its gap stays open | of each unreadable directory, after 1 s, then as for an error |
  | Worker refuses the offer | stays, still dropping its events | offered again within 10 ms |
  | No result yet (a slow scan) | stays | none until it reports (issue #62): one scan-mode scan of a folder runs at a time, so a slow scan-mode scan walks once (other scans of the same folder can still run beside it). A late result counts, since it was offered after the drop. A scan the worker never reports keeps the folder in scan mode, with its gap open |
  | Queue above the high bound again while scanning | loses its reads again; earlier scan ids no longer count | once the queue is at the low bound |
  | Any other scan (after an overflow, a directory create, delete or move, an old scan id, or the caller's) fails, or cannot read its folder or a directory above it (issue #62) | enters scan mode, scanning (its events still queue reads), or stays; the scans of it offered so far no longer count, since they may have walked before the changes the failed scan missed | after 1 s unless one is queued, then as for an error |
  | Any other scan cannot read a directory below its folder | each unreadable directory as in the row above | as in the row above |
  | Any other scan succeeds | unchanged | unchanged |
  | `Close` (daemon stop) while in scan mode | stays; `Close` returns the folders, and results after it are ignored | none: the reconcile scan of the next start (T1.2.4, T1.2.8) finds the changes |

  Every scan-mode scan waits while the live queue is above the low bound. Limits: a directory that stays unreadable is retried every 30 s and listed in `BackpressureDirs` for as long as it stays so, under the `backpressure` cause, whose copy does not claim that changes still arrive too fast; a folder is walked by one scan at a time, so a slow scan delays the next but never runs twice; a folder chosen again while scanning is scanned again from the start, once its scan out has reported. `TestSchedScanMode*` cover each row with an injected clock, and `TestSchedScanModeModel` runs 1000 random sequences (`pgregory.net/rapid`) with bounds of a few paths and scans that walk early, report late, succeed, fail or are partial, overflows whose lost change only a scan can find, and a `Close` in a quarter of the sequences: at the end every file is as the model of the write path says or lies in a folder still in scan mode or under a scan still running, and after `Close` every deleted file still has its tombstone.
- **Time:** an injected clock; `Advance` acts on the deadlines and `NextDeadline` says when the next one is. The caller hands every event it has received to `Event` before it calls `Advance`, as the watcher drains the kernel queue before it gives up on a pair, so a rename half does not expire while its pair waits in the channel.
- **Not in T1.2.6:** the wiring to the watcher, the reader and the daemon (T1.2.12; T1.2.7 adds the reader only); read errors other than a vanished file (the reader of T1.2.7 reports a permission error as its own status, `ReadDenied`; since T1.2.9 it comes back as `Result.Denied`, which keeps the file pending); events rows (T1.3.1).

**Capture wiring** (T1.2.12 part 1, `internal/daemon/capture.go`):

- **Per workspace:** the daemon starts the capture of every registered workspace at daemon start and at registration: its own watcher, scheduler (over an in-memory Path State Table), unwatched loop and two workers that carry out the work items, which group commit writes to the workspace store. A worker does not wait for the commit of a tombstone or missed marker: it submits it and takes the next item, and at most 256 of them wait for their commit, so many deletions share group commits and do not hold up file capture. Each is still handled when its commit ends (a failed one gets its gap record), and versions of one path are ordered by `seq`, which the scheduler gives in the order it hands work out, whatever commits first. At daemon start the Path State Table is rebuilt from the latest version of each path ([architecture section 4.2](../02-architecture.md#4-storage-layout), migration 4), and once the watcher watches, a reconcile scan of the whole workspace compares the disk with it (T1.2.8, issues #54 and #95): an unchanged file is not read and gets no version row, and a file deleted while the daemon did not run, or replaced by a directory, gets a tombstone. A path the scope took out meanwhile gets none and keeps its versions. **Known gap until T1.2.16:** the scan does not know mount points, so a folder with captured files that a mount hides when the daemon starts has them recorded as deleted, against spec 6.3. Their earlier versions are kept and can be restored, but their latest version is a tombstone, and unmounting while the daemon runs does not undo it until the files change or the daemon starts again. Every file without a full stat tuple in the store is read once: all of them after the upgrade to migration 4, and a renamed file after the next start. A candidate is read even when the table holds a later ctime, if the file is still as the scan saw it: the wall clock stepped back. Until the initial ingest of a workspace is done, the files the start scan finds new are queued by the ingest classes of section 5.3 instead of as scan candidates.
- **Sequence and paths:** each work item takes the next workspace `seq` when the scheduler offers it, so the versions of a path are numbered in the order the scheduler hands its work out. The sequence goes on after the highest `versions.seq`; a refused offer leaves a gap, so `seq` is monotonic, not dense. A path gets its `paths` row with the first version that names it, `first_seen_seq` that version's `seq`.
- **Reads:** `ReadFile` streams into `PutReader`, and the version references the stored object (`Write.Object`, architecture section 4.2). `ReadFile` ends `ReadNotRegular`, with the path's stat, for a path that is there but is not a regular file. A symlink is then read with `capture.ReadLink` and stored as a symlink version that holds its target (P1-FR-21). Any other type (a FIFO, a socket, a device or a directory) is not in scope (spec 1.1) and is `OutcomeNotFile`: no version of an in-scope file was lost, so it gets no missed marker (spec section 2.1). `ReadChanged` and `ReadRacy` are `OutcomeChanged` and `ReadVanished` is `OutcomeVanished`; `ReadDenied` (with `Result.Denied`, which keeps the path pending and lists it for barriers, T1.2.9), a failed read and a failed commit are `OutcomeChanged` too, so the path is tried again.
- **Renames and markers:** a rename's target gets a version with the object, kind, size, mode and mtime of the source's version, and the source a tombstone; schema v1 has no `renamed_to`, so the tombstone does not name the target. A rename is reported durable only when both rows committed. Otherwise the target has no version of its own: `Complete` gives it none (version 0), reads it again as new content (in a folder in scan mode it forgets the path, so the folder's scan finds it as new), and queues the source's tombstone again, ahead of any later work on the source. A rename waiting to copy that target's version (a chained rename `b` to `c` after `a` to `b`) has nothing to copy: it is not offered, and its own target is handled the same way. Tombstones and missed markers have no object; a missed marker's `captured_at_ms` is the wall time of the last event before the loss.
- **Young-file second read** (issue #74 option (b), owner decision of 2026-12-25): a durable read whose file's ctime is less than `capture.RecheckDelay` (N, provisional 2 s) before the read started reports `Result.Recheck`. The scheduler then offers a `WorkRead` with `Recheck` set and the version just made, N after that read, in every mode: neither the low bound nor scan mode holds it. It goes out only if the path is still clean at that version, since a later change makes a read of its own. The second read stores a new version only if the object id differs, and never asks for a third. While it waits the path is clean, not pending; a barrier (T1.2.9) waits for it only if its file was, at any time since the first read, in an unwatched subtree or a folder in scan mode, or affected by `IN_Q_OVERFLOW` (spec 2.2), which T1.2.9 builds. After `Close` no second read goes out; the next start makes it up (T1.2.8): the version of a young read is marked, the mark is cleared once a later read finds the same content, and a version still marked has its file read once more.
- **Scope changes** (P1-FR-04, issue #90): a re-register that changes `protect_secrets` rebuilds the scope and scans the whole workspace again. A `settings.set` that changes `exclude`, `protectSecrets` or `protectGitDir` rebuilds it and scans each subtree it brings into scope: every folder in scope under the new scope only, and every folder in scope under both that directly holds a file or link in scope under the new scope only, never a folder below one already listed. The new scope is in force before the call returns: `settings.set` and `register` give it to the scheduler (`Scheduler.SetScope`) and to the scans the workers start from then on, so an event for a change made after the reply is judged by it (second review of PR #99). The scans of the unwatched loop use the watcher's scope, which changes only at its walk (below), and a scan already running keeps the scope it started with; so the scheduler judges by its own scope every read it would queue, not only those of events (issue #103): the retry of a read in progress whose stat changed, the read again of a path changed during its read, the read again of the target of a rename not stored, a candidate of a scan that started with the old scope (a worker scan, the start reconcile scan or a pass of the unwatched loop) and an ingest path. A path out of scope is not queued: it is clean again with its last durable stat, or forgotten if it has none, as a dropped pending read. A delete that such a scan reports for a path out of scope is judged the same way, as a delete event is: it gets no tombstone and the path stays clean at its last durable version, and a read in progress of that path ends as its own outcome says (review of PR #104). The daemon's reader checks the scope in force before it reads, so a read offered before the change and taken by a worker after it reads and stores nothing; a read already past that check finishes, and the scheduler does not retry it. One goroutine then applies the rest in order, the newest scope waiting winning (when more than one waited, it scans the whole workspace, since the scheduler dropped the pending reads of what a scope between them took out): `Watcher.SetScope`, which walks the tree again, watches what is now in scope and drops what is not, then the scans. Until that walk is done, a folder the change brings into scope has no watch yet, and its scan finds what is there. What a change takes out needs no scan: the watcher drops its watches, the scheduler drops its pending reads (the path is clean again with its last durable stat, or forgotten if it has none) and its versions are kept.
- **Stop:** the daemon stops each capture with `Scheduler.Close`, then carries out what the notes need (tombstones, renames, missed markers, and the reads and renames already offered) for at most 5 s in total for all workspaces (provisional, the owner can override it). What is left gets a gap with reason `unrecorded` on its path, and the goroutines and the store close. Changes not read yet are found by the reconcile scan of the next start.

**Git object links** (T1.2.19, `internal/daemon/gitlink.go`): the scheduler and the scans drop `GitObjects` paths, so their content never reaches the reader. Each capture runs one linker goroutine with a set of pending paths: the daemon's event loop adds the files created or renamed into `.git/` and the folders created or moved there (the folder above for `HEAD`, `objects/` and `refs/`, which can complete a submodule Git directory), and `.git/` as a whole after an overflow and after each scope the watcher takes, the first one at the start included. For a folder the linker walks it; for each file that the scope in force gives to Git protection it calls `LinkGitObject`. A file gone before its link is not a failure. Links that failed are retried every 30 s, and the folders of `.git/` without a watch are walked at the same time. Links are kept when the scope takes their files out; releasing them is retention's (T1.5.3).

**Status engine** (T1.2.12 part 2, `internal/daemon/status.go`):

- **Evaluation:** each running capture evaluates its status every second, and on `workspace.status`. The inputs that walk the workspace or scan the database (excluded folders, store size, corrupt copies, mount class) are reused for 30 s, and taken again after a settings change. `status.changed` goes to every connection that said `daemon.hello` when the state, the reasons or `paused_at` change; it is queued per connection, and a client that does not read it within 1 s, or has 256 waiting, is disconnected.
- **State order:** Unprotected, Paused, Degraded, Catching up, Protected. A workspace whose capture does not run is Unprotected, also when no cause id says why (root gone, watcher stopped, capture failed to start, or a write to the store failed; a full disk has the cause `store_disk_full`).
- **Lag warning** (`capture_slow`, spec 7, owner decisions of 2026-12-25, issue #106): a live warning only; the benchmark of P1-NFR-03 stays the evidence for the target. The scheduler reports it (`Stats.Slow`) over the last 60 s; `lag_ms_p99` stays the p99 of the finished samples.
  - **Finished sample:** one per durable read caused by an event, from the last event the read covers to the durable commit.
  - **Waiting sample:** exactly one per file that has a change not yet durable, whatever the number of events, retries or torn reads: its current age, from the first event that no durable version covers.
  - **Not counted:** initial ingest reads, reconcile reads, young-file second reads, unreadable files (`read_denied`). A file has no sample while its reads are refused. Its clock is not restarted: if it becomes readable and the next read still stores nothing (for example a torn read), the waiting sample has its full age from the first uncovered event, the refused time included, because the age runs from the first event that no durable version covers.
  - **New event on a waiting file:** it adds no sample and does not restart the clock, so a busy file cannot hide a stuck queue. When a read becomes durable and events arrived after it started, the file is waiting again, with the clock at the first of those later events. A rename moves the clock with the file to its new name. A delete, or the file leaving the scope, drops the waiting sample (a delete keeps its missed marker). So a file written without pause is never read and makes the workspace Degraded after 10 s, on purpose: none of its newest content is saved.
  - **Enter and exit:** `capture_slow` holds exactly while the p99 (nearest rank) of the finished and waiting samples is over 1 s and at least 3 of those samples are over 1 s, or any waiting sample is over 10 s. The 3 and the 10 s are provisional. Slow finished samples keep counting while they are in the window, so after the queue recovers the state can stay Degraded for at most 60 s after the last of them finished, and ends sooner when enough fast samples bring the p99 to 1 s or less. There is no exit timer and no early reset; the engine evaluates every second, so the exit is reported with no new event.
- **Catching up:** until the scans of a reconcile have reported and each file they found is stored (a failed store write is retried every 2 s and does not use up tries), or its reads ran out of tries (a file that keeps changing or cannot be read; it is still retried). `queue_depth` counts the paths waiting to be read or being read. It also lasts while the initial ingest has a file whose reads have not run out of tries (section 5.3). It also lasts until the walk of `.git/` asked for at start, registration, a rescan or an overflow has tried to link every Git object there (T1.2.19); an object that cannot be linked does not hold it (`git_objects_unprotected`).
- **One count per folder** (issue #65): a folder both without a watch and in scan mode (`EACCES`) is counted under `backpressure` only, whose copy (changes may be missed until a scan succeeds) holds for it.
- **Quota:** `quotaGiB`, else 5 GiB or a tenth of the free space when the capture starts (plus what the store already holds), whichever is smaller. `store_disk_full` ends once no path is left unstored, at the next write that succeeds or when 16 MiB are free again (provisional).
- **Gaps:** `reason` is a cause id, with `scope` the folder for `unwatched_dirs` (topmost folders), `backpressure` (one gap per period of scan mode) and `unsupported_subtree`; or `reconcile`, `overflow`, `root_gone` (whole workspace); `daemon_stopped`, from a clean stop to the next start; `daemon_down`, after a crash, from when the capture last ran (the modification time of `alive` in the workspace store, written every 30 s; the last captured version when it is missing) to the start; `watcher_failed`; `store_write_failed`, from a failed write (a full disk also has the cause and gap `store_disk_full`) until every path whose content, symlink or rename failed to be written is stored, deleted, moved (the new path then carries it) or out of scope; after a failed tombstone or missed marker, until the next write that succeeds; `read_denied` on a file that cannot be read, until it is read, deleted or moved; `unrecorded`, a delete, rename or loss that could not be stored. Causes that do not change the state make no gap.
- **Not produced yet:** `paused_at` (T1.2.11), `memory_ceiling` (P1-FR-73), `quota_reached` and `retention_shortened` (T1.5.3), `unsupported_subtree` (T1.2.16) and `unprotected.oversize`. `store_permissions` is reported when the capture cannot start on wider key permissions; the recursive check is T1.6.1.
- **Open, owned by no task yet:** the per-file size limit (P1-FR-05) and `rewindspace.enabled` are stored (T1.2.15) but capture does not apply them.

**Barrier** (T1.2.9, spec 2.2; `internal/capture/barrier.go`, `internal/daemon/barrier.go`):

- **Scope changes:** the scan of each folder that the walk of a new scope gives a watch is waited for, as the scans of the unwatched loop are.
- **Scan mode entered after the mark** drops nothing a barrier waits for, nor the read of a path that is not stored or was refused.
- **One mark:** the scheduler's work has a generation. `Begin` starts a new one, right after the drain of step 1; the barrier waits for older work only, so changes made while it runs do not hold it. Its reads go to a queue ahead of all others, outside the back-pressure bounds, and go back to their queues when it ends.
- **One request per connection:** the server handles the requests of a connection in order, so a barrier holds the later requests of its own connection for as long as it runs. A client that calls barriers (T2.3.2) uses a connection of its own for them.
- **Order:** (1) `Watcher.Sync` puts an `OpSync` event behind what the kernel has queued, and the barrier waits until the daemon has handled it, then takes its mark with `Begin` and waits until the scans of a start or a scope change have reported; (2) a re-read of the mount table, and its own scan of each folder without a watch (listed before the mark, so a folder that gets its watch while the barrier runs is still scanned, and again once the scans of step 1 have reported) and in scan mode, also one that enters scan mode later for an older change; (3, 4) it waits for the reads, renames, scans, tombstones and missed markers of the mark, the second reads of spec 2.2 step 3, and the walk of the Git object linker.
- **What holds `barrier_ok`:** a path not stored (failed write, store disk full) or a failed tombstone or missed marker: `timeout`. A tombstone commit off the worker is waited for. The initial ingest is waited for like any pending read. A refused read: `permission_denied`. A root that is gone or a stopped watcher: `scan_failed` with path `.`, at once. A change made before step 1 that is deleted or replaced before it is read, a file whose awaited second read is deleted or replaced, or a refused file that is deleted or replaced: `timeout`, when the deletion or replacement is handled after the drain of step 1 (the barrier tracks losses from its mark). A folder can be swapped for another one without changing the ctime of the files in it, so a paid change is kept while a barrier runs, also after its file is deleted or moved away, and is lost when the event of a folder that was moved or created at a path above it is handled, whichever of the two events comes first. This is decided from the events only, so a folder that is swapped, moved away and back, or removed and made again during a barrier gives `timeout` also when its changed files were read in time. An `IN_Q_OVERFLOW` handled after the mark may have dropped such an event: the barrier gives `timeout` if a change it waits for was not read yet, or was read since the mark. It does not if it had nothing to read, or waits only for second reads, which know the inode of their file. The barrier drains the events again after every read that pays, before it answers. One made during the drain is not reported, nor a change with no event that is deleted or replaced before a scan or read finds it; a file written over in place is not replaced and is stored as it is at some moment after the call (spec 2.2, owner decisions of 2026-12-26). A tombstone or missed marker that could not be stored: `timeout` from the next barrier, once. A failed write with no path left to store holds only the barrier that finds it: the barrier returns `timeout` at once, and its checkpoint is a write that succeeded. A Git object that was tried and could not be linked does not hold it: it is L0 (spec 1.5) and shows as `git_objects_unprotected`.
- **Second reads:** a read is exposed when, at any time from its start to the barrier, its file was in an unwatched folder or a folder in scan mode, or an `IN_Q_OVERFLOW` scan had not reported. A file renamed while its exposed second read is pending, or renamed into an unwatched folder or a folder in scan mode, is read under its new name. An exposed second read stays waited for while a read of its path is pending or out, until that read stores a new version or the second read goes out. A file whose read was refused has no awaited second read: the refusal is its answer.
- **Unsupported subtrees:** the barrier reports them from the mount table by itself. Until T1.2.16 the watcher and scans still enter them.

### 5.5 Write path and group commit

```mermaid
sequenceDiagram
  participant R as Reader pool
  participant H as Hash/compress/encrypt
  participant P as Pack writer
  participant J as Journal (SQLite)
  R->>H: bytes + stat
  H->>H: object_id = keyed BLAKE3(plaintext)
  H->>J: lookup object_id (read txn, cached bloom filter first)
  alt new object
    H->>P: append record(s)
  end
  Note over P,J: every ≤ 20 ms or 256 writes
  P->>P: fsync(pack) (+ fsync(dir) if new pack)
  P->>J: BEGIN; insert objects, chunks, packs, versions; COMMIT (synchronous=FULL)
  J-->>R: versions durable, Path State → Durable
```

- Spike S3 (`modernc.org/sqlite`, WAL, `synchronous=FULL`, REF-WSL): a full group of 256 versions, pack `fsync` included, commits in 5.6 ms p50 and 16 ms p99, about 37k versions/s, so the 20 ms / 256 values stand and the pure Go driver is kept.
- A barrier (spec section 2.2) or a shutdown commits the pending group at once instead of waiting for the window.
- **What a group writes** (T1.1.6, architecture section 4.2): the `objects`, `chunks`, `packs` and `versions` rows of its writes, in one transaction. The 256 limit counts writes: a write is content plus an optional versions row, so an object-only write counts too. A retried write adds no second versions row (`UNIQUE(path_id, seq)`).
- **Events rows are deferred:** their encrypted CBOR payload (P1-FR-82) is not specified yet, and nothing writes them before the event sources of T1.3.1. That task specifies the payload and adds the events rows to the same group transaction as the versions they explain. It encrypts each payload with `store.PayloadCipher` (T1.6.2, [architecture section 4.2](../02-architecture.md#42-metadata-schema-sqlite-version-1-and-migrations)).
- **Reader** (`capture.ReadFile`, T1.2.7, spec section 8): opens the file below the root with `openat2` (`RESOLVE_BENEATH`, `RESOLVE_NO_SYMLINKS`), after an `O_PATH` stat that refuses anything but a regular file, so no link is followed and no FIFO or device is opened. It streams the file into `PutReader`, reading at most one byte past its size, and only when the read reaches the end with the size read exactly, and the stat of the path and of the open file equal to the one before (mode, size, mtime, ctime, inode), does the stream end with `io.EOF`. Otherwise the stream fails, so `PutReader` commits nothing, and the read ends `ReadChanged` (the scheduler's `OutcomeChanged`), `ReadVanished` (gone or replaced: `OutcomeVanished`), `ReadNotRegular` (there, but not a regular file, with its stat: see "Capture wiring" in section 5.4) or `ReadDenied` (`EACCES`, `EPERM`, for T1.2.9). Before the stat it compares with, it samples `CLOCK_REALTIME_COARSE`; a ctime not older than that sample, and less than 1 s after it, ends the read `ReadRacy` before any content is read (spec section 8, racy timestamps): the wiring retries it after the settle delay and counts it as a torn try, and a barrier (T1.2.9) retries it after one tick within its timeout. The daemon wires the reader to the scheduler (T1.2.12, "Capture wiring" in section 5.4), together with the young-file second read (owner decision on issue #74). The limits that remain are those of spec section 8, among them a same-size write in place that started before the stat and is still running during the read, which no stat check sees on any kernel; on a watched path its closing `IN_MODIFY` makes the scheduler read the file again, and wherever that event is not seen the young-file second read captures the final form of a write that ends within N after the first read (`TestCaptureYoungFileSecondRead`). A write that ends later than that, or one whose last ctime change was N or more before the first read, in an unwatched subtree, a folder in scan mode or after an overflow, and a write that ends while the daemon is down, still leave the mixed version the latest until the file changes again.
- A **bloom filter** of known object ids avoids a SQLite lookup for most new content.
- If the commit fails, the appended pack bytes are unreferenced and later reclaimed by compaction (open, sealed or damaged pack). Recovery still cuts a torn tail at the end of an open pack (T1.1.2); only a hole in the middle is never cut: that pack is set aside as damaged (T1.1.9), and so is an open pack with a record that fails authentication when the store reopens it (issue #88).
- Back-pressure: when the queue holds > 10k paths or > 256 MiB of pending bytes, low-priority work pauses; above 50k paths, subtrees with the most pending paths switch to scan mode and a gap is recorded (details in the scheduler contract, section 5.4).

### 5.6 Timeline grouping

Every version belongs to exactly one action. Sources, by precedence (higher wins when windows overlap):

| Precedence | Action kind | Source | Window |
|---|---|---|---|
| 1 | `restore` | Daemon's own restore | Exact: versions written by the restore |
| 2 | `git_op` | Changes to `.git/HEAD`, `.git/index`, refs, plus the newest `.git/logs/HEAD` line for the label ("checkout: moving from main to fix") | From first `.git` change until 1 s after the last |
| 3 | `terminal_command` | VS Code shell integration start/end events, with command line and cwd | `[start, end + 500 ms]`, paths under cwd preferred |
| 4 | `editor_session` | Saves from VS Code for the same file, merged while saves are < 5 min apart | Per file |
| 5 | `external_burst` | Anything else | Events with gaps < 2 s, closed after 2 s quiet or 60 s total |
| - | `manual_checkpoint` | User command | Point in time |

Rules:

- If two terminal commands overlap in time, versions go to a combined action "2 terminal commands" (Phase 2 improves this with agent hooks). This covers the versions changed while both run; those changed while only one of them runs stay with it.
- A version in the 500 ms tail of an ended command, while another command runs or is also in its tail, goes to the one whose cwd holds the path; failing that, to the running one, else to the one that ended last.
- Git windows that overlap are one `git_op`, labelled with the newest reflog line.
- A version of a file from another source ends that file's `editor_session`, so a later save starts a new one. In the same way, it ends an open `external_burst` that holds the file, so that undoing the burst does not take the other change with it.
- A `terminal_command` action can still have versions of one file on both sides of a combined action. Undo planning (M1.4) has to handle that.
- **Grouper** (T1.3.2, `store.Group`): a pure function over the versions and the signals of these sources. Nothing calls it yet and it writes no `actions` row. `manual_checkpoint` holds no versions, so the grouper does not make it.
- Labels hide known token patterns: command lines are stored encrypted and shown with those patterns masked (`ghp_…`, `sk-…`, `AKIA…`, `xox…`, long base64 strings after `=`).
- **Masking** (T1.3.5, `store.MaskCommand`): display only, the stored line is unchanged. GitHub covers `gh[pousr]_` and `github_pat_` with 16 or more characters and any dot-joined parts of 16 or more, AWS covers `AKIA` and `ASIA`, `sk-` needs 16 more characters. "Long" is 20 or more base64 or base64url characters (a percent escape counts as one), after `=` or `=` and a quote, with any short dot-joined parts before and any parts after. A long path or host name after `=`, and a long hyphenated word containing `sk-` (`task-runner-integration-tests`), are masked too. Secrets of other shapes (for example a password after a space, or a value after an encoded `%3D`) are not masked.
- **Risky action:** an action is risky when `deleted ≥ minDeletedFiles` or `changed bytes ≥ minChangedMiB` or it deletes an entire directory with ≥ 10 files. The notification is sent when the action closes, or after 3 s of an open action.

### 5.7 Restore planning

#### 5.7.1 Plan structure

```
RestorePlan {
  id, created_at, kind: file | action_undo | selection | checkpoint | to_copy,
  items: [ { path, target: VersionRef | Absent, expected_current: Hash | Absent | Any, mode, mtime } ],
  uncovered: [ { path, reason } ],   // pre-restore checkpoint cannot capture these (spec 4.3 step 1)
  options: { conflict_policy: skip | ask | overwrite, exact: bool },
  summary: { files, bytes, deletes, conflicts_at_plan_time },
  paused_action: bool               // action_undo of an action taken while paused (5.7.2)
}
```

#### 5.7.2 Undo an action

For each path `p` touched by action `A`:

- `before(p)` = newest durable version of `p` with `seq < A.started_seq` (or Absent if `p` did not exist).
- `after(p)` = newest version of `p` inside `A`.
- `expected_current` = `after(p)` content hash (or Absent if `after` is a tombstone). For an action taken while paused, which has no versions, `expected_current` is the state the reconcile scan after resume recorded for `p`, so the plan can only be built after that scan.
- `target` = `before(p)`.
- If `before(p)` is a missed marker or not durable: the item is **not restorable**, listed with reason.
- For an action taken while paused, `before(p)` is the newest copy from before the pause, and the plan is marked `paused_action` so the preview and the Timeline use their paused wording (EXPERIENCE). A file edited while paused after `A` matches `expected_current` and is replaced; the pre-restore checkpoint captures it first (spec 4.3 step 1), so Undo restore brings it back, unless it is listed in `uncovered`. `paused` on an action is derived, not stored: it is true when `A.started_at_ms` falls inside `[from_ms, to_ms)` of a gap whose reason is `paused`. An ongoing pause has `to_ms` NULL, which means open-ended.

At apply time, if `p` changed after `A` (current ≠ `expected_current`), it is a conflict. For an action taken while paused, that means changed after the reconcile scan at resume.

#### 5.7.3 Restore to a checkpoint

For each path known at or after the checkpoint:

- `target` = newest durable version with `seq ≤ checkpoint.seq`, or Absent if the path did not exist then.
- Paths created after the checkpoint: kept by default; deleted only with `exact = true`.
- `expected_current` = current durable version at plan time; for a path whose current content cannot be captured, the state on disk at plan time (spec 4.2, section 5.7.5).

#### 5.7.4 Restore state machine

```mermaid
stateDiagram-v2
  [*] --> Planned: restore.plan
  Planned --> Applying: restore.apply (pre-restore checkpoint taken)
  Applying --> Applying: batch done (second syncfs ok), progress = batch
  Applying --> Committed: last batch done
  Applying --> Failed: unrecoverable error (e.g. ENOSPC, syncfs error)
  Failed --> Applying: resume (restore.apply again with the same plan_id)
  Failed --> RolledBack: restore.undo apply started
  Applying --> RolledBack: resume impossible, rollback to pre-restore checkpoint
  Committed --> [*]
  RolledBack --> [*]
```

- Items are applied in batches of up to 1000 items or 256 MiB (spec section 4.3, spike S4): write the temp file `.<name>.rws-tmp-<id>` of every item in the target directory without `fsync`, `syncfs`, then `rename` each over its target (for Absent targets: `unlink`), then `syncfs` again. Missing parent directories are created.
- **Re-check before each replace:** right before an item's `rename` or `unlink`, its current state (`lstat` + hash) is compared with the state the pre-restore checkpoint captured for it and, unless the policy is `overwrite`, with the plan's expected state (spec section 4.2, invariant 3). An item that already holds its target state (target content, or absent for a delete) is done, not a conflict. Any other mismatch skips the item as a conflict, reports it and removes its temp file.
- **Pre-restore checkpoint at apply:** an item the plan showed as covered whose current content cannot be captured now (quota, store disk full, unstable file) is skipped and reported with its reason, never overwritten. Under `overwrite`, a conflict is replaced only after its current content was captured (spec section 4.3 step 1).
- **One-item restore** (a plan with one item, for example Restore File To...) follows spec section 4.1: temp file, `fsync`, `rename`, `fsync` of the directory, or for an Absent target `unlink`, then `fsync` of the directory; no `syncfs`. It is journaled like a batch of one (same pre-restore checkpoint, journal record, temp naming and cleanup on start), so resume and Undo restore work the same way.
- Progress is persisted after each batch, after its second `syncfs`. On resume, the items of the unfinished batch and those before `progress` are re-checked with the conflict rule (cheap, and makes resume idempotent: each target either passes the conflict check of spec 4.2 or already holds its target state and is done). A resumed batch runs its second `syncfs` before it is recorded done, even when every item in it was already done.
- Temp files left by a crash or a failed batch are removed on daemon start and on resume (they match a known pattern and restore id).
- **Durability of a restore** uses two `syncfs` calls per batch on each mounted filesystem inside the workspace that the batch writes to, usually one (spike S4: 10k small files in 0.34 s, against 10.3 s with `fsync` per file). A `syncfs` error fails the batch (state Failed). Because the error can mean that written data was lost, resume redoes the whole batch from the store: it deletes and rewrites the temp files of every item in the batch from the store, including the items that already hold their target content (after a writeback error the page cache can show content that never reached the disk), runs the first `syncfs`, renames every item that passes the conflict check of spec 4.2 or is done (so an `overwrite` conflict whose current content was captured is still renamed), unlinks again the done delete items (`ENOENT` counts as success), and runs the second `syncfs`. The pending redo is recorded in the journal (`restores.redo_batch`, written in the same transaction that marks the restore `failed`), so a resume after a crash during the redo rewrites the batch again instead of treating its done items as written.
- **Second `restore.apply` on a Failed plan** resumes with the original `conflict_policy` and returns the same `restore_id`; a different `conflict_policy` is rejected with `-32602` invalid params.
- **Leaving Failed:** the journal records `failed` (architecture section 4.2), and a Failed restore is never resumed on daemon start; it shows as a partial restore until the user picks Resume (above) or Undo restore. `restore.undo` builds its plan from content: every target whose current content equals the restore's target content is reverted to its pre-restore checkpoint copy, including items renamed inside the failed batch. Once that plan's apply starts, the failed restore is closed as RolledBack (spec section 4.3 step 6).

#### 5.7.5 Plan builders (T1.4.1, `internal/restore/plan.go`)

The builders read the store and the workspace; they write nothing. `items` are the only paths apply may change. `uncovered` names the items whose current content the pre-restore checkpoint cannot capture (`over_size`, `secret_file`, `excluded`). `not_restorable` names paths that are left as they are. Where the store cannot say what is right, the path goes to `not_restorable`.

**Expected state.** It is the newest durable version of the path (`file`, `checkpoint`, `to_copy` expects nothing there) or the state the action recorded (undo). A missed marker is skipped over for `file` and `checkpoint`; a corrupt version is a valid expected state, since only its id is compared. For an uncovered item the content on disk is hashed at plan time: `file` and `checkpoint` expect that (spec 4.2), and an undo refuses the path (`changed_since`) when it differs from what the action recorded, because a newer change that cannot be captured could never be overwritten.

**Unchanged paths.** A checkpoint restore and a paused-action undo leave out a path whose newest version equals the target (object, type, mode) while the disk still has that version's type, size, mode and mtime. They are not items and not counted.

**Delete.** An undo or an exact restore deletes a path only when the planner is told a seq since which every file has been stored (initial ingest ended, and no exclude rule, secret answer or size limit kept a file out since). The store keeps no record of that, so without it every such path is `absence_unknown`, also after a tombstone. In addition:

- an undo needs an action that started after that seq, no gap over the path during the action and, for a path with no earlier version, an intact history;
- an exact restore needs a checkpoint with `barrier_ok` taken at or after that seq and, for a path with no version at the checkpoint, an intact history.

The task that serves `restore.plan` over IPC has to provide that seq; until then no plan of either kind deletes such a file.

**Refused paths:**

- **Path:** a parent that is a link or a file, a directory, FIFO, socket or device at the path, an unsupported subtree, or a path that cannot be checked or read (`permission_denied`).
- **File and folder swapped:** a delete above or below a refused path is refused too (`file_folder_swap`), so that an apply never removes one side and leaves the other unrestored. A selection of one side of the swap refuses the delete the same way. Restoring both sides in one apply is not built: it needs ordered deletes and writes.
- **Version:** a missed marker or a corrupt copy as the wanted state; a missed marker as the state an action recorded; in an exact restore, a path missing at the checkpoint whose newest version is a missed marker.
- **Undo, another writer:** a version of the path outside the action, taken since the action started (issue #136, combined commands).
- **Undo, retention:** when the action's first version of a path is older than the retention period, GC may have removed the version before it.
- **Paused action:** a path whose newest version from before the pause is not a copy (none, a tombstone or a missed marker).
- **Checkpoint:** one past the checkpoint retention of section 5.8 is refused. Without `barrier_ok`, a path under a gap of that moment is not restored.

A content target under a gap may be older than the state right before the action or at the moment asked for: the gap is shown on the Timeline, and the expected state still stops apply from overwriting a change the plan did not see.

#### 5.7.6 Apply engine (T1.4.2, `internal/restore/apply.go`)

The engine takes the pre-restore checkpoint through a `Snapshotter` (T1.4.4) and records through a `Journal` (T1.4.3); it has no other state. Items are applied by path order.

- **Paths:** every path is resolved from the workspace root with no link followed (`openat2`), and again right before its `rename` or `unlink`; the check and the change use one directory descriptor. A path expected absent is renamed with `RENAME_NOREPLACE`.
- **Skipped items** are reported with a reason: `conflict`, the checkpoint's reason (`quota_reached`, `store_disk_full`, `unstable` and so on), or what keeps the path from being read or written. A full or failing workspace disk skips nothing: the batch fails.
- **A done item** that the checkpoint should have covered and could not keeps its mode and mtime.
- **Not closed:** a write between the check of a path and its `rename` or `unlink`, or a folder moved between its resolution and that call, is not detected.

`restore to a copy` takes a workspace-relative destination that does not exist. Not built yet: restore to a time, a destination outside the workspace, the conflict count of the summary (the apply check of T1.4.2 compares content), and the `restore.plan` IPC method with plan ids and the pause check.

### 5.8 GC and compaction

1. **Retention mark:** versions older than retention become **expired**. The age of a version counts from when it stopped being current: it is older than retention when it and the next version of its path were both captured before the retention period began. Exceptions:
   - the newest durable version of every existing path;
   - the newest durable content version before each tombstone younger than retention;
   - versions referenced by an unfinished restore (`planned`, `applying` or `failed`, since a Failed restore can stay open indefinitely) or a manual checkpoint younger than its own retention (default 30 days).
2. **Object liveness:** an object is live if any non-expired version (or chunk manifest of one) references it, or a writer of the store holds it (content stored whose version has not committed yet).
3. **Sweep:** expired version rows and dead objects are removed from the index in one transaction; `packs.live_bytes` updated.

   `ObjectStore.GC` (`internal/store/gc.go`, T1.5.1) does steps 1-3. Where the rules leave a doubt it keeps the data:
   - "Newest durable version" keeps both the newest version with content and the newest one not marked corrupt. A path whose newest row is a missed marker counts as existing.
   - Every checkpoint younger than 30 days counts as a manual one, and keeps the state of every path at its `seq`.
   - While any restore is unfinished, nothing is removed, since the plan does not yet say which versions it needs (M1.4).
   - A path keeps its newest row while it keeps any row. The rows with the highest `seq` and `id` stay, so neither number is used again. `paths` rows stay.
   - A hold belongs to one writer. A group commit releases its own when it ends, committed or failed. `Put` and `PutReader` give theirs to the caller, which releases it (`Release`) once its version committed or will not; capture does so at the end of each read. A rename's row takes and releases none.
   - Retention compares wall clock times (`captured_at_ms`) and assumes the clock is right. After a clock set back, or forward by more than the retention period, versions can be kept or expired wrongly, a predecessor of a recent tombstone included. Whatever wires GC into the daemon (T1.5.3) decides on a guard first.
   - A versions row whose object is not stored fails its commit.
4. **Compaction** of a sealed pack with live ratio < 50%, and of every damaged pack (`<seq>.pack.damaged`, T1.1.9) whatever its live ratio, since it has no footer and holds a hole or a record that fails authentication:
   1. copy live records into the open pack (rolling over to a new one as usual), `fsync` it;
   2. in one transaction, repoint object rows to the copies and retire the old pack by removing its `packs` row;
   3. after commit, delete the old pack file and `fsync` the directory; on crash before deletion, the next run deletes the pack no row references; on crash before commit, the copies are unreferenced and reclaimed by a later compaction.

   `ObjectStore.Compact` (`internal/store/compact.go`, T1.5.2) does step 4. The live ratio is the bytes of the records `objects` rows name over the bytes of the records in the file. A second writable pack is never created, since opening the store refuses one. Where there is a doubt the pack is kept:
   - A pack with a record of a write that has not committed, and the pack taking appends, are left for a later run.
   - A sealed pack where a record its rows name does not read back is kept.
   - A pack that cannot be read is kept; the run goes on to the next one and returns the error at the end.
   - A damaged pack in which no record authenticates is kept: that is what a wrong key looks like.
   - Nothing is removed while a version or a manifest names an object with no `objects` row; `rws fsck --reindex` comes first. GC runs before compaction, so dead content has lost its rows.
   - An intact copy of an object whose own record is corrupt is copied too and takes its place.
   - A corrupt object of a removed damaged pack stays marked `corrupt = 1` with no location, so storing its content again repairs it.
   - The store lock is held for one pack at a time, so writes wait for it. Low priority and the read rate limit are T1.5.4; nothing runs compaction until T1.5.3 wires it into the daemon.
   - Open item for T1.5.3: `Reindex` keeps a `packs` row whose file is gone, so a copy of `meta.sqlite3` older than a compaction does not open, and `rws fsck --reindex` does not repair that. Dropping such a row when no `objects` row needs it would.
5. **Quota pressure:** when over quota after GC, shorten effective retention step by step (7 d → 3 d → 1 d) and notify. Never below "newest version" rule.

**Scrubber** (`ObjectStore.Scrub`, `internal/store/scrub.go`, T1.5.5): [architecture section 4.2](../02-architecture.md#42-metadata-schema-sqlite-version-1-and-migrations). Where there is a doubt nothing is marked. Its handling of I/O errors (issue #39 item 3) is a provisional choice the owner can override. Open item: no task yet calls `Scrub` from the daemon, so the 7-day schedule of spec section 3 is not met until one does ([issue #143](https://github.com/henryng15/rewindspace/issues/143)).

### 5.9 Keys

- At store initialisation (T1.2.13, [architecture section 4](../02-architecture.md#4-storage-layout)) generate a 32-byte **master key** (`crypto/rand`); store it in Secret Service (`go-keyring`) under service `rewindspace`, account = store id. Fallback: `$DATA_DIR/keys/master.key` with `0600` and a warning in status.
- Derive per-purpose keys with BLAKE3 `derive_key`: context strings `"rewindspace 2026 object-id v1"`, `"rewindspace 2026 aead v1"`, `"rewindspace 2026 payload v1"`, 32 bytes each. A golden test pins the three keys of a fixed master key.
- **Where the key lives is decided once, when the store's key is created** (`internal/store/keys.go`, T1.1.7). Creating and opening are separate calls:
  - `CreateMasterKey` runs only while a store is first initialised, before its `store.toml` is written, and is safe to retry. A key already in the keychain is used and the marker written (a crash between storing the key and writing the marker). Else a new key goes to the keychain and the marker is written. Only when the keychain fails (no session bus, no Secret Service, locked, a timeout) does the new key go to `keys/master.key`.
  - `OpenMasterKey` opens an initialised store and never creates a key:
    - `keys/master.key` exists: the key is read from it. A keychain that works later is not used; moving the key is a `rws key` command, not automatic.
    - `keys/keychain` exists: a marker file that says the key is in the keychain. A failing keychain or a missing item is an error (`ErrKeyUnavailable`); it never falls back to a new key file, because a new key cannot read the history written with the old one.
    - Neither exists (the key file or the whole `keys/` directory was lost): `ErrKeyUnavailable`, and nothing is written.
  - Both exist: refused (`ErrKeyCorrupt`).
  - Every failure matches `ErrKeyUnavailable`, `ErrKeyPermissions` or `ErrKeyCorrupt`, so the daemon can map it to a status reason.
- **Wiring left to later tasks:** the daemon calls these when it opens a store. T1.6.1 adds the recursive P1-FR-81 check of `$DATA_DIR` (every directory `0700`, every file `0600`, except the files under `workspaces/<id>/gitlinks/`, which keep the mode of the Git object they link, P1-FR-81) and refuses a wider store at start; T1.2.12 adds the `key_file` status reason (P1-FR-80 visible warning) when the key source is the file.
- **Encoding**, the same in the file (plus a newline) and in the keychain: `rewindspace-key-v1 <64 hex digits> <16 hex digits>`; the second number is the first 8 bytes of the BLAKE3-256 hash of the key. A truncated or damaged key is refused (`ErrKeyCorrupt`) and never replaced.
- **Permissions:** `keys/` must be a directory and `master.key` a regular file, owned by the user, with no group or other bits (`0700` and `0600`); a symlink, a wider mode or another owner is refused (`ErrKeyPermissions`, P1-FR-81) and never tightened silently. New files are written to a `0600` temporary file, synced, hard-linked into place and the directory synced, so a crash leaves no partial key.
- **Keychain calls** need a D-Bus session bus address (`DBUS_SESSION_BUS_ADDRESS` or `/run/user/<uid>/bus`); without one the keychain counts as missing, so D-Bus never autolaunches a bus. Each call gives up after 30 s, since an unlock prompt may never be answered. `rws doctor` probes by opening a Secret Service session, which reads no item and shows no prompt.
- Losing the master key means losing history. `rws key export` writes a recovery file after confirmation; the user guide explains the trade-off.

### 5.10 Extension UX

The visual and interaction contract is [DESIGN.md](../design/DESIGN.md) with [EXPERIENCE.md](../design/EXPERIENCE.md); where this section and those files differ, they win for look, icons and exact copy.

**View container "Rewindspace"** (activity bar icon) with three views:

1. **Timeline** (main): actions, newest first. Expanding a row lists files with per-file restorability.
2. **File History** (follows the active editor): versions of the current file.
3. **Storage**: usage, top paths, retention, "Free space now".

**Status bar:** one item with the spec section 7 state; click opens the Protection Report. Exact texts: [DESIGN.md status bar item](../design/DESIGN.md#status-bar-item).

**Commands** (`Rewindspace: …`): Protect This Folder, Stop Protecting, Pause Protection, Resume Protection, Create Checkpoint, Restore Workspace To…, Undo Last Risky Action, Show Protection Report, Show File History, Restore File To…, Open Storage, Purge History, Diagnostics.

**Notifications:** risky action, restore, degraded and unprotected. Exact texts: [EXPERIENCE.md notification patterns](../design/EXPERIENCE.md#notification-patterns).

**Wording rules:** follow spec section 9. Never "safe", always counts.

**Empty and first-run states:** first-run walkthrough (VS Code `walkthroughs` contribution) with three steps: protect folder, try a restore demo (creates and deletes a demo file in a temp folder, then restores it), learn about limits.

### 5.11 CLI (recovery without VS Code)

| Command | Purpose |
|---|---|
| `rws list` | Registered workspaces, status |
| `rws timeline [--workspace P] [--since 1h] [--kind terminal]` | Actions |
| `rws history <path>` | Versions of a path |
| `rws show <version>` | Print content to stdout |
| `rws restore <version> [--to <path>]` | Restore one version |
| `rws undo <action>` | Undo an action (prints plan, asks to confirm) |
| `rws restore-checkpoint <id\|time> [--subtree P] [--exact]` | Workspace restore |
| `rws checkpoint [--label L]` | Manual checkpoint |
| `rws fsck [--reindex]` | Integrity check |
| `rws purge [--workspace P \| --all]` | Delete history (confirmation) |
| `rws doctor` | Environment checks |

## 6. IPC methods added in Phase 1

| Method | Params | Result |
|---|---|---|
| `workspace.probe` | `{root}` | `{fs_type, supported, reason?, estimate?: {files, bytes, dirs, partial}, watches?: {in_use, max, warn}}`. Writes nothing. `root` is resolved as in `workspace.register`, and a path that is not an existing directory gets `-32602`. A refused filesystem is not an error: `supported` is false, `reason` is its EXPERIENCE copy, and there is no `estimate`. On a supported filesystem `estimate` counts what the default scope (T1.2.1) keeps with secret files excluded, since the secret question comes after the probe. The walk does not follow symlinks or enter other mounts; a mount point is any mount of `/proc/self/mounts` below the root, and a walk that skips one sets `partial: true`, since T1.2.16 captures supported mounts inside a workspace (issue #80). A folder the walk cannot read also sets `partial: true`. The walk reads each directory in batches and checks its time budget between batches, so one huge directory cannot hold it past the budget. It stops after 2 s and then returns its counts so far with `partial: true`, and the prompt copy says `More than N files, X MiB so far` in place of `About N files, X MiB` (EXPERIENCE). `watches` is the section 5.4 watch budget check, using the same counting code as `rws doctor` (`internal/doctor/watches.go`), and is absent when the filesystem is refused. It is also absent when `/proc` cannot be read, and the daemon logs why. `warn` is true when `in_use` plus the directories of the walk that the daemon does not already watch exceeds 80% of `max`: a directory the daemon watches is part of `in_use` and is not counted twice (section 5.4). With `partial: true` `dirs` is a lower bound, so `warn` can be false when the full walk would warn (T1.2.13) |
| `workspace.register` | `{root, protect_secrets}` | `{workspace_id}` |
| `workspace.unregister` | `{workspace_id, keep_history}` | `{}` |
| `workspace.pause` / `workspace.resume` | `{workspace_id}` | `{state}` (P1-FR-93); `workspace.pause` fails with `restore_applying` while a restore is Applying |
| `workspace.list` | `{}` | `[{workspace_id, root, status}]` |
| `workspace.status` | `{workspace_id}` | `{state, reasons: [{cause, count?, items?: [{path, detail}]}], paused_at?, lag_ms_p99, queue_depth, ingest?, store_bytes, quota_bytes, unprotected: {excluded, oversize, unwatched_dirs}, gaps_recent}`. `cause` is a cause id from [EXPERIENCE.md status reasons](../design/EXPERIENCE.md#status-reasons); `items` names at most 3 folders for causes whose copy names them, such as `unsupported_subtree` (`path` relative to the workspace root, `detail` the filesystem type); `paused_at` is set while Paused |
| `workspace.report` | `{workspace_id}` | Protection report |
| `settings.set` | `{workspace_id, key, value}` | `{}`; `-32602` without `workspace_id`, for a malformed or unregistered `workspace_id` (also one whose database is gone), for an unknown key or for an invalid value; `store_damaged` when `store.toml` is missing or not valid while the store holds data, or when the workspace database cannot be read (T1.2.15) |
| `timeline.list` | `{workspace_id, before_seq?, limit ≤ 500, filter?}` | `{actions[], next_before_seq?}`; each action carries `paused` |
| `action.get` | `{action_id}` | `{action, files: [{path, change, before?, after?, restorable, reason?}]}`; `action.paused` is true for an action taken while paused, and then `restorable` means "has a copy from before the pause" |
| `file.history` | `{workspace_id, path, limit}` | `{versions[]}` |
| `object.read` | `{version_id, offset, length}` | `{data_b64, eof}` or `{temp_path}` |
| `checkpoint.create` | `{workspace_id, label}` | `{checkpoint_id, seq}`; error `workspace_paused` while paused |
| `checkpoint.barrier` | `{workspace_id, timeout_ms}` | `{checkpoint_id, barrier_ok, duration_ms, gaps: [{path, reason, fs_type?}]}`, `reason` one of `timeout`, `permission_denied`, `unsupported_filesystem`, `scan_failed`, `young`; `path` is relative to the workspace root and absent for `timeout`; `fs_type` is set for `unsupported_filesystem`; `gaps` empty when `barrier_ok` is true (spec 2.2); error `workspace_paused` while paused |
| `restore.plan` | `{workspace_id, kind, …}` | `{plan_id, summary, paused_action, items_preview[], not_restorable[], uncovered: [{path, reason}]}` |
| `restore.apply` | `{plan_id, conflict_policy}` | `{restore_id}` (progress via notifications). Called again on a plan whose restore is `Failed`, it resumes from the journal (invariant 6) with the original `conflict_policy` and returns the same `restore_id`; a different `conflict_policy` is rejected with `-32602` |
| `restore.undo` | `{restore_id}` | `{plan_id}`. On a Failed restore the plan reverts every target that holds its restore target content (section 5.7.4) |
| `storage.usage` | `{workspace_id}` | usage breakdown |
| `storage.gc` | `{workspace_id, aggressive}` | `{freed_bytes}` |
| `history.purge` | `{workspace_id \| all, confirm_token}` | `{}` |
| Notifications | `status.changed`, `action.risky`, `ingest.progress`, `restore.progress` | `status.changed` carries `workspace_id` plus the `workspace.status` result fields |

Error codes added in Phase 1 (Rewindspace range `-32000..-32099`, [Phase 0 section 4.2](phase-0-foundation.md#42-protocol-types)):

| Code | Name | Returned by | Error data |
|---|---|---|---|
| `-32002` | `workspace_paused` | `checkpoint.create`, `checkpoint.barrier`, `restore.plan`, `restore.apply`, `restore.undo` on a paused workspace (P1-FR-93) | `{workspace_id, paused_at}` |
| `-32003` | `restore_applying` | `workspace.pause` while a restore of the workspace is Applying (P1-FR-93) | `{workspace_id, restore_id}` |
| `-32004` | `unsupported_filesystem` | `workspace.register` on a path the mount classifier refuses (P1-FR-02) | `{root, fs_type, reason}`; `root` is the resolved real path |
| `-32005` | `store_damaged` | `workspace.register` when `store.toml` is not valid, or is missing while the store holds data, also for a root that is already registered; and for a root that is not registered while a workspace database exists that cannot be read, which refuses new roots but is not a damaged store (issue #82, [architecture section 4](../02-architecture.md#4-storage-layout)) | `{reason}`, one of `store_toml_missing`, `store_toml_invalid`, `workspace_unreadable` |

## 7. Milestones and tasks

### M1.1 - Store core (≈ 2.5 weeks)

| Id | Task | Output | Done when |
|---|---|---|---|
| T1.1.1 | Pack record codec (encode, decode, AEAD, zstd flag) | `internal/store/pack_record.go` | Round-trip + tamper tests |
| T1.1.2 | Pack writer/reader, seal, footer, open-pack recovery (truncate torn tail) | `internal/store/pack.go` | Crash test: kill mid-append, reopen, valid prefix kept |
| T1.1.3 | SQLite schema v1, migrations, connection setup (WAL, `synchronous=FULL`, busy timeout) | `internal/store/meta.go` | Migration tests |
| T1.1.4 | Object put/get with keyed BLAKE3, dedup, bloom filter | `internal/store/object.go` | Dedup test |
| T1.1.5 | FastCDC chunking + chunk manifests | `internal/store/chunk.go` | Append-to-large-file test |
| T1.1.6 | Group commit coordinator | `internal/store/commit.go` | Throughput test vs spike S3 numbers |
| T1.1.7 | Key manager (keychain + file fallback, derive keys); `rws doctor` gains keychain and store directory checks | `internal/store/keys.go`, `internal/doctor` | Tests for both key paths; doctor tests report keychain availability and store directory modes |
| T1.1.8 | Store-level `Fsck` and `Reindex` (P1-FR-36; the `rws fsck [--reindex]` CLI moved to T1.2.13 by issue #37); `rws doctor` gains the store integrity summary (result and time of the last `fsck` or scrub) and the daemon version match (CLI version against the `daemon.hello` version) | `internal/store/fsck.go`, `internal/doctor`, `cmd/rws` | Corruption and reindex tests; doctor tests for both new checks, including no store yet and a daemon that is not running; the `cmd/rws` status error tests enforce their time bound (issue #17) |
| T1.1.9 | Failpoints at every durability step + crash tests; damaged open pack handling (see the note below the table): the store opens, renames a damaged open pack to `<seq>.pack.damaged` and keeps it read-only, and writes new records to a new open pack; `Put` does not deduplicate against a `corrupt = 1` row (issue #35); `Reindex` clears a stale `corrupt = 1` on a row whose record it has just authenticated (issue #39) | `internal/failpoint`, `tests/fault/store_*`, `internal/store/pack.go`, `internal/store/object.go`, `internal/store/fsck.go` | Invariants 1, 2 under all failpoints, as a crash (`SIGKILL`) and as an error; a sync failpoint proves `Put` syncs the pack before it commits the metadata; a deterministic test zeroes bytes in the middle of an open pack: the store opens, every record before and after the hole stays readable by offset, objects whose records overlap the hole get `objects.corrupt = 1` and `Get` returns `ErrObjectCorrupt` for them, new `Put` calls go to a new open pack, and nothing is truncated; after a close and reopen the pack is still `.pack.damaged`, the marks stay and appends go on in the same new open pack; `store.Reindex` (T1.1.8) on that store finds the records after the hole; a `Put` of content whose row is `corrupt = 1` stores it again, repoints the row and clears the flag; after Fsck marks the objects of a pack whose `packs` row was lost, `Reindex` clears those marks |

Damaged open pack (T1.1.9, issue #26, owner decision of 2026-12-24): since T1.1.2, pack recovery refuses to cut a hole in the middle of an open pack (`ErrPackCorrupt`). After a power loss, unsynced records can leave such a hole. Nothing is ever cut: the pack is renamed to `<seq>.pack.damaged` after one `fsync` (issue #35), so it stays set aside across restarts, takes no more appends and is never the newest open pack; a new open pack takes new records, and the dead bytes are reclaimed later by compaction (section 5.8 step 4), which includes damaged packs. Recovery still cuts a torn tail at the end of an open pack (T1.1.2): only a hole is never cut. This keeps every byte that `--reindex` might need. Corrupt objects found this way are counted by the existing `scrub_corrupt` status cause (EXPERIENCE), which counts every object with `corrupt = 1`, whatever found it.

### M1.2 - Capture (≈ 3 weeks)

| Id | Task | Output | Done when |
|---|---|---|---|
| T1.2.1 | Exclude engine (defaults with positive identification + gitignore-syntax user rules + secret policy) | `internal/capture/scope.go` | Rule tests |
| T1.2.2 | Mount classifier (drvfs, network, FUSE), built on the `/proc/self/mounts` parser, `MountFor` and `Mount.Drvfs` that T0.6 added to `internal/doctor`: move them and their fixtures into one shared package (for example `internal/mounts`) that registration and `rws doctor` both call, so the two never disagree about a path. No second parser | The shared package; `internal/doctor` calls it | Parser tests with the fixture mounts files (the T0.6 fixtures move with the code); `rws doctor` and the shared classifier give the same answer on every fixture (the registration half of this check is in T1.2.13) |
| T1.2.3 | inotify watcher with watch registry, one instance per workspace, `ENOSPC` handling, overflow handling; doctor watch count (section 5.4) | `internal/capture/inotify.go`, `internal/doctor` | Fault tests with lowered limits; an overflow in one of two workspaces gaps only that one; doctor test with a fixture `/proc` counts each watch once |
| T1.2.4 | Reconcile scanner (full and subtree); extended by issue #52 (owner decision of 2026-12-25): a loop scans every folder in `Watcher.UnwatchedDirs()` every 30 s (spec 6.2, S-13), feeds what it finds to the scheduler as normal changes, and on each pass retries adding the watch, so a raised inotify limit takes effect without a restart | `internal/capture/scan.go`, `internal/capture/inotify.go` (the watch retry method) | Changes-while-down test; for the issue #52 extension: a change inside an unwatched folder is captured within 30 s plus the scan time, and after the limit is raised the folder is watched again and leaves `UnwatchedDirs()` |
| T1.2.5 | Path State Table with interning + memory accounting | `internal/capture/state.go` | Memory test: 100k paths ≤ 15 MiB |
| T1.2.6 | Scheduler: settle, priority queue, back-pressure, rename pairing | `internal/capture/sched.go` | Unit tests |
| T1.2.7 | Reader with torn-read detection; streaming `ObjectStore.PutReader` and `GetWriter` for chunked content (issue #34): `PutReader` takes content of any size, chunks as it reads and writes chunk by chunk, `GetWriter` writes each chunk as it is checked, so memory grows with the chunk size (at most 4 MiB), not the file size; the per-file limit (P1-FR-05) stays as specified. `PutReader` reads, chunks and encodes outside the store lock and takes it only to append and commit, so one large capture does not stall other writes or group commit (issue #39). After a `GetWriter` error the bytes already written are not the object: the caller discards them | `internal/capture/read.go`, `internal/store/object.go` | Concurrent writer test; racy timestamp tests (spec section 8, owner decision of 2026-12-25 in PR #72): on the running kernel, every second same-size write that leaves the stat equal is flagged racy by the rule, and on a kernel before 6.13 at least one such write is seen in 2000 tries; with coarse timestamps simulated through a test seam, a same-size write during the read never gives `ReadDone` with torn content; a racy file read again after one tick gives `ReadDone`; a ctime more than 1 s after the clock sample skips the rule. Memory (owner decision of 2026-12-25 in PR #72, option A, with the sizes and threshold the owner left to the measurements; conditions, every figure and the reasons in [stream memory](../spikes/stream-memory.md)): with the zstd codec made first and GC pacing off (GC percent -1) and a garbage collection forced every 4 MiB of content (issue #121; it replaces "with the default GC", under which the check failed on a busy machine), the peak heap growth of storing through `PutReader` and restoring through `GetWriter` rises by less than 16 MiB from a 100 MiB file to a 400 MiB file, each size run twice and the lower figure counted, and the restored bytes match; the 32 MiB figure is logged; the growth below 32 MiB at a GC percent of 10 is logged as a supplementary figure, and heap figures are not RSS (T1.5.4); `PutReader` gives the same object id and the same rows as `Put` for each of the three content shapes (a blob under 1 MiB, a one-chunk blob of 1 MiB or more, a manifest); a damaged middle chunk makes `GetWriter` return `ErrObjectCorrupt`; a `PutReader` whose reader fails halfway leaves no `objects` row |
| T1.2.8 | Initial ingest with Git classification and resumable cursor (section 5.3), and the rebuild of the Path State Table (owner decision of 2026-12-25, issue #95; issue #54): a schema migration (the next free number after migration 3) adds `ctime_ns` and `inode` to `versions`, so a stored version records the full stat tuple `(mode, size, mtime_ns, ctime_ns, inode)`; at daemon start the table is rebuilt from the latest version of each path and the reconcile scan compares against it; a row from before the migration (`ctime_ns` NULL) never matches, so its file is read once. A second read lost by a restart is made up (owner decision of 2026-12-25 on PR #113): the same migration marks a version whose read was young (ctime less than `N` before the read started, T1.2.12), and a later read of the file that finds the same content clears the mark. A latest version still marked does not match at the rebuild, so its file is read once more, and changed content becomes a new version. A rename row has NULL `ctime_ns` and `inode`, since no stat of the target is taken, so a renamed file is read once after a restart. A path whose latest version is a tombstone is not put in the rebuilt table; one whose latest version is a missed marker is put in with no stat, so a file there is read and a file that is gone gets a tombstone. The task feeds its ingest counts into the T1.2.12 status engine (`internal/daemon/status.go`), which reports them as `ingest` in `workspace.status` under `Catching up`; test (5) is on that path and belongs to this task. It updates architecture section 4.2 for the new columns. **Delivery in two pull requests** (a PR-sizing choice under the AGENTS.md rule "one logical change per pull request", not a change of scope, as for T1.2.13): part 1, the Path State Table rebuild, is the schema migration, the full stat tuple on every read version, the rebuild at daemon start with the reconcile scan comparing against it and the make-up of a lost second read, and covers Done-when items (6) to (9) and the young-mark item of issue #114; part 2 is the initial ingest (Git classification, priority order, resumable cursor) and the ingest progress counts in status, and covers items (1) to (5). The task is done when both have landed | `internal/capture/ingest.go`, `internal/store/meta.go` (migration), `internal/store/rebuild.go`, `internal/daemon/rebuild.go`, `internal/daemon/capture.go`, `internal/daemon/status.go`, `internal/proto/proto.go`, architecture section 4.2 | Each its own test: (1) priority order on a fixture repository: untracked and ignored files, then modified tracked files, then clean tracked files; (2) a kill (failpoint) mid-ingest, then a restart, continues from the cursor and reads no file twice; (3) a non-Git root is ingested in path order; (4) a change made during ingest is captured, because the watcher starts first; (5) status is `Catching up` with "N of M files protected; untracked files done"; (6) after a restart the rebuilt table matches the stored stats, and an unchanged file is not read again and gets no new version row; (7) a file deleted while the daemon is stopped has a tombstone as its latest version after the restart; (8) a migration test opens a fixture of the schema version before this migration, added by this task, and keeps its rows; (9) a same-size write in place spans the first read of a young file and ends after it, with the daemon stopped before the second read: after the restart the file is read once more and its latest version is the final content, and after one more restart it is not read again |
| T1.2.9 | Barrier implementation as spec 2.2 (owner decisions of 2026-12-25, issue #66 and PR #68): step 2 also stat-scans every folder in `Scheduler.BackpressureDirs`, because a folder in scan mode put its pending paths back to `clean` (issue #62 item 4), and takes one mark right after the drain of step 1, with the windows of spec 2.2 left unreported (owner decisions of 2026-12-26, PR #128); an in-scope folder or file that cannot be read (`EACCES`, `EPERM`) or a step 2 scan that fails gives `barrier_ok = false` with `gaps` naming each path and reason; the scheduler gains a read outcome for a permission error that keeps the file pending, never `clean`, and lists it for the next barrier; this rule wins over scan mode, which puts other pending paths back to `clean` (section 5.5), and deleting such a file gives a missed marker (P1-FR-15); a `ReadRacy` read (T1.2.7, spec section 8) is retried after one coarse tick within the timeout; the barrier's scans and reads go ahead of the queue and are not held by the backpressure bounds (provisional decision of 2026-12-25; the owner can override it); a folder excluded by a user rule is out of scope; a pending young-file second read (T1.2.12) holds the barrier only if its file, at any time from its first read to the barrier, was in an unwatched subtree or in a folder in scan mode, or was affected by `IN_Q_OVERFLOW` (the overflow gap was open; owner decisions of 2026-12-25, issue #92 and PR #113), and if it is still pending at the timeout the gap is `young` with that path, alone, with no `timeout` entry for that wait; each gap is stored as a `gaps` row of schema v1 (`scope` the workspace-relative path, NULL for `timeout`, `from_ms` = `to_ms` the checkpoint time, `reason` `barrier_<reason>`, and `barrier_unsupported_filesystem:<fs_type>` for that reason), so no migration is needed, and its path is stored at rest like every other path (architecture 4.2) | `internal/capture/barrier.go`, `internal/capture/sched.go` | Spec 2.2 tests, each case its own test: (1) a folder in scan mode with a change that scan mode dropped: the barrier captures it, `barrier_ok = true`; (2) the step 2 scan of a folder in scan mode fails (`scanHook` error): `barrier_ok = false`, gap `scan_failed` with that path; (3) an in-scope folder with mode 000: `barrier_ok = false`, gap `permission_denied` with that path, on every barrier until it is fixed; (3b) a changed in-scope file with mode 000 whose capture read fails before any barrier: the scheduler keeps it pending, and every later barrier returns `barrier_ok = false` with gap `permission_denied` until the mode is fixed, then the next barrier captures it and returns `barrier_ok = true`; (3c) the same, but the file is written just before the barrier, so the barrier's own read is the first to fail: gap `permission_denied`, and the file stays pending; (3d) such a file deleted while pending: a missed marker (owner decision in PR #68; 3 to 3d skipped when run as root, with a message); (4) the same folder excluded by a user rule: `barrier_ok = true`, no gap; (5) a timeout: one gap `timeout` with NULL `scope`; (6) a checkpoint with `barrier_ok = false` is stored with its `gaps` rows; (7) a folder that is an unsupported subtree (T1.2.16): `barrier_ok = false`, gap `unsupported_filesystem` with its path and `fs_type`, and with the folder excluded, no gap; (8) a tmpfs mounted on a folder just before the barrier, with no time for the mount table poll: the barrier's own re-read finds it and returns that gap; (9) a file in a watched folder with a second read pending: the barrier does not wait for it and returns no `young` gap; (10) a file in an unwatched subtree with a second read pending and a long enough timeout: the barrier returns `barrier_ok = true` after the second read; (11) the same with a short timeout: `barrier_ok = false` with one gap `young` with that path and no `timeout` gap; (12) a file first read in a watched folder whose folder enters scan mode while the second read is pending: the barrier returns `barrier_ok = true` only after the second read; (13) a file first read in a watched folder, then `IN_Q_OVERFLOW` while the second read is pending, with the reconcile scan finished before the barrier: the barrier still returns `barrier_ok = true` only after the second read. The `proceed` and `block` policy is tested in T2.3.2 (P2-FR-06); the `user_excluded` status cause in T1.2.12 |
| T1.2.10 | Model-based property test of capture | `tests/model/` | 10k random sequences pass nightly |
| T1.2.11 | Pause and resume (P1-FR-93): stop capture but keep the watcher for risky-action detection, store `paused_at_ms` in the `workspace` table (architecture section 4.2) so the pause survives a restart, record the gap, `workspace_paused` on checkpoint and restore calls, `restore_applying` on pause during an Applying restore, reconcile scan on resume; IPC `workspace.pause` / `workspace.resume` | daemon, `internal/capture/scan.go` | P1-FR-93 daemon integration test passes; golden files `testdata/protocol/error.workspace_paused.data.json` and `error.restore_applying.data.json` |
| T1.2.12 | Status engine: spec section 7 states and gap records; `workspace.status` and `status.changed` with `reasons` and `paused_at` ; a folder that is both unwatched and failing its scans (`EACCES`) is counted once, under one cause chosen here with a test (issue #65); the daemon's shutdown drains the scheduler's notes after `Close` with a bound (provisional 5 s, the owner can override it) and records a gap for any note it could not store, since a rename taken before `Close` and never reported would keep `NextDeadline` set forever (issue #65); the wiring of capture into the daemon passes the stored `protect_secrets` (T1.2.13) to the scope at start, and a re-register that changes it rebuilds the scope and rescans the workspace (P1-FR-04); the reader (T1.2.7) is wired to the scheduler; the young-file second read (issue #74 option (b), owner decision of 2026-12-25): in every mode, a `ReadDone` whose ctime is less than `N` before the read started (provisional `N` = 2 s, the owner can override it) is read once more `N` after that read, and a changed hash becomes a new version, so a same-size write in place that spans the first read and ends within `N` is captured in its final form; a write that lasts longer than `N` is still missed (spec section 8); what a barrier does while such a second read is pending is set by spec 2.2 (owner decision of 2026-12-25, issue #92) and built by T1.2.9; a `settings.set` of `exclude`, `protectSecrets` or `protectGitDir` (T1.2.15, T1.2.14) starts a subtree rescan of what it brings into or takes out of scope (owner decision of 2026-12-25 on PR #89, issue #90); this task lands after T1.2.13, which stores `protect_secrets`. **Delivery in two pull requests** (a PR-sizing choice under the AGENTS.md rule "one logical change per pull request", not a change of scope, as for T1.2.13): part 1, the capture wiring, is the capture of every registered workspace (the watcher, the scheduler, the unwatched loop, and the reader wired to the scheduler, writing versions to the workspace store), the scope built from the stored `protect_secrets` at start, the re-register that rebuilds it and rescans, the subtree rescan after a `settings.set` of `exclude`, `protectSecrets` or `protectGitDir`, and the young-file second read (what a barrier does while one is pending is T1.2.9's); it covers the Done-when items about these: the `protect_secrets` re-register tests, the `settings.set` tests for `exclude`, `protectSecrets` and `protectGitDir`, and the same-size write in place across the first read in an unwatched subtree. Part 2 is the status engine: `internal/daemon/status.go`, `workspace.status` and `status.changed`, the cause ids and their unit tests, the golden files, the issue #65 single-cause count, and the shutdown drain with its gap record. The task is done when both have landed. Until T1.2.8 (initial ingest, issue #95) lands, capture starts with a reconcile scan of the whole workspace in its place | `internal/daemon/status.go`; the capture wiring in `internal/daemon/daemon.go` and `internal/daemon/register.go` | Unit tests on the state machine (P1-FR-90), one per cause id, including `quota_near` at 90% of the quota and `user_excluded` counting a folder excluded by `rewindspace.exclude` and the root `.git/` excluded by `rewindspace.protectGitDir = false` (spec 1.5, spec 2.2, spec 7); golden files for both messages; a secret file is captured only while `protect_secrets` is true, a re-register that turns it on captures an existing secret file without a restart, and a re-register that turns it off stops capturing changes to that file without a restart (its earlier versions are kept); after a `settings.set` that removes an `exclude` rule, a file in the folder it excluded is captured without a restart, and after one that adds a rule, changes under the newly excluded folder are no longer captured; after `settings.set protectSecrets true`, an existing secret file is captured without a restart (issue #90); after `settings.set protectGitDir true`, an existing file of `.git/` is captured without a restart; in an unwatched subtree, a test holds a same-size write in place open across the first read, past the settle delay and ending before `N`, and checks that the latest version after the second read is the final content (issue #74) |
| T1.2.13 | Daemon side of registration (P1-FR-01, P1-FR-02, issue #23): `workspace.register` resolves `root` to an absolute real path, refuses a path that is not an existing directory (`-32602`) and a filesystem the T1.2.2 classifier refuses (`unsupported_filesystem`, with the EXPERIENCE copy as reason and the resolved `root`); on first use it initialises the store, then creates the workspace store directory and its `meta.sqlite3` (T1.1.3), as [architecture section 4](../02-architecture.md#4-storage-layout) sets out (store and workspace id format, `store.toml`, initialisation order, atomic creation through `workspaces/.new-<id>/`, the root-to-id map); schema migration 2 adds `workspace.root` and `workspace.protect_secrets` (architecture section 4.2); registering the same root again returns the same `workspace_id`, also after a daemon restart, and stores the new `protect_secrets`; `workspace.probe` (owner decision of 2026-12-24 on issue #23) with the rules of the section 6 table; daemon start removes leftover `.new-*` directories; registration tests need a temp directory on ext4, btrfs or xfs (the `/tmp` of the GitHub runner and of REF-WSL is ext4), so a test helper skips a registration test with a clear message that names the type when `TMPDIR` is on another type (issue #48); the `rws fsck [--reindex]` CLI over `store.Fsck` and `store.Reindex` (T1.1.8, moved here by issue #37), which finds the store id in `store.toml` and refuses while the daemon holds `$STATE_DIR/daemon.lock`. **Delivery in two pull requests** (a PR-sizing choice under the AGENTS.md rule "one logical change per pull request", not a change of scope): part 1, registration (PR #81), is everything above except the `rws fsck` CLI and covers every Done-when item except the two `rws fsck` ones; part 2 is the `rws fsck [--reindex]` CLI in `cmd/rws` and covers "`rws fsck` on a registered store reports it clean, and after its `objects` rows are deleted `rws fsck --reindex` restores them" and "`rws fsck` while the daemon holds the store is refused". The task is done when both have landed | `internal/daemon/register.go`, `internal/store/meta.go` (migration 2), `internal/doctor/watches.go` (the shared watch count), `internal/proto` and `extension/src/protocol.ts` (both methods and error codes), `cmd/rws` | Daemon integration tests over the socket: register an ext4 directory, the same directory again (same id), the same directory after a daemon restart (same id), two concurrent registrations of one root (one id); a missing path; a file; a symlink to a directory (resolved, and the symlink and its target get the same id); the first registration creates `store.toml` (`0600`), the key and `$DATA_DIR` (`0700`); a failpoint crash after step 2 and one after `CreateMasterKey` and before the rename: in both, the next registration reuses the id in `store.toml.new` and the key opens with `OpenMasterKey`; a torn `store.toml.new` is replaced; `store.toml` deleted from a registered store: registration fails with `store_damaged` (reason `store_toml_missing`), also for the registered root, and nothing under `$DATA_DIR` changes, also across a daemon restart, whose start then removes no `.new-*` directory (issue #80); a registration that fails after creating `.new-<id>` removes it; a `store.toml` with an unknown `format`, also in a store with no data, is refused with `store_damaged` (reason `store_toml_invalid`) and left unchanged; a leftover `store.toml.new.tmp` is removed; a leftover `.new-<id>` directory is removed at start and its root is not registered; registration, `workspace.probe` and `rws doctor` classify every T1.2.2 fixture the same way; probe counts match a known tree (a secret file, a symlink to a directory and a mount inside it are not counted, and the skipped mount sets `partial: true`; the mount is a line of an injected mount table, so no mount namespace is needed, and a real nested mount is tested in T1.2.16), a cut walk returns `partial: true` (a test hook shortens the 2 s budget), `watches` matches `rws doctor` on the same fixture `/proc`, does not count again the directories the daemon already watches, and `warn` flips at 80%, and probe writes nothing under `$DATA_DIR`; golden `testdata/protocol/error.unsupported_filesystem.data.json` and `error.store_damaged.data.json`, and the params and result golden files of both methods; a migration test opens the `meta_v1` fixture, migrates it to version 2 and keeps its rows; a `meta.sqlite3` that does not open at start keeps its root's id: registering that root fails with `store_damaged` (`workspace_unreadable`) and creates no `workspaces/` entry, and after the database is restored and the daemon restarts the root gets its old id back (PR #81 review); a `meta.sqlite3` that is empty, has no `workspace` row, has a NULL, empty, relative or unclean root, or has schema v1 is unreadable too: start writes nothing into it, registering its root or a new root fails with `store_damaged` (`workspace_unreadable`), and registered roots keep their ids (issue #82); `rws fsck` on a registered store reports it clean, and after its `objects` rows are deleted `rws fsck --reindex` restores them (P1-FR-36); `rws fsck` while the daemon holds the store is refused |
| T1.2.14 | Git directory protection (P1-FR-07, spec section 1.5, issue #44): the scope engine sends the `objects/**` of the workspace root `.git/` and of each submodule Git directory (under `.git/modules/`, or under `.git/worktrees/<id>/modules/` for a submodule checked out in a linked worktree, issue #110) to Git protection, except `objects/info/alternates` and `objects/info/packs`, which are versioned like other mutable `.git/` files; the commit-graph files `objects/info/commit-graph` and `objects/info/commit-graphs/**` are hard-linked with the other objects (issue #50); a submodule Git directory is one that passes Git's `is_git_directory` test (spec section 1.3): it holds `HEAD`, `objects/` and `refs/`, at any depth under `.git/modules/` or `.git/worktrees/<id>/modules/`, and is never inside the `refs/`, `logs/` or `objects/` of another Git directory (issue #50); nested repositories outside `.git/` stay in scope; `NewScope` takes `protectGitDir`, and `false` excludes the content of `.git/` with the rule `rewindspace.protectGitDir` while the watcher keeps `.git/` for `git_op` detection (section 5.6); the value reaches the daemon through `settings.set`, whose handler is T1.2.15 (issue #49), which lands before this task; immutable object files are hard-linked into `gitlinks/` when the store is on the same filesystem; when it is not they are L0 with the cause `git_objects_unprotected` (EXPERIENCE status reasons); the "copy Git objects" opt-in of spec section 1.5 is deferred to Phase 2 (Phase 2 section 3) | `internal/capture/scope.go`, `internal/capture/gitlinks.go` | Scope rule tests for pack, loose and submodule objects; `objects/info/alternates` and `objects/info/packs` (versioned); `objects/info/commit-graph` and `objects/info/commit-graphs/*` (hard-linked, issue #50); submodule Git directories with a multi-segment name (`.git/modules/libs/foo/`) and nested (`.git/modules/a/modules/b/`); branches `x/HEAD` and `x/objects/y` (their `refs/` and `logs/` files versioned, not hard-linked, and no Git directory found inside `refs/` or `logs/`); a nested repository and `protectGitDir = false` (content excluded; `.git/` still watched and its changes still reported, the input of the `git_op` detector of T1.3.3; a scan neither enters the root `.git/` nor reports a folder in it as unreadable, and the watcher does not list one as unwatched, since spec section 2.2 puts it out of scope); default directory rules do not apply inside the root `.git/`, and secret patterns do not apply under the `refs/`, `logs/` and `objects/` of its Git directories, nor under the `refs/` and `logs/` of a linked worktree of the workspace repository or of a submodule (spec section 1.3, owner decisions of 2026-12-25 on issues #97 and #110): the objects of a submodule at `node_modules/foo` go to Git protection, a ref named `release.key` is versioned, and `.git/hooks/id_rsa` is a secret file; `.git/worktrees/wt/refs/worktree/release.key` is versioned while other files of `.git/worktrees/wt/` keep the secret rule (`TestLinkedWorktreeRefsAreNotSecret`); submodules inside a linked worktree and linked worktrees of a submodule get the same rules in the layouts `git submodule` and `git worktree add` create (`TestSubmoduleAndWorktreeGitDirs`); with `protectGitDir = false` the watcher still retries a `.git/` folder that lost its watch, and a `.git` file (a gitfile pointer) stays in scope; a hard-linked object survives deletion of the original and restores byte for byte; a store on another filesystem reports `git_objects_unprotected`; scenario S-16 is part of the T1.8.1 suite |
| T1.2.15 | Settings delivery, daemon side (issue #49, owner decision of 2026-12-25; issue #63): the daemon's `settings.set` handler validates each key and value of architecture section 8, persists it per workspace and applies it live (`exclude` rebuilds the workspace's scope in the daemon; the subtree rescan of what it changes is in T1.2.12, which wires capture into the daemon: owner decision of 2026-12-25 on PR #89). Rules: `workspace_id` is required and a call without it is rejected with `-32602`, because Phase 1 has no global settings; only the Phase 1 keys of architecture section 8 are accepted, and any other key gets `-32602`. Storage: schema migration 3 adds the settings to the workspace database, because architecture section 4.2 gives the `workspace` table only `id`, `paused_at_ms`, `root` and `protect_secrets` (migration 2, T1.2.13); this task updates section 4.2 to match. Order: this task lands after T1.2.13 (migration 2) and before T1.2.14, which reads `protectGitDir`; the extension side, which sends the values, is in T1.7.1 | `internal/daemon/settings.go`, `internal/store/meta.go` (migration 3), architecture section 4.2 | A handler test per key; an invalid value, an unknown or later-phase key and a call without `workspace_id` are rejected with `-32602` and change nothing; a value survives a daemon restart; a change to `exclude` takes effect in the daemon's scope without a restart; a migration test opens the `meta_v1` fixture, migrates it to version 3 and keeps its rows |
| T1.2.16 | Unsupported subtrees (spec 6.3, owner decision of 2026-12-25 on issue #48, issue #69): classify every mount point inside a registered workspace from `/proc/self/mountinfo` at registration and daemon start, poll that file and re-check on every mount table change; the watcher and every scan stop at a mount point of a refused class and never enter it; status cause `unsupported_subtree` (T1.2.12) and barrier gap `unsupported_filesystem` (T1.2.9) unless the folder is excluded; nothing under an unsupported subtree is entered, whatever its type; versions captured under a folder before a mount hides it are kept with no tombstone or missed marker, and the folder is reconciled when the mount goes away; a restore never writes into an unsupported subtree (spec 4.3); the root itself becoming a refused mount makes the workspace Unprotected (`unsupported_fs`) | `internal/mounts`, `internal/capture/inotify.go`, `internal/capture/scan.go`, `.github/workflows/ci.yml` (allow unprivileged user namespaces on the runner, `sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0`) | Tests in a user and mount namespace (`unshare -rm`); they skip with a message where that is not allowed, except under CI (`CI=true`), where they fail instead, so CI always proves the task: a tmpfs mounted on a folder of an ext4 workspace is never watched or scanned and is listed with its type; a tmpfs mounted after start is found within 1 s of the mount table change and stops being watched; after it is unmounted, the folder is watched and reconciled again; a bind mount of an ext4 folder inside the workspace is watched and captured; the same tmpfs folder excluded by a rule is not listed as unsupported; an ext4 bind mount inside the tmpfs folder is not entered either; files captured before a tmpfs is mounted over their folder keep their versions and get no tombstone, and after the unmount the reconcile records what changed; the same when the tmpfs is mounted while the daemon is stopped: the start gives the hidden files no tombstone (known gap of section 5.4, left by T1.2.8); `restore.plan` lists a target under the tmpfs folder as not restorable (`unsupported_filesystem`); a tmpfs mounted on the workspace root makes the status Unprotected with `unsupported_fs` |
| T1.2.17 | Unregister (P1-FR-08, owner decision of 2026-12-25 on issue #79): `workspace.unregister {workspace_id, keep_history}` stops capture for the workspace. With `keep_history = true`, a schema migration adds `workspace.unregistered_at_ms`, the call sets it, and the workspace leaves the map from root to id for good: a later `workspace.register` of the same root creates a new workspace, and linking it to the old history needs a user action (spec section 8). With `keep_history = false`, the call deletes the workspace directory: it renames it to `workspaces/.del-<id>/`, `fsync`s `workspaces/`, then removes it. On a store that is not damaged, daemon start finishes a removal that a crash interrupted, together with the `.new-*` cleanup and before Lookup; a damaged store writes nothing, so its `.del-*` stay (architecture section 4); Lookup reads only `<id>` directories, so it never reads a `.del-*`. What works on the kept history after unregister with keep (owner decision of 2026-12-25, [issue #93](https://github.com/henryng15/rewindspace/issues/93)): (A) read only, allowed: `file.history`, `object.read`, `timeline.list`, `action.get`, `storage.usage`, `workspace.report`; (B) `workspace.status`, allowed, returns state `Unprotected` with the cause id `unregistered` (no new state; owner decision of 2026-12-25 on PR #113), so a client can show why nothing is captured; (C) deleting kept history, allowed: `history.purge`, `storage.gc`; (D) refused, because a restore writes into a root that is no longer protected and `restore.plan` would leave a `planned` journal record that could never close and would pin versions from GC: `restore.plan`, `restore.apply`, `restore.undo`; (E) refused, because they act on capture, which is stopped: `settings.set`, `checkpoint.create`, `checkpoint.barrier`, `workspace.pause`, `workspace.resume`, a second `workspace.unregister`. A refused call gets `-32602`. Unregister with keep records a gap with reason `unregistered` that stays open (spec section 7), in place of the `daemon_stopped` gap of a capture stop. Linking kept history to a moved or re-registered root (spec section 8) is not in Phase 1 ([phase 2](phase-2-agent-observability.md#3-scope)). This task updates the architecture section 4 layout and Lookup text for `.del-<id>` and `unregistered_at_ms`. Lands after T1.2.15 (migration 3) | `internal/daemon/register.go`, `internal/store/meta.go` (migration) | Daemon integration tests: unregister with keep, then restart: not protected and not in `workspace.list`; registering the same root again gives a new id, and after a restart that root maps to the new id while the unregistered database (same root, `unregistered_at_ms` set) stays out of the map; one test per row group on the unregistered id: (A) each read-only method returns the kept data; (B) `workspace.status` returns state `Unprotected` with cause `unregistered`, and the database holds one open `unregistered` gap and no open `daemon_stopped` gap; (C) `history.purge` and `storage.gc` delete kept history; (D) each restore method gets `-32602` and writes no journal record; (E) each capture method gets `-32602` and changes nothing; unregister with delete removes the directory; a crash during the delete (failpoint after the rename) is finished at start, and on a damaged store the `.del-*` directory is left as it is; an unknown `workspace_id` gets `-32602` and changes nothing |
| T1.2.18 | A read raced by a rename-over (owner decision of 2026-12-25, issue #102): a read in progress whose file is renamed over by another regular file can read the new file and be stored as the change the read was started for, and that change then gets no missed marker (P1-FR-15). Close it with an inode (or ctime) check of the stored result. The scheduler holds no stat of the change today (a `flight` keeps none and events carry none), so the task chooses where the compared value comes from. Low priority, noted only: a FIFO renamed onto a path that is deleted or renamed over again while its own read runs gets an extra missed marker although no file change was lost (harmless) | `internal/capture/sched.go`, `internal/capture/read.go` | Regression test first, failing on the current code, `TestReadRacedByRenameOver`: a read is held before it opens the file, another regular file is renamed over its path, the read is released; the change the read was started for gets a missed marker, and the latest version of the path is the content of the new file |
| T1.2.19 | Git object links in the daemon (P1-FR-07, spec section 1.5, [issue #116](https://github.com/henryng15/rewindspace/issues/116), owner decision of 2026-12-25: after #106, before T1.2.8): the capture of each workspace calls `capture.LinkGitObject` for every `GitObjects` file of the root `.git/` and its submodule Git directories, into `workspaces/<id>/gitlinks/`: those there at registration and daemon start (also those made while the daemon was down) and those made or renamed into place later, on a goroutine of its own so file capture does not wait for it. Their content is never read. A link that cannot be made gives `git_objects_unprotected` and is retried; a link whose original is gone counts in `store_bytes` | `internal/daemon/gitlink.go`, `internal/daemon/capture.go`, `internal/daemon/status.go` | `TestGitObjectsLinkedAtRegistrationAndStart`, `TestGitObjectsLinkedAsCreated`, `TestGitObjectsSurviveGC`, `TestGitObjectsProtectGitDir`, `TestGitObjectsSubmoduleCompletedLater`, `TestGitObjectsLinkFailureInStatus`, `TestGitObjectsCatchingUpUntilLinked`, `TestLinkerOverflow`, `TestLinkerUnwatched`, `TestLinkerTooManyFailures` and `TestStoreBytesCountsDeletedObjects` (`internal/daemon/gitlink_test.go`), and the linked-worktree case of `TestLinkGitObjectRealRepository` |

Mount classes (T1.2.2, issue #23 item 2, issue #48): `internal/mounts` classifies the mount that holds a path by its type in `/proc/self/mounts`. `supported` is ext4, btrfs and xfs, the allow-list of spec 6.1, and is the only class that registration accepts. Every other class is refused (spec 6.3, P1-FR-02), each with its copy in [EXPERIENCE](../design/EXPERIENCE.md#unsupported-filesystems): `drvfs` (`drvfs`, `9p` with `aname=drvfs`), `nfs`, `smb`, `sshfs`, `network` (other network and cluster filesystems: `ceph`, `afs`, `lustre`, `gpfs`, `beegfs`, `orangefs`, `pvfs2`, `ocfs2`, `gfs2`, `ncpfs`, `coda`, `glusterfs`, and `9p` with `trans=tcp` or `trans=rdma`), `fuse` (`fuse`, `fuseblk`, any other `fuse.<name>`) and `untested` (every other type, for example tmpfs, overlay, zfs, vfat, 9p over virtio or a file descriptor, virtiofs, lxfs, or an unknown type; its copy names the type). `Class.Refused` means "not supported", and `Mount.Reason` gives the copy. `rws doctor` flags every refused class on its `filesystem` or `drvfs` line and skips the workspace part of the watch count exactly then (issue #48, PR #51 review). A type joins the allow-list only by the evidence rule of spec 6.1. Mount points inside a workspace: registration checks the root; T1.2.16 classifies every mount point inside a registered workspace and treats one of a refused class as an unsupported subtree (spec 6.3, issue #48).

### M1.3 - Timeline (≈ 1.5 weeks)

| Id | Task | Output | Done when |
|---|---|---|---|
| T1.3.1 | Event sources from extension: saves, shell integration, git API → `events.ingest` method | `extension/src/sources/*`, IPC method | Integration tests |
| T1.3.2 | Grouper with precedence rules and windows | `internal/store/timeline.go` | Unit tests per rule |
| T1.3.3 | Git op detector (`.git` changes + reflog label) | `internal/capture/git.go` | Scenario tests checkout/reset/rebase; the same checkout is detected as `git_op` with `protectGitDir = false` (spec section 1.5, T1.2.14) |
| T1.3.4 | Risky action detector + notification, rate limit and badge (P1-FR-46), paused variant (P1-FR-93) | daemon + extension | Scenario S-01; `extension/src/notify/risky.test.ts` passes; while paused, `action.risky` has no new versions, counts the files with a pre-pause copy, and the notification text matches EXPERIENCE ("have a copy from before the pause; changes made after the pause were not saved") |
| T1.3.5 | Command-line secret masking | `internal/store/mask.go` | Unit tests with token fixtures |
| T1.3.6 | Timeline queries with paging and filters | IPC `timeline.list` | 100k actions benchmark |

### M1.4 - Restore (≈ 2 weeks)

| Id | Task | Output | Done when |
|---|---|---|---|
| T1.4.1 | Plan builders: file, selection, action undo, checkpoint, to-copy; uncovered-path list | `internal/restore/plan.go` | Unit tests, including an over-size target listed in `uncovered`; undo of an action taken while paused gives a `paused_action` plan with pre-pause targets and `expected_current` from the reconcile scan |
| T1.4.2 | Apply engine with conflict check right before each `rename` / `unlink`, two-phase batches (temp files, `syncfs`, renames, `syncfs`), skip of covered items that cannot be captured at apply time, one-item path (spec section 4.1) | `internal/restore/apply.go` | Property invariant 3; tests: target changed after the first `syncfs` is skipped as a conflict, quota reached at apply time skips a covered target, an `overwrite` conflict that cannot be captured is skipped, an `overwrite` conflict changed again after the pre-restore capture and before its batch renames is skipped and reported, a one-item restore calls no `syncfs` |
| T1.4.3 | Journal, resume, rollback, temp cleanup; batch redo after a `syncfs` error; second `restore.apply` on a Failed plan | `internal/restore/journal.go` | A Failed restore (journal `failed`) is not resumed on daemon start; fault tests at every restore failpoint, including a `syncfs` error failpoint (the batch is redone from the store); invariant 6; resume after a crash between the renames of a batch treats the already-renamed and already-unlinked items as done, not as conflicts, and runs the batch's second `syncfs` before recording it; at the `syncfs` error failpoint the redo rewrites the already-renamed items from the store, and a daemon kill during that redo leads to a second full redo at the next resume; when the rollback after a failed resume also fails, the restore is marked `failed`; an interrupted restore whose resume fails at daemon start is rolled back, not marked `failed`; a second apply with the same policy returns the same `restore_id`, with another policy `-32602` |
| T1.4.4 | Pre-restore checkpoint and "undo restore", including undo of a Failed restore (plan built from content) | daemon | Tests; a batch fails after half its renames, Undo restore reverts those items too and closes the restore as RolledBack; undo of an action taken while paused replaces a file edited while paused after the action, and Undo restore brings that edit back |
| T1.4.5 | Suppress self-capture of restore writes but record a `restore` action | capture integration | Test |

### M1.5 - Resources (≈ 1 week)

| Id | Task | Output | Done when |
|---|---|---|---|
| T1.5.1 | Retention marking, liveness, sweep | `internal/store/gc.go` | Invariant 5 property test |
| T1.5.2 | Compaction with retire protocol, damaged packs included (section 5.8 step 4) | `internal/store/compact.go` | Fault tests; a damaged pack is compacted whatever its live ratio: its intact live records are copied, its corrupt objects stay marked, and the file is retired |
| T1.5.3 | Quota pressure policy | daemon | Test with small quota: Degraded at 90%, Unprotected for the largest files at 100% |
| T1.5.4 | CPU/IO priority, read rate limiter, RSS ceiling; the zstd codec cost found in PR #72 ([stream memory](../spikes/stream-memory.md): 36.7 MiB of live heap with one encoder per CPU on 16 CPUs, 17.8 MiB with concurrency 1) | daemon | Benchmark checks, recorded in `bench/results/` with the machine, kernel, Go version and `GOMAXPROCS`: (1) the real `rewindspaced` peak RSS (`VmHWM`) while it captures one 400 MiB file and four 100 MiB files at once, at the default GC and with the `SetMemoryLimit` the daemon sets, stays under the RSS ceiling (P1-FR-73) with P1-NFR-08's 256 MiB as the limit; (2) the same runs with the codec at one encoder per CPU and at concurrency 1, giving RSS and capture throughput (MiB/s, 1 and 4 files at once) for each; (3) the codec setting is chosen from those numbers and approved by the owner before it changes |
| T1.5.5 | Scrubber; it verifies each object by streaming it through `GetWriter` into `io.Discard` (T1.2.7, issue #39), since `Fsck` and `Get` hold whole content | `internal/store/scrub.go` | Injected corruption test; a memory test of the scrubber's `GetWriter` path uses the T1.2.7 trend check (owner decision of 2026-12-25 in PR #72, [stream memory](../spikes/stream-memory.md)): with the codec made first and GC pacing off (GC percent -1) and a collection forced every 4 MiB of content (issue #121), the peak heap growth of scrubbing rises by less than 16 MiB from a 100 MiB object to a 400 MiB object, the lower of two runs per size; the scrubber sets `objects.corrupt` and `packs.scrubbed_at_ms` as `store.Fsck` does (T1.1.8, issue #23), and a doctor test shows its result and time in the `rws doctor` integrity line |

### M1.6 - Security (≈ 0.5 week, mostly done inside M1.1)

| Id | Task | Output | Done when |
|---|---|---|---|
| T1.6.1 | Permission checks on store and socket; the files under `gitlinks/` are exempt and never `chmod`ed (P1-FR-81) | daemon | Tests |
| T1.6.2 | Encrypted event payloads | store | Test |
| T1.6.3 | Purge (CLI + extension) with confirmation tokens | daemon, CLI, ext | Tests |
| T1.6.4 | No-network test in an empty network namespace | CI | Green |
| T1.6.5 | Privacy page (`docs/user/privacy.md`) | doc | Reviewed |

### M1.7 - Extension UX (≈ 2 weeks)

| Id | Task | Output | Done when |
|---|---|---|---|
| T1.7.0 | Spike S5 (VS Code shell integration fidelity) and `@vscode/test-electron` harness (both deferred from Phase 0) | `docs/spikes/S5.md`, `extension/test/e2e/` | Report written; one e2e test runs in CI |
| T1.7.1 | Registration flow + secret prompt; the extension side of settings delivery (T1.2.15, issue #63): send every current Phase 1 `rewindspace.*` value with `settings.set` when a folder is registered, and the new value on every change. Lands after T1.2.15 | extension, `extension/src/settings.ts` | Integration tests; a settings test: registering sends every Phase 1 setting, and a changed setting is sent once with its new value |
| T1.7.2 | Timeline view (virtualized), action details, filters, level words for L0 to L3 | extension | Integration tests, including `· not copied` and `· checkpoint` rows; P1-NFR-11 |
| T1.7.3 | File History view, diff provider (`rewindspace:` scheme), binary and secret handling | extension | Tests |
| T1.7.4 | Restore preview with uncovered paths, conflict list, progress, undo restore, skipped-not-saved rows, Failed restore row with Resume and Undo restore | extension | Tests |
| T1.7.5 | Status bar (reason row picked by `cause`, `Paused at` from `paused_at`), Protection Report, Storage view | extension | Tests |
| T1.7.6 | Notifications (risky, degraded) | extension | Scenario tests |
| T1.7.7 | Walkthrough with restore demo | extension | Manual + test |
| T1.7.8 | Pause Protection and Resume Protection commands (active editor's folder, QuickPick in multi-root), Paused status bar state, messages when a checkpoint or restore command gets `workspace_paused` | extension | `extension/test/e2e/pause.test.ts` passes: single root, multi-root QuickPick, `Paused at {time}`, checkpoint and restore refused messages |

### M1.8 - Hardening and beta (≈ 2 weeks)

| Id | Task | Output | Done when |
|---|---|---|---|
| T1.8.0 | Benchmark harness: `bench/corpora.toml`, fetch script, result JSON, memory watchdog (deferred from Phase 0) | `bench/harness/` | Harness fetches C-SMALL and writes a result |
| T1.8.1 | Full scenario suite (section 8.2) automated | `tests/e2e/` | All pass |
| T1.8.2 | LazyFS power-loss suite; spike S6 first decides whether it runs in CI or only locally | `tests/fault/powerloss` | No invariant violation; includes the LazyFS variant of the T1.1.9 damaged open pack test (torn-write mode, so unsynced records leave a hole) |
| T1.8.3 | Benchmarks on REF-WSL for all P1-NFR | `bench/results/` + report | Targets met or revised with evidence |
| T1.8.4 | User guide, guarantees page, privacy page, limitations page; the limitations page lists these devcontainer setups as "not verified" until a recorded check in [devcontainer filesystems](../spikes/devcontainer-filesystems.md) says otherwise (issue #48): the two ext4 setups probed on Docker Desktop with WSL2 (bind mount, named volume) as real devcontainers, since only the type and inotify events were probed, a devcontainer on a native Linux Docker host, Docker Desktop on macOS (virtiofs or grpcfuse), rootless Docker or Podman, and the daemon itself running inside a container. Each check records the type seen inside the container, the result of registering, and whether edits made inside the container and on the host are captured. No page says that devcontainers are supported | `docs/user/` | Reviewed |
| T1.8.5 | Sigstore signing in `release.yml`; Marketplace + Open VSX listing (description, screenshots, demo GIF), issue templates | repo + listings | Published as pre-release |
| T1.8.6 | Dogfooding: owner uses it for 2 weeks on real projects with real agents; issues logged | issue list | No open data-loss bug |
| T1.8.7 | 5-10 external beta users, feedback form | feedback notes | Collected and triaged |
| T1.8.8 | Daemon log rotation (10 MiB x 5) and `rws service install` (systemd user unit), if dogfooding shows the need | `internal/daemon`, `cmd/rws` | Rotation unit test and `systemctl --user is-active` reports active on a systemd distro; or, if dogfooding shows no need, a note in this doc that the task was dropped |
| T1.8.9 | Filesystem evidence runs for the allow-list (spec 6.1 evidence rule, owner decision of 2026-12-25 on issue #48, issue #69): a script makes a loop image per type (ext4, btrfs, xfs), mounts it and runs the watcher fault tests (T1.2.3), the reconcile tests (T1.2.4), the scenarios that touch capture (section 8.2: S-01, S-04 to S-07, S-13, S-14, S-17 to S-20) and, where spike S6 decides it can run there, the power-loss suite (T1.8.2) with `TMPDIR` on it; it runs on the GitHub runner (passwordless sudo) and once on REF-WSL, and the power-loss suite runs only locally if S6 says so | `scripts/fs-evidence.sh`, `docs/spikes/filesystem-evidence.md`, spec 6.1 rows linking it | Every suite passes on each type and the results, kernel and tool versions are recorded; the owner approves; a type whose run fails is taken off spec 6.1 unless the owner decides otherwise; the same script also runs `TestRacyRuleOnThisKernel` (T1.2.7, spec section 8) once on a kernel before 6.13, for example a GitHub `ubuntu-24.04` runner, and records its counts, since REF-WSL and the CI runner both have multigrain timestamps |

## 8. Test plan

### 8.1 Automated layers

See [engineering standards](../03-engineering-standards.md#2-testing-strategy). Phase 1 owns invariants 1-6.

### 8.2 Scenario suite (end-to-end, automated)

| Id | Scenario | Expected |
|---|---|---|
| S-01 | Untracked `data/` (300 files) deleted by `rm -rf dist/ data/` in a VS Code terminal | Risky notification within 3 s; undo restores all 300 byte-exact |
| S-02 | Uncommitted edits to 12 tracked files, then `git reset --hard` | `git_op` action; undo restores the 12 edits |
| S-03 | `git checkout .` with 5 modified files | Same as S-02 |
| S-04 | `sed -i 's/foo/bar/g'` across 50 files from an external terminal (not VS Code) | `external_burst` action of 50 files; undo restores |
| S-05 | Rename a directory of 1k files, then delete it | Rename recorded without new objects; undo of delete restores under the new name |
| S-06 | Editor edits and terminal command touching different files at the same time | Correct action split |
| S-07 | Atomic-save editor (vim with `backupcopy=no`) saving 20 times | 20 versions, no spurious deletes |
| S-08 | 40 MiB file with default 32 MiB limit | Listed as over-size, L0 in report |
| S-09 | `.env` with secrets not opted in, then deleted | Timeline shows "not protected (secret file)" honestly |
| S-10 | Undo an action after the user changed one of its files again | That file is a conflict and skipped; others restored |
| S-11 | `SIGKILL` daemon at each restore failpoint | Resume yields the full intended state; no temp files left |
| S-12 | Store filesystem full (small tmpfs/loop device) during churn | Existing history intact; status Unprotected; recovery after space freed |
| S-13 | `max_user_watches` lowered below directory count | Degraded status; changes in unwatched dirs captured within 30 s; barrier catches them immediately |
| S-14 | Forced `IN_Q_OVERFLOW` (`max_queued_events` lowered) during a burst | Gap recorded; reconcile scan captures final states |
| S-15 | Register a folder under `/mnt/c` | Refused with explanation |
| S-16 | `rm -rf .git` | `.git` restored; `git log` and `git status` work |
| S-17 | 500 MiB binary edited in the middle 10 times | Store grows by ≈ changed chunks only |
| S-18 | `rm -rf` of a 10k-file tree, restore all | Meets P1-NFR-09 scaled |
| S-19 | Daemon down for 10 min while files change | Gap shown; reconcile versions labelled "changed while Rewindspace was not running" |
| S-20 | Clock moved back 1 h during churn | Ordering correct by sequence |

## 9. Deliverables (outputs)

- **Public beta** `rewindspace` extension (`linux-x64`, WSL2) on Marketplace (pre-release) and Open VSX.
- `rws` CLI with recovery commands.
- User docs: guide, guarantees, privacy, limitations.
- Benchmark report on REF-WSL (C-SMALL, C-MEDIUM, C-LARGE, C-CHURN, C-BINARY).
- Fault-injection and power-loss suite in CI/nightly.
- Engineering write-up: "How Rewindspace never references a non-durable byte" (blog post or `docs/writeups/`).

## 10. Exit criteria

- [ ] Every MUST requirement passes its acceptance test.
- [ ] Scenario suite S-01..S-20 automated and green.
- [ ] Invariants 1-6 hold under the full failpoint and power-loss suites.
- [ ] P1-NFR targets met on REF-WSL, or revised in this file with measured evidence and a reason.
- [ ] Two weeks of dogfooding with zero open data-loss or wrong-restore bugs.
- [ ] Docs published; listing live as pre-release.

## 11. Risks

| Risk | Mitigation |
|---|---|
| inotify limits on large repos make capture degraded by default | Doctor advice, unwatched-subtree scanning, prioritise by recent activity; later consider fanotify (needs privileges) |
| Reading files that tools are writing produces torn versions | Stat-before/after check, settle delay, `IN_CLOSE_WRITE` hint |
| SQLite write contention under churn | Single writer task, group commit, read-only connections for queries |
| Restore of many small files slow on WSL ext4 | Two-phase batches with `syncfs` instead of per-file `fsync` (spike S4: 30 times faster); no parallel writers needed |
| Users expect it to protect `node_modules` | Clear default-exclude list in onboarding and report |
| Secret Service missing on WSL | File fallback with warning; document `gnome-keyring` option |

## 12. Open questions (resolve during the phase)

- Exact default per-file size limit: 32 MiB vs 64 MiB (decide from C-BINARY results).
- Whether to include `dist/` and `build/` by default (decide from dogfooding data on store size).
- Whether editor-buffer (unsaved) content should be captured (probably not; VS Code hot exit covers it).
- Reconcile baseline after a restart and changes within one timestamp tick (T1.2.4, T1.2.5): [issue #54](https://github.com/henryng15/rewindspace/issues/54). The baseline rebuild is in T1.2.8 (issue #95).
