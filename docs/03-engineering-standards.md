# 03 - Engineering Standards

These rules apply to every phase. Phase documents add phase-specific tests and targets on top.

## 1. Code standards

### Go

- Go version pinned in `go.mod` (`go` and `toolchain` lines).
- `gofmt -l .` prints nothing; `go vet ./...` and `staticcheck ./...` MUST pass.
- Errors are returned and wrapped with `fmt.Errorf("...: %w", err)`. No `panic` outside `main` startup, tests and the stubs of a red commit.
- `unsafe` and raw syscalls only in `internal/capture` (OS bindings) and `internal/sandbox`; every use has a comment saying why it is safe.
- Every goroutine has an owner and a stop path (context cancellation). No unbounded goroutine fan-out over filesystem work.
- The daemon sets `debug.SetMemoryLimit` below the RSS ceiling.
- Logging with `log/slog` (JSON handler); structured fields, no file contents and no secret values in logs.
- Dependencies: `go mod tidy` leaves no diff, `govulncheck ./...` passes, and every new dependency is justified in its pull request.

### TypeScript (extension)

- `strict: true`. ESLint with zero warnings (`--max-warnings 0`); no separate formatter. No `any` without a comment.
- The extension never touches workspace files for protection purposes; it only calls the daemon.
- Activation event: `onStartupFinished`. Activation MUST finish in < 200 ms (measured in tests).

## 2. Testing strategy

| Layer | Tool | What it covers | Gate |
|---|---|---|---|
| Unit | `go test`, `vitest` | Pure logic: record encoding, plan building, grouping, attribution rules | Every PR |
| Property-based | `pgregory.net/rapid` | Random fs-operation sequences against a model; invariants in section 2.1 | Every PR (short), nightly (long) |
| Integration | `go test` with temp dirs | Daemon + real filesystem + SQLite | Every PR |
| Fault injection | in-house failpoints (build tag `failpoint`) + `SIGKILL` harness | Crash at every failpoint in ingest, commit, compaction, restore | Every PR (all store failpoints, in `ci.yml`) |
| Power-loss | LazyFS (FUSE that drops unsynced data) | Durability claims of section 3 of the spec | Nightly |
| Extension integration | `@vscode/test-electron` | UI flows against a real daemon | Every PR |
| End-to-end scenarios | Scripted shell + agent-hook replays | "rm -rf then restore", "git reset --hard then restore", agent traces | Every PR (fast set) |
| Benchmarks | Own harness + `hyperfine` + `criterion` | Section 3 | Nightly, release |

### 2.1 Storage invariants (checked by property tests)

1. **Round trip:** for every durable version `V` of path `P`, restoring `V` yields bytes whose hash equals `V.object_id`.
2. **No dangling metadata:** every `object_id` referenced by a version exists in a pack with a valid record, after any crash point.
3. **Conflict safety:** right before each replace or delete, a restore never changes a path whose current hash differs from the hash its pre-restore checkpoint captured, or from the plan's expected hash unless the policy is `overwrite`.
4. **Monotonic sequence:** sequence numbers per workspace are strictly increasing across restarts.
5. **GC safety:** after GC, the newest durable version of every existing path and every in-retention tombstone predecessor is still restorable.
6. **Idempotent resume:** resuming an interrupted restore any number of times yields the same final state as one uninterrupted run. If a resume at daemon start fails, the rollback yields the state before the restore (spec section 4.3 step 5); a resume the user starts that fails leaves the restore `failed` (step 6).

### 2.2 Model-based test design

The model is an in-memory map `path → node` (file content and mode bits, symlink target, or folder) plus the contents that died since the last check. The test (`tests/model`, T1.2.10) runs a real daemon process on a real temp workspace and drives it over its socket. The generator emits: create, overwrite, append, same-size rewrite in place, truncate, rename (file and directory, also over a file or symlink), delete (file and recursive), a change deleted before it can be read, chmod, symlink, rename into and out of the workspace, sleeps, barriers, and "crash daemon": a `SIGKILL` of the daemon process, then a start, so nothing in flight is finished and the start reconciles the workspace.

