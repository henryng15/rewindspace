# Filesystem evidence runs (T1.8.9)

- **Task:** T1.8.9 ([phase 1 M1.8](../phases/phase-1-workspace-protection.md))
- **Question:** do the capture tests pass with the workspace and the store on each filesystem type of the allow-list ([spec 6.1](../01-protection-guarantees.md#61-supported-at-phase-1-beta): ext4, btrfs, xfs)?
- **Status:** REF-WSL and GitHub runner runs recorded (2026-12-31): every suite passes on ext4, btrfs and xfs on REF-WSL, and every suite but power loss (not run there) on the GitHub runner, and the racy rule holds on a kernel before 6.13 (6.8). Approved by the owner on 2026-12-31 (in chat): ext4, btrfs and xfs stay in spec 6.1 (issue #212 closed).

## What a run does

[`scripts/fs-evidence.sh`](../../scripts/fs-evidence.sh) makes a sparse 4 GiB image per type in a folder under `/tmp`, formats it, mounts it as a loop device and runs the Go suites with `TMPDIR` on the mount, so every workspace and store of the tests is on that type. It checks the type of `TMPDIR` before it runs anything on it. Go runs as the calling user; `sudo` is used only to mount, chown and unmount. The image is unmounted and removed on exit, also after a failure. All types run before the script exits non-zero for a failure.

| Suite | Tests | `-race` | Why |
|---|---|---|---|
| Watcher (T1.2.3) | `internal/capture`: `TestWatcher*`, `TestInotify*`, `TestWalkDirs` | yes | inotify behaviour, `ENOSPC`, overflow |
| Reconcile (T1.2.4) | `internal/capture`: `TestScan*`, `TestUnwatchedLoop*`, `TestEventScanDir` | yes | scans, unwatched folders |
| Scenarios ([section 8.2](../phases/phase-1-workspace-protection.md#82-scenario-suite-end-to-end-automated)) | `tests/e2e`: S-01, S-04 to S-07, S-13, S-14, S-17 to S-19 | no | a real daemon; without `-race` S-17 and S-18 run at full size |
| S-20 | `TestSchedScanAfterClockStepBack`, `TestReadFileRacyClockStep`, `TestQuotaClockGuard`, `TestClockSuspect`, `TestEventsIngestClampKeepsOrder` | yes | S-20 has no end-to-end test (T1.8.1); the script does not move the clock |
| Power loss (T1.8.2) | `tests/fault/powerloss`, only when `RWS_LAZYFS` is set | yes | the store works through FUSE over that type; it does not test the type's own crash behaviour ([S6](S6.md)) |
| Racy rule (T1.2.7) | `TestRacyRuleOnThisKernel`, once, on the default `TMPDIR` | no | counts on this kernel; T1.8.9 needs one run before Linux 6.13 |

The script fails when a selection matches no test. A skipped test does not fail the run: the results list every skip with its reason, and a skip is not evidence for what that test checks.

## How to run

**GitHub** (workflow [`fs-evidence.yml`](../../.github/workflows/fs-evidence.yml), manual only):

```sh
gh workflow run fs-evidence.yml --ref <branch>
gh run watch
gh run download <run-id>
```

GitHub offers a manual run only once the workflow file is on `main`. It has two jobs: the three types on `ubuntu-24.04`, without the power-loss suite, and the racy rule alone on `ubuntu-22.04`, whose kernel is before 6.13 (the `ubuntu-24.04` image has a newer one). The results are in the job summary and in the artifacts `fs-evidence` and `fs-evidence-old-kernel`.

**REF-WSL**, from the repository root:

```sh
sudo apt install btrfs-progs xfsprogs vim
RWS_LAZYFS="$(tests/fault/powerloss/build-lazyfs.sh)" scripts/fs-evidence.sh --output ~/fs-evidence/ref-wsl.md
```

The script asks for the `sudo` password once, to mount. `--dry-run` prints the commands without `sudo`; `ext4`, `btrfs` or `xfs` as arguments limit the types; `--help` lists the rest. The full `go test` output is in `<results file>.logs/`.

## Results

Recorded per environment from the results file: date, kernel, tool versions, mount options, and per type and suite the command, pass or fail and the test counts.

### GitHub runner (ubuntu-24.04, and ubuntu-22.04 for the racy rule)

Run [53036514864](https://github.com/henryng15/rewindspace/actions/runs/53036514864) of 2026-12-31 (20:53 UTC) at commit `5cb35ba` on `main`. Result: **PASS** for both jobs, no test failed or skipped. `RWS_LAZYFS` is not set on the runner, so the power-loss suite did not run there (it runs on REF-WSL, below).

Job `ext4, btrfs and xfs` (`ubuntu-24.04`):

- Kernel: 7.0.0-1020-azure (not before 6.13), Ubuntu 24.04.5 LTS, go1.27.5 linux/amd64.
- Tools: e2fsprogs (mke2fs) 1.47.0, btrfs-progs v6.6.3, xfsprogs 6.6.0, vim 9.1.
- Mount options: ext4 `rw,relatime`; btrfs `rw,relatime,ssd,discard=async,space_cache=v2,subvolid=5,subvol=/`; xfs `rw,relatime,inode64,logbufs=8,logbsize=32k,noquota`.

| Suite | ext4 | btrfs | xfs |
|---|---|---|---|
| Watcher (T1.2.3) | pass 24 | pass 24 | pass 24 |
| Reconcile (T1.2.4) | pass 26 | pass 26 | pass 26 |
| Scenarios (S-01, S-04 to S-07, S-13, S-14, S-17 to S-19) | pass 10 | pass 10 | pass 10 |
| S-20, capture | pass 2 | pass 2 | pass 2 |
| S-20, daemon | pass 3 | pass 3 | pass 3 |
| Power loss (T1.8.2) | not run | not run | not run |

Racy rule (T1.2.7) on this job, default `TMPDIR` (ext4): pass 1; coarse clock resolution 1000000 ns, 0 of 2000 second writes left the stat equal, 0 of them not flagged racy.

Job `racy rule before 6.13` (`ubuntu-22.04`): kernel 6.8.0-1077-azure (before 6.13), Ubuntu 22.04.5 LTS, go1.27.5, default `TMPDIR` on ext4. `TestRacyRuleOnThisKernel`: pass 1. Counts: coarse clock resolution 1000000 ns, **1999 of 2000 second writes left the stat equal, 0 of them not flagged racy**: on a kernel without multigrain timestamps a second write within the clock tick almost always leaves the stat tuple equal, and the racy rule flagged every one of them.

### REF-WSL

Run of 2026-12-31 (18:39 UTC) at commit `d310952` (this branch rebased on `main` 6ae742c), with `RWS_LAZYFS` set, so the power-loss suite ran on each type. Result: **PASS**, no test failed or skipped.

- Kernel: 6.18.58.1-microsoft-standard-WSL2 (not before 6.13), Ubuntu 24.04.3 LTS, go1.27.5 linux/amd64.
- Tools: e2fsprogs (mke2fs) 1.47.0, btrfs-progs v6.6.3, xfsprogs 6.6.0, vim 9.1, LazyFS built by `tests/fault/powerloss/build-lazyfs.sh`.
- Mount options: ext4 `rw,relatime`; btrfs `rw,relatime,discard=async,space_cache=v2,subvolid=5,subvol=/`; xfs `rw,relatime,inode64,logbufs=8,logbsize=32k,noquota`.

| Suite | ext4 | btrfs | xfs |
|---|---|---|---|
| Watcher (T1.2.3) | pass 24 | pass 24 | pass 24 |
| Reconcile (T1.2.4) | pass 26 | pass 26 | pass 26 |
| Scenarios (S-01, S-04 to S-07, S-13, S-14, S-17 to S-19) | pass 10 | pass 10 | pass 10 |
| S-20, capture | pass 2 | pass 2 | pass 2 |
| S-20, daemon | pass 3 | pass 3 | pass 3 |
| Power loss (T1.8.2) | pass 2 | pass 2 | pass 2 |

Racy rule (T1.2.7), on the default `TMPDIR` (ext4): pass 1. Counts: coarse clock resolution 4000000 ns, 0 of 2000 second writes left the stat equal, 0 of them not flagged racy. This kernel has multigrain timestamps, so it does not stand for a kernel before 6.13.
