---
name: Rewindspace
status: accepted
updated: 2026-12-25
sources:
  - ../00-product-overview.md
  - ../01-protection-guarantees.md
  - ../phases/phase-1-workspace-protection.md
  - ../phases/phase-2-agent-observability.md
  - ../phases/phase-3-context-change-feed.md
  - ../phases/phase-4-safe-execution.md
---

# Rewindspace - Experience Spine

Behavior contract for the extension UI. Visual rules (colors, icons, status bar text, row anatomy) live in [DESIGN.md](DESIGN.md). The guarantee spec [01-protection-guarantees.md](../01-protection-guarantees.md) wins on any conflict.

## Foundation

- **Form factor:** VS Code extension on Linux and WSL2 (Phase 1 beta). Desktop only, no responsive breakpoints.
- **UI system:** VS Code workbench. Native Tree Views, status bar item, notifications, QuickPick, modal dialogs, native diff editor, one report webview.
- **Readers:** developers who use AI agents, students who rarely commit, power users running parallel agents ([product overview](../00-product-overview.md#3-who-it-is-for)). The UI must work for someone who does not know Git well.

## Information Architecture

| Surface | Reached from | Purpose | Phase |
|---|---|---|---|
| **Timeline** view | Activity bar `Rewindspace` | Actions newest first, gaps inline, filters, Diff and Undo | 1 |
| **File History** view | Same container; follows the active editor | Versions of one file, tombstones, missed markers | 1 |
| **Storage** view | Same container | Usage, retention, top paths, Free space now | 1 |
| **Protection Report** (webview) | Status bar click, command | Coverage, exclusions, gaps, storage | 1 |
| **Diff editor** | File row click, Diff action | Version vs current, vs previous, vs any version | 1 |
| **Walkthrough** | First install, Help | Protect folder, status bar, Timeline, restore demo, pause, limits | 1 |
| **Session detail** (same webview shell) | Session row | Metrics, failures, gaps | 2 |
| **Drafts** view | Same container | Drafts, Run Agent, Preview, Accept, Discard | 4 |

- **Commands:** the list in [Phase 1 section 5.10](../phases/phase-1-workspace-protection.md#510-extension-ux), category `Rewindspace`, Title Case. No UI copy may point to a command that is not on that list.
- **Modal limit:** one modal at a time, only for destructive confirmations (restore, overwrite conflict, purge, stop protecting with history delete).
- **No default keybindings.** Users bind commands themselves.

## Voice and Copy

Honest, short, numeric. The UI states facts the daemon can prove and nothing more.

- **Banned words:** `safe`, `safely`, `fully protected`, `backed up`, `guaranteed`, `don't worry`, `oops`. No exclamation marks, no emoji.
- **Always counts.** Say what can be restored **and** what cannot, with the reason: `198 can be restored, 16 were never captured`.
- **Name the source factually:** `Terminal command`, `Git checkout`, `Claude Code (session refactor-auth, turn 14)`. No blame words (`the agent broke`, `bad command`).
- **Levels in words:** user copy says `verified copy` for L3, `checkpoint` for L2, `best-effort` for L1 and `not copied` for L0. Codes `L0` to `L3` appear only in badges and tooltips.
- **Buttons:** sentence case, verb first, with the count when it applies to many items: `Restore 198 files`, `Show`, `How to fix`, `Undo restore`.
- **Length:** notifications at most two sentences. Tooltip first line is one sentence.
- **Secrets:** command lines show masked tokens (`ghp_…`, `sk-…`); secret file diffs need an explicit Reveal.
- **English only, plain hyphen only.** VS Code notifications render plain text: no markdown bold in the actual strings.

## Notification Patterns

| Event | API and severity | Exact text | Buttons |
|---|---|---|---|
| **Risky action** | `showWarningMessage` | `Terminal command deleted 214 files (38.2 MiB). 198 can be restored, 16 were never captured.` | `Restore 198 files`, `Show` |
| Risky, all captured | warning | `Terminal command deleted 214 files (38.2 MiB). All 214 can be restored.` | `Restore 214 files`, `Show` |
| Risky, none captured | warning | `Terminal command deleted 214 files (38.2 MiB). None of them were captured.` | `Show`, `Why` |
| Risky, while paused | warning | `Terminal command deleted 214 files (38.2 MiB) while protection was paused. 150 have a copy from before the pause; changes made after the pause were not saved.` | `Resume and review 150 files` (resumes protection, then opens the restore preview after the reconcile scan, because restores are refused while paused), `Show` |
| Risky, while paused, no earlier copy | warning | `Terminal command deleted 214 files (38.2 MiB) while protection was paused. None of them have a copy from before the pause.` | `Resume`, `Show` |
| **Restore preview** | modal `showWarningMessage` | `Restore 198 files to 15:41:58?` Detail: `38.2 MiB will be written. 2 files changed after this action and will be skipped. 16 files have no copy. The current state is saved first, so you can undo this restore.` | `Restore 198 files`, `Choose files...` |
| **Restore preview, paused action** | modal `showWarningMessage` | `Bring back 150 files as they were before the pause (15:02)?` Detail: `Rewindspace did not save changes made while protection was paused. 64 files have no copy from before the pause. The current state is saved first, so you can undo this restore.` When the plan already finds conflicts, the detail adds `{n} files changed after protection was resumed and will be skipped.` | `Restore 150 files`, `Choose files...` |
| Restore preview, not all covered | modal warning | Same title. Detail ends `The current state is saved first, except 3 files that cannot be saved (over 32 MiB). Changes to those 3 cannot be undone.` | same |
| Restore preview, created files kept (T1.7.13, provisional) | modal warning | Same title. Detail has `3 files that appeared during this action will be kept: Rewindspace cannot be sure they were not there before.` (one: `1 file that appeared during this action will be kept: ... it was not there before.`); only in the preview of an action's undo, not of a restore's undo | same |
| **Restore progress** | `withProgress`, Notification location | Title `Restoring 198 files`, message `120 of 198` | none (not cancellable while applying) |
| Restore done | `showInformationMessage` | `Restored 198 files.` | `Undo restore` |
| **Restore with conflicts** | information | `Restored 196 files. 2 were skipped because they changed since the plan or their last capture.` | `Show skipped`, `Undo restore` |
| Restore, current state not saved | information | `Restored 196 files. 2 were skipped because their current state could not be saved first (history quota reached).` | `Show skipped`, `Undo restore` |
| **Overwrite a conflict** | modal warning | `Overwrite src/auth.py with the 15:40:12 version?` Detail: `Your change from 15:44:03 will be replaced. It stays in the Timeline.` | `Overwrite` |
| Restore failed | `showErrorMessage` | `Restore stopped at 120 of 198 files: the disk is full. Restored files stay restored; the rest are unchanged.` | `Resume`, `Undo restore`, `Show` |
| Interrupted restore found at start | information | `A restore was interrupted. It was resumed: 198 of 198 files restored.` (or `It was rolled back to 15:44:10.`) Skipped or left files add `2 files were skipped.` or `2 files were left as they are.` When files were done before the interruption, whose skips are not kept (T1.7.12, provisional): `It was resumed to the end of its 198 files. Whether files were skipped before the interruption is not recorded.` | `Show` |
| Connection lost during a restore (T1.7.12, provisional) | error | `The Undo did not finish: Rewindspace stopped while restoring files. When it starts again, it finishes or undoes the restore where it can.` | none |
| Restore never started (T1.7.12, provisional) | information | `The Undo did not start before Rewindspace stopped. No file was changed.` | none |
| Restore never sent to the service (T1.7.12, provisional) | information | `The Undo did not start: Rewindspace could not reach the background service. No file was changed.` | none |
| Restore failed, found after a lost connection (T1.7.12, provisional) | error | `The Undo did not finish. Some files may be restored and others not.` | `Resume`, `Undo restore`, `Show` |
| Restore finished, found after a lost connection (T1.7.12, provisional) | information | `The Undo finished. The Timeline shows it as a Restore action.` | `Show` |
| **Degraded** | warning, once per cause per session | Per cause, see [status reasons](#status-reasons) | Per cause |
| **Unprotected** | error, once per cause per session | Per cause, see [status reasons](#status-reasons) | Per cause |
| Register folder | information | `Protect this folder? About 20,000 files, 340 MiB.` When the probe walk was cut, skipped a nested mount or could not read a folder (`partial`), both numbers are lower bounds: `Protect this folder? More than 20,000 files, 340 MiB so far.` In a multi-root window each folder is asked in turn and named: `Protect the folder app? About 20,000 files, 340 MiB.` (T1.7.1, provisional). `Protect` and `Never` are remembered per folder; `Not now` offers it again in the next window session | `Protect`, `Not now`, `Never` |
| Secret files | information | `Protect secret files? They are stored encrypted on this machine only.` | `Yes`, `No` |
| Unsupported filesystem | warning | `Rewindspace cannot protect {root}: {copy}`, with the copy of the refused class from [unsupported filesystems](#unsupported-filesystems), for example `Rewindspace cannot protect /mnt/c/work/app: WSL does not report file changes on Windows drives. Move the project into the Linux filesystem, for example ~/projects.` | `Learn more` |
| Pause Protection | information | `Protection paused for app. New changes are not captured until you resume.` | `Resume` |
| Resume Protection | information | `Protection resumed for app. Checking for changes made while paused.` | none |
| Checkpoint while paused | information | `Protection is paused for app, so no checkpoint was created.` | `Resume` |
| Create Checkpoint label (T1.7.9, provisional) | `showInputBox` | Prompt `Label of the checkpoint of app (optional)`, placeholder `For example: before the refactor`. Escape cancels; an empty label is no label | none |
| Create Checkpoint progress (T1.7.9, provisional) | `withProgress`, Notification location | Title `Creating a checkpoint of app...` while `checkpoint.create` runs (up to the 5 s barrier and the store write). Running the command again for the same folder meanwhile does nothing | none |
| Create Checkpoint (T1.7.9, provisional) | information | `Created checkpoint "before refactor" for app. Level: checkpoint.` (`Created a checkpoint for app. Level: checkpoint.` with no label) | none |
| Create Checkpoint, not every file checked (T1.7.9, provisional) | warning | `Created checkpoint "before refactor" for app. Level: best-effort.` followed by the [Barrier gap](#state-patterns) lines, at most 5, then `and {n} more.`; a gap on the folder root names the folder (`Checkpoint incomplete: app could not be scanned.`) | none |
| Create Checkpoint failed (T1.7.9, provisional) | error | `Rewindspace could not create a checkpoint for app: {message}`, with the daemon's reason, for example for a label over 256 bytes or with a control character | none |
| Restore while paused | information | `Protection is paused for app. Resume it to restore files.` | `Resume` |
| Pause refused during a restore (T1.7.8, provisional) | error | `Rewindspace cannot pause protection for app while a restore is being applied.` (daemon `restore_applying` or `restore_in_progress`) | none |
| Resume, folder not paused (T1.7.8, provisional) | information | `Protection is not paused for app.` | none |
| Pause or Resume, no protected folder (T1.7.8, provisional) | information | `Rewindspace does not protect any folder of this window.` While a folder answered `Protect` has no registration yet (or its registration failed): `Rewindspace has not started protecting the folders of this window yet.` | none |
| Pause or Resume, service not reachable (T1.7.8, provisional) | error | `Rewindspace cannot reach its background service. Try again in a moment.` | none |
| Pause or Resume failed (T1.7.8, provisional) | error | `Rewindspace could not pause protection for app: {message}` (`resume protection` for Resume) | none |
| Purge | modal warning | `Delete all history for app?` Detail: `1.2 GiB of versions will be deleted. This cannot be undone.` | `Delete history` |
| Risky tool call (P2) | warning | `Claude Code (session refactor-auth, turn 14) ran rm -rf tests/ patches/ plan/ ~/: 214 workspace files deleted, all restorable. Paths outside the workspace are not protected.` | `Undo step`, `Show` |
| Accept draft (P4) | modal warning | `Apply 12 changes from draft fix-auth?` Detail: `1 sensitive change is unchecked. 1 conflict needs a choice first. The current state is saved first, so you can undo this.` | `Apply 12 changes` |

- **Every restore goes through the preview**, including the `Restore` button on a risky notification.
- **Conflict wording:** a conflict is a path whose current state differs from the plan's expected state, or from the copy saved when the restore started (spec 4.2). For an action undo that means `changed after this action` (`changed after protection was resumed` for an action taken while paused); for a checkpoint or time restore it means `changed since the plan or its last capture`. A file that merely changed after the checkpoint is a normal restore item, not a conflict.
- **Undo promise:** `so you can undo this restore`, `so you can undo this` and `It stays in the Timeline` appear only when the pre-restore checkpoint covers every target path (spec 4.3). Otherwise the detail gives the count and reason, as in the "not all covered" row.
- **Resume** on Restore failed is the `Failed` to `Applying` transition of the restore state machine ([Phase 1 5.7.4](../phases/phase-1-workspace-protection.md#574-restore-state-machine)): it calls `restore.apply` again with the same `plan_id` and the original conflict policy. **Undo restore** on a failed restore goes through the preview and reverts every file that holds its restored content, including files of the batch that failed; the failed restore is then closed and never resumed. Doing nothing leaves a partial restore row on the Timeline; the daemon never resumes a failed restore on its own. Otherwise the daemon rolls back only when an interrupted restore cannot be resumed.
- **Skipped, not saved:** a file shown as covered whose current state cannot be saved when the restore starts (quota, disk full, file still changing) is skipped, never overwritten, and listed with its reason. `Overwrite` of a conflict follows the same rule.
- **Risky subject and wording** (T1.3.4, provisional decision of 2026-12-26, the owner can override it): the subject names the action kind: `Terminal command`, `Git operation`, `Editor saves`, `External changes`. An action risky by its size and not by its deletes says `changed {n} files ({size})` instead of `deleted`, with the same endings. One file reads `It can be restored.`, or when it cannot, `It was never captured.`, `It was changed by a later action.` or `It cannot be restored. Show tells why.` (the next rule), and counts of one take the singular (`1 has a copy from before the pause`, `1 was never captured`).
- **Why files cannot be restored** (T1.7.14; wording approved by the owner on 2026-12-29, the message texts are provisional decisions of 2026-12-29, the owner can override them): after the restorable count, each group has its own count: `{n} were never captured` (`missed_version`), `{n} were changed by a later action` (`changed_by_other_action`, the words of the Timeline row) and `{n} cannot be restored` (every other reason, followed by `Show tells why.`). With none restorable: `None of them were captured.` when all were never captured, `All {n} were changed by a later action.` when all were changed, `None of them can be restored. Show tells why.` when all have other reasons, else `None of them can be restored: {groups}.`. One file reads `It was never captured.`, `It was changed by a later action.` or `It cannot be restored. Show tells why.`. With none restorable the buttons are `Show`, and `Why` only when some files were never captured. The paused texts do not change.
- **Rate limit:** risky notifications at most once per action and at most 3 per workspace in any 60 s (sliding window over the notifications shown); after that, further risky actions only raise the Timeline view badge (`2 risky actions not reviewed`). The badge clears when the Timeline view is opened. This is P1-FR-46.
- **Show** reveals and selects the action row in the Timeline and expands it.
- **Why** and **How to fix** open the Protection Report at the section that explains the cause: Coverage for excluded, over-size, unwatched or never-captured files; Storage for quota and retention; Status for every other cause.

### Status reasons

One row per cause. The daemon sends the cause ids in `workspace.status.reasons` ([Phase 1 section 6](../phases/phase-1-workspace-protection.md#6-ipc-methods-added-in-phase-1)), worst state first; the extension picks the row by id. `{reason}` fills the status bar tooltip (`Rewindspace: {State}. {reason}.`) and the report Status section. Notifications follow the Degraded and Unprotected rows above.

| Cause (source), id | State | `{reason}` | Notification text | Buttons |
|---|---|---|---|---|
| Unwatched folders, inotify limit (spec 6.2), `unwatched_dirs` | Degraded | `1,204 folders have no live watch and are checked every 30 s` | `Rewindspace cannot watch 1,204 folders (inotify limit). They are checked every 30 s instead.` | `How to fix` |
| Queue backpressure or a failed scan, scan mode (spec 5, spec 6.2), `backpressure` | Degraded | `3 folders are checked by scan until a full scan of each succeeds` | `Rewindspace may have missed changes in 3 folders. They are checked by scan until a full scan of each succeeds.` | `Why` |
| Capture running behind (spec 7), `capture_slow` | Degraded | `Capture is running behind. The newest changes may not be saved yet` | `Capture is running behind. The newest changes may not be saved yet.` | `Why` |
| Folders excluded by a user rule (spec 2.2, spec 7), `user_excluded` | no change | Extra tooltip line: `2 folders are excluded by your rules and are not protected` | none | `Why` |
| Quota near limit, at or above 90% (spec 7), `quota_near` | Degraded | `History uses 4.6 GiB of 5 GiB` | `Rewindspace history is near its quota: 4.6 GiB of 5 GiB.` | `Open Storage` |
| Stored copies failed verification (spec 3), `scrub_corrupt` | Degraded | `3 stored copies failed verification and cannot be restored` | `Rewindspace found 3 stored copies that failed verification. They cannot be restored.` | `Show` |
| Memory ceiling (P1-FR-73), `memory_ceiling` | Degraded | `Memory limit reached (256 MiB), initial capture is paused` | `Rewindspace reached its memory limit (256 MiB). Initial capture is paused.` | `Why` |
| Quota reached (spec 5), `quota_reached` | Unprotected | With `count`: `History quota reached (5 GiB), new changes to the 12 largest files are not captured`. Without `count` (110% of the quota, no new content is captured): `History quota exceeded (5 GiB), new changes are not captured` | With `count`: `Rewindspace history reached its 5 GiB quota. New changes to the 12 largest files are not captured.` Without: `Rewindspace history is over its 5 GiB quota. New changes are not captured.` | `Open Storage` |
| Retention shortened (Phase 1 5.8), `retention_shortened` | no change | none | warning: `Rewindspace shortened history to 3 days to stay under its 5 GiB quota.` | `Open Storage` |
| Key-file fallback (P1-FR-80), `key_file` | no change | Extra tooltip line: `Encryption key is in a 0600 file: no OS keychain found` | warning, once: `Rewindspace stores its encryption key in a 0600 file because no OS keychain was found.` | `Why` |
| Git objects not hard-linked: store on another filesystem, or a link failed (spec 1.5, T1.2.14, T1.2.19), `git_objects_unprotected` | no change | Extra tooltip line: `Git objects are not protected: Rewindspace cannot hard-link them into its history store` | warning, once: `Rewindspace cannot protect this repository's Git objects because it cannot hard-link them into its history store (for example, the store is on another filesystem). Your files and Git refs are still protected wherever the rest of the workspace is.` | `Why` |
| Store permissions too wide (P1-FR-81, T1.6.1), `store_permissions` | Unprotected | `The history store is not used: a folder or file in it is open to other users or cannot be checked` | `Rewindspace is not capturing changes: a folder or file in its history store is open to other users or cannot be checked (wider than 0700 for folders or 0600 for files, owned by another user, a symbolic link, or a folder it cannot read). Nothing in it was changed.` When a folder is refused with the `store_permissions` error, whose data names the path: `Rewindspace refused its history store: {path} is open to other users or cannot be checked. Nothing in it was changed.` | `Why` |
| macOS does not let the daemon read the folder (spec 7, T1.10.5), `folder_access_denied` | Unprotected | `macOS does not let Rewindspace read this folder. New changes are not captured` | `Rewindspace is not capturing changes in {root}: macOS does not let it read this folder. Allow access in System Settings, Privacy & Security.` When a folder is refused with the `folder_access_denied` error: warning `Rewindspace cannot protect {root}: macOS does not let it read this folder. Allow access in System Settings, Privacy & Security.` | `Why` |
| Service not reachable or stopped (spec 7), extension only | Unprotected | `Background service not reachable` | `Rewindspace is not capturing changes: the background service stopped.` | `Restart`, `Show logs` |
| Store disk full (spec 8), `store_disk_full` | Unprotected | `The disk holding the history is full` | `Rewindspace stopped capturing new changes: the disk holding its history is full. Existing history is kept.` | `Open Storage` |
| Store deleted (spec 8), `store_deleted` | Unprotected | `The history store was deleted. Earlier history is gone` | none (state row below) | |
| Store damaged: `store.toml` missing or not valid (architecture section 4, issue #80), `store_damaged` | Unprotected | `The history store is damaged: its store.toml is missing or not valid. Nothing in it was changed` | `Rewindspace is not capturing changes: its history store is damaged (store.toml is missing or not valid). Nothing in it was changed.` | `Why` |
| A workspace database cannot be read; new folders are refused (`store_damaged` error with reason `workspace_unreadable`, architecture section 4, issue #82), `workspace_unreadable` | no change | Extra tooltip line: `A workspace database in the history store cannot be read, so new folders cannot be protected until it can` | When a folder is refused for this reason: warning `Rewindspace cannot protect this folder yet: a workspace database in its history store cannot be read. Folders already protected are not affected.` | `Why` |
| Folders on an unsupported filesystem inside the workspace (spec 6.3, T1.2.16), `unsupported_subtree` | Degraded | `2 folders are on a filesystem Rewindspace does not support and are not protected: data (tmpfs), win (drvfs)` (at most 3 names, then `and {n} more`). A cloud folder inside the workspace on macOS is listed with `cloud folder` as its type (spec 6.3) | `Rewindspace cannot protect 2 folders in this workspace because they are on a filesystem it does not support. Move them, or exclude them to accept that they are not protected.` | `Why` |
| Unsupported filesystem (spec 6.3), `unsupported_fs` | Unprotected | Per class, see [unsupported filesystems](#unsupported-filesystems), for example `WSL does not report file changes on /mnt/c`, or for a type not tested `Rewindspace has not been tested on tmpfs at /scratch` | Unsupported filesystem row above | `Learn more` |
| Unregistered with its history kept (P1-FR-08, T1.2.17), `unregistered` | Unprotected | `This folder is no longer protected. Its earlier history is kept` | none | |
| Protection turned off by the setting `rewindspace.enabled` false (T1.2.23, owner decision of 2026-12-27), `disabled` | Unprotected | `Protection is turned off for this folder (rewindspace.enabled). New changes are not captured` | none (the user set it) | |
| Folder not registered, extension only | Unprotected | `This folder is not protected` | Register folder row above | `Protect` |

### Unsupported filesystems

One row per class that registration refuses (spec 6.3, P1-FR-02): every type that is not ext4, btrfs or xfs (spec 6.1). The mount classifier (`internal/mounts`, T1.2.2) picks the class from the type of the mount that holds the folder, as `/proc/self/mountinfo` gives it. `{type}` is that type, word for word. `{copy}` fills the Unsupported filesystem notification (`Rewindspace cannot protect {root}: {copy}`), the Timeline welcome, the `reason` of the `unsupported_filesystem` error (T1.2.13) and `rws doctor` (`Not supported: {copy}`). `{reason}` is the status reason when the folder of a registered workspace is on such a filesystem, with the mount point of the example.

| Class (mount types), id | `{copy}` | `{reason}` |
|---|---|---|
| Windows drive in WSL (`drvfs`, or `9p` with `aname=drvfs`), `drvfs` | `WSL does not report file changes on Windows drives. Move the project into the Linux filesystem, for example ~/projects.` | `WSL does not report file changes on /mnt/c` |
| NFS (`nfs`, `nfs4`), `nfs` | `NFS does not report file changes made on other machines. Move the project to a local disk, for example ~/projects.` | `NFS does not report file changes made on other machines to /net/home` |
| SMB or CIFS share (`cifs`, `smb3`, `smbfs`), `smb` | `SMB shares do not report file changes made on other machines. Move the project to a local disk, for example ~/projects.` | `SMB shares do not report file changes made on other machines to /mnt/nas` |
| SSHFS (`fuse.sshfs`), `sshfs` | `SSHFS does not report file changes made on the remote machine. Move the project to a local disk, for example ~/projects.` | `SSHFS does not report file changes made on the remote machine to /home/ana/remote` |
| Other network or cluster filesystem (`ceph`, `afs`, `lustre`, `gpfs`, `beegfs`, `orangefs`, `pvfs2`, `ocfs2`, `gfs2`, `ncpfs`, `coda`, `glusterfs`, `9p` with `trans=tcp` or `trans=rdma`), `network` | `Network filesystems do not report file changes made on other machines. Move the project to a local disk, for example ~/projects.` | `Network filesystems do not report file changes made on other machines to /mnt/ceph` |
| FUSE (`fuse`, `fuseblk`, any other `fuse.<name>`), `fuse` | `FUSE filesystems do not report every file change. Move the project to a supported filesystem, for example ~/projects.` | `FUSE filesystems do not report every file change on /home/ana/gdrive` |
| Any other type, not tested (for example `tmpfs`, `overlay`, `zfs`, `vfat`, `exfat`, `9p` over virtio or a file descriptor without `aname=drvfs`, `virtiofs`, `lxfs`, or a type Rewindspace does not know), `untested` | `Rewindspace has not been tested on {type} and cannot promise that it sees every change there. Move the project to an ext4, btrfs or xfs folder, for example ~/projects.` | `Rewindspace has not been tested on tmpfs at /scratch` |
| Case-sensitive APFS on macOS (deferred, phase 1 macOS section 1), `untested` | `Rewindspace has not been tested on case-sensitive APFS and cannot promise that it sees every change there. Move the project to a volume that is not case-sensitive, for example ~/projects.` | `Rewindspace has not been tested on case-sensitive APFS at /Volumes/Work` |
| iCloud Drive or another cloud folder on macOS (spec 6.3), no class: the filesystem is APFS | `Rewindspace does not protect iCloud Drive or other cloud folders, where a file that is not downloaded cannot be captured. Move the project to a folder outside them, for example ~/projects.` | none (registration refuses it) |

## State Patterns

| Situation | Where | What the user sees |
|---|---|---|
| **No folder open** | Timeline welcome (`viewsWelcome`) | `Open a folder to protect it.` [Open Folder] |
| **Folder not protected** | Timeline welcome | `This folder is not protected. Rewindspace keeps versions of files changed by any tool, including terminal commands.` [Protect This Folder] |
| **Unsupported filesystem** | Timeline welcome | The specific reason (as in the notification) and [Learn more]. No Protect button |
| **Service not reachable** | Timeline welcome, status bar Unprotected | `Rewindspace cannot reach its background service. Nothing is being captured.` [Restart service] [Show logs] |
| **Catching up** | Top row of Timeline | `$(sync~spin) Catching up: 12,400 of 20,000 files captured. Files not yet captured cannot be restored.` |
| **Protected, no changes yet** | Timeline welcome | `No changes yet. Actions appear here as files change.` |
| **Paused** | Top row of Timeline | `$(debug-pause) Paused at 15:02. New changes are not captured.` (time from `paused_at`) [Resume] inline (runs Resume Protection) |
| **Loading a page** | View progress bar (`withProgress` with `viewId`) | No spinner rows, no skeletons |
| **Load error** | Single row | `$(error) Could not load the Timeline: {reason}`. Click retries; context menu has Show logs |
| **Filter matches nothing** | View message (`TreeView.message`) | `No actions match "src/**" in the last 24 h.` [Clear filter] title action |
| **File not protected** | File History view message | `{file} is not protected: {excluded by rule / over 32 MiB / secret file}.` |
| **Barrier gap** | Timeline gap row under the checkpoint | `Checkpoint incomplete: {path} {could not be read (permission denied) / could not be scanned / is on an unsupported filesystem ({type}) / changed moments ago and could not be checked again in time}.`, and for a timeout, which has no path: `Checkpoint incomplete: the workspace was not fully checked in time.` One line per entry of `gaps`, at most 5, then `and {n} more`. Click opens the Protection Report at Coverage |
| **File has no versions yet** | File History view message | `No versions of {file} yet.` |
| **Binary file** | Instead of a diff | Info message `{file} is binary (2.1 MiB, hash 9f3a…). No diff available.` [Restore to a copy...] |
| **Secret file** | Instead of a diff | Row shows `lock`; inline action `$(eye) Reveal diff`. Diff opens only after that click |
| **Corrupt object** | File row, report | `circle-slash` row, reason `copy failed verification`; excluded from restore offers |
| **Store deleted** | Status bar Unprotected, report | `The history store was deleted. Earlier history is gone.` |

## Interaction Primitives

- **Click:** action row expands; file row opens the diff (version vs current); gap row does nothing; status bar opens the report.
- **Every inline action has a twin** in the context menu and the Command Palette, so nothing depends on hover.
- **Pickers use QuickPick:** Restore Workspace To... (checkpoints and recent actions, newest first, time and label), Restore File To... (versions), Choose files... (`canPickMany`, conflicts and not-restorable files shown disabled with reason).
- **Diff editor:** read-only left side from the `rewindspace:` scheme. Title `auth.py (15:40:12) ↔ current`.
- **Restore defaults:** conflicts skipped, files created after the point kept. `Exact` and `Overwrite` are explicit choices with their own confirmation.
- **Undo restore** sits on the completion notification and on the restore row. It covers the paths the pre-restore checkpoint captured (spec 4.3).
- **Pause Protection, Resume Protection and Create Checkpoint** act on the workspace folder of the active editor. In a multi-root workspace with no active editor in a registered folder, they ask with a QuickPick of the registered folders.
- **Settings** live under `rewindspace.*` in the native Settings editor. No custom settings UI.

## Accessibility Floor

No formal WCAG target is opted in; the floor below is required.

- **Keyboard:** every action reachable without a mouse (tree navigation, context menu key, Command Palette). Webview controls in Tab order with a visible `focusBorder` ring.
- **Screen readers:** `accessibilityInformation` on the status bar item and every tree item, written as a full sentence (see [DESIGN.md](DESIGN.md#components)). Progress uses `withProgress` so VS Code announces it. Report webview uses real headings, `<table>` with `<th>`, and `aria-live="polite"` on the status line.
- **Never color alone:** state is always icon plus words. Spinning icons carry no meaning the text does not also carry.
- **Themes:** checked before each release in Dark Modern, Light Modern, Dark High Contrast and Light High Contrast.

## Key Flows

### Flow 1 - Undo an agent's `rm -rf` (Linh, a student, Phase 1)

1. Linh opens a project. Notification `Protect this folder? About 3,100 files, 45.3 MiB.` They choose `Protect`, then `No` for secret files. Status bar shows `Catching up 40%`, then `Protected · 0.2 s`.
2. An agent runs `rm -rf src/ data/` in the terminal. The action closes.
3. **Climax:** warning `Terminal command deleted 214 files (38.2 MiB). 198 can be restored, 16 were never captured.` They choose `Restore 198 files`.
4. Preview modal shows 198 files, 0 conflicts, 16 without copy. They confirm.
5. Progress `Restoring 198 files`, then `Restored 198 files.` with `Undo restore`.
6. The Timeline shows the terminal row and a restore row above it; the 16 lost files are listed under the terminal row with reason `excluded` or `never captured`.
- **Failure path:** disk full during restore shows the error row of the notification table; `Resume` continues after space is freed.

### Flow 2 - Restore the workspace with a conflict (Sam, a solo developer, Phase 1)

1. Sam runs **Restore Workspace To...** and picks `15:40 checkpoint: before refactor` in the QuickPick.
2. Preview: `Restore 41 files to 15:40:00?` with `1 file changed since its last capture and will be skipped`. The 40 other files changed after 15:40 too; reverting them is the point of the restore, so they are normal items. Only `src/auth.py`, edited again before Rewindspace captured it, differs from the plan's expected state. Sam confirms.
3. Result: `Restored 40 files. 1 was skipped because it changed since the plan or its last capture.` Sam chooses `Show skipped`.
4. The restore row expands to `src/auth.py  changed since the plan or its last capture, skipped`. Sam opens its diff, decides, and runs `Overwrite` from the row, confirming the modal.
- **Failure path:** VS Code crashes mid-restore; on restart the daemon resumes it and the extension shows the interrupted-restore notification.

### Flow 3 - Degraded protection (Sam, Phase 1)

1. A large monorepo exceeds the inotify limit. Status bar turns to `$(warning) Degraded` with the warning background.
2. One notification: `Rewindspace cannot watch 1,204 folders (inotify limit). They are checked every 30 s instead.` Sam chooses `How to fix`, which opens the report at the Coverage section with the exact command to raise the limit.
3. After the limit is raised and protection recovers, the status bar returns to Protected and the Timeline keeps a gap row for the degraded period.

## Assumptions

- **Status bar before first daemon answer:** hidden for up to 2 s, then Unprotected `Background service not reachable`. Confirmed by the owner on 2026-12-24.
- **Unregistered folder** maps to the Unprotected state, so the status bar stays within the five spec states. Confirmed by the owner on 2026-12-24.
- **Restore cannot be cancelled** once writing starts: a journaled restore finishes or rolls back; Cancel exists only at the preview. Confirmed by the owner on 2026-12-24.
- **Risky notification rate limit:** 3 per 60 s per workspace, then only the Timeline badge counts (P1-FR-46). Confirmed by the owner on 2026-12-24. Sliding window, badge cleared when the Timeline view opens: decided in issue #4.
- **Pause details** (survives restart, risky actions still notified with `changes made after the pause were not saved`, checkpoints refused, target folder rule) and **skip when the current state cannot be saved:** provisional decisions of 2026-12-24 (spec sections 4.3 and 7); the owner can override them.
- **No formal WCAG level;** tested in Light Modern, Dark Modern and both High Contrast themes. Confirmed by the owner on 2026-12-24.
- **Pause and Resume commands** in Phase 1 (P1-FR-93). Confirmed by the owner on 2026-12-24.
- **Example names** (Linh, Sam) and numbers are illustrative.
