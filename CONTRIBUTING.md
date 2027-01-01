# Contributing to Rewindspace

For anyone who builds, tests or changes this repository: people and coding agents. It lists what to install, the exact commands CI runs, and how to run the daemon and CLI locally. The workflow rules themselves live in `AGENTS.md` (see [Workflow](#workflow)).

## Prerequisites

| Tool | Version | Why |
|---|---|---|
| **OS** | Linux x86_64 (kernel 5.10 or newer) or WSL2 | The daemon is Linux only for now ([ADR 0004](docs/adr/0004-linux-wsl2-first.md)) |
| **Filesystem** | Clone onto ext4, btrfs or xfs; on WSL2, onto the Linux disk (ext4), not `/mnt/c` | The supported filesystems of [docs/01-protection-guarantees.md](docs/01-protection-guarantees.md) section 6. On drvfs (`/mnt/c`) inotify delivers no events |
| **Git** | any recent | Clone and branches |
| **Go** | `go1.27.5` (`go.mod`: `go 1.27.0`, `toolchain go1.27.5`) | Daemon, CLI, tests. CI reads the version from `go.mod` |
| **C compiler** (`gcc`) | any | `go test -race` needs cgo |
| **Node.js and npm** | Node 22 (22.13 or newer), 24, or 26 and newer; not 23 or 25 (vitest 5.1.2 needs `^22.12 \|\| ^24 \|\| >=26`, eslint 10.17.0 needs `^20.19 \|\| ^22.13 \|\| >=24`, so the odd releases are not supported: 23 by neither, 25 not by vitest). CI uses the newest LTS (`lts/*`), Node 26 today | Extension build, lint and tests. `package.json` sets no Node engine; the bundle targets `node22` |
| **staticcheck** | `v0.8.2` (staticcheck 2026.2.2) | Lint. Run with `go run`, nothing to install |
| **govulncheck** | `v1.11.0` | Vulnerability check. Run with `go run`, nothing to install |
| **sqlite3 CLI** | any 3.x | Only to rebuild the `meta_v1` test fixture |
| **VS Code** | 1.140 or newer (`engines.vscode`) | Only to run or install the extension |
| **Xvfb** (`xvfb-run`) and the libraries VS Code needs (GTK 3, NSS, ALSA) | any | Only for `npm run test:e2e` without a display; the test downloads its own VS Code stable (about 350 MB) into `extension/.vscode-test/` |

`staticcheck`, `govulncheck`, the npm packages and the VS Code for the e2e tests are downloaded on first use, so the first run needs network access.

## Get the code

```sh
git clone https://github.com/henryng15/rewindspace.git
cd rewindspace
go version          # go1.27.5
```

## Checks CI runs

CI is one job named `ci` in [.github/workflows/ci.yml](.github/workflows/ci.yml). These are its commands in its order, run from the repository root unless a `cd` says otherwise. Run them all before you push. A second workflow, [.github/workflows/macos.yml](.github/workflows/macos.yml), tests the packages in `scripts/darwin-packages.txt` on macOS runners.

```sh
# Go, main module
gofmt -l .                      # must print nothing
go vet ./...
go run "honnef.co/go/tools/cmd/staticcheck@v0.8.2" ./...
# the packages that build for darwin; staticcheck is installed first, because
# `go run` under GOOS=darwin would build a darwin staticcheck
go install "honnef.co/go/tools/cmd/staticcheck@v0.8.2"
GOOS=darwin CGO_ENABLED=0 go vet $(grep -v '^#' scripts/darwin-packages.txt)
GOOS=darwin CGO_ENABLED=0 "$(go env GOPATH)/bin/staticcheck" $(grep -v '^#' scripts/darwin-packages.txt)
# CI first lifts the Ubuntu AppArmor restriction on unprivileged user
# namespaces, without which the tests that mount in one skip (and fail
# under CI=true):
#   sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0
CGO_ENABLED=1 go test -race ./...

# fault tests: failpoints exist only with the build tag failpoint
go vet -tags failpoint ./...
go run "honnef.co/go/tools/cmd/staticcheck@v0.8.2" -tags failpoint ./...
go test -tags failpoint ./internal/failpoint/... ./tests/fault/...

CGO_ENABLED=0 go build ./...    # cgo off, as in release
go run "golang.org/x/vuln/cmd/govulncheck@v1.11.0" ./...

# bench/spikes is a separate module, so ./... at the root skips it
cd bench/spikes
go vet ./...
go run "honnef.co/go/tools/cmd/staticcheck@v0.8.2" ./...
go run "golang.org/x/vuln/cmd/govulncheck@v1.11.0" ./...
cd ../..

# extension
cd extension
npm ci
npm run build
npm run lint
npm test
xvfb-run -a npm run test:e2e   # a real VS Code; plain `npm run test:e2e` with a display
npm audit --omit=dev
cd ..
```

- **Quick loop:** `go test ./...` skips the race detector and is faster while you work.
- **Little RAM** (for example WSL2 with a small memory limit): add `-p 2` to `go test`, for example `CGO_ENABLED=1 go test -race -p 2 ./...`.
- Protocol golden tests (`testdata/protocol/`) run inside `go test` and `npm test`; there is no separate step.
- **Power-loss suite** (T1.8.2, [S6](docs/spikes/S6.md)): not in `ci`, it runs nightly ([.github/workflows/nightly.yml](.github/workflows/nightly.yml)). Locally it needs FUSE (`/dev/fuse`, `fusermount3`), git, cmake, a C++ compiler and pkg-config, no root: `RWS_LAZYFS="$(tests/fault/powerloss/build-lazyfs.sh)" go test ./tests/fault/powerloss/`. Without `RWS_LAZYFS` its tests skip.

## Filesystem evidence runs

The runs behind the supported filesystems (T1.8.9) are not part of `ci`: `scripts/fs-evidence.sh` mounts ext4, btrfs and xfs images (needs `sudo`, `btrfs-progs`, `xfsprogs`, `vim`) and runs the capture tests on each. `--dry-run` shows the commands without `sudo`. See [filesystem evidence](docs/spikes/filesystem-evidence.md).

## Run the daemon and CLI

Start the daemon in one terminal; it stays in the foreground and logs to a file, not to the terminal. Stop it with Ctrl-C.

```sh
go run ./cmd/rewindspaced
```

In a second terminal:

```sh
go run ./cmd/rws status          # version, protocol, uptime, pid; exit 1 if no daemon runs
go run ./cmd/rws doctor          # OS, kernel, WSL, filesystem of . (or a path), inotify, keychain, store
go run ./cmd/rws fsck [--reindex] # check every workspace store; stop the daemon first
go run ./cmd/rws --version
```

`rws doctor` exits 1 when a check fails, for example on `/mnt/c`. `rws fsck` refuses while the daemon runs and exits 1 when it finds damage. Only one daemon runs per runtime directory (`$XDG_RUNTIME_DIR/rewindspace`), which the test-daemon tip below relies on: a second one prints `already running (pid N)` and exits with code 3 (under `go run` you see `exit status 3`). To build versioned binaries instead, see [README.md](README.md#build).

**Where it keeps its files** (`internal/daemon` `DefaultPaths`):

| What | Path | Fallback without the XDG variable |
|---|---|---|
| Socket `daemon.sock` and lock `daemon.lock` | `$XDG_RUNTIME_DIR/rewindspace/` | `~/.local/state/rewindspace/run/` |
| Log `daemon.log` | `$XDG_STATE_HOME/rewindspace/logs/` | `~/.local/state/rewindspace/logs/` |
| Data (the store) | `$XDG_DATA_HOME/rewindspace/` | `~/.local/share/rewindspace/` |

The XDG variables are used only when they hold an absolute path. To keep a test daemon apart from your real one, point all three at a temp directory before you start the daemon, and export the same three in the second terminal:

```sh
dev=$(mktemp -d); echo $dev      # second terminal: dev=<the printed path>
export XDG_RUNTIME_DIR=$dev/run XDG_STATE_HOME=$dev/state XDG_DATA_HOME=$dev/data
```

## Package the VSIX

The [release.yml](.github/workflows/release.yml) workflow builds the `linux-x64` binaries and VSIX. Run by hand, it uploads them unsigned as a workflow artifact and publishes nothing. On a tag push `v*` (not a manual run, even on a tag) it also signs them with Sigstore, attaches them to a GitHub pre-release and publishes the VSIX as a pre-release to Open VSX and, through the reusable [marketplace.yml](.github/workflows/marketplace.yml) workflow, to the Marketplace (see [Release](#release)). The same build locally, from the repository root:

```sh
cd extension && npm ci && npm run build && cd ..
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=$(node -p "require('./extension/package.json').version")" \
  -o extension/bin/linux-x64/ ./cmd/rewindspaced ./cmd/rws
cd extension && npm run package    # writes rewindspace-linux-x64.vsix
```

To try it, run `code --install-extension rewindspace-linux-x64.vsix` from a terminal of a Remote - WSL window, then reload the window: the status bar shows `Rewindspace: connected`.

`npx vsce ls` in `extension/` lists the files the package will hold. The listing page is `extension/README.md`; its screenshots under `extension/media/listing/` are linked from the repository, not packaged. To take them again (a scripted run of the VS Code e2e harness):

```sh
cd extension && RWS_LISTING_OUT=$PWD/media/listing xvfb-run -a -s "-screen 0 1280x800x24" npm run capture:listing
```

## Release

The owner publishes; nothing else does.

Once, before the first release:

1. Make the repository public. The listing page links its screenshots and the user docs on GitHub (`raw/HEAD` and `blob/HEAD`), so they break while the repository is private.
2. License: MIT (owner decision of 2026-12-29). `LICENSE` at the root and the same text in `extension/LICENSE`, which the VSIX packages; change both together.
3. Create the Marketplace publisher `henryng15` and the Open VSX namespace of the same name (`npx ovsx create-namespace henryng15 -p <token>`, after signing the Eclipse publisher agreement). Then claim ownership of the namespace with a "Claim namespace ownership" issue in [EclipseFdn/open-vsx.org](https://github.com/EclipseFdn/open-vsx.org/issues) (granted for `henryng15` in [issue 18135](https://github.com/EclipseFdn/open-vsx.org/issues/18135)). Until it is granted, Open VSX holds back any extension that is also on the Marketplace: `ovsx publish` reports success, but the extension is not listed.
4. Create the GitHub environment `release`: restrict its deployment branches and tags to the tag pattern `v*` (Selected branches and tags), add the owner as required reviewer, and add the secret `OVSX_PAT` there only. Without the tag rule, a workflow on any branch could name the environment and read the token. Create a second environment, `marketplace`, the same way (tag pattern `v*`, the owner as required reviewer) with no secret: the Marketplace publish runs in it.
5. On the Marketplace publisher management page, open the publisher `henryng15`, select Trusted Publishing and add a policy: repository owner `henryng15`, repository `rewindspace`, workflow `marketplace.yml`, environment `marketplace`. The environment must be `marketplace`, never `release`: an early version of `marketplace.yml` (commit 81b4259, still reachable) can be called from other repositories in an environment named `release`. `release.yml` calls `marketplace.yml`, and the Marketplace matches the policy against the file the publishing job is in, so the policy names `marketplace.yml`, not `release.yml`. The Marketplace then takes the GitHub OIDC token of that workflow, so no Marketplace token (`VSCE_PAT`) is kept anywhere.
6. Add a tag ruleset for `v*` so that only the owner can create, move or delete those tags.
7. Create the issue labels `bug`, `data-loss`, `urgent` and `enhancement`, which the issue forms apply.

For each release, follow [engineering standards section 4.2](docs/03-engineering-standards.md#42-release-process):

1. Move the entries of `## [Unreleased]` in `extension/CHANGELOG.md` (Keep a Changelog) under the new version with the date, and add the benchmark summary.
2. Set the version in `extension/package.json` (an odd minor for a pre-release, for example `0.1.0`) and commit both on `main`.
3. Push the tag `v<version>` and approve the `release` environment when the run asks. The workflow refuses a tag that does not match the version. It signs the files, makes the GitHub pre-release, then publishes to Open VSX and, in the called `marketplace.yml`, checks the signature of the released VSIX and publishes it to the Marketplace. If one store fails, run that failed job again from the same run. `marketplace.yml` is a file of its own so that its OIDC token can never sign a file with the identity of `release.yml`.

Check a signed file of the release with:

```sh
cosign verify-blob --bundle rws-linux-x64.sigstore.json \
  --certificate-identity "https://github.com/henryng15/rewindspace/.github/workflows/release.yml@refs/tags/v0.1.0" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com rws-linux-x64
```

## Rebuild the meta_v1 fixture

`internal/store/testdata/meta_v1.sqlite3` is a database written at schema version 1. Its source is `meta_v1.sql` next to it. Rebuild it only after a fix to `meta_v1.sql`, never from newer code: it stands for a database an old release wrote.

```sh
cd internal/store/testdata
rm meta_v1.sqlite3
sqlite3 meta_v1.sqlite3 'PRAGMA journal_mode=WAL' '.read meta_v1.sql'   # prints: wal
cd ../../..
go test ./internal/store/
```

## Workflow

The full rules are in `AGENTS.md`. It is kept out of git, so a fresh clone does not have it: ask the owner for a copy. [README.md](README.md) explains the local symlink. In brief:

- **Plan first:** every change traces to a task in [docs/phases/](docs/phases/), a requirement id or an ADR. No task, no code: add the task first and get the owner's approval.
- **Spec wins:** behaviour follows [docs/01-protection-guarantees.md](docs/01-protection-guarantees.md); change the spec first, then the code. Code, tests and Definition of Done: [docs/03-engineering-standards.md](docs/03-engineering-standards.md).
- **Branch:** `<type>/<topic>`, for example `feat/pack-writer`. Never push to `main`.
- **Commits:** one line, `<type>(<scope>): <imperative summary>`, at most 72 characters. Types: `feat`, `fix`, `docs`, `test`, `refactor`, `perf`, `build`, `ci`, `chore`, `style`.
- **Red commit first:** a pull request that adds behaviour starts with `test(<scope>): add failing tests for <task id>`, holding only tests and stubs that compile and fail. Bug fixes start with a regression test.
- **Pull request description:** what and why, plan ids or exemption, red and green test runs, risks and what was left out.
- **Independent review:** a reviewer agent with a fresh context reviews every pull request using [docs/process/reviewer-prompt.md](docs/process/reviewer-prompt.md) and posts an `## Independent review` comment. Every finding gets a fix or a reasoned reply.
- **Merge:** squash merge only, with the green `ci` check; the pull request title becomes the commit on `main`.
- **Style:** English, plain hyphen only in docs (no em dash).
