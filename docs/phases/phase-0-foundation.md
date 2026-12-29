# Phase 0 - Foundation

| | |
|---|---|
| **Goal** | The smallest base that builds, tests and packages: a Go daemon and CLI, and an extension that talks to the daemon, before any protection logic |
| **Why first** | Phase 1 is hard enough; it should not also fight build, IPC and packaging problems |
| **Skills shown** | Systems setup, IPC design, CI |
| **Release** | Internal alpha (not published) |
| **Estimate** | 1-1.5 weeks part-time |

## 1. Scope

In scope:

- One Go module with two binaries, `cmd/rewindspaced` and `cmd/rws` ([ADR 0006](../adr/0006-go-daemon-and-cli.md)). Packages are created by the task that needs them, never empty ahead of time.
- Protocol types for `daemon.hello`, `daemon.status`, `daemon.shutdown` in Go and TypeScript, kept in sync by golden JSON tests.
- `rewindspaced`: single-instance lock, socket, the three methods, JSON logs to a file.
- Extension: activate, find or spawn the daemon, connect, show connection state, reconnect.
- `rws`: `status`, `doctor`.
- CI (`ci.yml`) and a manual packaging workflow (`release.yml`) that produces an unsigned `linux-x64` VSIX.
- Four spikes that settle Phase 1 design numbers (section 7).

Out of scope: capture, storage, restore, any UI beyond the status bar.

**Deferred on purpose** (no over-engineering; each item lands where it is first needed):

