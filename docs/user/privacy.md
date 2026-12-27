# Privacy

Rewindspace keeps a history of your workspace on your own machine. This page says what it stores, where, how the store is protected, how to delete it, and what it does not protect. The contract behind every statement here is [Protection guarantees](../01-protection-guarantees.md); where this page and that file differ, that file wins.

Rewindspace is in development. Some parts below are not built yet; [Development status](#development-status) lists them.

The other user pages: the [user guide](guide.md), [Guarantees](guarantees.md) and [Limitations](limitations.md).

## What Rewindspace stores

- **Versions of your files.** Each time a file in a protected folder changes, the daemon stores its content. A deleted file gets a deletion marker that points back to its last stored content. A symlink is stored as its target text and is never followed. With each version it stores the size, the mode bits, the modification and change times and the inode number. Only files in scope are stored: inside a folder you chose to protect, not excluded by a rule (`node_modules/` and other rebuildable folders are excluded by default, and you can add rules with `rewindspace.exclude`), and at most 32 MiB by default.
- **Your Git folder.** The small files of `.git/` (`HEAD`, `config`, `index`, refs, logs) are stored as versions like other files. Git object files are not copied: the store keeps hard links to them, so they stay alive after `git gc` deletes them. Set `rewindspace.protectGitDir` to `false` to store nothing from `.git/`.
- **Timeline events.** To group changes into actions such as "terminal command" or "Git checkout", Rewindspace records where a change came from and when: saves in VS Code, terminal commands from VS Code shell integration (the command line, its working folder, its start and end times and its exit code), Git operations (with the newest line of `.git/logs/HEAD`, for example "checkout: moving from main to fix"), the branch and commit that VS Code reports when HEAD changes, and other changes on disk. These events are recorded while protection is paused too, since they hold no file content.
- **Command lines.** They are stored encrypted (see below) and shown with known token shapes masked: GitHub tokens (`ghp_…` and similar, `github_pat_…`), `sk-…` keys, AWS keys (`AKIA…`, `ASIA…`), Slack tokens (`xox…`) and long base64 strings after `=`. Masking applies only to what is shown; the stored line is unchanged. A secret of another shape, for example a password after a space, is not masked.
- **File paths.** The workspace root and the path of every stored file are kept as plain text, so that history can be searched.

Rewindspace stores nothing from outside the folders you protect.

## Where it is stored

| What | Where (Linux) |
|---|---|
| History store | `$XDG_DATA_HOME/rewindspace`, by default `~/.local/share/rewindspace` |
| Daemon socket and lock | `$XDG_RUNTIME_DIR/rewindspace`, or `~/.local/state/rewindspace/run` |
| Daemon log | `$XDG_STATE_HOME/rewindspace/logs`, by default `~/.local/state/rewindspace/logs` |

- The store is outside your workspace. Deleting the workspace folder does **not** delete its history; use [Purge](#deleting-history).
- The store keeps one folder per workspace with its metadata database and its pack files, which hold the stored content.
- The daemon log can contain the paths of your protected folders and of files in them, and the values of settings such as `rewindspace.exclude`. The log file has mode `0600`. It is kept with no time limit, and Purge does not delete it; to remove it, delete `daemon.log` in the log folder above.
- Only your user account can connect to the daemon: its socket has mode `0600`.
- Only your user account can read the store: its folders have mode `0700` and its files `0600`. Git object files linked into it keep the mode Git gave them (normally `0444`), inside `0700` folders. Each time the daemon starts and each time a folder is registered, it checks the whole store. If a folder or file in it is open to other users, belongs to another user, is a symbolic link or is a folder the daemon cannot read, the daemon stops using the store and shows "The history store is not used: a folder or file in it is open to other users or cannot be checked" until it is fixed. It never changes the modes itself.

## Encryption at rest

- **File content** is encrypted with XChaCha20-Poly1305 before it is written to a pack file. A changed or damaged record fails authentication when it is read, and Rewindspace does not offer it for restore.
- **Timeline event data**, which can contain command lines, is encrypted the same way. Each encrypted value is bound to its own record, so it cannot be moved to another record or workspace without failing authentication.
- **Timeline labels** are encrypted the same way, with a key of their own: the command line of a terminal command, the label of a Git operation (the newest line of `.git/logs/HEAD`, which can be a commit message), and every other label of an action on the Timeline. Each is bound to its own action.
- **Not encrypted:** only file content, timeline event data, command lines and timeline labels are encrypted. Everything else in the metadata database is plain text: file paths, sizes, mode bits, times and inode numbers, when each version was stored, the kind and times of each action on the Timeline and which versions it holds, and settings such as exclude rules. Git object files linked into the store stay exactly as Git wrote them, which is not encrypted.

**The key.** When the store is created, Rewindspace makes a random 32-byte master key and puts it in your OS keychain (Secret Service, service name `rewindspace`). If no keychain is available, the key goes to `keys/master.key` inside the store, with mode `0600`, and VS Code warns once: "Rewindspace stores its encryption key in a 0600 file because no OS keychain was found." In that case a copy of the whole store folder includes the key, so encryption does not protect that copy.

**Losing the key means losing your history.** Rewindspace never replaces a lost key with a new one, because a new key cannot read the old history. You can keep a copy of the key, see [Backing up the key](#backing-up-the-key).

## Backing up the key

The key can be lost: a keychain reset or a new login keyring loses it, and so does deleting `keys/master.key` or restoring the store folder from a backup without it. A copy of the key, kept somewhere else, lets you read the history again.

**The trade-off.** The copy is the key itself. Anyone who has the file and a copy of the store can read every stored file version, command line and timeline label of every protected folder. Without a copy, a lost key loses the history; with one, the copy needs the same care as a password. Keep it away from the store and from this computer, for example on a USB stick in a drawer or in a password manager, and do not put it in a protected folder, a Git repository or a synced folder.

**Export.** In a terminal, run `rws key export <file>`, for example `rws key export /media/usb/rewindspace.key`. It asks first: "Anyone who has this file can read the history of every protected folder." Type `yes` to write the file. It writes a new file with mode `0600`, readable only by you, and never prints the key. A USB stick formatted as FAT or exFAT does not keep file modes: then the file is readable by whoever can read the stick, and the command warns you to keep it safe. It refuses a file that already exists, a file inside a protected folder, whose history would keep the key, and a file inside the store folder itself. With the key in your keychain, the keychain may ask you to unlock it.

**Import.** If Rewindspace reports that the key of the store is lost, stop the daemon and run `rws key import <file>` with the file you exported. It checks that the file is a whole key file and that the key opens your history, then installs it as `keys/master.key` in the store; start Rewindspace again to use it. It also works when the key was in a keychain that no longer answers. It changes nothing when the key of the store still works, when the file is damaged, when the key belongs to another store, or when the store holds no stored file version to check the key against: then there is no history to recover, and you can start over by stopping Rewindspace and moving the store folder away. After an import the key stays in that file, not in the keychain, with the warning about a key in a file.

Moving the key between the keychain and a file is not offered.

## Secret files

Files that often hold secrets (`.env`, `.env.*`, `*.pem`, `*.key`, `id_rsa*`, `id_ed25519*`, `*.p12`, `credentials*.json`, `.npmrc`, `.pypirc`) are **not stored until you decide**.

- When you first protect a folder, VS Code asks once: "Protect secret files? They are stored encrypted on this machine only."
- If you do not answer or choose No, they stay excluded, and the status bar tooltip says "secret files not protected".
- If you choose Yes, they are stored encrypted like every other file. Their diffs stay hidden until you click Reveal diff, and they are never included in any export, trace or MCP response.
- **Secrets committed to Git are not covered by this choice.** Git keeps the content of a committed `.env` or `id_rsa` in `.git/objects`, and Rewindspace hard-links those object files into the store, unencrypted, whatever you chose above. If you remove the secret from Git history (for example with `git filter-repo` and `git gc`), the store still keeps it until [retention](#how-long-history-is-kept) expires or you [purge](#deleting-history). Set `rewindspace.protectGitDir` to `false` to keep Git objects out of the store.

## No network

- The daemon makes no network calls. A test runs it in a network namespace with no working network interface, under a filter that stops it on the first network socket it opens, and checks that it still registers a folder, captures changes and answers requests.
- The VS Code extension and the `rws` command talk to the daemon only through its local socket. The extension has no network code.
- Rewindspace collects no telemetry. VS Code itself has its own telemetry settings, which Rewindspace does not change.

## How long history is kept

- The newest stored version of every file that still exists is always kept, however old it is, until you delete the history.
- An older version can be removed once the retention period (7 days by default) has passed since a newer version replaced it.
- The last stored version of a deleted file is kept for up to the retention period after the deletion. The file's name and the time it was deleted are kept after that, until you purge the history, so the Timeline can tell a recreated file from a changed one.
- Every checkpoint keeps the state of every file at its moment for 30 days. This includes the checkpoints Rewindspace takes on its own, such as the one taken before each restore, not only the ones you create.
- While a restore of a workspace is unfinished, nothing is removed from that workspace's history. A failed restore stays unfinished until you resume it or undo it.
- History has a disk quota: by default 5 GiB or 10% of the free space when the folder was registered, whichever is smaller. When history reaches the quota, Rewindspace first removes expired data. If it is still over the quota, it shortens retention to 3 days and then to 1 day, and stops storing new changes of the largest files; the status and a notification say so. The newest version of an existing file is never removed for the quota.
- Removing expired versions does not erase their bytes at once. A pack file is rewritten without them only when less than half of it is still in use, so expired content can stay on disk, encrypted, for a while.
- A hard link to a Git object that Git has deleted is released when retention expires.

## Deleting history

- **Purge** deletes the history (stored versions and the timeline) of one folder or of all folders, after you confirm. It cannot be undone. In VS Code, run **Rewindspace: Purge History**; it asks first, for example "Delete all history for app? 1.2 GiB of versions will be deleted. This cannot be undone." On the command line, run `rws purge --workspace <folder>` or `rws purge --all` in a terminal and type `yes` to confirm; `--workspace` also works for a folder you already deleted. `--all` also removes the leftover history of folders that are no longer protected, including the history you kept when you stopped protecting a folder. Your workspace files are never changed. The folder stays protected with its settings, so unless protection is paused, the files that are in it now are stored again right after the purge.
- **Stop Protecting** a folder lets you keep its history or delete it, and stops storing new versions.

Purge cannot remove copies that a backup or sync tool made before, and Rewindspace does not promise a secure wipe of the disk.

## What is not protected

- **Paths and times** are readable by anyone who can read the store (see [Encryption at rest](#encryption-at-rest)).
- **Programs running as your user**, including coding agents, can read your workspace itself, and Rewindspace does not protect its history from them. Store permissions (`0700` folders, `0600` files) keep other local users out, not programs that run as you.
- **A key in a file** travels with every copy of the store folder.
- **An exported key** lets anyone who has it read the history (see [Backing up the key](#backing-up-the-key)).
- **Masking** of command lines covers only the token shapes listed above, and only on screen.
- **Git objects** hard-linked into the store are not encrypted, including secrets committed to Git (see [Secret files](#secret-files)).
- **The daemon log** stays after a purge (see [Where it is stored](#where-it-is-stored)).
- **Anything outside the folders you protect**, and files that are excluded or over the size limit, are not stored at all, so they are not in the history either.

## Development status

This page describes the design of Phase 1. On the current development version:

- Editor saves, terminal commands with their command lines, and the HEAD changes VS Code reports are recorded (task T1.3.1), encrypted as described above. The Timeline groups changes by the terminal commands and editor saves (task T1.3.7); the HEAD changes VS Code reports are not used yet. Old events are not removed yet; they stay until you purge the history or unregister the folder with its history deleted. Git operations found from `.git/` changes are stored as Timeline actions with their label encrypted (task T1.3.7), not as events.
- The VS Code extension asks to protect each folder, with the secret-file question (task T1.7.1), and shows the status bar with its tooltip, the Protection Report (T1.7.5), the key-file warning (T1.7.6) and Purge History. Not in it yet: the tooltip line "secret files not protected" (T1.7.5), Reveal diff, which comes with File History (T1.7.3), and Stop Protecting (the daemon side, `workspace.unregister`, is done in T1.2.17; no command offers it yet).
- The daemon does not rotate or shorten its log yet (task T1.8.8).
- The quota is enforced (task T1.5.3), but retention is applied only when history reaches its quota. Below the quota, no history expires yet, so versions and Git object links can stay longer than the retention period, until the quota is reached or you purge.
- The per-file size limit is stored but not applied by capture yet (proposed task T1.2.23), so a file over 32 MiB may be stored. See [Large files](limitations.md#large-files).
- `rws doctor` checks the mode of the store folder only, not of everything in it; the daemon checks the whole store (task T1.6.1).
