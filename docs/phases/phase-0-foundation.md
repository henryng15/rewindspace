# Phase 0 - Foundation

| | |
|---|---|
| **Goal** | Everything needed to build, test, package and release, with a daemon and extension that talk to each other, before any protection logic |
| **Why first** | Phase 1 is hard enough; it should not also fight build, IPC and packaging problems |
| **Skills shown** | Systems setup, IPC design, CI/CD, cross-target packaging |
| **Release** | Internal alpha (not published) |
| **Estimate** | 2-3 weeks part-time |

## 1. Scope

In scope:

- Rust workspace with empty crates from the target layout ([02-architecture.md](../02-architecture.md#6-repository-layout-target)).
- `rws-proto` with the handshake and status types, JSON Schema and TypeScript generation.
- `rewindspaced`: single-instance lock, socket, `daemon.hello`, `daemon.status`, `daemon.shutdown`, structured logs, detach.
- Extension: activate, find or spawn the daemon, connect, show connection state, reconnect.
- `rws`: `status`, `doctor`.
- CI (`ci.yml`), release dry run (`release.yml`) producing a signed `linux-x64` VSIX artifact.
- Test, fault and benchmark harness skeletons.
- Time-boxed spikes that de-risk Phase 1 (section 7).

Out of scope: capture, storage, restore, any UI beyond status.

## 2. Inputs

- This documentation set.
- GitHub repo `henryng15/rewindspace` (private).
- REF-WSL machine.

## 3. Requirements

### 3.1 Functional

| Id | Pri | Requirement | Acceptance |
|---|---|---|---|
| P0-FR-01 | MUST | `cargo build --workspace` and `npm run build` (extension) succeed from a clean clone with documented prerequisites | CI job `build` green on a fresh runner |
| P0-FR-02 | MUST | Only one daemon per OS user | Starting a second daemon exits with code 3 and message "already running (pid N)" |
| P0-FR-03 | MUST | Daemon listens on `$STATE_DIR/daemon.sock` with mode `0600`, directory `0700` | Integration test checks modes |
| P0-FR-04 | MUST | `daemon.hello` negotiates protocol major version; mismatch returns error `-32001 protocol_mismatch` with both versions | Unit + integration test |
| P0-FR-05 | MUST | Extension spawns the bundled daemon if none is running, detached, so closing VS Code does not stop it | Test: start VS Code, close it, daemon pid still alive |
| P0-FR-06 | MUST | Extension reconnects with exponential backoff (250 ms → 8 s) after daemon restart | Test kills daemon, extension reconnects, status bar returns to connected |
| P0-FR-07 | MUST | Status bar shows `Rewindspace: connected` / `starting` / `not running` | Extension integration test |
| P0-FR-08 | MUST | `rws status` prints daemon version, protocol, uptime, pid; exit 1 if not running | CLI test |
| P0-FR-09 | MUST | `rws doctor` reports: OS, kernel, WSL yes/no, filesystem type of a given path, whether the path is a drvfs mount (`/mnt/<x>`), inotify `max_user_watches` and `max_queued_events`, keychain availability, store dir permissions | Manual check on REF-WSL + unit tests for parsers |
| P0-FR-10 | MUST | Generated JSON Schema and TS types are checked into the repo and CI fails if stale | CI step `schema-fresh` |
| P0-FR-11 | MUST | `release.yml` (manual trigger) builds `linux-x64` daemon + CLI, bundles them into a target-specific VSIX, signs binaries with Sigstore, uploads artifacts | Workflow run artifact downloadable; `cosign verify-blob` passes |
| P0-FR-12 | SHOULD | Daemon log rotation (10 MiB x 5) | Unit test on rotation logic |
| P0-FR-13 | SHOULD | `rws service install` writes a systemd user unit when systemd is available | Manual on a systemd distro |

### 3.2 Non-functional

| Id | Requirement | Target |
|---|---|---|
| P0-NFR-01 | Extension activation time | < 200 ms (excluding daemon spawn) |
| P0-NFR-02 | Daemon idle RSS (no workspaces) | < 20 MiB |
| P0-NFR-03 | Daemon cold start to socket ready | < 300 ms on REF-WSL |
| P0-NFR-04 | CI wall time for `ci.yml` | < 15 min |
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
    Ext->>D: spawn detached (setsid, stdio to log)
    D->>D: flock(daemon.lock) or exit 3
    D->>D: mkdir STATE_DIR 0700, bind socket 0600
    loop until ready or 5 s
      Ext->>Sock: connect (100 ms backoff)
    end
  end
  Ext->>D: daemon.hello {client, version, protocol: 1}
  D-->>Ext: {daemon_version, protocol, capabilities}
```

- Stale socket file (no listener): the daemon removes it after acquiring the lock.
- Version skew: if the extension bundles a newer daemon than the running one, it asks the old daemon to `daemon.shutdown {reason: "upgrade"}` only when no restore is in progress, then spawns the new one.

### 4.2 Protocol crate

- Every method has `Params` and `Result` structs deriving `Serialize`, `Deserialize`, `JsonSchema`.
- `cargo run -p rws-proto --bin gen-schema` writes `schema/protocol.schema.json`; `npm run gen:types` writes `extension/src/gen/protocol.ts`.
- Error codes are an enum with stable numbers in the `-32000..-32099` range.

### 4.3 Bundled binaries in the VSIX

- Path: `extension/bin/<target>/rewindspaced` and `rws`.
- The extension resolves the binary by `process.platform` + `process.arch`; if missing, it shows "This platform is not supported yet".
- `rws` is also exposed to the user: the extension offers "Add rws to PATH" (symlink into `~/.local/bin`), needed later for agent hooks.

## 5. Work breakdown

| Id | Task | Output | Done when |
|---|---|---|---|
| T0.1 | Create Rust workspace, crates, `rust-toolchain.toml`, `rustfmt.toml`, `clippy.toml`, `deny.toml` | `Cargo.toml`, `crates/*` | `cargo build`, `cargo clippy`, `cargo deny check` pass |
| T0.2 | Create extension project (TypeScript, esbuild, ESLint, Prettier, vitest, `@vscode/test-electron`) | `extension/` | `npm run build`, `npm test` pass |
| T0.3 | `rws-proto`: hello, status, shutdown types; error enum; schema + TS generation | `crates/rws-proto`, `schema/`, `extension/src/gen/` | Freshness check passes |
| T0.4 | Daemon: lock, socket, JSON-RPC loop, hello/status/shutdown, logging, rotation | `crates/rws-daemon` | Integration tests P0-FR-02..04 |
| T0.5 | Extension: daemon locator, spawn, connect, backoff, status bar, output channel | `extension/src/daemon/*` | Tests P0-FR-05..07 |
| T0.6 | CLI: `status`, `doctor` | `crates/rws-cli` | Tests P0-FR-08, 09 |
| T0.7 | `ci.yml` | `.github/workflows/ci.yml` | Green on main |
| T0.8 | `release.yml` dry run with Sigstore signing | `.github/workflows/release.yml` | Artifact + signature verify |
| T0.9 | Fault harness skeleton: `fail` crate wired, a test that crashes the daemon at a failpoint and restarts it | `tests/fault/` | One passing crash test |
| T0.10 | Benchmark harness skeleton: `bench/corpora.toml`, fetch script, result JSON schema, memory watchdog | `bench/harness/` | Harness fetches C-SMALL and writes a dummy result |
| T0.11 | Spikes S1-S6 (section 7), each written up | `docs/spikes/S*.md` | All six written with conclusions |
| T0.12 | `CONTRIBUTING.md` with prerequisites and commands | `CONTRIBUTING.md` | A clean-clone walkthrough works |

## 6. Test plan

- Unit: protocol encoding, error mapping, doctor parsers (`/proc/mounts`, `/proc/sys/fs/inotify/*`, `/proc/version` for WSL).
- Integration: daemon single instance, socket modes, hello mismatch, shutdown.
- Extension integration: spawn, reconnect, status bar.
- Fault skeleton: crash at failpoint, restart, socket recovers.

## 7. Spikes (time-boxed, 0.5-2 days each)

| Id | Question | Method | Output |
|---|---|---|---|
| **S1** | Do changes made from Windows under `/mnt/c` produce inotify events in WSL2 today? | Write from Windows (PowerShell) and from WSL; observe with `inotifywait` | Confirm or correct spec section 6.3 |
| **S2** | What are `max_user_watches` and `max_queued_events` on REF-WSL, and how many directories do C-MEDIUM and C-LARGE have? | `cat /proc/sys/fs/inotify/*`, `find -type d | wc -l` | Decide default degraded-mode behaviour and doctor advice |
| **S3** | SQLite throughput on WSL ext4 with WAL + `synchronous=FULL`: commits/s at batch sizes 1, 10, 100, 1000 | Small Rust bench | Choose group-commit window and batch size |
| **S4** | fsync cost per file vs `syncfs` for restoring 10k small files on WSL ext4 | Rust bench | Choose restore durability strategy |
| **S5** | Fidelity of VS Code shell integration events: command line, cwd, exit code, timing; behaviour in bash/zsh/fish | Test extension | Decide what terminal actions can show in Phase 1 |
| **S6** | Can LazyFS (or equivalent) run in GitHub Actions? | Try in a workflow | Decide whether power-loss tests run in CI or only locally |

## 8. Deliverables

- Buildable repo with CI.
- Internal alpha VSIX (`linux-x64`) with daemon that starts and connects.
- `rws doctor`.
- Six spike reports.
- `CONTRIBUTING.md`.

## 9. Exit criteria

- [ ] All P0 MUST requirements pass their acceptance tests.
- [ ] P0-NFR targets measured and recorded (even if some miss, with a note).
- [ ] Release dry run produces a signed VSIX that installs on REF-WSL.
- [ ] Spikes S1-S6 written; spec and Phase 1 plan updated from their findings.

## 10. Risks

| Risk | Mitigation |
|---|---|
| Spawned daemon dies with the VS Code server process group in WSL Remote | Use `setsid` and double fork; test explicitly under VS Code Remote - WSL |
| VS Code Remote: extension runs on the WSL side, so binaries must target Linux, not Windows | Mark the extension `extensionKind: ["workspace"]` so it runs where the files are |
| glibc mismatch on older distros | Build with musl or an old glibc baseline (manylinux-style container) |

## 11. Open questions

- Publisher id for Marketplace and Open VSX (needs the owner's account).
- License (MIT, Apache-2.0, or source-available with a commercial tier). Decide before the public beta.
