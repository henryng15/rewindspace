# Changelog

All notable changes to Rewindspace are listed here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org/). A pre-release has an odd minor version.

## [Unreleased]

### 0.1.0 (pre-release, not published yet)

The first pre-release: Phase 1, workspace protection, for Linux x86_64 and WSL2.

#### Added

- Protect a folder: Rewindspace asks when you open one, and keeps versions of its files whoever changes them (the editor, a terminal command, Git, an AI coding agent). Default excludes, secret files only on opt-in, a size limit, and a folder on an unsupported filesystem refused with the reason.
- A local background service (`rewindspaced`) with an encrypted, append-only history store, crash-safe writes and a key kept in the OS keychain or a 0600 file.
- Timeline: changes grouped into actions (editor saves, terminal commands, Git operations, bursts of external changes, checkpoints, restores), with filters and paging.
- Undo an action, restore a version from File History or to a copy, with a preview, a conflict check, resume after a crash, and Undo restore.
- File History with diffs against the current file or another version.
- A warning for risky actions that delete or change many files, with a button to restore them.
- Honest status: the status bar, the Protection Report and notifications say when changes are not captured and why.
- Pause and resume protection, Create Checkpoint, a Storage view, retention and a disk quota with garbage collection.
- Walkthrough with a restore demo.
- `rws` command line: `status`, `doctor`, `fsck`, `purge`, `key export` and `key import`.
- User guide, guarantees, limitations and privacy pages.

#### Known limits

- Capture is best-effort: a version that changes again before it is read can be missed. See the limitations page.
- Restore of a whole folder to a checkpoint, and recovery from the command line, are not in this version.

#### Performance

Measured on the reference machine (WSL2, 16 CPUs), median of five runs, on an otherwise idle machine; a loaded machine can be slower ([report](https://github.com/henryng15/rewindspace/blob/HEAD/bench/results/T1.8.3-report.md)):

- First protection of a 7,089-file project in 15 s, and of a 97,400-file one in 6.5 minutes.
- At 100 file writes per second (5,000 writes, each file written at most every 500 ms): 99 % of writes captured within 228 ms, the slowest within 370 ms, and no write missed in those runs.
- Idle: 0.84 % of one CPU and about 150 MiB of memory after the 97,400-file project; about 70 MiB while capturing 100 writes per second.
- Undo of `rm -rf` on the 7,089-file project in 1.7 s.
- Right after the first protection, the history took 39 % of the size of a 7,089-file source-code project and 22 % of a 97,400-file one.
