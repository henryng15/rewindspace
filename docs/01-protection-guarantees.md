# 01 - Protection Guarantees (Specification)

This document is the **contract** between Rewindspace and its users. Code, UI text, tests and marketing must match it. If behaviour has to change, change this file first (see `AGENTS.md`).

Keywords **MUST**, **SHOULD**, **MAY** follow RFC 2119.

Text marked **macOS** applies only on macOS, where it takes precedence over the Linux wording around it. It follows the [macOS plan](phases/phase-1-macos.md); the port is planned and not released (section 6.4).

## 1. Scope of protection

### 1.1 What is protected

A file is **in scope** when all of these hold:

- It is inside a **registered workspace root** on a **supported local filesystem** (section 6).
- It is not matched by an **exclude rule** (section 1.3).
- Its size is at or below the **per-file limit** (default 32 MiB, configurable up to 1 GiB).
- It is a regular file. Symlinks are recorded as links (target string), never followed.

Directories are not versioned on their own. Their existence is derived from the files in them. Empty directories are recorded only as part of a checkpoint manifest (Phase 1 SHOULD).

### 1.2 What is never protected

- Anything outside registered workspace roots, including `~/`.
- Network filesystems, FUSE mounts other than test harnesses, WSL paths under `/mnt/<drive>`, and every other filesystem type that is not on the allow-list of section 6.1 (section 6.3), including a folder inside a registered workspace that is the root of a mount of such a type (an unsupported subtree, section 6.3).
- State that is not a file: databases (except their files, if in scope), processes, environment variables, Git remotes, cloud resources.
- File metadata other than: size, mode bits (permissions, executable flag), modification time. Ownership, xattrs and ACLs are not restored.

**macOS** (owner decision of 2027-01-01 (in chat), G9 of the macOS plan): iCloud Drive and other cloud folders are refused (section 6.3). Files that are not downloaded are not protected, whatever folder they are in (section 6.3).

### 1.3 Default excludes

Regenerable directories are excluded by default because they are large and can be rebuilt. The list is conservative: a directory is excluded only when it is **positively identified**.

| Pattern | Excluded when |
|---|---|
| `node_modules/` | always |
| `.venv/`, `venv/`, `env/` | contains `pyvenv.cfg` |
| `__pycache__/`, `.pytest_cache/`, `.mypy_cache/`, `.ruff_cache/` | always |
| `target/` | a sibling `Cargo.toml` exists |
| `.next/`, `.turbo/`, `.nuxt/`, `.parcel-cache/`, `.gradle/` | always |
| `objects/**` of the workspace root `.git/` and of each submodule Git directory under it, except `objects/info/alternates` and `objects/info/packs`. A submodule Git directory is one that passes Git's own `is_git_directory` test: a directory that holds `HEAD`, `objects/` and `refs/`, at any depth under `.git/modules/` (`.git/modules/libs/foo/`, or nested as `.git/modules/a/modules/b/`) or under `.git/worktrees/<id>/modules/` (a submodule checked out inside a linked worktree), and never inside the `refs/`, `logs/` or `objects/` of another Git directory | handled by Git protection (section 1.5), not by the general store |

Not excluded by default: `dist/`, `build/`, `out/`, `data/`. They may contain hand-made content; the user can exclude them.

