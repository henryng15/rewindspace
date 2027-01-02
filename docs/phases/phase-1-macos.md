# Phase 1 on macOS - port plan

| | |
|---|---|
| **Goal** | The Phase 1 protection of Linux works on macOS, and every place where macOS gives a weaker promise is written in the spec and shown to the user |
| **Status** | **Approved** by the owner on 2027-01-01 (in chat), with every row of section 3 |
| **First release** | Pre-release VSIX `darwin-arm64`, macOS 15 or later, workspace on APFS |
| **Contract** | [01-protection-guarantees.md](../01-protection-guarantees.md), with the changes of section 3 |
| **Evidence** | Spikes [S7](../spikes/S7.md) (file watching) and [S8](../spikes/S8.md) (filesystem primitives), measured on GitHub macOS runners |
| **Decision record** | [ADR 0007](../adr/0007-macos-port.md) |

There is no Mac on hand. Everything is developed on Linux and proved on GitHub macOS runners, which are free for a public repository, except one manual session on a borrowed Mac (T1.11.4) that must happen before the release.

## 1. Scope

In scope: daemon, CLI and extension on Apple silicon with the Phase 1 features: capture, Timeline, diff, restore, purge, quota, doctor.

Later, each with its own task when needed: Intel (`darwin-x64`; macOS 27 runs on Apple silicon only), Keychain storage of the key, start at login, case-sensitive APFS, Homebrew, notarization (99 USD a year).

The Linux behaviour does not change. A refactoring pull request may change Linux tests only by adding build tags or renaming a hook.

## 2. Design

### 2.1 Seams

- **Files per system, no interface.** `capture.Watcher` stays a concrete type with the same methods on both systems: each binary has exactly one watcher, and the scheduler tests already run without one. This replaces the watcher interface that section 5.4 of the [Phase 1 plan](phase-1-workspace-protection.md) and the architecture document announce.
- **`internal/osfs`** (new) holds the filesystem calls that differ: open, stat, link and rename beneath a folder without following symlinks, atomic exchange, and the sync calls. Capture, restore and daemon use it.
- **`internal/macos`** (new) is the only package with cgo: the FSEvents stream. A stub for `darwin && !cgo` lets Linux CI type-check the rest.
- **Shared and unchanged:** torn-read check, ingest, restore planner, journal, store format, protocol framing.
- **Shared, with one rule per system:** the scheduler and barrier accounting. On Linux a write that ends on a watched path always sends an event, and two rules rely on it (`exposedNow` in `internal/capture/barrier.go`, `trusted` in `internal/capture/sched.go`). On macOS a file that stays open sends nothing until it is closed (S7), so every path counts as exposed: a pending second read of a young file holds the barrier, and a delete before that read gets its missed marker (T1.10.2).

Type-check with `GOOS=darwin` on commit `26387ea`: 15 non-test files do not compile (6 in `capture`, 5 in `daemon`, 2 in `restore`, 1 in `doctor`, 1 in `cmd/rws`) and 13 test files. `store`, `proto`, `mounts` and `failpoint` compile as they are. The reads of `/proc` compile but fail at run time. On the runners the tests of those four packages pass, and so do the extension's build, lint and 581 unit tests; 2 extension test files wait for a daemon that builds (S8).

### 2.2 Watching and barriers

FSEvents is a hint, not a record (S7): one stream covers the whole tree, flags add up per file, a write is reported only when the file is closed, and large bursts drop events, always with a flag on the root. Delivery takes about 11 ms at best.