The settle is a barrier (spec 2.2) that returns `barrier_ok = true`; one with gaps is run again. The checks run after each such barrier (owner decision of 2026-12-26, in chat), both the ones the generator places among the operations and the one that ends each sequence, not after every operation, so that several operations race the capture between two checks. After each barrier:

- the latest durable version of every file and symlink in scope equals the model (content, kind, mode bits);
- every stored path that is gone has a tombstone or a missed-version marker as its latest version, and nothing out of scope is stored;
- every content that died since the last check (deleted, renamed or moved over, or in a deleted folder) has a row of its own in the history of its path: a version of that content stored after it came there and before the same content came there again (a later copy does not stand for the lost one), or a missed-version marker of a change made after that. No other death may use that row, so two contents lost at one path need two markers. Otherwise a gap must cover its path from its death up to the barrier. The one exception is the inotify merge limit of spec 2.2 (the `timeout` reason; owner decision of 2026-12-26, in chat): a file moved or renamed onto a path, then replaced by a file moved onto that path from outside the workspace or from a folder the daemon does not watch, with no other operation on the path, its folder or a folder above it and no wait between the two, may lack a marker; only the first of the two;
- after a crash, the same holds: only what was durable survives, the start's reconcile scan captures the files as they are, and a content lost while the daemon did not run is covered by the gap of the downtime.

The model allows the limits of spec section 8, which the generator stays out of, and the no-event limit of spec 2.2 below a folder made since the last barrier.

### 2.3 Coverage

- `go test -coverprofile` for Go. Targets: `internal/store`, `internal/restore` ≥ 85% of statements; others ≥ 70%.
- Coverage is reported, not used as the only quality gate. Invariant tests are the real gate.

## 3. Benchmark methodology

### 3.1 Reference machines

| Id | Machine | Notes |
|---|---|---|
| **REF-WSL** | Owner's Windows PC, WSL2, ext4 VHD, 20 GiB RAM for WSL (`MemTotal` 20001 MiB, spike S2) | Primary target; record CPU model, disk type |
| **REF-CI** | GitHub-hosted `ubuntu-latest` | Noisy; trend only, never a hard gate |
| **REF-MAC** | Apple Silicon (later) | From Phase 1 macOS port |

Memory rule for REF-WSL: the VM freezes when RAM runs out. Benchmarks MUST cap parallel jobs, set an RSS ceiling for the daemon and run a watchdog that stops the run when `MemAvailable` drops below 400 MiB.

### 3.2 Corpora

Pinned by commit hash in `bench/corpora.toml`, fetched by the harness (`go run ./bench/harness fetch <id>`, T1.8.0) into `$XDG_CACHE_HOME/rewindspace-bench`, never committed.

| Id | Source | Rough size | Purpose |
|---|---|---|---|
| **C-SMALL** | A small web app: the create-vite package of `vitejs/vite` (its app templates) + 754 generated files | 1000 files | Typical student project |
| **C-MEDIUM** | A mid-size OSS repo (e.g. `django/django` at a pinned tag) | ~5-10k files | Typical project |
| **C-LARGE** | A large OSS repo (e.g. `torvalds/linux` at a pinned tag) | ~80k+ files | Stress |
| **C-BINARY** | Generated: 200 files of 1-100 MiB, mixed compressible and random | ~5 GiB | Chunking, quota |
| **C-CHURN** | Scripted workload: N writes/s across M files with given size distribution | synthetic | Capture latency |

Exact file counts and sizes are measured and stored with every result.

### 3.3 Metrics

