# Rewindspace

**Local history for a whole folder: undo what a terminal command, Git or an AI coding agent changed.**

Rewindspace keeps versions of the files in a folder you protect, whoever changes them: you in the editor, a terminal command, Git, or an AI coding agent. It groups the changes into actions on a Timeline, so you can see what one command did and undo it. It runs on your machine only: no account, no cloud, no AI service.

> **Pre-release.** This is an early version for testing. Read the [limitations](https://github.com/henryng15/rewindspace/blob/HEAD/docs/user/limitations.md) before you rely on it.

![The Timeline after a terminal command deleted 40 files](media/listing/timeline.png)

## Features

- **Timeline:** actions newest first (a terminal command, a Git operation, a burst of changes by another tool, editor saves), with how many files each changed and how many can be restored.
- **Undo an action:** a preview says which files will be restored and which cannot be, then restores them. A restore can be undone too.
- **Risky actions:** when a command deletes or changes many files, a warning says how many can be restored, with a button to restore them.
- **File History:** the versions of one file, with a diff against the current file or the version before.
- **Honest status:** the status bar says whether new changes are captured, and why not when they are not. The Protection Report lists what is not protected.
- **Checkpoints, pause and storage:** create a named checkpoint, pause protection for a folder, and see how much space the history uses.

![File History with a diff of two saved versions](media/listing/file-history.png)

![Choosing the files to restore](media/listing/restore-choose-files.png)

![The status bar and the Protection Report](media/listing/status-report.png)

## Requirements

- Linux x86_64 with kernel 5.10 or newer, or WSL2 on Windows. On WSL2, use a Remote - WSL window.
- VS Code 1.140 or newer.
- The folder on a local ext4, btrfs or xfs filesystem. On WSL2, keep the project in the Linux filesystem (for example `~/projects`), not under `/mnt/c`.

macOS and native Windows are not supported yet.

## Get started

1. Open a folder. Choose **Protect** when Rewindspace asks.
2. Open the Rewindspace view in the activity bar to see the Timeline.
3. Run **Rewindspace: Try the Restore Demo** to see a file deleted and restored in a temporary folder.

## Limits in short

- Capture is best-effort: a version can be missed when a file changes again before it is read (150 ms after the last change by default). The Timeline marks a version it knows it missed.
- Excluded paths (such as `node_modules/`), files over the size limit (32 MiB by default), secret files you did not opt in, and some filesystems are not protected.
- History is kept for 7 days by default, within a disk quota.

## Documentation

- [User guide](https://github.com/henryng15/rewindspace/blob/HEAD/docs/user/guide.md)
- [Guarantees](https://github.com/henryng15/rewindspace/blob/HEAD/docs/user/guarantees.md): what Rewindspace promises, and what it does not.
- [Limitations](https://github.com/henryng15/rewindspace/blob/HEAD/docs/user/limitations.md)
- [Privacy](https://github.com/henryng15/rewindspace/blob/HEAD/docs/user/privacy.md): what it stores, where, how it is encrypted, and how to delete it.

## Feedback

Report a bug, a data loss or an idea in the [issue tracker](https://github.com/henryng15/rewindspace/issues/new/choose). Never paste secrets or the content of your files into an issue.
