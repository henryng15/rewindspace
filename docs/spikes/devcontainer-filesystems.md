# Devcontainer filesystems on Docker Desktop with WSL2

- **Task:** issue #48 ([owner decision](https://github.com/henryng15/rewindspace/issues/48), item 4 of its Work list); the checks still open are in the T1.8.4 row of the [phase 1 plan](../phases/phase-1-workspace-protection.md#m18---hardening-and-beta--2-weeks)
- **Question:** which filesystem type does a devcontainer workspace show inside the container, would registration accept it, and do changes made inside the container and from outside reach inotify?
- **Date:** 2026-12-25

Decision: no doc says that devcontainers are supported. Two layouts were **observed** to show ext4 inside the container, with every change reaching inotify, so registration inside such a container would be accepted: a bind mount of a folder on the WSL ext4 disk, and a named volume. A bind mount of a Windows folder shows drvfs and is refused, which is correct: a file written by Windows produces no event. Everything else stays **not verified** until a recorded run says otherwise (list below).

## Machine (REF-WSL)

| Fact | Value |
|---|---|
| Docker | Docker Desktop 28.3.2, WSL2 backend |
| Kernel | 6.18.58.1-microsoft-standard-WSL2 |
| Image | `alpine:3.21`, running `inotifywait -m -r` on `/w` |
| Runs | one run per setup |

## Method

- Each case uses `docker run` with the mount kind that a devcontainer uses for its workspace:
  - a bind mount of the workspace folder, which is the default;
  - a named volume, which is what "Clone Repository in Container Volume" uses.
- The type of `/w` is read from `/proc/self/mounts` inside the container. The Rewindspace class is what `internal/mounts` gives for that line.
- Edits are made inside the container, then from outside it: from the WSL distro, from another container, or from Windows PowerShell, depending on the setup.
- The VS Code Dev Containers extension itself was not driven, and the Rewindspace daemon did not run inside the container: only the inotify probe did.

## Results

| Setup | Type of `/w` in `/proc/self/mounts` | Edit inside the container | Edit from outside | Rewindspace class |
|---|---|---|---|---|
| Bind mount of a WSL ext4 folder | `ext4` (`/dev/sdd`) | events seen | edit from the WSL distro: events seen | `supported` |
| Named volume | `ext4` (`/dev/sdf`) | events seen | edit from another container: events seen | `supported` |
| Bind mount of `C:\Users\Public\rws-probe` | `9p` with `aname=drvfs`, `trans=fd` | events seen | edit from WSL: MODIFY seen, but no CREATE; **file written by Windows PowerShell: no event at all** | `drvfs` (refused) |

## What this means

- **Observed only:** the two ext4 setups are the two common devcontainer layouts on Docker Desktop with WSL2, when the repo lives in the WSL filesystem or in a volume. Both show an allow-listed type (spec 6.1), and every change made inside the container or from outside reached inotify. This is one run of a probe, not the evidence run of the spec 6.1 rule, so it supports no claim that devcontainers are supported.
- **drvfs stays refused:** the Windows drive case shows why. A file that Windows writes produces no event inside the container. The classifier already refuses it, because `9p` with `aname=drvfs` maps to `drvfs`.

## Not verified

- The two ext4 setups above as real devcontainers: the probe recorded the filesystem type and the inotify events only, not registering a workspace or capturing changes.
- A devcontainer on a native Linux Docker host.
- Docker Desktop on macOS (virtiofs or grpcfuse).
- Rootless Docker or Podman.
- Running the daemon itself inside a container, as opposed to the inotify probe.

Until those are checked, the [limitations page](../user/limitations.md#containers-and-devcontainers) (T1.8.4) lists them as "not verified". Each check records the filesystem type seen inside the container, the result of registering, and whether edits made inside the container and on the host are captured, and its results go in this file.

## Cleanup

The probe containers and the volume were removed. The folder `C:\Users\Public\rws-probe`, which holds three small test files, is left for the owner to delete.

## Doc changes in this pull request

- `docs/01-protection-guarantees.md` section 6.1 links this file from the ext4 row and says that no devcontainer setup is claimed as supported.
- Phase 1 plan: the T1.8.4 row lists the setups above as "not verified".