| Metric | Definition |
|---|---|
| `ingest_time_s` | Registration until status becomes Protected |
| `ingest_mib_s` | In-scope bytes / ingest time |
| `capture_latency_ms` p50/p95/p99 | Time from the workload's write completion to the version being durable. The harness takes, for each write, the `captured_at_ms` of the first content version of its path at least as new as the write (its mtime not older): its own version, or for a write written over before it was read, the version of a later write, so every write counts and a lagging capture shows. `captured_at_ms` is set just before the group commit, so up to about 40 ms early (T1.8.3); the daemon's `lag_ms_p99` is recorded next to it. A run with a write no version covers, or with no latency, fails |
| `missed_versions` | Count of missed-version markers under a given churn |
| `unstored_writes` | Count of the workload's writes with no version of their own: no content version of their path has the size and mtime the write left |
| `barrier_latency_ms` p50/p95/p99 | Barrier call to return |
| `restore_time_s` | 1 file, 1k files, all files of C-MEDIUM, after `rm -rf`. Phase 1 measures only all files, the case of P1-NFR-09 (T1.8.3) |
| `idle_cpu_pct`, `idle_rss_mib` | 10 min idle after ingest |
| `busy_cpu_pct`, `busy_rss_mib` | Under C-CHURN at 100 changes/s |
| `store_ratio` | Store bytes / in-scope plaintext bytes after ingest |
| `write_amplification` | Bytes written to store / bytes changed in workspace under churn |
| `gc_time_s`, `compaction_time_s` | For a store with 50% dead bytes |

### 3.4 Reporting

- Each run writes `<date>-<machine>-<git sha>.json` (schema in `bench/harness/result.go`), and `-runs N` writes the median and spread of the N runs in `<date>-<machine>-<git sha>-<corpus>-<benchmark>-summary.json` (T1.8.3); the runs kept as evidence go to `bench/results/` (`-out bench/results`) with a Markdown summary. `bench/README.md` lists the command of each P1-NFR.
- A release MUST include a benchmark summary in the changelog.
- Report medians of at least 5 runs and the spread. Never report a single best run.
- A target is met when the median of the runs meets it; a report says how many runs missed it (owner decision of 2026-12-28 (in chat), "giữ median rule cho NFR-07", for P1-NFR-07 on the T1.8.3 review; provisional for other targets, which the owner can override).

## 4. CI/CD