- **Translator:** a function from FSEvents records and an `lstat` result for each record's path to the existing capture events. It trusts the `lstat` result, the inode and the event id, never one flag alone. It has no build tag, so recorded S7 traces test it on Linux: the traces hold no `lstat` results, so the test derives them from the file operations recorded with each trace.
- **Drops:** a drop flag on any path of the stream becomes the existing overflow, a gap and a full scan.
- **Barrier:** create a sync file in a private folder outside the workspace, wait for its event, then scan the workspace. No sync event within the timeout is a `timeout`. The workspace and the private folder must be two paths of **one** stream: with two streams the order broke in 98 to 418 of 1,000 rounds. `FSEventStreamFlushSync` is not used: it missed the last change in 92% or more of rounds.
- **Barrier evidence (S7):** with the planned layout (private folder, one stream with two paths), no operation came after the sync file in any of 28,439 rounds (run 53164341112), but only 13 of them had a drop flag, and no burst or stalled callback was run. With the sync file inside the root, 39,300 rounds had no operation after it, and every miss carried a drop flag. So `TestSyncNoMiss` and `TestDropIsOverflow` run the two-path stream with a burst (T1.10.1).
- **Start:** always a full scan, as after a restart on Linux. The event history of macOS is not used: one replay in S7 lost about 90% of 12,502 paths without a flag, cause unknown.
- **Periodic scan:** every `max(30 s, 100 x the last scan time)`, at most 5 min apart, finds writes to files that stay open. Walking 101,000 entries took 232 to 342 ms on the arm64 runners. A full capture `Scan` of 100,000 files (T1.9.4, macos-15 run 53268757169) took 1.71 s, 1.57 s and 0.67 s, so a scan costs 2 to 7 times the walk, and two of three runs are above the G4 target; T1.10.2 and T1.11.3 use the scan time, not the walk time.

### 2.3 Filesystem

| Linux | macOS | Note |
|---|---|---|
| `openat2` beneath, no symlinks | `openat` with `O_RESOLVE_BENEATH` and `O_NOFOLLOW_ANY` | 0 escapes under attack (S8). `..` inside the root and mounts are still crossed: the name is checked first, and the filesystem id after the open |
| `O_PATH` handle, `statx` | The parent folder is opened beneath the root, then `fstatat` without following links | The file itself is not opened. macOS has no handle free of side effects, so a file is checked to be regular before it is opened, and again after. An open that macOS 15 refuses as an escape gives `EACCES`, which is left unmapped because a denied open gives it too |
| Birth time as file identity | Birth time, but setting an older mtime moves it back | A restore sets mtime, so the identity check must expect the change (T1.9.4, T1.9.5) |
| `linkat` from `/proc/self/fd` (Git objects) | `linkat` by name, then compare device and inode, remove on a mismatch | `/dev/fd` links fail |
| `renameat2` exchange, no-replace | `renameatx_np` swap, exclusive | |
| `fsync`, `syncfs` | The fallback of spec 4.3 step 3: each temporary file and each touched directory is synced with `F_FULLFSYNC` | Go's `File.Sync` is already `F_FULLFSYNC` (p50 0.7 ms on arm64). 1,000 files take about 0.9 s (S8). A faster order (about 0.2 s) would need a spec change and is not proposed. Whether `F_FULLFSYNC` reports a writeback error, which the redo rule of step 3 needs, is not verified (G1). SQLite gets `fullfsync` and `checkpoint_fullfsync` |
| `/proc/self/mountinfo` | `getfsstat` | `/Users` lives on the Data volume, not on the read-only `/` |

Names are stored as on disk and looked up by exact name, so a rename from `a.txt` to `A.txt` leaves a tombstone. Linux lookups are not checked, so this does not hold in a case-folding ext4 or f2fs folder (`chattr +F`). A restore never writes two targets that macOS treats as one file.

### 2.4 Folder permissions (TCC)

macOS asks the user before a program reads `~/Documents`, `~/Desktop`, `~/Downloads` or iCloud folders, and a daemon may not inherit the permission of VS Code. A denied folder must never look protected: registration lists the root first, with a time limit, and a later denial makes the workspace **Unprotected** with its own cause. Runners are unlikely to show the real prompts, so T1.11.4 checks them on a real Mac.

## 3. Owner decisions on the guarantees

Each row changes [the spec](../01-protection-guarantees.md) for macOS only. Nothing in the port may rely on a row before the owner accepts it. The owner accepted every row, G1 to G11, on 2027-01-01 (in chat).

