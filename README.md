# Rewindspace

**A rewindable workspace for developers and AI coding agents.**

Rewindspace is a VS Code extension backed by a local daemon. It lets you and your agents change code, try ideas and recover the workspace safely, without committing all the time.

![Architecture](docs/diagrams/architecture.svg)

- **Protection & recovery:** every in-scope file version that was captured durably can be found on a Timeline, diffed and restored, including untracked and ignored files and changes made by terminal commands.
- **Agent observability:** see what each agent did, tool call by tool call, and undo one step.
- **Context change feed:** agents ask "what changed since I last looked" over MCP and get warned before writing on stale content.
- **Safe execution:** agents work in sandboxed draft workspaces; you accept (3-way merge, undoable) or discard.

Local-first. No cloud. No AI API required.

> **Status:** Phase 0 (foundation). The binaries only print their version so far. Start with [docs/](docs/README.md).

## Build

Needs the Go toolchain pinned in `go.mod`.

```
go build ./...
go vet ./...
gofmt -l .        # prints nothing when formatted
go test ./...

# binaries with a version, into ./bin
go build -ldflags "-X main.version=0.0.0-dev" -o bin/ ./cmd/...
bin/rws --version
```

![Roadmap](docs/diagrams/roadmap.svg)

| Phase | Focus | Release |
|---|---|---|
| 0 | Foundation | internal |
| 1 | Workspace protection (Data Infrastructure) | public beta |
| 2 | Agent observability (AI Infra) | update |
| 3 | Context change feed (AI Infra) | update |
| 4 | Safe execution (AI Infra + Data) | advanced |

Contributor and agent rules live in a local `AGENTS.md` that is kept out of git. It is a symlink to `~/.config/rewindspace-dev/AGENTS.md`; a checkout of an old commit can replace or remove the link, so restore it with `ln -sfn ~/.config/rewindspace-dev/AGENTS.md AGENTS.md`.