| Workflow | Trigger | Steps |
|---|---|---|
| `ci.yml` | PR, push to `main` | one job named `ci`: `gofmt -l .`, `go vet ./...`, `staticcheck ./...`, `GOOS=darwin CGO_ENABLED=0` `go vet` and `staticcheck` over the packages in `scripts/darwin-packages.txt` (since T1.9.2), `CGO_ENABLED=1 go test -race ./...` (cgo for the race detector, tests only), `CGO_ENABLED=0 go build ./...` (cgo off, as in release), `govulncheck ./...`, the same `go vet`, `staticcheck` and `govulncheck` in the separate `bench/spikes` module, extension `npm ci`, build, lint, unit tests and later integration tests, `npm audit --omit=dev`; `go vet -tags failpoint ./...`, `staticcheck -tags failpoint ./...` and the fault subset, `go test -tags failpoint ./internal/failpoint/... ./tests/fault/... ./internal/daemon/... ./internal/restore/...` (since T1.1.9 every store failpoint, as crash and as error; since T1.2.12 the in-process capture fault tests of the daemon) and `go test -tags failpoint -run 'TestS11|TestS18' ./tests/e2e/` (since T1.8.1 scenario S-11, and S-18 at full size, which the race run shrinks); later property tests (short). Protocol golden tests run inside `go test` and `npm test`. The job allows unprivileged user namespaces on the runner, runs `go test` with `-v` and lists every skipped Go test at the end (issue #100) |
| `macos.yml` | PR that touches Go files, `go.mod`, `go.sum`, `scripts/`, testdata or the workflow; push to `main`; nightly; manual | since T1.9.2: `go test -race` over the packages in `scripts/darwin-packages.txt` on `macos-15`, and on `macos-26` too except on pull requests; lists every skipped test. Not a required check, since it is path filtered; port pull requests merge only when it is green |
| `nightly.yml` | schedule, manual | LazyFS power-loss suite (since T1.8.2: builds LazyFS, then `go test -race ./tests/fault/powerloss/`); later long property tests and benchmarks on REF-CI. All failpoints already run in `ci.yml` |
| `fs-evidence.yml` | manual | filesystem evidence runs (since T1.8.9): `scripts/fs-evidence.sh` on ext4, btrfs and xfs loop images on `ubuntu-24.04`, and its racy rule test on `ubuntu-22.04` (a kernel before 6.13); results uploaded as artifacts ([filesystem evidence](spikes/filesystem-evidence.md)) |
| `spike-macos-watch.yml`, `spike-macos-fs.yml` | push to their spike branch, manual | spikes [S7](spikes/S7.md) and [S8](spikes/S8.md) on `macos-15`, `macos-26` and `macos-26-intel`; measurements only, not a gate |
| `release.yml` | tag `v*` | build daemon + CLI per target, sign, package per-target VSIX, attach to GitHub release, publish to Open VSX, call `marketplace.yml` |
| `marketplace.yml` | called by `release.yml` on a tag `v*` | check the signature of the released VSIX, publish it to the Marketplace with Trusted Publishing (since T1.8.10) |

This table is the target. Each gate is added by the task that creates what it checks: T0.7 starts `ci.yml` with exactly the steps listed in its task row, including `npm audit` and a pure Go build matching the release. Tool versions (`staticcheck`, `govulncheck`) are pinned in the workflow and actions are pinned by major version. Short property tests join with the first `rapid` tests in M1.1. The fault subset joins with T1.1.9, extension integration tests with T1.7.0, and `nightly.yml` with T1.8.2, which runs the power-loss suite there by the decision of spike S6 (the workflow moved here from T1.8.0); the long property run of T1.2.10 and the T1.8.0 benchmark harness run by hand until the owner adds them to it. T0.8 starts `release.yml` with a manual trigger only: it builds `linux-x64` and uploads the unsigned VSIX as a workflow artifact. T1.8.5 adds the tag trigger: on a tag push `v*` it checks the tag against the `package.json` version, signs the binaries and the VSIX with Sigstore keyless signing (`cosign sign-blob --bundle` with the workflow's GitHub OIDC identity) in a job of its own, the only one with `id-token: write` that runs steps (since T1.8.10 a step-less job also has it, to hand it to `marketplace.yml`), which runs no npm or Go code, attaches them with their bundles and `SHA256SUMS` to a GitHub pre-release, and publishes the VSIX as a pre-release to Open VSX from a job in the GitHub environment `release`, which holds `OVSX_PAT`, with the `ovsx` locked in `package-lock.json`. T1.8.10 moves the Marketplace publish to `marketplace.yml`, a reusable workflow that `release.yml` calls after the GitHub release, in the environment `marketplace` (no secret, the one the Marketplace policy names), and only when the calling repository is this one, since a public reusable workflow can be called from any repository: it checks the VSIX signature against `release.yml`, then runs the locked `vsce publish --oidc` (Trusted Publishing, no stored token); a file of its own, so its OIDC token cannot get a Sigstore certificate with the identity of `release.yml`. It triggers only on `workflow_call` and its job is gated on `github.event_name == 'push'` and a `v*` tag ref like the jobs of `release.yml`, which `TestMarketplaceWorkflowGates` in the same test file checks. Every signing, release and publish job of `release.yml` is gated on `github.event_name == 'push'` as well as the tag ref, so a manual run of it, also on a tag, only builds; `tests/workflows/release_test.go` checks these gates. **Exception to the pinning rule above:** `release.yml` and `marketplace.yml`, whose jobs hold the signing identity, the Marketplace OIDC identity and the Open VSX token, pin every action by full commit SHA with the version in a comment, and pin the cosign they install (`cosign-release`).

### 4.1 Packaging

- The daemon and CLI binaries are bundled inside **platform-specific VSIX** packages (`vsce package --target linux-x64`, later `linux-arm64`, `darwin-arm64`, `darwin-x64`, `win32-x64`). Both Marketplace and Open VSX support target-specific extensions.
- Linux binaries are static pure Go builds (`CGO_ENABLED=0`), so they run on common distributions and WSL images.
- Binaries are signed with Sigstore (`cosign sign-blob`), signature published with the release.

### 4.2 Release process

1. Update `CHANGELOG.md` (Keep a Changelog format) and version numbers (extension `package.json`; Go binaries get the same version through `-ldflags -X`).
2. Run the release checklist: full fault suite green, benchmarks run on REF-WSL, guarantee doc reviewed.
3. Tag `vX.Y.Z`. Pre-releases use Marketplace pre-release channel (`vsce publish --pre-release`, odd minor versions).
4. The Marketplace takes the GitHub OIDC token of `marketplace.yml` (Trusted Publishing, `vsce publish --oidc`), so it needs no stored secret; `OVSX_PAT` lives only in the GitHub environment `release`.

### 4.3 Versioning and migrations

- Semantic versioning. Store format and SQLite schema have their own version numbers.
- Schema migrations are forward-only, tested from every released schema version, and run inside one transaction.
- A daemon MUST refuse to open a store with a newer major format version.

## 5. Security and privacy

### 5.1 Threat model

| Threat | In scope | Mitigation |
|---|---|---|
| Store copied off the machine (backup tool, cloud sync, stolen disk image) | Yes | Content and sensitive metadata encrypted at rest |
| Another local user reads the store | Yes | Directories `0700`, files `0600`, socket `0600` |
| Malicious process running as the same user | **No** | It can read the workspace itself; documented |
| Agent prompt injection asking the agent to delete history | Partly | Store outside workspace; `rws` commands that purge history require interactive confirmation; hooks never expose purge |
| Supply chain | Yes | `govulncheck`, `go.sum` and `package-lock.json` committed, minimal dependencies, signed releases |

### 5.2 Data handling rules

- **No network calls** in the daemon, CLI or extension, except the explicit, opt-in features that say so (none in Phase 1-3).
- **No telemetry** by default. If added later: opt-in, documented fields, counts only, never paths or content.
- File **paths are stored in plaintext** in SQLite for queryability. This is documented; a later option may encrypt the whole database (SQLCipher).
- Event payloads that can contain commands, prompts or tool inputs are encrypted.
- Secret-pattern files: opt-in only, redacted in UI, never exported (spec section 1.4).
- `rws purge` deletes the history of one workspace or of all of them, only after the user types `yes` on a terminal, and removes nothing outside `$DATA_DIR/workspaces/`. The folders stay registered and protected (Phase 1 section 5.12).

## 6. Observability of Rewindspace itself

- Logs: JSON lines, rotated (10 MiB x 5), level `info` by default.
- Metrics: counters and histograms kept in memory, exposed through `daemon.metrics` (for the extension's "Diagnostics" command and for benchmarks).
- `rws doctor`: checks filesystem support, inotify limits, keychain availability, store integrity summary, daemon version match.
- `rws bugreport`: bundles logs, metrics, config and `doctor` output, with paths hashed, for the user to attach manually.

## 7. Documentation standards

- Each phase updates: user guide (`docs/user/`), guarantee spec if affected, ADRs for new decisions, changelog.
- Diagrams: D2 with `--sketch` for maps, Mermaid inside Markdown for sequences and state machines. Commit sources next to rendered SVG.
- Style: short sentences, bold key terms, `-` bullets, plain hyphen only.

## 8. Definition of Done (any task)

- [ ] Task traced to a plan id in `docs/phases/` or an ADR, or a named exemption from `AGENTS.md`.
- [ ] Tests written first in a red commit that compiles and fails, red and green runs in the pull request. Bootstrap tasks: the `Done when` output instead. Docs-only: n/a, stated in the pull request.
- [ ] Landed through a pull request with an `## Independent review` comment on the final head commit and every finding answered (see `AGENTS.md`).
- [ ] Invariant and fault tests still green.
- [ ] Docs updated (user guide, spec, phase doc status).
- [ ] No new `go vet`, `staticcheck` or ESLint warnings; `govulncheck` clean.
- [ ] Memory and CPU impact checked if the change touches capture, store or restore.
- [ ] Commit messages follow `AGENTS.md`.