| # | Spec | On macOS | Against Linux | Proposal |
|---|---|---|---|---|
| G1 | 6.1 | APFS joins the allow-list as **pending** until its evidence run (T1.11.2) is approved, and with no power-loss run in that evidence (LazyFS is Linux only). Only darwin builds accept it; until then, none is released. It rests on Apple's description of `F_FULLFSYNC`; whether that call reports a writeback error is not verified | Weaker evidence; the evidence rule of 6.1 is kept for the order | Accept and state it |
| G2 | 2.1, 2.2 | A write to a file that stays open sends no event until the file is closed. It is found by the periodic scan (30 s to 5 min) or the next barrier, and until then the workspace stays Protected. Versions in between are lost without a marker. If the file is deleted before it is found, what was written while it was open is lost too: an undo brings back the older content with no marker; when a second read of a young file was still pending, the file gets a missed marker instead, and the undo of the delete does not restore it. As every path counts as exposed, this holds for any file deleted, renamed over or replaced within N = 2 s of its last change, held open or not: the undo of a command or Git operation that touches such files can refuse them or restore the wrong content, as on an exposed Linux path (T1.2.25, T1.2.26); issue #231 tracks narrowing it. A barrier still waits for every pending second read. A read that lies entirely inside one long write call can store mixed old and new bytes, and a barrier can return ok with that version, as on Linux (spec section 8): APFS moves the timestamps only near the end of the call ([S8](../spikes/S8.md#timestamps-during-a-long-write)). The next close event, scan or barrier after that stores the final content | Weaker | Accept (wording corrected by the owner on 2027-01-01 after T1.9.11, undo limit accepted the same day) |
| G3 | 2.1, 2.2 | A file created and deleted, or a version replaced, within one delivery (usually 10 to 40 ms) gets no missed marker | Weaker | Accept |
| G4 | 2.2 | Every barrier scans the workspace. Own target, for now p95 at most 1 s with 100,000 files | Slower, more complete | Accept |
| G5 | 6.2 | No watch limit, but bursts of about 10,000 files or more can cause an overflow gap and a scan; 100 writes a second lost nothing (S7) | Different | Accept, publish the numbers |
| G6 | 8 | A write through `mmap` can be readable while neither timestamp moves, until the file is unmapped (S8: still unchanged after 40 s). Scans, barriers and the torn-read check miss it until then. WSL ext4 moved both timestamps at the write | Weaker than the same limit on Linux | Accept: closing it needs a full content read at every barrier |
| G7 | 4.3 | Restore skips and reports targets whose names differ only by case or Unicode form | Weaker | Accept for the preview |
| G8 | 1.4 | Secret file patterns ignore case | Stronger | Accept |
| G9 | 1.2, 6.3 | iCloud Drive and other cloud folders are refused. Files not downloaded are not protected | New limit | Accept |
| G10 | 7 | New cause `folder_access_denied`. An update may lose the folder permission | New state | Accept |
| G11 | 5 | Background thread priority replaces `nice` and `ionice` | Wording | Accept |

The preview also keeps the key in the existing 0600 file instead of the Keychain, whose calls hang while it is locked (S8).

## 4. Tasks

**H** marks a high-risk task: its review uses the high-stakes reviewer. Tasks in one wave touch different files and run in parallel.

### M1.9 - Groundwork (no behaviour change on Linux)

