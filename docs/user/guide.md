# Rewindspace user guide

Rewindspace keeps versions of the files in a folder you protect, whoever changes them: you in the editor, a terminal command, Git, or an AI coding agent. It runs on your machine only. It needs no account, no cloud and no AI service.

This guide is for developers who install the extension. The other user pages:

- [Guarantees](guarantees.md): what Rewindspace promises, and what it does not.
- [Limitations](limitations.md): what it cannot do, or does not do yet.
- [Privacy](privacy.md): what it stores, where, how it is encrypted, and how to delete it.

Rewindspace is in development. This guide describes what the current development version does. Parts that are not built yet are marked **coming**; [Coming next](#coming-next) lists them.

## Requirements

- Linux x86_64 with kernel 5.10 or newer, or WSL2 on Windows.
- VS Code 1.140 or newer. On WSL2, use a Remote - WSL window.
- The folder must be on a local ext4, btrfs or xfs filesystem. On WSL2, keep the project in the Linux filesystem (for example `~/projects`), not under `/mnt/c`.

macOS and native Windows are not supported yet.

## Install

Rewindspace is a pre-release on the [VS Code Marketplace](https://marketplace.visualstudio.com/items?itemName=henryng15.rewindspace) and on [Open VSX](https://open-vsx.org/extension/henryng15/rewindspace). In the Extensions view, search for `Rewindspace` and choose **Install**. On WSL2, install it in the Remote - WSL window, so it runs on the Linux side. From a terminal (on WSL2, a terminal of the Remote - WSL window):

```
code --install-extension henryng15.rewindspace --pre-release
```

To install by hand, download `rewindspace-linux-x64.vsix` from the [GitHub releases](https://github.com/henryng15/rewindspace/releases), or build it as [Package the VSIX](../../CONTRIBUTING.md#package-the-vsix) in CONTRIBUTING describes, then run:

```
code --install-extension rewindspace-linux-x64.vsix
```

Each GitHub release also holds `SHA256SUMS` and a Sigstore signature (`.sigstore.json`) for the VSIX and for each binary. To check a download, run `sha256sum -c --ignore-missing SHA256SUMS` in its folder, and check its signature with `cosign verify-blob` as [Release](../../CONTRIBUTING.md#release) in CONTRIBUTING shows.

Reload the window. The package holds two programs:

- `rewindspaced`, the background service. The extension starts it when it is not running. It keeps running when you close VS Code, so changes are still captured. It is not started at login: after a reboot it starts again when you open VS Code.
- `rws`, the command line tool (see [Command line](#command-line)). It is in the `bin/linux-x64/` folder of the installed extension. You can also build it with `go build ./cmd/rws`.

## Protect a folder

When you open a folder, Rewindspace checks its filesystem and asks:

`Protect this folder? About 20,000 files, 340.0 MiB.`

- **Protect:** Rewindspace starts protecting the folder and remembers your answer.
- **Not now:** you are asked again the next time you open a window.
- **Never:** you are not asked again for this folder. There is no command yet to protect it later (coming).

After `Protect`, it asks about secret files:

`Protect secret files? They are stored encrypted on this machine only.`

Files such as `.env`, `*.pem` and `id_rsa` stay excluded unless you choose `Yes`. The setting `rewindspace.protectSecrets` answers this question for you: `true` or `false` skips it. See [Secret files](privacy.md#secret-files) for what each choice means.

In a multi-root window, each folder is asked in turn, by name.

If the folder is on a filesystem Rewindspace does not support, it says why instead of asking, for example:

`Rewindspace cannot protect /mnt/c/work/app: WSL does not report file changes on Windows drives. Move the project into the Linux filesystem, for example ~/projects.`

See [Filesystems](limitations.md#filesystems) for the full list.

### The first scan

Right after you protect a folder, Rewindspace reads every file in scope. The status bar shows `Catching up` with a percentage. Untracked and ignored files go first, since Git cannot bring them back; clean tracked files go last. A file that was not read yet cannot be restored.

## What is protected

A file is protected when all of these hold:

- It is inside a folder you protect.
- That folder is on a supported filesystem.
- No exclude rule matches it.
- It is a regular file or a symlink. A symlink is stored as its target text and never followed.

Excluded by default: `node_modules/`; `.venv/`, `venv/` and `env/` when they contain `pyvenv.cfg`; `__pycache__/`, `.pytest_cache/`, `.mypy_cache/` and `.ruff_cache/`; `target/` next to a `Cargo.toml`; `.next/`, `.turbo/`, `.nuxt/`, `.parcel-cache/` and `.gradle/`. Folders such as `dist/`, `build/` and `out/` are protected, since they can hold hand-made files; exclude them yourself if you want.

The small files of `.git/` (`HEAD`, `config`, `index`, refs, logs) are versioned like other files. Git object files are protected by hard links, not copies, so they cost no space while Git keeps them. This needs the history store on the same filesystem as the folder.

The exact rules are in [Guarantees](guarantees.md#what-is-in-scope). What is never protected is in [Limitations](limitations.md#what-is-never-protected).

## Settings

All settings are per folder, under `rewindspace.*` in the Settings editor.

| Setting | Default | What it does |
|---|---|---|
| `rewindspace.exclude` | `[]` | More paths not to protect, in `.gitignore` syntax |
| `rewindspace.protectSecrets` | `null` | `true` or `false` answers the secret files question; `null` asks |
| `rewindspace.protectGitDir` | `true` | `false` stores nothing from `.git/`; Git operations are still detected |
| `rewindspace.retentionDays` | `7` | Days of history to keep (see [History length](limitations.md#history-length)) |
| `rewindspace.quotaGiB` | `null` | Disk space the history of the folder may use; `null` means 5 GiB or 10% of the free space when the folder was protected, whichever is smaller |
| `rewindspace.riskyAction.minDeletedFiles` | `20` | Warn about an action that deletes at least this many files |
| `rewindspace.riskyAction.minChangedMiB` | `50` | Warn about an action that changes at least this many MiB |
| `rewindspace.maxFileSizeMiB` | `32` | The per-file size limit, from 1 to 1024 (1 GiB): see [Large files](limitations.md#large-files) |
| `rewindspace.enabled` | `true` | `false` turns protection off for the folder: nothing is captured, no risky action is reported and the status is Unprotected, until you set it back to `true`. For a short break, Pause Protection keeps reporting risky actions |

A change of `exclude` applies a moment after you make it. Versions stored before it stay in history until they expire or you purge the history.

## The status bar

The Rewindspace item in the status bar shows one state. In a multi-root window it shows the worst state of the folders, and the tooltip lists each one.

| Text | Meaning |
|---|---|
| `Protected · 0.3 s` | New changes become durable in about 0.3 s (p99 capture lag) |
| `Catching up 62%` | The first scan, or a scan after a restart or a resume, is running. Files not yet captured cannot be restored |
| `Degraded` | Some changes may not be captured. The tooltip says why |
| `Paused` | You paused protection. New changes are not captured until you resume |
| `Unprotected` | New changes are not captured. The tooltip says why |

Rewindspace never says a folder is "safe". It says what it captured and what it did not.

Click the item, or run **Rewindspace: Show Protection Report**, to open the Protection Report. It has four sections:

- **Status:** the state of each folder and why.
- **Coverage:** folders excluded by your rules, unwatched folders and folders on an unsupported filesystem.
- **Gaps:** how many periods in the last 24 hours were not Protected.
- **Storage:** history size, quota and retention.

When protection is Degraded or Unprotected, a notification says why, once per cause per window session. Its button opens the report at the section that explains it.

## The Timeline

Open the Rewindspace icon in the activity bar. The **Timeline** view lists actions, newest first:

| Row | What it groups |
|---|---|
| `Terminal` | Files changed while a command ran in a VS Code terminal, with the command line |
| `Git` | A checkout, merge, rebase or reset, with Git's own description of it |
| `Editor` | Files saved in VS Code |
| `External` | Files changed by another program |
| `Restore` | The files a restore wrote |
| `Checkpoint` | A checkpoint you created with [Create Checkpoint](#create-a-checkpoint), with its label |

Each row says how many files were created, modified and deleted, and how many can be restored. Expand a row to see each file. A file that cannot be restored shows why, for example `never captured`, `excluded` or `over the size limit`. Right-click a row with files that can be restored and choose **Undo this action** to open the [restore preview](#restore).

An action taken while protection was paused is listed too, once it ends. Its level is `not copied`, and its row counts the files that have a copy from before the pause, for example `198 of 214 have a pre-pause copy`.

The level of an action is in words, with its code in the tooltip:

- `best-effort` (L1): changes captured as they happened. A version can be missed if a file changed again before Rewindspace read it.
- `checkpoint` (L2): a checkpoint whose files were all stored. A checkpoint that could not check every file is `best-effort`.
- `not copied` (L0): nothing was stored, as for an action taken while paused.
- `verified copy` (L3) is the level of one stored version a restore can put back, shown in [File History](#file-history).

[Guarantees](guarantees.md#protection-levels) explains each level.

Use the filter button in the view title to filter by path (glob), kind and time range. Command lines are shown with known token shapes masked, such as `ghp_…` and `sk-…`.

## File History

The **File History** view, under the Timeline, lists the versions of the file in the active editor, newest first. **Rewindspace: Show File History** (also in the explorer and editor tab context menus) shows another file. Each row gives the time with seconds, what happened (`Created`, `Modified`, `Deleted`, or `Not captured: newer change at 15:42:07` for a change Rewindspace knows it missed), the size, the action and the level: `verified copy` for a version a restore can put back, `not copied` with the reason for one it cannot.

- Click a row, or its **Diff** button, to compare that version with the current file. The context menu adds **Diff with Previous Version** and **Diff with Version...**.
- A binary file opens no diff: a message gives its size and hash and offers **Restore to a copy...**.
- A file that matches a secret pattern shows a lock; its content stays hidden until you click **Reveal diff**.
- A secret file you did not opt in reads, for example, `.env is not protected: secret file.`: Rewindspace keeps no version of it (see [Secret files](privacy.md#secret-files)).
- **Restore This Version** (context menu) puts that version back in place, through the [restore preview](#restore): `Restore 1 file to 15:41:58?`. If the file changed since its last capture, it is skipped, not overwritten. **Undo restore** brings back what was there.
- **Restore to a copy...** writes that version to a new file and leaves the file as it is. It asks the path, inside the folder, and suggests the name with the capture time, for example `src/auth-2026-12-27-154158.py`. A path that already exists is refused with a message, and nothing is written. The preview reads `Restore a copy from 15:41:58 to src/auth-2026-12-27-154158.py?`.

A version that cannot be restored (its copy failed verification, or it is older than the retention) has no diff and no restore.

## Risky actions

When one action deletes at least 20 files, or changes at least 50 MiB, Rewindspace warns you, for example:

`Terminal command deleted 214 files (38.2 MiB). 198 can be restored, 16 were never captured.`

Files that cannot be restored are counted by reason: those never captured, those changed by a later action (undo skips them, so they stay as they are now), and all others together, for which **Show** tells why.

- **Show** opens the action in the Timeline, expanded, so you see which files cannot be restored and why.
- **Why** (when none can be restored and some were never captured) opens the Coverage section of the Protection Report.
- **Restore 198 files** opens the [restore preview](#restore) of the action's undo. Nothing is written before you confirm.
- **Resume and review** (for an action taken while paused) resumes protection, waits for the scan of what changed while paused, then opens the preview of that action's undo: `Bring back 150 files as they were before the pause (15:02)?`

You get at most 3 of these notifications per folder in any 60 s. After that, the Timeline view shows a badge with the count of actions not reviewed. Opening the Timeline clears it.

The thresholds are the `rewindspace.riskyAction.*` settings.

## Restore

Every restore goes through the **restore preview**, a dialog that opens before anything is written, for example:

`Restore 198 files to 15:41:58?` `38.2 MiB will be written. 2 files changed after this action and will be skipped. 16 files have no copy. The current state is saved first, so you can undo this restore.`

It counts the files to write and to delete, the files that changed after the action (skipped, never overwritten), the files with no copy, and the files that appeared during the action that it keeps because Rewindspace cannot be sure they were not there before (delete them yourself if you do not want them). **Choose files...** lists every file so you can restore only some of them. Open it from a risky notification or from **Undo this action** on a Timeline row.

While a restore runs, a notification shows its progress, and the Timeline shows its row at the top, for example `Restoring 120 of 198 files`. When it ends:

- `Restored 198 files.` Its row offers **Undo restore**, which opens the preview of putting back the state saved before the restore. Files skipped as conflicts are listed under the row.
- `Restore stopped at 120 of 198 files: the disk is full. Restored files stay restored; the rest are unchanged.` The row stays as a **failed restore**, with **Resume** to finish it and **Undo restore** to put back what it already wrote. Until you do one of them, nothing is removed from that folder's history.
- If the background service stops during a restore, you are told the Undo did not finish. When the service starts again it finishes or undoes the restore where it can, and you are told what it did; if it had not started, you are told no file was changed. If the service stopped before it named the restore to VS Code, VS Code cannot tell which restore was yours: the row says the state is not known, and the Timeline shows any `Restore` action. If the service is only slow to answer, the row says the state is not known: a finished restore shows as a `Restore` action on the Timeline.

The Timeline keeps the restore rows of the current window session. [Restore](guarantees.md#restore) in Guarantees states the rules.

### Try the restore demo

**Rewindspace: Try the Restore Demo** shows a restore from start to end without touching your folders:

1. It creates a temporary folder and protects it.
2. It saves `demo.txt` there, then deletes it.
3. It finds the delete on that folder's Timeline and undoes it.
4. It checks that `demo.txt` is back with the same text.
5. It stops protecting the temporary folder, deletes its history and removes the folder.

A message then says how each step went. The walkthrough **Get Started with Rewindspace** (Help, then Welcome) has the demo and a short tour.

## Create a checkpoint

**Rewindspace: Create Checkpoint** records a named moment of one folder, for example before you let a tool rewrite your code. It picks the folder as Pause Protection does: the folder of the active editor; in a multi-root window with no such editor, it asks which folder. It then asks for a label, which you can leave empty. Press Escape to cancel.

Rewindspace first checks the whole folder and stores every changed file (see [Checkpoints](guarantees.md#checkpoints)), which can take a few seconds; a notification shows `Creating a checkpoint of app...` meanwhile, and running the command again for that folder does nothing until it is done. A message then names the level:

- `Created checkpoint "before refactor" for app. Level: checkpoint.` when every file was checked.
- `Level: best-effort.`, followed by what could not be checked, for example `Checkpoint incomplete: secret could not be read (permission denied).` It lists at most 5 such files or folders, then how many more.

The checkpoint shows on the Timeline at once, as a `Checkpoint` row with its label and level. A label is at most 256 bytes and has no control characters; Rewindspace says why when it refuses one. While protection is paused, no checkpoint is created and the message offers Resume.

Restoring a folder to a checkpoint is not in the current version.

## Pause protection

**Rewindspace: Pause Protection** stops capture for one folder, for example while a tool rewrites thousands of generated files. It acts on the folder of the active editor; in a multi-root window with no such editor, it asks which folder.

While paused:

- The status bar shows `Paused`; its tooltip gives the time you paused.
- Nothing is read or stored. Every change is `not copied`.
- Each action is still listed on the Timeline once it ends, marked `not copied`, with how many of its files have a copy from before the pause.
- A command that deletes many files is still reported, with how many of its files have a copy from before the pause. Changes made after the pause were not saved.
- Checkpoints and restores are refused until you resume.
- The pause stays after VS Code or the background service restarts.

**Rewindspace: Resume Protection** resumes it. Rewindspace first scans the folder for what changed while paused (`Catching up`), then returns to Protected. The Timeline shows a `Paused` row with a Resume button while a folder is paused.

## Delete history

**Rewindspace: Purge History** deletes the history of a folder after you confirm. It cannot be undone. Your files are not changed, and the folder stays protected. See [Deleting history](privacy.md#deleting-history) for the details and the command line form.

## Storage

The **Storage** view, under the Rewindspace icon in the activity bar, shows, per folder, how much space the history uses, the quota and the retention. **Rewindspace: Open Storage** opens it. The top paths by history size and `Free space now` are coming.

## Command line

`rws` works without VS Code. Commands that exist today:

| Command | What it does |
|---|---|
| `rws status` | Shows the running background service: version, uptime, pid. Exits 1 if it is not running |
| `rws doctor [path]` | Checks this machine and the filesystem of `path` (default: the current folder): kernel, WSL, filesystem, inotify limits, keychain, store folder |
| `rws fsck [--reindex]` | Checks every stored copy in the history store. Stop the background service first. `--reindex` rebuilds the object index from the stored data before the check |
| `rws purge --workspace <folder>` or `rws purge --all` | Deletes history after you type `yes` (see [Deleting history](privacy.md#deleting-history)) |
| `rws key export <file>` | Writes a copy of the encryption key, after you type `yes` (see [Backing up the key](privacy.md#backing-up-the-key)) |
| `rws key import <file>` | Puts back a key that `rws key export` wrote, when the key of the store is lost. Stop the background service first |

`rws doctor` is the first thing to run when a folder is refused or protection is Degraded. Recovery from the command line (`rws timeline`, `rws history`, `rws restore`) is coming.

## Where files are kept

| What | Where |
|---|---|
| History store | `~/.local/share/rewindspace` (`$XDG_DATA_HOME/rewindspace`) |
| Background service log | `~/.local/state/rewindspace/logs/daemon.log` (`$XDG_STATE_HOME/rewindspace/logs`) |

The history store is outside your folders, so deleting a folder does not delete its history. [Privacy](privacy.md#where-it-is-stored) has the full list.

## Coming next

These are planned for the Phase 1 beta and are not in the current version:

- **Rewindspace: Restore File To...**, a list of the versions of the current file to restore one from.
- **Rewindspace: Restore Workspace To...**, to restore a folder to a checkpoint.
- A command to protect a folder later, and a command to stop protecting a folder.
- Recovery from the command line: `rws timeline`, `rws history`, `rws restore`.
- Gap rows on the Timeline, and the storage details above.

[Limitations](limitations.md) lists what else is not done yet.