Inside the workspace root `.git/` (owner decisions of 2026-12-25 on issues #97 and #110):

- **Default directory rows:** the directory rows of this table do not apply anywhere in the root `.git/`, submodule Git directories included. A submodule checked out at `node_modules/foo` keeps its Git directory `.git/modules/node_modules/foo/` under Git protection.
- **Secret patterns** (section 1.4): they do not apply under the `refs/`, `logs/` and `objects/` of a Git directory (the root `.git/` or a submodule Git directory), nor under the `refs/` and `logs/` of the Git directory of a linked worktree, whether of the workspace repository (`.git/worktrees/<id>/`) or of a submodule (`<submodule Git directory>/worktrees/<id>/`, such as `.git/modules/<name>/worktrees/<id>/`), because Git chooses those names from branch and tag names and hashes. A branch named `release.key` keeps its ref versioned, and so does `.git/worktrees/<id>/refs/worktree/release.key`. A submodule checked out inside a linked worktree (`.git/worktrees/<id>/modules/<name>/`) is a submodule Git directory like any other, so this exception and Git protection of its `objects/` cover it. Everywhere else in `.git/` (`config`, `hooks/`, `info/` and any other file) they apply as in the rest of the workspace, so `.git/hooks/id_rsa` is a secret file.
- **`rewindspace.exclude` rules** apply as elsewhere, with one exception: a Git object file stays under Git protection whatever file pattern matches it (`*.pack` does not exclude `.git/objects/pack/x.pack`). Only a folder rule that matches a folder above it, such as `.git/objects/`, excludes it.
- The `.git/` of a nested repository outside the root `.git/` is not Git protection's and follows the normal rules.

### 1.4 Secret files

Files matching secret patterns (`.env`, `.env.*`, `*.pem`, `*.key`, `id_rsa*`, `id_ed25519*`, `*.p12`, `credentials*.json`, `.npmrc`, `.pypirc`) are **excluded until the user decides**, except under the `refs/`, `logs/` and `objects/` of a Git directory in the workspace root `.git/`, and under the `refs/` and `logs/` of the Git directory of a linked worktree of the workspace repository or of a submodule (section 1.3).

- On first registration, the extension MUST ask once: "Protect secret files? They are stored encrypted on this machine only."
- If the user does not answer, they stay excluded and the status shows "secret files not protected".
- If opted in, their diffs are **redacted by default** in the UI and they are never included in any export, trace or MCP response.

**macOS** (owner decision of 2027-01-01 (in chat), G8 of the macOS plan): secret file patterns ignore case.

### 1.5 Git directory protection (Phase 1 SHOULD)

Losing `.git/` loses history ([evidence](https://github.com/anthropics/claude-code/issues/107274)). Rewindspace protects it cheaply:

- Small mutable files (`HEAD`, `config`, `index`, `packed-refs`, `refs/**`, `logs/**`, and the small text files `objects/info/alternates` and `objects/info/packs`) are versioned like normal files.
- Immutable object files (every other file under `objects/`: `pack/*.pack`, `*.idx`, loose objects, the commit-graph files `objects/info/commit-graph` and `objects/info/commit-graphs/**`, and Git's temporary `tmp_*` and `incoming-*` files; the same under the `objects/` of each submodule Git directory of section 1.3) are protected by **hard links** into the store, which costs no space while the original exists. Git never modifies these files in place (it writes new files and renames), so a hard link is a safe snapshot. Versioning the commit-graph files instead would store a large full copy on every `git gc` or `git fetch`.
- After `git gc` or `git prune` deletes old objects, the hard links keep them alive, so they start to cost disk space. They count against the quota and are released when retention expires.
- Hard links work only when the store is on the same filesystem. If not, in Phase 1 the `.git/` objects are not protected (L0, status cause `git_objects_unprotected`). A "copy Git objects" opt-in that protects them by copy (disk cost shown) comes in Phase 2.
- Objects already there are linked at registration and daemon start, new ones as they appear; an object deleted before it is linked is not protected. An object whose link cannot be made (another filesystem, permissions, a full disk) is L0 while that lasts, with the same cause `git_objects_unprotected`; the link is tried again.
- With `rewindspace.protectGitDir` set to `false`, the whole `.git/` is out of scope: no versions of its mutable files and no hard links. Status and the protection report count it as excluded by the rule `rewindspace.protectGitDir`. `.git/` is still watched, so Git operations are still detected and labelled (`git_op`, Phase 1 section 5.6); only its content is not stored.

## 2. Protection levels

Every restorable version and every time range carries a level. The UI MUST show the level, never a generic "safe".

| Level | Name | Condition | Promise |
|---|---|---|---|
| **L3** | **Durable** | Version content and metadata committed to stable storage (section 3) | Restorable byte-for-byte, verified by hash |
| **L2** | **Barrier** | Applies to the moment just before an integrated action (Phase 2), when its barrier returned `barrier_ok = true` | The workspace state at that moment is fully L3 for every in-scope file the daemon knew about |
| **L1** | **Best-effort** | Changes from non-integrated sources (user terminal, other apps, unintegrated agents) | The latest version that the daemon captured before a deletion or overwrite is L3. Intermediate versions may be missed |
| **L0** | **Unprotected** | Out of scope, excluded, over size, budget exhausted, daemon not running, workspace paused, protection turned off (`rewindspace.enabled` false), unsupported filesystem | Nothing |

### 2.1 The loss window (L1)

For a non-integrated change, a version can be lost if the file changes again or is deleted before the daemon reads it. The **loss window** of a change is:

`window = settle_delay + queue_wait + read_time`

- `settle_delay` (default 150 ms): wait after the last event on a path before reading, to avoid reading half-written files.
- `queue_wait`: time waiting behind other work. Bounded by backpressure (section 5).
- `read_time`: time to read and hash the file, plus a retry after the settle delay when the read was racy (section 8).

**Target (met in the Phase 1 benchmark, p99 228 ms, `bench/results/T1.8.3-report.md`):** p99 time from last write to durable version ≤ 1 s at 100 file changes per second on the reference machine.

When a version is known to be missed (an event arrived but the content was gone or changed before reading), the daemon MUST record a **missed version** marker, and the UI MUST say so ("a newer change at 15:41:55 was not captured").

Several writes in place to a file that is still waiting for its read (its settle delay or the queue) are one change. The read captures the content after the last of them, and the earlier contents are neither versions nor missed markers, because the events of one write and of several look alike. A file deleted or renamed over while it waits is not such a write: its unread change gets a marker (owner decision of 2026-12-27, in chat, T1.2.24).

**macOS** (owner decision of 2027-01-01 (in chat), G2 and G3 of the macOS plan). These are weaker than on Linux:

- **A file that stays open** sends no event until it is closed. A write to it is found by the periodic scan or the next barrier, and until then the workspace stays **Protected**. The periodic scan runs every 30 s or 100 times the duration of the last scan, whichever is longer, and at most 5 minutes apart. Versions in between are lost without a marker. If the file is deleted before the write is found, what was written while it was open is lost too: an undo brings back the older content with no marker. **macOS:** when a second read of a young file (section 8) was still pending, the file gets a missed marker instead, and the undo of the delete does not restore it.
- **One delivery:** a file created and deleted, or a version replaced, within one delivery of events (usually 10 to 40 ms) gets no missed marker.

### 2.2 The barrier (L2)

A barrier is a synchronous call `checkpoint.barrier(workspace, timeout)`:

1. Drain every pending watcher notification already delivered by the OS, and re-read the mount table (section 6.3), so a mount made just before the barrier is seen.
2. Stat-scan every path marked dirty, every subtree that has no active watch (section 6.2) and every folder in scan mode (section 5, section 6.2).
3. Capture every changed in-scope file found in steps 1-2. Also wait for every pending young-file second read (section 8) whose file, at any time from its first read to the barrier, was in an unwatched subtree or in a folder in scan mode, or was affected by `IN_Q_OVERFLOW` (the overflow gap of section 6.2 was open), because no event may end its write there. No other second read makes the barrier wait (owner decisions of 2026-12-25, issue #92 and PR #113).
4. Make all of it durable (section 3).
5. Return a checkpoint id with `barrier_ok = true` only if steps 1-4 completed for every path they cover. Otherwise return it with `barrier_ok = false` and `gaps`, one entry `{path, reason}` per folder or file that is not covered:
   - `timeout`: the timeout ended before steps 1-4 completed, or a step can no longer complete and no reason below says why: a write to the store failed, or a change made before step 1 was deleted or replaced before it was read, or may have been, because during the barrier a folder above its file was swapped or made again, or `IN_Q_OVERFLOW` dropped events that could have said so (no `path`: it covers the whole workspace). A deletion or replacement made while step 1 drains the events cannot be told apart from one made before the call and is not reported. When a file is moved onto a path from outside the workspace or from a folder the daemon does not watch (an excluded folder, or an in-scope one left without a watch), right after another file was moved or renamed onto that same path (also a rename inside the workspace), and before the daemon reads that first event, Linux inotify can merge the two events into one: the content that was at the path before the second move can then be lost with no event, so it gets no missed marker (section 2.1) and no gap. Every other lost change that the daemon can detect still gets its own missed marker (owner decision of 2026-12-26, in chat). A change with no event (an unwatched folder, scan mode, an overflow) counts from when a scan or read finds it; one deleted or replaced before that is not reported, nor is one deleted and made again with the same inode number, which looks like a write in place. A file written over in place is not replaced: the barrier stores it as it is at some moment after the call.
   - `permission_denied`: an in-scope folder or file cannot be read (`EACCES` or `EPERM`, or on macOS not downloaded, section 6.3), found by this barrier, by the last scan of that folder or by the last content read of that file. A file whose content read failed this way stays pending, never `clean`, until a read of it succeeds or it is deleted or leaves scope; step 3 of every barrier reads it again. This holds for as long as the folder or file stays in scope and unreadable: it is never silently skipped.
   - `unsupported_filesystem`: an in-scope folder is an unsupported subtree (section 6.3): the root of a mount whose type is not on the allow-list. The watcher and scans never enter it, so nothing under it is covered. The entry also carries `fs_type`, the type of that mount.
   - `scan_failed`: the step 2 scan of a folder in scan mode or of an unwatched subtree failed or did not complete, for any other reason.
   - `young`: a second read that step 3 waits for was still pending when the timeout ended. The entry names the file's path and comes alone: that wait gives no `timeout` entry.

   Paths in `gaps` are relative to the workspace root. The barrier's own scans and reads are taken ahead of queued work and are not held back by the backpressure bounds (section 5); only the timeout limits them (provisional decision of 2026-12-25; the owner can override it).

A folder that the user excludes by a rule (`rewindspace.exclude`, P1-FR-03, or `protectGitDir = false` for `.git/` content, section 1.5) is out of scope: the barrier judges the rest of the workspace, the status counts such folders as excluded and not protected, and the Protection Report Coverage section lists them (section 7). Excluding an unreadable folder is how the user accepts that it is not protected.

**What a barrier guarantees:** every in-scope change that happened before step 1 started, and that is visible to a stat scan of the dirty set, unwatched subtrees and folders in scan mode, is L3 when the call returns with `barrier_ok = true`. It does **not** guarantee changes to a file that was written without any OS notification and without being in the dirty set, an unwatched subtree or a folder in scan mode. On supported filesystems with healthy watches, this does not happen.

**Failure policy** (timeout default 5 s, configurable). It applies to every `barrier_ok = false`, whatever its reason; the setting keeps its name `rewindspace.barrier.onTimeout`:

- `proceed` (default): the integrated action continues; the checkpoint is stored with `barrier_ok = false` and its `gaps`, and the Timeline shows a gap row that names each path and reason.
- `block`: the hook asks the agent to stop the tool call, with a reason.

**Target:** barrier p95 ≤ 150 ms, p99 ≤ 1 s on an idle-to-moderately-busy workspace of 100k files.

**macOS barrier** (owner decision of 2027-01-01 (in chat), G2, G3 and G4 of the macOS plan). Steps 1 to 3 differ; steps 4 and 5 and the failure policy are the same.

- Step 1 does not rely on the notifications already delivered: the barrier creates a sync file in a private folder outside the workspace, on the same event stream as the workspace, and waits for the event of that file. No event of the sync file before the timeout ends is a `timeout` gap.
- Step 2 scans the whole workspace, on every barrier. This is slower than on Linux and more complete.
- Step 3 waits for every pending young-file second read (section 8), because every path counts as exposed on macOS: a file that stays open sends no event. A read that lies entirely inside one long write call can still store mixed old and new bytes, and a barrier can return `barrier_ok = true` with that version, as on Linux (section 8): APFS moves `ctime` and `mtime` only near the end of the call ([S8](spikes/S8.md#timestamps-during-a-long-write)). Once they move, the next close event, scan or barrier reads the file again and stores the final content, keeping the mixed version in history (owner decision of 2027-01-01 (in chat), G2 of the [macOS plan](phases/phase-1-macos.md)). In S8 no read that started after a stat showed the new stamps found old data; the `F_NOCACHE` case on a case-sensitive volume was not covered.
- A drop flag of the event stream is an overflow (section 6.2): what this section says about `IN_Q_OVERFLOW` applies to it.
- **What it guarantees:** every in-scope change that happened before step 1 started, and that is visible to a stat scan of the workspace, is L3 when the call returns with `barrier_ok = true`. It does **not** cover a write that moved no timestamp (section 8), nor content that was already gone without the daemon being able to tell: written to a file held open and deleted before it was found, or created and deleted, or replaced, within one delivery of events (section 2.1). A barrier can return `barrier_ok = true` after such a loss.
- **Target**, in place of the one above: p95 at most 1 s with 100,000 files. It is our own target for now, not measured for a barrier yet (T1.11.3 confirms or revises it).

## 3. Durability definition

A version is **durable (L3)** only when all of these completed, in this order:

1. The object bytes (compressed, encrypted) were appended to a pack file and the pack file was `fsync`ed.
2. If a new pack file was created, its directory was `fsync`ed.
3. The metadata transaction that references the object (version row, object index row) committed in SQLite with `journal_mode=WAL` and `synchronous=FULL`.

A version that passed step 1 but not step 3 is invisible and is reclaimed by GC. A metadata row MUST never reference bytes that are not durable.

**macOS** (owner decision of 2027-01-01 (in chat), G1 of the macOS plan): plain `fsync` there reaches only the cache of the drive ([S8](spikes/S8.md)), so every `fsync` of a file or a directory that this section and section 4 require is `F_FULLFSYNC`, and SQLite also runs with `fullfsync` and `checkpoint_fullfsync`. This rests on Apple's description of `F_FULLFSYNC`: no power-loss run covers it, and whether the call reports a writeback error is not verified.

**Verification:**

- The object id is a **keyed BLAKE3 hash of the plaintext**, computed while reading the source file.
- On write, the encrypted record carries an AEAD tag, so corruption is detected on read.
- A background **scrubber** re-reads packs on a schedule (default: every pack within 7 days) and marks corrupt objects. Corrupt objects are reported in status and excluded from restore offers. The scrubber runs for each workspace whose capture runs, paused or not. Kept history (a workspace unregistered with its history kept) has no capture, so it is not scrubbed until the workspace is registered again (owner decision of 2026-12-27 (in chat): "ok cả 3 đều chấp nhận"); `rws fsck` checks it. A registered workspace whose capture failed to start is in the same position until its capture starts (provisional orchestrator decision of 2026-12-27, the owner can override it). The 7 days are counted on the wall clock: a clock set back by less than the time since a pack's last check delays its next check by the size of the step.

## 4. Restore guarantees

### 4.1 Single file

Restoring file `F` to version `V`:

- Write the content to a temporary file in the same directory, `fsync` it, `rename` it over `F` (atomic replace on POSIX), then `fsync` the directory so the rename is durable.
- If `V` is a tombstone, `F` is deleted (`unlink`), then the directory is `fsync`ed.
- Mode bits and mtime are restored.
- A restore with a single target path writes this way instead of with the `syncfs` batches of section 4.3, but is otherwise handled like a batch of one: the conflict rule (section 4.2), the pre-restore checkpoint and the journal of section 4.3, and a temporary file with the same naming, removed on daemon start. After a crash, `F` holds either its old or its new content, never a partial file, and no temporary file survives the next daemon start.

### 4.2 Conflict rule

A restore **plan** records, for each target path, the **expected current state** (content hash or "absent") at plan time. When applying:

- The check runs for each path right before it is replaced or deleted (`lstat`, then the content hash), not only when the restore starts. It compares the current state with the state the pre-restore checkpoint captured for that path (section 4.3 step 1) and, unless the policy is `overwrite`, with the expected state. A path the checkpoint did not cover is compared with the expected state only.
- A path that already holds the restore's target state (its target content, or absent when the restore deletes it), for example because it was renamed or unlinked before a crash, is **done**: it is not reported as a conflict, and its mode bits and mtime are set again, unless the pre-restore checkpoint should have covered the path and could not (section 4.3 step 1): then they are left as they are, because the current ones have no copy. After a crash a done path is not written again, unless its batch or an earlier one has a pending redo (section 4.3 step 3). After a `syncfs` error it is rewritten from the store anyway (section 4.3 step 3), because after a writeback error the page cache can show content that never reached the disk. This is what makes resume idempotent.
- If every comparison matches, apply.
- If not, that path is a **conflict**. Default policy: skip the path and report it. Other policies: `ask`, `overwrite` (only with explicit user confirmation per restore). A mismatch with the checkpoint state is always skipped and reported, whatever the policy, because that content has no copy.

**Rewindspace MUST never overwrite a change that is newer than the plan expected without explicit confirmation.**

### 4.3 Multi-file restores

POSIX has no atomic multi-file replace, so multi-file restores are **journaled**:

1. **Pre-restore checkpoint:** capture the current state of every target path (a restore is itself undoable). A target path whose current content cannot be captured (for example over the per-file limit, a secret file not opted in, quota reached, store disk full) is **not covered**: the restore cannot undo the change to that path. The plan MUST list every uncovered path with its reason, and the preview MUST show them before the user confirms. The checkpoint is taken when the apply starts; a path the plan showed as covered that cannot be captured then (for example quota reached, store disk full, file unstable) is **skipped, not overwritten**, and reported with its reason. A conflict is overwritten (section 4.2, `overwrite`) only after its current content was captured; otherwise it is skipped the same way. No path the plan showed as covered is ever changed without a pre-restore copy. (Provisional decision of 2026-12-24; the owner can override it.)
2. Write a restore journal record `planned` with the full plan.
3. Mark `applying` (steps 2 and 3 may be one write that creates the record as `applying` with the full plan, since no file changes between them), then apply files in a deterministic order, in batches (spike S4): write the temporary file of every item in the batch, `syncfs`, rename each over its target (or delete it for an absent target), `syncfs` again, then record the batch as done. Content is durable before any rename, so a crash leaves each target either in its state before the restore or fully restored, never partly written. On platforms without `syncfs`, each temporary file and each touched directory is `fsync`ed instead. A `syncfs` error fails the batch and is recorded in the journal; every later resume of that batch rewrites from the store every item that is done or passes the conflict check, until the batch is recorded as done, so a crash during that redo does not skip it.
4. After the last batch, mark `committed`.
5. On daemon start, any restore in `applying` state (interrupted by a crash) MUST be either **resumed** (default, idempotent per file because of the conflict rule) or **rolled back** to the pre-restore checkpoint if resume fails. At daemon start this step wins over step 6: a resume that hits an error is rolled back, and the restore is marked `failed` only if the rollback fails too.
6. A restore that stopped on an error is marked `failed` and shown as partial. It is not resumed on daemon start: it stays partial until the user resumes it or undoes it. Undo reverts every target whose current content equals the restore's target content to its pre-restore copy, including items renamed inside the failed batch (the conflict rule skips anything changed since), and closes the failed restore as `rolled_back`. If that undo is itself rolled back, or fails and is then undone, the failed restore is reopened as `failed`, so its partial result stays visible. (Owner decision of 2026-12-26, in chat.)

A target path inside an unsupported subtree (section 6.3) is never written: the plan lists it as not restorable, and only a restore to a copy elsewhere is offered for it.

**macOS** (owner decision of 2027-01-01 (in chat), G7 of the macOS plan): a restore skips and reports targets whose names differ only by case or Unicode form, so it never writes two targets that macOS treats as one file. The reason is `name_collision` (owner decision of 2027-01-02 (in chat)). It covers two targets of one restore, and a target whose file, or a folder above it, is stored on disk under another case or form. The plan lists them as not restorable, and apply checks again. So the undo of a rename that changes only the case or the form leaves the file under its new name. This is weaker than on Linux. Names are stored as on disk and looked up by exact name, so a rename from `a.txt` to `A.txt` leaves a tombstone. macOS has no `syncfs`, so step 3 syncs each temporary file and each touched directory, with `F_FULLFSYNC` (section 3). The redo rule of step 3 needs a sync that reports writeback errors, and whether `F_FULLFSYNC` does is not verified.

The restore's writes are captured as versions like any change, so the newest version of each path matches the disk (sections 2.1, 2.2 and 4.2). The Timeline shows them as the restore's one `restore` action, with its pre-restore copies, never as another source's change, and the restore's temporary files are not captured while the restore runs and until the capture has caught up after it, or for at most a minute. Known limits: a write by another writer of exactly the content the restore wrote at that path, before the capture has caught up with the end of the restore, counts as the restore's; the writes of a committed restore that the capture had not read before a crash show up at the next start as another source's change; the capture waits at most a minute to catch up after a restore ends, so a write of the restore it has not read by then shows up as another source's change; and a temporary file of the restore is captured as a file when one is left: one of the resume or rollback that daemon start runs, one in a folder moved during the apply, or one found after the capture has caught up, such as one the apply could not remove. (Owner decision of 2026-12-27, in chat.)

## 5. Resource guarantees

- **Disk quota** (default 5 GiB or 10% of free space at registration, whichever is smaller): when reached, GC runs first. If still over, new captures of the largest files stop first, the level of affected files drops to L0, and the status MUST say so. Owner decision of 2026-12-26: while the store is over its quota, new content of 1 MiB or more is not captured, and from 110% of the quota no new content is; deletions, renames and missed-version markers are still recorded. When the refusal eases (from 110% back under it) or ends (back under the quota), a reconcile scan of the workspace captures the current content of the files whose changes were not captured. A change that was not captured is recorded as missed when the daemon stops or its file is deleted first. Every barrier returns `barrier_ok = false` while such a change is not captured.
- **GC never deletes** the latest durable version of a path that still exists, or the last durable version before a deletion that is younger than the retention period (default 7 days). GC does not trust a wall clock that looks wrong (owner decision of 2026-12-26). It never compares with a time later than the trusted one: the wall clock at the last check where it agreed within a minute with the time elapsed on a clock that counts suspend, plus the time elapsed on that clock since. So a clock stepped forward, by any amount, removes nothing that is younger by the trusted time, and a suspend is no step. GC does not run while a version was captured more than a minute after the current time, so a clock set back keeps GC off until the clock passes the newest capture time again. A clock change made while the daemon did not run is not detected.
- **CPU and IO budgets:** initial ingest runs at low priority (`nice 10`, `ioprio idle` on Linux); initial ingest, compaction and the scrubber are rate-limited (default 50 MiB/s read). Compaction and the scrubber stay rate-limited but run at normal priority, and so do the parts of an ingest read that hold the store lock (the pack append, the pack sync and the commit, the group commit), because capture writes wait for that lock, so a starved low-priority thread would stall capture (owner decision of 2026-12-26 (in chat), T1.5.4). The ingest rate limit is lifted only for a workspace that a barrier is waiting on or that is stopping: while its barrier or its stop's drain runs, no ingest read of that workspace is paced, including reads that start during it, and reads already running keep their low priority. The ingest of every other workspace stays paced. Steady-state capture is not rate-limited, but is bounded by backpressure: when the queue exceeds its limit, the daemon switches the affected subtrees to scan mode and records a gap.
- **Memory:** the daemon MUST respect an RSS ceiling of 256 MiB. In Phase 1 the ceiling is fixed; a setting for it comes in a later task (T2.11.1; owner decision of 2026-12-26 (in chat)). Target idle RSS for a 100k-file workspace: ≤ 150 MiB.

**macOS** (owner decision of 2027-01-01 (in chat), G11 of the macOS plan): background thread priority replaces `nice` and `ionice`.

## 6. Platform support

### 6.1 Supported at Phase 1 beta

This table is the **allow-list**: registration accepts a workspace only when its root is on one of these filesystem types (owner decision of 2026-12-25, [issue #48](https://github.com/henryng15/rewindspace/issues/48)). Every other type is refused (section 6.3). There is no setting that accepts another type in Phase 1.

| Filesystem | Platform | Watcher | Evidence | Notes |
|---|---|---|---|---|
| ext4 | Linux x86_64, kernel ≥ 5.10; WSL2 (Linux side), ext4 in the WSL virtual disk | inotify | [Evidence run](spikes/filesystem-evidence.md) (T1.8.9): every suite passes on REF-WSL, and every suite but power loss (not run there) on the GitHub runner (2026-12-31); approved by the owner on 2026-12-31 (in chat). Observations, not evidence runs: [S1](spikes/S1.md), every change on WSL ext4 reaches inotify, from WSL and from Windows through `\\wsl.localhost\...`; [devcontainer filesystems](spikes/devcontainer-filesystems.md), a bind mount of a WSL ext4 folder and a named volume both show ext4, and every change reaches inotify | Primary target. On WSL2 the workspace must be on the Linux filesystem |
| btrfs | Linux x86_64, kernel ≥ 5.10 | inotify | [Evidence run](spikes/filesystem-evidence.md) (T1.8.9): every suite passes on REF-WSL, and every suite but power loss (not run there) on the GitHub runner (2026-12-31); approved by the owner on 2026-12-31 (in chat); kept on the list by the owner decision of issue #48 | |
| xfs | Linux x86_64, kernel ≥ 5.10 | inotify | [Evidence run](spikes/filesystem-evidence.md) (T1.8.9): every suite passes on REF-WSL, and every suite but power loss (not run there) on the GitHub runner (2026-12-31); approved by the owner on 2026-12-31 (in chat); kept on the list by the owner decision of issue #48 | |
| APFS (**macOS**, pending) | macOS 15 or later, Apple silicon (`darwin-arm64`). No darwin build is released | FSEvents | **Pending:** evidence run not done (T1.11.2 of the [macOS plan](phases/phase-1-macos.md)). Observations, not evidence runs: [S7](spikes/S7.md), [S8](spikes/S8.md), on virtual machines | See **macOS** below |

**Evidence rule:** a filesystem type joins this table only with recorded evidence in `docs/spikes/` and the owner's approval. ext4, btrfs and xfs are on the table by the owner decision of issue #48, before their evidence; their evidence run is T1.8.9, before the beta, approved by the owner on 2026-12-31 (in chat) for all three, and a type whose run fails leaves the table unless the owner decides otherwise. Every type added later needs its evidence first. Evidence is a recorded run on that type of the watcher fault tests (T1.2.3), the reconcile tests (T1.2.4), the scenario subset that touches capture (Phase 1 section 8.2) and, where it applies, the power-loss suite (T1.8.2). The row of the type links its evidence. Candidates for later: overlay as a container root, zfs, f2fs, bcachefs.

**macOS** (owner decision of 2027-01-01 (in chat), G1 of the macOS plan): APFS joins the allow-list as **pending** until its evidence run (T1.11.2) is approved by the owner. That evidence has no power-loss run, because LazyFS is Linux only, so it is weaker than for the Linux types. Only darwin builds accept APFS; until the approval, none is released. Durability on APFS rests on Apple's description of `F_FULLFSYNC` (section 3); whether that call reports a writeback error is not verified.

**Containers:** inside a container, registration checks the type that the container sees for the workspace, as anywhere else. No devcontainer setup is claimed as supported. What was observed, and what is not verified, is in [devcontainer filesystems](spikes/devcontainer-filesystems.md).

### 6.2 Watch limits

inotify needs one watch per directory. If `inotify_add_watch` fails with `ENOSPC` (limit `fs.inotify.max_user_watches` reached):

- The subtree is marked **unwatched** and protected by periodic stat scans (default every 30 s), at L1 with a larger loss window.
- The status shows "Degraded: N directories without live watch" with the command to raise the limit.
- Barriers always scan unwatched subtrees (section 2.2).

If the kernel reports `IN_Q_OVERFLOW`, events were lost: the daemon MUST run a full reconcile scan of the workspace and record a gap for the overflow period. A scan that fails, or cannot read a directory, MUST be retried, and the gap stays open (as scan mode, section 5) until a scan of that folder succeeds.

**macOS** (owner decision of 2027-01-01 (in chat), G5 of the macOS plan): there is no watch limit, so no subtree is unwatched for that reason. Events can be dropped: a drop flag on any path of the stream is an overflow, handled as `IN_Q_OVERFLOW` above (a gap and a full reconcile scan). Bursts of about 10,000 files or more can cause such a gap and scan; 100 new files a second for 30 s lost nothing ([S7](spikes/S7.md), on virtual machines).

### 6.3 Unsupported, detected and refused

Registration MUST refuse a workspace whose root is on any filesystem type that is not in section 6.1, and the refusal MUST state the reason: the copy of the class in [EXPERIENCE](design/EXPERIENCE.md#unsupported-filesystems). `rws doctor` flags the same types with the same copy.

- WSL paths under `/mnt/c` and other drvfs mounts: inotify delivers no events there at all, neither for changes made from Windows nor for changes made from WSL, although adding the watch succeeds (spike S1, WSL 3.0.5, kernel 6.18). The reason says that WSL does not report changes on Windows drives.
- NFS, SMB, SSHFS and other network filesystems: changes made on another machine produce no event here. The reason names the kind of filesystem.
- FUSE mounts: a FUSE filesystem does not report every change. The reason says so.
- Every other type is **untested**, for example tmpfs, overlay, zfs, vfat, exfat, 9p over virtio, virtiofs, lxfs, or a type Rewindspace does not know. There is no recorded evidence that every change there reaches the watcher, and some of them can hide another machine or a Windows drive, which the type alone does not tell. The reason names the type and says that Rewindspace has not been tested on it.

**Unsupported subtrees** (owner decision of 2026-12-25, issue #48): registration checks the root, and the daemon also checks every mount point inside a registered workspace, read from `/proc/self/mountinfo` when the workspace is registered or the daemon starts and again on every change of the mount table (the daemon polls that file for changes). A mount point whose type is not on the allow-list is an **unsupported subtree**:

- The watcher and every scan stop at it and never enter it. Nothing under it is captured, so it is L0.
- The status is Degraded with cause `unsupported_subtree`, which names such folders with their type, at most 3 and then a count of the others (section 7).
- Every barrier returns `barrier_ok = false` with an `unsupported_filesystem` gap for it (section 2.2), unless the user excludes the folder by a rule; then it is listed as excluded and not protected.
- A mount point whose type is on the allow-list is watched and captured like any other folder, unless it is inside an unsupported subtree: nothing under an unsupported subtree is entered, whatever its type.
- Versions captured under a folder before a mount hides it are kept, whatever the type of the mount, on the allow-list or not. (Owner decision of 2026-12-26, in chat.) The hidden paths get no tombstone and no missed marker, because they were not deleted; under an unsupported subtree they are shown as not protected while the mount is there. The files of a mount whose type is on the allow-list are captured as usual. When the daemon cannot tell a mount from one it saw before (an xfs device renamed, or its record of the mounts seen lost), it counts the mount as new, so the paths it may hide get no tombstone; that hidden state ends once a scan of the whole mount point finds every stored path below it that the mount could hide, and deletes there get tombstones again (T1.2.21). When the mount goes away, a reconcile scan of the folder records what changed, as the reconcile after a daemon restart does.
- A restore never writes into an unsupported subtree: `restore.plan` lists each target path there under `not_restorable` with reason `unsupported_filesystem`, and it can be restored to a copy elsewhere (P1-FR-64 in the [Phase 1 plan](phases/phase-1-workspace-protection.md)).
- If the workspace root itself becomes a mount of a refused type after registration, the workspace is Unprotected with cause `unsupported_fs`, as a refused registration would be, until the mount goes away. If a change of the mount table leaves the root out of reach (a mount above it goes away), the workspace is Unprotected until the root is back; capture then starts again.

**macOS** (owner decision of 2027-01-01 (in chat), G9 of the macOS plan): registration MUST also refuse iCloud Drive and other cloud folders, although they can be on APFS. The cloud folders are `~/Library/Mobile Documents` (iCloud Drive) and `~/Library/CloudStorage` (File Provider extensions such as Dropbox or OneDrive), and every folder in them; the refusal is `unsupported_filesystem` with the cloud copy of [EXPERIENCE](design/EXPERIENCE.md#unsupported-filesystems). A cloud folder inside a registered root, for example when the root is the home folder, is not entered (owner decision of 2027-01-02, in chat): nothing under it is captured, and it is treated as an unsupported subtree of the type `cloud folder`, so once it exists the status is Degraded with cause `unsupported_subtree`, every barrier returns `barrier_ok = false` with an `unsupported_filesystem` gap for it unless a rule excludes it, and a restore never writes there. Only the cloud folders of the user who runs the daemon are known. Not covered: iCloud sync of Desktop and Documents, which stay at their usual paths, is not detected. These two locations are the ones Apple documents; no runner has a cloud account, so they are not verified. Files there that are not downloaded follow the next paragraph. The mount table is read with `getfsstat`, not from `/proc/self/mountinfo`.

**macOS, files that are not downloaded** (owner decision of 2027-01-02 (in chat), T1.10.7). A file that a cloud service has not downloaded can be in any folder, for example on iCloud Desktop and Documents with "Optimize Mac Storage". The daemon MUST NOT download it by reading it, and MUST report it as not protected:

- A file with the `SF_DATALESS` flag is never opened. A folder with it is never listed by capture, by the check that the daemon may read a root, or by the registration estimate; the other walks of the daemon rely on the policy below alone. A workspace root with the flag is treated as a folder the daemon may not read (section 7, `folder_access_denied`).
- At start the daemon turns materialization off for its process (`setiopolicy_np`, `IOPOL_TYPE_VFS_MATERIALIZE_DATALESS_FILES`), so that a read that still reaches such a file fails instead of downloading it. The failure is reported in the same way.
- They are reported as a file or folder that cannot be read (section 2.2): a barrier returns `permission_denied` for it, a file stays pending and is listed in the status as `read_denied`, and a restore does not write over it. Versions captured while it was downloaded are kept.

None of this is verified on a Mac with a cloud account (the runners have none): the flag, the policy and the error of a refused read (`EDEADLK` in the xnu sources) are checked on a real Mac in T1.11.4.

### 6.4 Later

- macOS (APFS, FSEvents) is a planned port ([macOS plan](phases/phase-1-macos.md), [ADR 0007](adr/0007-macos-port.md)). Text marked **macOS** in this document says what it promises. No darwin build is released.
- Windows native (NTFS and ReFS Dev Drive, ReadDirectoryChangesW). ReFS block cloning is an optimization for Phase 4 drafts, not a requirement.

## 7. Honest status

The extension MUST show one of these states, computed by the daemon:

| State | Meaning |
|---|---|
| **Protected** | Daemon running, watches healthy, capture not running behind (below), budget OK |
| **Catching up** | Initial ingest or reconcile scan in progress, including the walk that links the Git objects there (section 1.5); shows progress and what is already protected |
| **Degraded** | Unwatched subtrees, unsupported subtrees (section 6.3), queue backpressure or a scan that failed or could not read a folder, capture running behind (below), budget near limit (store at or above 90% of the disk quota), or stored copies failed verification (found by the scrubber, `rws fsck` or when the store opens) |
| **Paused** | User paused protection (see below) |
| **Unprotected** | Daemon down, unsupported filesystem, budget exhausted, a write to the store failed (section 8), the folder was unregistered with its history kept (cause `unregistered`), or protection is turned off for it (cause `disabled`, below) |

**macOS** (owner decision of 2027-01-01 (in chat), G10 of the macOS plan): a new cause, `folder_access_denied`, for a folder that macOS does not let the daemon read (its folder permissions, TCC). A denied folder is never shown as protected: registration lists the root first, with a time limit, and a later denial makes the workspace **Unprotected** with this cause. An update of Rewindspace may lose the folder permission. The permission prompts are not verified on a real Mac yet (T1.11.4).

**Capture running behind** (`capture_slow`, owner decision of 2026-12-25, issue #106) is a live warning over the last 60 s. A sample is the time from the last event a durable read covers to its commit, or, for a file with a change not yet durable, its age since the first event no durable version covers. The state is Degraded exactly while the p99 of the samples is over 1 s and at least 3 samples are over 1 s, or one such file has waited over 10 s (the 3 and the 10 s are provisional). It does not replace, and is not evidence for, the target of section 2.1 or P1-NFR-03, which the benchmark measures from the last write.

The status counts the folders that the user excluded by a rule as excluded and not protected, without changing the state, and the Protection Report lists them (section 2.2).

Every period that was not **Protected** is stored as a **gap** with start, end and reason, and gaps are shown on the Timeline.

**Pause** (provisional decision of 2026-12-24; the owner can override it):

- A pause applies to one workspace and survives a daemon restart.
- While paused, no content is read or stored, so every change is L0. The watcher keeps running, so risky actions are still detected and notified, with the explicit note that changes made after the pause were not saved. The notification counts the affected files that have a copy from before the pause (a durable version with content, not a tombstone or missed marker) and claims nothing more: it never says that copy is the latest content, because the daemon does not track what changed while paused (section 9). Undoing an action taken while paused restores those pre-pause copies, and its restore preview and its Timeline row say so: Rewindspace did not save changes made while paused. A file that exists when the restore applies is saved by the pre-restore checkpoint first, unless it is not covered (section 4.3 step 1), so Undo restore can bring it back. (Owner decision of 2026-12-24, issue #24, replacing an earlier per-file tracking design.)
- `checkpoint.create` and `checkpoint.barrier` fail with error `workspace_paused` instead of returning a checkpoint that protects nothing. `restore.plan`, `restore.apply` and `restore.undo` fail the same way, because while paused the daemon reads no workspace content, so it can neither take the pre-restore checkpoint nor check conflicts. A `to_copy` restore needs neither, but is refused too so that the rule has one form: the user resumes first, which the risky-action button does in one step.
- A pause is refused (error `restore_applying`) while a restore of the workspace is `applying`, and allowed while one is `failed`.
- On resume, a reconcile scan runs (Catching up) before the state can return to Protected.

**Turned off** (`rewindspace.enabled` false; owner decision of 2026-12-27, T1.2.23):

- It applies to one workspace and survives a daemon restart. No content is read or stored, so every change is L0, and unlike a pause nothing is recorded: no action, no risky-action notification.
- The state is Unprotected with the cause `disabled`, and the time it lasts is a gap with reason `disabled`.
- `checkpoint.create`, `checkpoint.barrier`, `restore.plan`, `restore.apply` and `restore.undo` fail with `workspace_paused`, as while paused.
- When it is set back to `true`, a reconcile scan runs (Catching up) before the state can return to Protected, and the gap ends.

## 8. Failure model

| Failure | Expected behaviour |
|---|---|
| Daemon killed (`SIGKILL`) | On restart: open SQLite (WAL recovery), keep unreferenced pack bytes for compaction (recovery cuts only a torn tail at the end of the open pack; an open pack with a hole in the middle, or with a record that fails authentication when the store reopens it (issue #88), is never cut: it is kept read-only and a new one is started), reconcile-scan workspaces, resume or roll back in-flight restores, record a gap for the downtime |
| VS Code crash or reload | Daemon keeps running; extension reconnects |
| Power loss | Same as daemon kill. Only L3 versions survive. No metadata row references non-durable bytes (verified for file data with the LazyFS power-loss suite, T1.8.2; LazyFS does not lose name operations or directory fsyncs, so step 2 of section 3 is verified by the failpoint suite, T1.1.9, see [spike S6](spikes/S6.md#what-lazyfs-does-not-model)) |
| Disk full (`ENOSPC`) on store | Stop new captures, keep existing data intact, status Unprotected for new changes, notify |
| Any other failed write to the store (`EIO`, `EDQUOT`, `EROFS`, a database error) | Status Unprotected with a gap while a file whose content failed to be written is not stored, deleted, moved or out of scope; the write is retried. A failed tombstone or missed-version marker is not retried: it lasts until a write succeeds. A file that changes while it is read is not a failed write |
| Disk full on workspace during restore | Restore stops at the failing batch, journal marks it `failed`, user is told; the user resumes it when space is available or undoes it (section 4.3 step 6) |
| Watcher overflow / limit | Section 6.2 |
| File changes while being read (torn read) | Detect via size/mtime/ctime/inode check before and after read, and the racy timestamp rule below; retry with backoff (3 tries, a racy read counts as a try); if still changing, mark `unstable` and capture again when it settles |
| Clock jumps | Ordering uses a per-workspace monotonic sequence number; wall-clock time is display-only |
| Corrupt object | AEAD failure on read: mark corrupt, exclude from restore, report |
| Store directory deleted | Detected on next access; status Unprotected; history is gone and the UI says so |
| Workspace renamed or moved | Workspace identity is by root path plus a workspace id, both recorded in the workspace's metadata database under the store, never inside the workspace (architecture section 4); a moved root is re-registered and can be linked to the old history by user action; a new folder created at a registered root's path is that same workspace |

**Racy timestamps** (owner decision of 2026-12-25 in PR #72, issue #54). Before Linux 6.13 a file's ctime is taken from a coarse clock that advances once per tick (`CLOCK_REALTIME_COARSE`, 4 ms on REF-WSL). Two writes of the same size in one tick then leave size, mtime and ctime equal, so a stat comparison alone cannot see the second one, during a read or after it. Since 6.13, multigrain timestamps give a change after a stat a newer ctime, so the stat comparison sees it; REF-WSL (6.18) never showed equal stats after a second write in 2000 tries. The reader adds Git's racy-clean rule:

- **Rule:** the reader samples the coarse clock just before it takes the stat that the read is compared with. If that stat's ctime is not older than the sample, the file changed in the current tick: the read is **racy**, stores nothing, and is retried later (status `ReadRacy`). Otherwise every later write gets a ctime at or after the sample, so it differs from the stat and the stat comparison catches it.
- **What it detects:** every change that updates ctime and lands in the same tick as the file's previous change, during the read or after it. A stat recorded by a read that was not racy cannot become racily clean, so the reconcile scan of section 6.2 and P1-FR-19 can trust it for every change that starts after that read; the exception is a long write that was already running during the read (next bullet), whose final content keeps the recorded stat.
- **No endless re-reads:** a racy read counts toward the 3 tries of a torn read, and the next try after the settle delay (50 ms or more, longer than a tick) is not racy unless the file changed again. A file that keeps changing becomes `unstable`, as any torn read. A ctime more than 1 s after the sample means the wall clock stepped back: the rule is skipped for that read, so a clock step cannot keep a file unread.
- **Limits that remain:** a change that does not update ctime is not seen: a write through a shared memory map until the kernel updates the timestamps, a writer that opens the file with `O_NOCMTIME` (owner or `CAP_FOWNER` only), or a change in the same tick after the wall clock stepped back by more than 1 s. On every kernel, 6.13 and later included, a write of the same size in place that started before the reader's stat and is still copying data during the read is not seen either: the kernel sets ctime when such a write starts (on Linux; **macOS:** APFS sets it only near the end of the call, so the read is missed the same way while the call runs, but the final stat differs from the one the read recorded and the next scan reads the file again, see section 2.2), so the stats before and after the read are equal and the read is not racy, and the reader stores mixed old and new bytes (reproduced in the PR #72 review on REF-WSL, 6.18, ext4, with one 11 s write of 512 MiB: 282 of 284 reads). The ctime does not change when such a write ends, so the stat of the final content equals the stat the mixed read recorded. Two things read the file again. The `IN_MODIFY` event that ends the write: on a watched path the scheduler reads the file once more, and the final content is captured too, with the mixed version kept in history. And the **young-file second read** (T1.2.12, owner decision of 2026-12-25 on issue #74, option (b)): a read of a file whose ctime is less than N (provisional 2 s) before the read started is followed, in every mode, by one more read N after it, and content with another object id becomes a new version. So a write in place that is open across such a read and ends within N after it is captured in its final form, also where no event is seen (`TestCaptureYoungFileSecondRead`, in an unwatched subtree, is the evidence). A file deleted before its second read runs keeps the content of its first read as its last version, with no missed marker, when it was on a watched path, outside scan mode and the overflow gap, from that first read to the delete and no event came after the first read, whether the delete is seen before the second read ends or after it: no write can have ended unseen there, so the undo of the delete restores that version. Otherwise it gets a missed marker as before (owner decision of 2026-12-29, in chat, T1.2.25; found by scenario S-01 in CI, where a marker dated when the second read went out fell in an earlier action and the undo of `rm -rf` refused 64 of 305 files). More generally, on a watched path, outside scan mode and the overflow gap from the first read on, and with no event after the first read, a second read that finds the file gone or replaced records nothing: no version, no tombstone and no missed marker. Replaced is another inode, or the same inode with a birth time (statx, where the filesystem gives one) after the ctime the first read recorded and not after its own ctime. The first read's content stays the last version, and the delete, create and rename events of that change record it, dated when they are handled, as for any other change. A second read that finds the file changing while it is read (a racy or torn read) is read again, as any such read is; if the file is then deleted, renamed over or found gone or replaced before an event or a scan finds a change, that read again counts as the second read, and one that finds the file gone or replaced records nothing: no missed marker dated before the delete, which records the change. A second read that finds the same file with another content still stores it as a new version; with no birth time, or a ctime before its birth time (the clock stepped back), a new file that got the inode number of the old one counts as the same file. On an exposed path the rules above stay: what the second read finds gone gets its tombstone and marker, and another file that it finds is read and stored (owner decision of 2026-12-31, issue #197; found by scenario S-02 in CI, where second reads raced the unlinks and creates of `git reset --hard`: a missed marker, a tombstone or the reset's content, dated when the second read ran, fell before the Git operation, and its undo refused a file, deleted `.git/index` or restored the reset's content). Where the event is not seen and the second read does not cover the write, the mixed version stays the latest version until the file changes again, and a barrier there returns `barrier_ok = true` with it. That is a write that ends more than N after the first read, or whose last ctime change was N or more before it (one long write call that started that early), in an unwatched subtree (section 6.2), a folder in scan mode (section 5) or while the overflow gap of `IN_Q_OVERFLOW` is open (section 6.2); and a write that ends while the daemon is not running, unless the latest version of the file was read while young and no second read has confirmed it: the next start reads that file once more (T1.2.8, owner decision of 2026-12-25 on PR #113). Nothing here claims that every torn read is detected; only the cases above are, and the reproduction tests of T1.2.7 are the evidence.
- **Evidence so far:** REF-WSL (6.18), the CI runner (`ubuntu-26.04`) and the `ubuntu-24.04` filesystem evidence runner (7.0) have multigrain timestamps: 0 of 2000 second writes left the stat equal. The T1.2.7 test that simulates a coarse kernel covers the case before 6.13, and the check on the running kernel (`TestRacyRuleOnThisKernel`, which fails if any stat-equal second write is not flagged) ran on a kernel before 6.13 in T1.8.9: on `ubuntu-22.04` (6.8.0-1077-azure, run 53036514864 of 2026-12-31) 1999 of 2000 second writes left the stat equal and every one was flagged racy ([filesystem evidence](spikes/filesystem-evidence.md)).

**macOS** (owner decision of 2027-01-01 (in chat), G2 and G6 of the macOS plan):

- **Racy rule clock:** the reader samples `CLOCK_REALTIME` for the racy timestamp rule above ([S8](spikes/S8.md)).
- **Shared memory maps:** a write through `mmap` can be readable while neither `mtime` nor `ctime` moves, until the file is unmapped ([S8](spikes/S8.md): still unchanged after 40 s, on virtual machines). Scans, barriers and the torn-read check miss it until then. This is weaker than the same limit on Linux: WSL ext4 moved both timestamps at the write.
- **Every path counts as exposed** in the young-file second read above, because a file that stays open sends no event: a file deleted before its second read gets a missed marker, and the second read records what it finds gone or replaced. So on macOS a file deleted, renamed over or replaced within N of its last change gets a missed marker or the later content, whether it was held open or not, and the undo of a command or Git operation that touches such files can refuse them (`missed_version`) or restore the wrong content, as on an exposed Linux path (T1.2.25, T1.2.26). This is accepted for now (owner decision of 2027-01-01 (in chat), G2 of the [macOS plan](phases/phase-1-macos.md)); issue #231 tracks narrowing it.

## 9. What the UI is allowed to say

- Allowed: "214 files deleted · 198 have verified copies · 16 were never captured (excluded or too large)".
- Allowed: "Restorable to 15:40:12. A newer change at 15:41:55 was not captured."
- Not allowed: "Your files are safe", "Fully protected", or any claim that ignores gaps, excluded files or missed versions.