| Id | Task | Output | Done when | Needs |
|---|---|---|---|---|
| T1.9.1 | Record the owner's answers to section 3 in the spec, and accept ADR 0007. Amend the watcher interface in `docs/phases/phase-1-workspace-protection.md` section 5.4 and `docs/02-architecture.md` section 7, with "amended by ADR 0007" notes in ADR 0004 and ADR 0006 | `docs/` | Owner approves the pull request | S7, S8 |
| T1.9.2 | macOS CI: `GOOS=darwin` vet and staticcheck in `ci` for the packages that compile, and a `macos` workflow that tests them on `macos-15` for pull requests and also on `macos-26` nightly and on `main` | `.github/workflows/`, `scripts/` | Both jobs green on the packages that compile today | - |
| T1.9.3 **H** | `internal/osfs` for both systems | `internal/osfs/` | `TestOpenBeneathSwap` and `TestLinkVerifiesInode` on both systems | T1.9.1 |
| T1.9.4 **H** | Capture uses the seams; `inotify.go` becomes `inotify_linux.go`; `ReadFileAt` and `ReadLinkAt` land first in their own pull request | `internal/capture/` | Linux suite green with unchanged assertions; `TestReadFileAt`; `TestBirthTimeAfterMtime` on macOS; the package vets for darwin except the watcher | T1.9.3 |
| T1.9.5 **H** | Restore uses the seams | `internal/restore/` | Restore and fault suites green; `TestApplySyncOrder` | T1.9.3, `ReadFileAt` |
| T1.9.6 **H** | Daemon parts per system: purge, quota clock, memory, priority, report (all without cgo, S8) | `internal/daemon/`, `cmd/rws/purge*` | `TestPurgeSwap` and `TestBootClock` on macOS | T1.9.3 |
| T1.9.7 | Mount table, APFS class, real case of the root path, doctor without WSL and inotify checks | `internal/mounts/`, `internal/doctor/`, `internal/daemon/register*` | `TestForDataVolume`, `TestResolveRootCase`, `TestDoctorDarwin` | T1.9.1 |
| T1.9.8 **H** | SQLite full sync on macOS | `internal/store/meta*` | `TestFullfsyncPragma` reads back 1 and 1 | T1.9.1 |
| T1.9.9 | `internal/macos`: FSEvents stream, stub without cgo | `internal/macos/` | `TestStreamDelivers`, and `TestStreamCloseRace` with `-race`, on macOS | T1.9.1 |
| T1.9.10 **H** | FSEvents translator | `internal/capture/fsevents_translate.go` | `TestTranslateTraces` on Linux for every S7 trace | T1.9.1 |
| T1.9.11 | Measure when APFS moves `ctime` and `mtime` during one long write in place, and during writes to a file that stays open (S8 addendum); G2 and T1.10.2 follow the result | `bench/spikes/s8/`, `docs/spikes/S8.md` | Numbers for macOS 15 and 26 in S8 | - |
| T1.9.12 | `prerestore.go` stats through `osfs.StatBeneath` | `internal/daemon/prerestore.go` | `TestPreRestoreStatBeneath` green on Linux and macOS; `internal/daemon` vets for darwin except the watcher | T1.9.3 |

### M1.10 - Working protection

| Id | Task | Output | Done when | Needs |
|---|---|---|---|---|
| T1.10.1 **H** | FSEvents watcher and its sync file | `internal/capture/fsevents_darwin.go` | `TestWatcherContract`; `TestSyncNoMiss` (1,000 rounds) and `TestDropIsOverflow`, both on the two-path stream and with a burst that sets a drop flag | T1.9.4, T1.9.9, T1.9.10 |
| T1.10.2 **H** | Barrier scan and periodic scan; every path counts as exposed on macOS (section 2.1) | `internal/daemon/barrier.go`, `internal/daemon/capture.go`, `internal/capture/fullscan.go`, `internal/capture/barrier.go`, `internal/capture/sched.go` | `TestBarrierFindsHeldOpenWrite`, `TestBarrierWaitsSecondReadHeldOpen` (a barrier waits for the pending second read of a young file that stays open), `TestBarrierAfterLongWrite` (after one `pwrite` of 256 MiB or more in place to a file that stays open returns, the next barrier stores the final content as the latest version, whatever reads ran during the write), `TestHeldOpenDeleteMarker` (a young file written again while open and deleted before its second read gets a missed marker), `TestFullScanPacing`; the state stays Protected during a periodic scan | T1.9.4, T1.9.11 |
| T1.10.3 **H** | Exact-name lookups; secret patterns ignore case | `internal/osfs/`, `internal/capture/scope*` | `TestCaseRenameTombstone`, `TestSecretCase` | T1.9.4 |
| T1.10.4 **H** | Restore targets that collide by case or Unicode form | `internal/restore/` | `TestUndoCaseRenameKeepsFile` | T1.9.5 |
| T1.10.5 | Denied folders, cloud folders, the new cause, extension copy | `internal/daemon/{register,status}*`, `internal/proto`, `testdata/protocol`, `extension/src` | `TestRootDeniedUnprotected` (injected `EPERM` and a blocked open), `TestCloudRootRefused`, golden files in both languages | T1.9.7 |
| T1.10.6 **H** | End-to-end, model and fault suites on macOS | `tests/` | All scenarios except S-13 and S-15 (S-14 forces an FSEvents drop with a burst instead of a lowered inotify queue), and 1,000 model sequences, green on the runner; each skip states its reason. `TestUndoDeleteDuringSecondRead` (young files deleted with no barrier first: the undo lists each file whose second read was still pending as `missed_version`, as G2 states, and restores the others) | T1.10.1 - T1.10.5 |
| T1.10.7 **H** | Files not downloaded from a cloud service | `internal/daemon/platform/`, `internal/capture/`, `internal/daemon/{daemon,access,register}.go`, `internal/daemon/{materialize,dataless}_test.go` | `TestDatalessNotRead` (a file with `SF_DATALESS` is reported not protected and never opened), `TestMaterializeOff` (the daemon turns off materialization at start on macOS; a read that the policy refuses is reported like a dataless file), both with injected flags and errors; checked on a real Mac in T1.11.4 | T1.9.4, T1.9.6 |

