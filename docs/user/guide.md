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

Rewindspace is not on the VS Code Marketplace or Open VSX yet. Build the package from the repository, as [Package the VSIX](../../CONTRIBUTING.md#package-the-vsix) in CONTRIBUTING describes, then install it from a terminal (on WSL2, a terminal of the Remote - WSL window):

```
code --install-extension rewindspace-linux-x64.vsix
```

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
| `rewindspace.maxFileSizeMiB` | `32` | The per-file size limit. Stored, but capture does not apply it yet: see [Large files](limitations.md#large-files) |
| `rewindspace.enabled` | `true` | Stored, but capture does not apply it yet. Use Pause Protection instead |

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
| `Checkpoint` | A checkpoint you created (coming, with Create Checkpoint) |

Each row says how many files were created, modified and deleted, and how many can be restored. Expand a row to see each file. A file that cannot be restored shows why, for example `never captured`, `excluded` or `over the size limit`.

The level of an action is in words, with its code in the tooltip:

- `best-effort` (L1): changes captured as they happened. A version can be missed if a file changed again before Rewindspace read it.
- `checkpoint` (L2): a checkpoint whose files were all stored. No checkpoint row appears today; checkpoint rows, with this level when the checkpoint covered every file, come with Create Checkpoint.
- `not copied` (L0): nothing was stored.
- `verified copy` (L3) is the level of one stored version, shown in File History (coming).

[Guarantees](guarantees.md#protection-levels) explains each level.

Use the filter button in the view title to filter by path (glob), kind and time range. Command lines are shown with known token shapes masked, such as `ghp_…` and `sk-…`.

## Risky actions

When one action deletes at least 20 files, or changes at least 50 MiB, Rewindspace warns you, for example:

`Terminal command deleted 214 files (38.2 MiB). 198 can be restored, 16 were never captured.`

- **Show** opens the action in the Timeline, expanded, so you see which files cannot be restored and why.
- **Why** (when no file was captured) opens the Coverage section of the Protection Report.
- **Restore 198 files** needs the restore preview, which is coming. For now the button says that restoring from a notification is not available yet.

You get at most 3 of these notifications per folder in any 60 s. After that, the Timeline view shows a badge with the count of actions not reviewed. Opening the Timeline clears it.

The thresholds are the `rewindspace.riskyAction.*` settings.

## Restore

The restore engine is built and tested, and the restore demo uses it. The way to start a restore from your own folders, the restore preview, is **coming**. When it lands, every restore will go through it: it lists the files to write, the files that changed after the action (skipped, never overwritten), and the files with no copy. The current state is saved first, so you can undo the restore. [Restore](guarantees.md#restore) in Guarantees states the rules.

### Try the restore demo

**Rewindspace: Try the Restore Demo** shows a restore from start to end without touching your folders:

1. It creates a temporary folder and protects it.
2. It saves `demo.txt` there, then deletes it.
3. It finds the delete on that folder's Timeline and undoes it.
4. It checks that `demo.txt` is back with the same text.
5. It stops protecting the temporary folder, deletes its history and removes the folder.

A message then says how each step went. The walkthrough **Get Started with Rewindspace** (Help, then Welcome) has the demo and a short tour.

## Pause protection

**Rewindspace: Pause Protection** stops capture for one folder, for example while a tool rewrites thousands of generated files. It acts on the folder of the active editor; in a multi-root window with no such editor, it asks which folder.

While paused:

- The status bar shows `Paused`; its tooltip gives the time you paused.
- Nothing is read or stored. Every change is `not copied`.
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

- **File History** view: every version of the current file, with diffs against the current file or another version.
- **Restore preview**, Undo restore, and restoring from a risky notification or the Timeline.
- **Rewindspace: Create Checkpoint**, a checkpoint with a label.
- A command to protect a folder later, and a command to stop protecting a folder.
- Recovery from the command line: `rws timeline`, `rws history`, `rws restore`.
- Gap rows on the Timeline, and the storage details above.
- Publication on the VS Code Marketplace and Open VSX.

[Limitations](limitations.md) lists what else is not done yet.