| Item | Lands in |
|---|---|
| Fault-injection harness and failpoints | T1.1.9, when there is a store to crash |
| Benchmark harness and corpora | T1.8.0, before the Phase 1 benchmarks |
| Sigstore signing of binaries | T1.8.5, before anything is published |
| Log rotation, `rws service install` (systemd unit) | T1.8.8 |
| `rws doctor` keychain and store directory checks | T1.1.7 |
| `rws doctor` daemon version match ([engineering standards](../03-engineering-standards.md) section 6); `rws status` already prints the daemon version | T1.1.8 (owner decision on issue #17) |
| `rws doctor` store integrity summary (engineering standards section 6) | T1.1.8 (owner decision on issue #17); the data comes from `store.Fsck` (T1.1.8) and the scrubber (T1.5.5) |
| `debug.SetMemoryLimit` in the daemon ([engineering standards](../03-engineering-standards.md) section 1), set below the RSS ceiling | Done in T1.5.4, with the RSS ceiling (P1-FR-73) |
| Extension integration tests in a real VS Code (`@vscode/test-electron`) | Done in T1.7.0 |
| Spike S5 (terminal shell integration) | Done in T1.7.0 ([report](../spikes/S5.md)) |
| Spike S6 (LazyFS in CI) | Done in T1.8.2 ([report](../spikes/S6.md)): nightly and local, not in `ci` |
| `rws` on the user's `PATH` | Phase 2 |

## 2. Inputs

- This documentation set.
- GitHub repo `henryng15/rewindspace` (private).
- REF-WSL machine with Go (version pinned in `go.mod`) and Node.js LTS.

## 3. Requirements

### 3.1 Functional

| Id | Pri | Requirement | Acceptance |
|---|---|---|---|
| P0-FR-01 | MUST | `go build ./...` and `npm run build` (extension) succeed from a clean clone with the prerequisites in `CONTRIBUTING.md` | CI job `build` green on a fresh runner |
| P0-FR-02 | MUST | Only one daemon per OS user | Starting a second daemon exits with code 3 and message "already running (pid N)" |
| P0-FR-03 | MUST | Daemon listens on `$STATE_DIR/daemon.sock` with mode `0600`, directory `0700` | Integration test checks modes |
| P0-FR-04 | MUST | `daemon.hello` negotiates protocol major version; mismatch returns error `-32001 protocol_mismatch` with both versions | Unit + integration test |
| P0-FR-05 | MUST | Extension spawns the bundled daemon if none is running, detached, so closing VS Code does not stop it | Node integration test: spawn through the extension's spawn function, exit the parent process, daemon pid still alive |
| P0-FR-06 | MUST | Extension reconnects with exponential backoff (250 ms → 8 s) after daemon restart | Unit test with a fake clock and a fake socket |
| P0-FR-07 | MUST | Status bar shows `Rewindspace: connected` / `starting` / `not running` | Unit test of the state-to-text mapping with a mocked `vscode` module |
| P0-FR-08 | MUST | `rws status` prints daemon version, protocol, uptime, pid; exit 1 if not running | CLI test |
| P0-FR-09 | MUST | `rws doctor` reports: OS, kernel, WSL yes/no, filesystem type of a given path, whether the path is a drvfs mount (`/mnt/<x>`), inotify `max_user_watches` and `max_queued_events` | Unit tests for the parsers on fixture files + manual run on REF-WSL |
| P0-FR-10 | MUST | Go and TypeScript protocol types agree | Go and TypeScript golden tests (section 4.2) pass in CI |
| P0-FR-11 | MUST | `release.yml` (manual trigger) builds static `linux-x64` binaries and bundles them into a target-specific VSIX artifact | Workflow artifact installs on REF-WSL and connects |

### 3.2 Non-functional

| Id | Requirement | Target |
|---|---|---|
| P0-NFR-01 | Extension activation time | < 200 ms (excluding daemon spawn) |
| P0-NFR-02 | Daemon idle RSS (no workspaces) | < 20 MiB |
| P0-NFR-03 | Daemon cold start to socket ready | < 300 ms on REF-WSL |
| P0-NFR-04 | CI wall time for `ci.yml` | < 10 min |
| P0-NFR-05 | VSIX size for `linux-x64` | < 15 MiB |

## 4. Design notes

### 4.1 Daemon startup sequence

```mermaid
sequenceDiagram
  participant Ext as Extension
  participant Sock as daemon.sock
  participant D as rewindspaced
  Ext->>Sock: connect
  alt socket missing or refused
    Ext->>D: spawn detached (new session, stdio to log file, unref)
    D->>D: mkdir STATE_DIR 0700
    D->>D: flock(daemon.lock) or exit 3
    D->>D: remove stale socket, bind socket 0600
    loop every 100 ms until ready or 5 s
      Ext->>Sock: connect
    end
    opt spawned daemon exited 3 and no socket yet
      Ext->>D: spawn again after the reconnect backoff (250 ms to 8 s)
    end
  end
  Ext->>D: daemon.hello {client, client_version, protocol: 1}
  D-->>Ext: {daemon_version, protocol, capabilities}
```

- Stale socket file (no listener): the daemon removes it after acquiring the lock.
- Shutdown window: a stopping daemon removes its socket first and releases the lock up to 5 s later (in-flight requests get that long), so a daemon spawned in that window exits 3 with no socket. The extension treats exit 3 as "another daemon still holds the lock" and keeps polling, then spawns again with the reconnect backoff. Any other exit stops the wait and shows an error.
- The extension spawns only on activation and while its spawn keeps exiting 3. A connection that drops later only reconnects (P0-FR-06), with backoff from 250 ms doubling to 8 s, reset after a successful `daemon.hello`.
- Version skew: if the extension bundles a newer daemon than the running one, it asks the old daemon to `daemon.shutdown {reason: "upgrade"}` only when no restore is in progress, then spawns the new one.

### 4.2 Protocol types

- Every method has a `Params` and a `Result` struct in Go (`internal/proto`) and a matching interface in TypeScript (`extension/src/protocol.ts`), both written by hand. Three methods do not justify a code generator.
- `testdata/protocol/<method>.params.json` and `<method>.result.json` hold one golden request and response per method: the params or result object only, not the JSON-RPC envelope (T0.4 tests the envelope). `error.protocol_mismatch.data.json` holds the error data of `-32001`. Golden files set every field, optional ones included.
- **Go check** (`internal/proto/proto_test.go`): decode each file into its struct with `DisallowUnknownFields` (a field unknown to Go fails), encode it back and compare as JSON, and check by reflection that every JSON field of the struct appears in the file, not null (catches a field the file lacks, even with `omitempty`). The reflection walk recurses into nested structs, pointers and slice elements (an empty slice of structs fails) and skips fields tagged `json:"-"`.
- **TypeScript check** (`extension/src/protocol.test.ts`): for each golden file keep a typed sample, `const sample = {...} satisfies DeepRequired<HelloParams>`, so `tsc` rejects a missing field, an extra field or a value outside a literal type. `DeepRequired<T>` is a small test helper that makes every property required, also in nested objects and array elements; `Required<T>` alone covers only the top level. A test asserts `deepStrictEqual(sample, golden)` (vitest `toStrictEqual`), so a field missing on either side fails. Golden files are read from `../testdata/protocol` relative to `extension/`. Importing the JSON and assigning it to the interface is not enough: JSON imports widen literals to `string` and accept extra fields.
- Both sides also fail if a golden file has no Go type or no TypeScript sample.
- Error codes are constants with stable numbers: the JSON-RPC 2.0 standard codes the daemon returns (`-32700`, `-32600`, `-32601`, `-32602`, and since Phase 1 `-32603` for a failure of the daemon itself, such as a failed disk write during registration) and codes defined by Rewindspace in the `-32000..-32099` range, starting with `-32001 protocol_mismatch` (error data `{daemon_protocol, client_protocol}`). The protocol major version is `1`.

### 4.3 Bundled binaries in the VSIX

- Path: `extension/bin/<target>/rewindspaced` and `rws`.
- The extension resolves the binary by `process.platform` + `process.arch`; if missing, it shows "This platform is not supported yet".
- Exposing `rws` on the user's `PATH` (needed for agent hooks) is a Phase 2 task, not Phase 0.

## 5. Work breakdown

Each task is one pull request. Tasks with behaviour start with a red commit (see `AGENTS.md`); bootstrap tasks prove themselves with their `Done when` command.

| Id | Task | Output | Done when |
|---|---|---|---|
| T0.1 | Go module, `cmd/rewindspaced` and `cmd/rws` that print their version (`-ldflags -X`) | `go.mod`, `cmd/*` | `go build ./...`, `go vet ./...` pass and `gofmt -l .` prints nothing |
| T0.2 | Extension project: TypeScript strict, esbuild, ESLint, vitest | `extension/` | `npm run build`, `npm run lint`, `npm test` pass |
| T0.3 | Protocol types and error codes in Go and TypeScript, golden fixtures | `internal/proto`, `extension/src/protocol.ts`, `testdata/protocol/` | Golden tests pass on both sides (P0-FR-10) |
| T0.4 | Daemon: lock, socket, JSON-RPC loop, hello/status/shutdown, `slog` JSON log file | `internal/daemon`, `cmd/rewindspaced` | Integration tests P0-FR-02..04 |
| T0.5 | Extension: daemon locator, spawn, connect, backoff, status bar | `extension/src/daemon/*` | Tests P0-FR-05..07 |
| T0.6 | CLI: `status`, `doctor` | `cmd/rws`, `internal/doctor` | Tests P0-FR-08, 09 |
| T0.7 | `ci.yml`, one job named `ci`: `gofmt -l .` (empty), `go vet ./...`, `staticcheck ./...`, `CGO_ENABLED=1 go test -race ./...`, `CGO_ENABLED=0 go build ./...` (cgo off, as in release), `govulncheck ./...`, then in `extension/`: `npm ci`, `npm run build`, `npm run lint`, `npm test`, `npm audit --omit=dev`. Protocol golden tests run inside `go test` and `npm test`, not as a separate step | `.github/workflows/ci.yml` | The workflow is green on the pull request that adds it; then `ci` becomes a required check on `main` |
| T0.8 | `release.yml` (manual): static build, target VSIX artifact; measure P0-NFR-01..05 | `.github/workflows/release.yml`, NFR numbers recorded by the author | Artifact installs on REF-WSL and shows `connected` (P0-FR-11); manual check: closing every VS Code window under Remote - WSL leaves the daemon running; P0-NFR numbers recorded |
| T0.9 | Spikes S1-S4 (section 7), each written up | `docs/spikes/S*.md`, small Go programs in `bench/spikes/` | All four written with numbers and a decision |
| T0.10 | `CONTRIBUTING.md` with prerequisites and commands | `CONTRIBUTING.md` | A clean-clone walkthrough works |

```mermaid
flowchart LR
  T01[T0.1 Go module] --> T03[T0.3 Protocol]
  T02[T0.2 Extension project] --> T03
  T03 --> T04[T0.4 Daemon]
  T04 --> T05[T0.5 Extension client]
  T04 --> T06[T0.6 CLI]
  T01 --> T07[T0.7 CI]
  T02 --> T07
  T05 --> T08[T0.8 Packaging]
  T06 --> T08
  T07 --> T08
  T01 --> T09[T0.9 Spikes]
  T08 --> T010[T0.10 CONTRIBUTING]
```

## 6. Test plan

- Unit: protocol golden files, error mapping, backoff schedule, status-bar mapping, doctor parsers (`/proc/mounts`, `/proc/sys/fs/inotify/*`, `/proc/version` for WSL) on fixture files.
- Integration (Go): daemon single instance, socket modes, hello mismatch, shutdown, using a temp `$STATE_DIR`.
- Integration (Node): spawn a real daemon binary through the extension's spawn code, check detach and reconnect.

## 7. Spikes (time-boxed, 0.5-1 day each)

| Id | Question | Method | Output |
|---|---|---|---|
| **S1** | Do changes made from Windows under `/mnt/c` produce inotify events in WSL2 today? | Write from Windows (PowerShell) and from WSL; observe with `inotifywait` | Confirm or correct spec section 6.3 |
| **S2** | What are `max_user_watches` and `max_queued_events` on REF-WSL, and how many directories do C-MEDIUM and C-LARGE have? | `cat /proc/sys/fs/inotify/*`, `find -type d \| wc -l` | Decide default degraded-mode behaviour and doctor advice |
| **S3** | SQLite throughput on WSL ext4 with WAL + `synchronous=FULL` using `modernc.org/sqlite`: commits/s at batch sizes 1, 10, 100, 1000 | Small Go program | Choose group-commit window and batch size; confirm pure Go SQLite is fast enough |
| **S4** | fsync cost per file vs `syncfs` for restoring 10k small files on WSL ext4 | Small Go program | Choose restore durability strategy |

Spikes run with a memory cap (REF-WSL has little free RAM) and write their data to a temp directory, never to the repo.

## 8. Deliverables

- Buildable repo with CI.
- Internal alpha VSIX (`linux-x64`) with a daemon that starts and connects.
- `rws doctor`.
- Four spike reports.
- `CONTRIBUTING.md`.

## 9. Exit criteria

- [ ] All P0 MUST requirements pass their acceptance tests.
- [ ] P0-NFR targets measured and recorded in T0.8 (even if some miss, with a note).
- [ ] The packaged VSIX installs on REF-WSL and connects, and the daemon survives closing every VS Code window under Remote - WSL.
- [ ] Spikes S1-S4 written; spec and Phase 1 plan updated from their findings.

## 10. Risks

| Risk | Mitigation |
|---|---|
| Spawned daemon dies with the VS Code server process group in WSL Remote | Spawn in a new session (`detached: true`) and `unref()`; test explicitly under VS Code Remote - WSL |
| VS Code Remote: extension runs on the WSL side, so binaries must target Linux, not Windows | Mark the extension `extensionKind: ["workspace"]` so it runs where the files are |
| Pure Go SQLite too slow for group commit | Spike S3 measures it; fallback is the cgo driver with a static musl build |

## 11. Open questions

- Publisher id for Marketplace and Open VSX (needs the owner's account).
- License (MIT, Apache-2.0, or source-available with a commercial tier). Decided: MIT (owner decision of 2026-12-29), in `LICENSE` and `extension/LICENSE`.
