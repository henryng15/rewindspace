# Rewindspace

**A rewindable workspace for developers and AI coding agents.**

Rewindspace is a VS Code extension backed by a local daemon. It lets you and your agents change code, try ideas and recover the workspace safely, without committing all the time.

![Architecture](docs/diagrams/architecture.svg)

- **Protection & recovery:** every in-scope file version that was captured durably can be found on a Timeline, diffed and restored, including untracked and ignored files and changes made by terminal commands.
- **Agent observability:** see what each agent did, tool call by tool call, and undo one step.
- **Context change feed:** agents ask "what changed since I last looked" over MCP and get warned before writing on stale content.
- **Safe execution:** agents work in sandboxed draft workspaces; you accept (3-way merge, undoable) or discard.

Local-first. No cloud. No AI API required.

> **Status:** Phase 1 (workspace protection), in development and not released. The development version captures the folders you protect, shows them on a Timeline and reports their status honestly; File History, the restore preview and checkpoints are still being built. Read the [user guide](docs/user/guide.md) and the [limitations](docs/user/limitations.md) before you rely on it. Project docs start at [docs/](docs/README.md).

## Build

Needs the Go toolchain pinned in `go.mod`. Prerequisites, the full set of CI checks and how to run the daemon: [CONTRIBUTING.md](CONTRIBUTING.md).

```
go build ./...
go vet ./...
gofmt -l .        # prints nothing when formatted
go test ./...

# binaries with a version, into ./bin
go build -ldflags "-X main.version=0.0.0-dev" -o bin/ ./cmd/...
bin/rws --version
```

## Use

```
bin/rewindspaced &     # the daemon; the extension starts it for you later
bin/rws status         # daemon version, protocol, uptime and pid; exit 1 if it is not running
bin/rws doctor [path]  # OS, kernel, WSL, filesystem of path (default: .), drvfs, inotify limits
bin/rws fsck [--reindex]  # check every workspace store; --reindex rebuilds the object index from the packs first
```

`rws doctor` exits 1 when a check fails or finds a problem, for example a path on a Windows drive (`/mnt/c`), where WSL reports no file changes. `rws fsck` needs the daemon stopped and exits 1 when it finds damage.

![Roadmap](docs/diagrams/roadmap.svg)

| Phase | Focus | Release |
|---|---|---|
| 0 | Foundation | internal |
| 1 | Workspace protection (Data Infrastructure) | public beta |
| 2 | Agent observability (AI Infra) | update |
| 3 | Context change feed (AI Infra) | update |
| 4 | Safe execution (AI Infra + Data) | advanced |

Start contributing with [CONTRIBUTING.md](CONTRIBUTING.md). Contributor and agent rules live in a local `AGENTS.md` that is kept out of git. It is a symlink to `~/.config/rewindspace-dev/AGENTS.md`; a checkout of an old commit can replace or remove the link, so restore it with `ln -sfn ~/.config/rewindspace-dev/AGENTS.md AGENTS.md`.