### M1.11 - Preview release

| Id | Task | Output | Done when | Needs |
|---|---|---|---|---|
| T1.11.1 **H** | Release job for `darwin-arm64`: built with cgo on a macOS runner, ad-hoc signed, then the existing Sigstore and publishing jobs | `release.yml`, `marketplace.yml`, `extension/package.json`, `tests/workflows` | `TestReleaseWorkflowGates`; the VSIX activates and protects a folder in VS Code on the runner; no release tag before T1.11.2 is approved (G1) | T1.10.1 - T1.10.5 |
| T1.11.2 | APFS evidence run for G1 | `scripts/`, `docs/spikes/` | Report approved by the owner | T1.10.6 |
| T1.11.3 | Benchmarks: barrier, idle CPU and memory, missed versions, overflow rate (a runner is a VM, so these show trends) | `bench/` | Report; the G4 target confirmed or revised | T1.10.6 |
| T1.11.4 | Session on a borrowed Mac: folder permission allowed, denied and after an update; sleep and wake; `TestSyncNoMiss`; VS Code closed; iCloud Desktop, with a file not downloaded: the daemon does not download it and reports it (T1.10.7) | Filled checklist | Every denied case shows Unprotected | T1.11.1 |
| T1.11.5 | User guide, guarantees and limitations pages, extension README | `docs/user/`, `extension/README.md` | Owner review | T1.11.2 - T1.11.4 |

### Waves

| Wave | Tasks in parallel |
|---|---|
| 0 | T1.9.1, T1.9.2 |
| 1 | T1.9.3, T1.9.7, T1.9.8, T1.9.9, T1.9.10, T1.9.11 |
| 2 | T1.9.4, T1.9.5, T1.9.6, T1.9.12 |
| 3 | T1.10.1 - T1.10.5, T1.10.7 |
| 4 | T1.10.6, T1.11.1 |
| 5 | T1.11.2, T1.11.3, T1.11.4, then T1.11.5 |

Refactoring pull requests merge one at a time, each after the full Linux suite. A port pull request merges only when the `macos` workflow is green too: it is a rule here and not a required check, because a required check that is filtered by path would block every other pull request.

## 5. Exit criteria

- [ ] Every task above meets its `Done when`.
- [ ] No barrier on macOS reports success while it missed a change that section 3 does not list.
- [ ] The Linux suite has the same assertions as before the port and is green.
- [ ] The borrowed-Mac checklist is filled with no open data-loss or false "Protected" finding.
- [ ] The limitations page lists every accepted row of section 3.

## 6. Risks

| Risk | Cheapest early test |
|---|---|
| The sync file does not keep the order of events on a real Mac, so a barrier claims too much | Held in S7 on virtual machines; `TestSyncNoMiss` in every run, and again in T1.11.4 |
| Flags that add up are misread: false markers or lost deletes | S7 traces replayed on Linux (T1.9.10) before any cgo work |
| A refactor changes Linux | Unchanged assertions, full suite for every merge |
| Restore deletes a file through a name collision | `TestUndoCaseRenameKeepsFile`, written first |
| A denied folder leaves the daemon blind or hung while it says Protected | Injected `EPERM` and blocked open, then T1.11.4 |
| Bursts keep a workspace in overflow gaps | S-18 and a checkout of 10,000 files right after T1.10.1 |
| Scans cost too much on a large tree | Scan 100,000 files on the runner right after T1.9.4. Done: 0.67 to 1.71 s (section 2.2), above the G4 target in two of three runs; T1.11.3 confirms or revises G4 |
| macOS kills a replaced ad-hoc signed binary | Replace by rename and run again on the runner (T1.11.1), then T1.11.4 |
