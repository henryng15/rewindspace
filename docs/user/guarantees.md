# Guarantees

This page says what Rewindspace promises about your files, in plain words. The full contract is [Protection guarantees](../01-protection-guarantees.md). Where this page and that file differ, that file wins. Rewindspace promises what is written there and nothing more.

What it cannot do, or does not do yet, is in [Limitations](limitations.md). How to use it is in the [user guide](guide.md).

## What is in scope

A file is **in scope** when all of these hold:

- It is inside a folder you protect.
- That folder is on a supported filesystem: ext4, btrfs or xfs (see [Platforms](#platforms)).
- No exclude rule matches it: the default excludes, your `rewindspace.exclude` rules, and secret files you did not opt in.
- Its size is at or below the per-file limit (32 MiB by default): see [Large files](limitations.md#large-files).
- It is a regular file or a symlink. A symlink is stored as its target text and never followed.

Folders are not versioned on their own. Of a file's metadata, a restore brings back only the mode bits and the modification time. Ownership, extended attributes and ACLs are not restored.

For `.git/`, the small files (`HEAD`, `config`, `index`, `packed-refs`, refs and logs) are versioned like other files. Git object files are kept by hard links into the history store. They cost no space while Git keeps them. After `git gc` deletes an object, its link keeps it alive: from then on it counts against the quota. Today the link is released only when history reaches its quota, and then only once it is older than the retention period (see [History length](limitations.md#history-length)). If the history store is on another filesystem than the folder, hard links are not possible and Git objects are not protected; the status tooltip says so.

## Protection levels

Every version and every period has a level. Rewindspace shows the level in words, never a generic "safe".

| Level | Word | When | Promise |
|---|---|---|---|
| L3 | `verified copy` | The version's content and metadata were written to stable storage | It can be restored byte for byte, checked by its hash |
| L2 | `checkpoint` | A checkpoint whose check covered every file | Every in-scope file Rewindspace knew about was L3 at that moment |
| L1 | `best-effort` | A change made by any tool: you, a terminal, another program, an agent | The last version Rewindspace read before a file was deleted or overwritten is L3. Versions in between may be missed |
| L0 | `not copied` | Out of scope, excluded, over the size limit, quota reached, paused, background service not running, unsupported filesystem | Nothing |

In Phase 1, every change is L1: no tool tells Rewindspace before it writes. Integrations that give L2 before an agent's tool call come in a later phase.

## Best-effort capture

Rewindspace learns about a change from the kernel (inotify), waits until the file has been quiet for 150 ms, then reads it. A version is lost if the file changes again, or is deleted, before that read.

When Rewindspace knows it missed a version (it saw the change but the content was gone or different when it read it), it records a **missed version** and says so, for example: `a newer change at 15:41:55 was not captured`. It never fills such a hole silently.

A file that keeps changing while it is read is read again, up to 3 times, and then once it has been quiet for 2 s.

The target for the loss window is that 99% of changes are durable within 1 s, at 100 file changes per second. On the reference machine it was met: 99% of changes were durable within 228 ms ([benchmark report](https://github.com/henryng15/rewindspace/blob/HEAD/bench/results/T1.8.3-report.md)). On a loaded machine the window is longer, so more versions can be lost as described above.

## Verified copies

A version is a `verified copy` (L3) only when its content was written and synced to disk, and the database row that points to it was committed after that. A crash can lose a version that was not finished, but it never leaves a row that points to content that is not on disk.

Each stored copy carries an authentication tag. A copy that was changed or damaged on disk fails the check when it is read, and Rewindspace does not offer it for restore. `rws fsck` checks every copy in the store. The contract also asks for a background check that re-reads every copy on a schedule; it does not run yet (see [Checking stored copies](limitations.md#checking-stored-copies)).

## Checkpoints

A checkpoint checks the whole folder before it records a moment: it handles every change the kernel already reported, scans every folder that has no live watch, and stores every changed file. A checkpoint is L2 only when that check covered every file. Otherwise it lists each folder or file it could not cover, with the reason (could not be read, could not be scanned, on an unsupported filesystem, changed moments ago, or not done in time).

A checkpoint covers changes that the kernel reported or that a scan can see. It does not cover a file written with no notification outside the folders it scans; on a supported filesystem with healthy watches, that does not happen.

Checkpoints are refused while protection is paused. **Rewindspace: Create Checkpoint** creates one ([user guide](guide.md#create-a-checkpoint)).

## Restore

These rules hold for every restore. Every restore starts from the [restore preview](guide.md#restore), which shows what will be written, skipped and left as it is before you confirm.

- **A single file** is written to a temporary file in the same folder, synced, and renamed over the target. After a crash, the file holds its old content or its new content, never a partial file.
- **Never over newer work.** Rewindspace checks each file right before it replaces or deletes it. If the file changed since the restore was planned, it is a **conflict**: it is skipped and reported. Rewindspace never overwrites a change newer than the plan expected without your explicit confirmation.
- **Undoable.** Before a restore writes anything, it saves the current state of every file it will change. Undo restore brings that state back. A file whose current state cannot be saved (for example over the size limit, or the quota reached) is not covered. The preview lists such files before you confirm. A file shown as covered that cannot be saved when the restore starts is skipped, not overwritten.
- **Multi-file restores are journaled.** A crash in the middle leaves each file in its state before the restore or fully restored. When the background service starts again, it finishes the restore, or rolls it back if it cannot.
- **A restore that stops on an error** (for example a full disk) stays partial until you resume it or undo it. It is never resumed on its own. Its Timeline row, the failed restore, offers **Resume** and **Undo restore**.
- A restore never writes into a folder on an unsupported filesystem.

Restoring a folder to a checkpoint is coming. When it lands, files created after the checkpoint are kept, unless you choose an exact restore.

## Honest status

The status bar shows one of five states, computed by the background service:

| State | Meaning |
|---|---|
| Protected | The service runs, watches are healthy, capture keeps up, and the quota is not near |
| Catching up | A first scan or a scan after a restart or a resume is running. Files not yet captured cannot be restored |
| Degraded | Some changes may be missed: folders without a live watch, folders on an unsupported filesystem, folders checked by scan, capture running behind, the memory limit reached, the quota at 90% or more, or stored copies that failed verification |
| Paused | You paused protection |
| Unprotected | New changes are not captured: the service is down, the filesystem is not supported, the quota is reached, the history store cannot be used or written, or the folder is no longer protected |

Every period that was not Protected is recorded as a **gap** with its start, end and reason.

Folders you exclude with a rule are counted as excluded and not protected. They do not change the state.

## Pause

- A pause applies to one folder and stays after a restart.
- While paused, nothing is read or stored, so every change is L0 (`not copied`).
- Risky actions are still reported. The notification counts the files that have a copy from before the pause, and says that changes made after the pause were not saved. It never says that copy is the latest content.
- Checkpoints and restores are refused while paused.
- On resume, Rewindspace scans the folder before it can show Protected again.

## Disk quota and history length

- History has a quota: 5 GiB or 10% of the free space when the folder was protected, whichever is smaller, unless you set `rewindspace.quotaGiB`.
- Rewindspace never removes the newest version of a file that still exists, and never removes the last version before a deletion that is younger than the retention period (7 days by default, or the shortened retention when the quota shortened it, see below).
- The retention period is a minimum, not a deadline. History can be kept longer than the retention period until the quota needs the space; see [History length](limitations.md#history-length).
- When the quota is reached, old versions are removed first. If that is not enough, retention is shortened to 7, then 3, then 1 day, and the status says so. If history is still over the quota, new changes of the largest files (1 MiB or more) are not captured, and from 110% of the quota no new content is captured. The status says so, and those files are L0. Deletions and missed versions are still recorded.
- While the background service runs, a wall clock that jumps forward does not make it remove history early. A clock change made while it was not running is not detected.

## Resources

- The first scan runs at low CPU and disk priority, and reads at most 50 MiB/s.
- The background service keeps its memory under 256 MiB. Near that limit it frees memory first; if that is not enough, it pauses the first scan and the status is Degraded. Live changes are still captured.

## Platforms

Rewindspace accepts a folder only on ext4, btrfs or xfs, on Linux x86_64 with kernel 5.10 or newer, or ext4 inside the WSL2 virtual disk. It refuses every other filesystem and says why. A folder inside a protected folder that is the mount point of another filesystem type is not entered: it is listed as not protected, and the status is Degraded unless you exclude that folder.

The test runs that prove each filesystem are planned before the beta; see [Filesystems](limitations.md#filesystems). No container or devcontainer setup is claimed as supported.

## What Rewindspace will never claim

Rewindspace states what it can prove. It says, for example:

- `214 files deleted · 198 have verified copies · 16 were never captured (excluded or too large)`
- `Restorable to 15:40:12. A newer change at 15:41:55 was not captured.`

It never says "your files are safe", "fully protected", or anything that ignores gaps, excluded files or missed versions.
