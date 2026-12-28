# Limitations

This page lists what Rewindspace cannot do, and what the current development version does not do yet. What it does promise is in [Guarantees](guarantees.md); how to use it is in the [user guide](guide.md); what it stores is in [Privacy](privacy.md).

## What is never protected

- Anything outside the folders you protect, including your home folder.
- Files that are excluded: by default rules (`node_modules/` and other rebuildable folders), by your `rewindspace.exclude` rules, or secret files you did not opt in.
- Folders on a filesystem that is not ext4, btrfs or xfs (see [Filesystems](#filesystems)).
- State that is not a file: databases (only their files, when in scope), running processes, environment variables, Git remotes, cloud resources.
- File ownership, extended attributes and ACLs. A restore brings back the content, the mode bits and the modification time only.

## Capture is best-effort

Rewindspace reads a file shortly after it changes (150 ms after the last change by default). It cannot read a version that is already gone:

- If a file changes again, or is deleted, before that read, the earlier version is lost. When Rewindspace knows it missed one, the expanded action in the Timeline marks the file `never captured`; File History shows it as `Not captured: newer change at` with the time of the change that replaced it. Some losses cannot be detected and get no such note, for example a rare case where Linux merges two moves onto the same path into one event.
- A change that does not update the file's change time is not seen, for example a write through a shared memory map until the kernel updates the time.
- A long write in place that is still running while Rewindspace reads the file can be stored as a mix of old and new bytes. Rewindspace reads the file again when the write ends, or shortly after, so the final content is captured too in the common cases. In a folder without a live watch, or for a write that ends while the service is not running, the mixed version can stay the latest one until the file changes again.

No tool tells Rewindspace before it writes in Phase 1, so every change is L1 (`best-effort`). Integrations with coding agents come in a later phase.

## When the background service is not running

The background service (`rewindspaced`) is started by the extension. It keeps running after VS Code closes, but it is not started at login. After a reboot, nothing is captured until you open VS Code.

When the service starts, it scans every protected folder and stores what changed while it was down. That captures the current content only: every version in between is lost, and files deleted in that time get no copy of their last content unless an earlier version was stored. The downtime is recorded as a gap.

A system service that starts at login (`rws service install`) may come later, if testing shows the need.

## Large files

A file over the per-file size limit (`rewindspace.maxFileSizeMiB`, 32 MiB by default, at most 1 GiB) is not captured. The versions it had before it grew over the limit are kept. The status and the Protection Report count it as over size. When it shrinks under the limit, or you raise the limit, it is captured again at once.

The restore engine already uses the limit: a file over it is not covered by the copy taken before a restore, so that restore cannot be undone for that file.

Files of 1 MiB or more are the first ones refused when history reaches its quota (see [History length](#history-length)).

## Filesystems

Rewindspace accepts a folder only on ext4, btrfs or xfs. It refuses every other filesystem with a reason:

| Filesystem | Why it is refused |
|---|---|
| Windows drives in WSL (`/mnt/c` and other drvfs mounts) | WSL reports no file changes there, neither from Windows nor from WSL |
| NFS, SMB, SSHFS and other network filesystems | Changes made on another machine produce no event here |
| FUSE filesystems | They do not report every change |
| Any other type, for example tmpfs, overlay, zfs, vfat, exfat, virtiofs | Not tested: there is no evidence that every change there is reported |

`rws doctor <folder>` tells you which filesystem a folder is on and whether Rewindspace accepts it.

A folder inside a protected folder that is the mount point of a refused type is not entered. Nothing under it is captured, and the status is Degraded until you move it or exclude it.

The test runs that prove ext4, btrfs and xfs (the watcher, reconcile and capture scenario suites on each type) are planned before the beta and not recorded yet. A type whose run fails may be taken off the list.

macOS and native Windows are not supported yet. They come after the Linux beta.

## Containers and devcontainers

No container or devcontainer setup is claimed as supported. Inside a container, Rewindspace checks the filesystem type the container sees, as anywhere else.

One probe on Docker Desktop with WSL2 ([devcontainer filesystems](../spikes/devcontainer-filesystems.md)) recorded the filesystem type and the kernel events only. It did not register a folder or capture changes. It found that a bind mount of a Windows folder shows drvfs and is refused, which is correct: a file written by Windows produced no event.

These setups are **not verified**:

| Setup | Status |
|---|---|
| Docker Desktop with WSL2, bind mount of a folder on the WSL ext4 disk, as a real devcontainer | Not verified. The probe saw ext4 and every change reached inotify, but did not register a folder or capture changes |
| Docker Desktop with WSL2, named volume ("Clone Repository in Container Volume"), as a real devcontainer | Not verified. Same as above |
| A devcontainer on a native Linux Docker host | Not verified |
| Docker Desktop on macOS (virtiofs or grpcfuse) | Not verified |
| Rootless Docker or Podman | Not verified |
| The background service itself running inside a container | Not verified |

A setup leaves this list only when a recorded check in [devcontainer filesystems](../spikes/devcontainer-filesystems.md) says otherwise. Each check records the filesystem type seen inside the container, the result of registering the folder, and whether edits made inside the container and on the host are captured.

## Watch limits

Linux needs one inotify watch per folder. When the limit (`fs.inotify.max_user_watches`) is reached, folders without a watch are checked by a scan every 30 s instead. A version that lives less than that can be missed there. The status is Degraded and says how many folders have no live watch.

`rws doctor` warns when a folder would bring the watches in use over 80% of the limit, and prints the command to raise it:

```
sudo sysctl -w fs.inotify.max_user_watches=1048576
echo fs.inotify.max_user_watches=1048576 | sudo tee /etc/sysctl.d/60-rewindspace.conf
```

The second line keeps it across restarts on a distribution with systemd.

## History length

- **Retention is applied only when history reaches its quota.** Below the quota, the current version removes no history, however old. Versions older than `rewindspace.retentionDays` stay on disk until the quota is reached or you purge.
- When history reaches its quota, Rewindspace removes expired versions, then shortens retention to 7, 3 and 1 day if needed. If history is still over the quota, new changes of files of 1 MiB or more are not captured, and from 110% of the quota no new change is. The status bar and a notification say so.
- Removed versions are not erased from disk at once: a pack file is rewritten without them only when less than half of it is still in use.
- Git objects that `git gc` deleted stay in the store, through their links, until retention removes them.

## Settings

- A change of `rewindspace.exclude` or `rewindspace.protectGitDir` applies a moment after you make it. What was stored before stays in history until it expires or you purge it.
- `rewindspace.enabled` set to `false` turns protection off for the folder: nothing is captured and no risky action is reported until it is `true` again. It is refused while a restore is being applied, as Pause Protection is.

## Timeline grouping

The Timeline groups changes into actions by their source and time. The grouping is a best guess:

- A command or a save that reaches the background service late (for example while it was restarting) can leave its changes in an `External` row.
- After a crash, the changes of its last seconds that a Git operation made can be grouped by another source.
- Gap rows show the periods that were not fully protected, such as the time Rewindspace was not running. Rewindspace does not see changes made while it is not running as they happen. When it starts again with protection on, it saves the state of each protected file at that time, not the edits in between, and a file created and deleted meanwhile is not in the history. Actions found by that scan read `Changed while Rewindspace was not running`.
- That label can also appear on a file first captured then (an initial scan that had not finished), and it is left out when protection was also paused or turned off, or Rewindspace stopped again before its first scan.
- The Timeline shows at most the 200 newest gaps of the time it lists.

## Restore

Recovery from the command line (`rws timeline`, `rws history`, `rws restore`) is not built yet. The Timeline shows only the restore rows of the current window session; once the window closes, a restore shows as its `Restore` action, and a failed restore can no longer be resumed or undone from VS Code.

These limits apply:

- How an interrupted restore ended after the background service started again is kept in its memory only: if the service stops again before VS Code asks, you are not told whether it was resumed or rolled back. Only the VS Code window that started the restore is told, and only while it stays open. It is not told either if the service stopped before naming the restore to it: the row then says the state is not known.
- A file whose current state cannot be saved before the restore (over the size limit, a secret file you did not opt in, the quota reached, the disk full) is not covered. Its change cannot be undone. The preview lists such files.
- A file changed by another program between Rewindspace's last check and its write is not detected.
- A restore never writes into a folder on a refused filesystem. It can only restore such files to a copy elsewhere.
- After the background service restarts (a crash, a reboot or an upgrade) or rescans the folder (after a pause, a change of the excludes or a full quota), the undo of an action from before that deletes none of the files that appeared during that action: Rewindspace cannot be sure they were not there before. The preview says how many it keeps; delete them yourself if you do not want them.

## Checking stored copies

No background check of stored copies runs in the current version. The contract asks for one that re-reads every stored copy within 7 days; it is not scheduled yet. Today a copy is checked only when it is read (for a restore) and when you run `rws fsck`, so damage to a copy that is never read stays unnoticed until you run `rws fsck`.

## Not built yet

These parts of Phase 1 are not in the current version: Restore File To..., Restore Workspace To... (restoring a folder to a checkpoint), a command to protect a folder you answered `Never`, Stop Protecting, command line recovery, the Storage view's top paths and `Free space now`, and log rotation (the service log grows with no limit). [Coming next](guide.md#coming-next) in the user guide lists them.

## Privacy limits

Programs that run as your user, including coding agents, can read your folders and the history store. File paths and times are stored in plain text. Git objects are linked into the store unencrypted. [What is not protected](privacy.md#what-is-not-protected) in the privacy page has the full list.
