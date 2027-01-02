# ADR 0006 - Go for the daemon and CLI

- **Status:** accepted, supersedes the language choice in [ADR 0001](0001-rust-daemon-typescript-extension.md)
- **Date:** 2026-12-24
- **Amended by:** [ADR 0007](0007-macos-port.md) (cgo in `internal/macos` only, so darwin binaries are built with cgo; Linux binaries stay `CGO_ENABLED=0`)

## Context

ADR 0001 chose Rust for `rewindspaced` and `rws`. The owner builds this part-time and alone, so time to a working Phase 1 matters more than the last few MiB of memory. The process split from ADR 0001 (daemon, CLI, thin TypeScript extension over JSON-RPC) stays.

The budgets that the language must meet:

| Budget | Source | Go fit |
|---|---|---|
| Idle RSS ≤ 150 MiB, busy ≤ 256 MiB (100k files) | P1-NFR-07, P1-NFR-08 | Yes. `debug.SetMemoryLimit` (soft limit) set below the RSS ceiling; GC overhead is tens of MiB |
| Barrier p95 ≤ 150 ms, capture p99 ≤ 1 s | P1-NFR-03, P1-NFR-05 | Yes. GC pauses are sub-millisecond, far below these targets |
| Daemon idle RSS with no workspace < 20 MiB | P0-NFR-02 | Yes, typically about 10 MiB |
| `fsync`, `syncfs`, `renameat2`, `FICLONE`, inotify, `flock` | spec sections 3 and 4 | Yes, through `golang.org/x/sys/unix` |

## Decision

- **Go** for `rewindspaced` and `rws`, using the Go version pinned in `go.mod`. The TypeScript extension is unchanged.
- **Pure Go build (`CGO_ENABLED=0`)**, so a static Linux binary runs on every distribution and WSL image without a glibc baseline.
- **Libraries, chosen per task when the task needs them, not up front:**

| Need | Candidate | Decided in |
|---|---|---|
| SQLite | `modernc.org/sqlite` (pure Go); fall back to `mattn/go-sqlite3` (cgo) only if spike S3 shows it is too slow | S3: decided, `modernc.org/sqlite` ([S3](../spikes/S3.md)) |
| Keyed BLAKE3 + derive key | `github.com/zeebo/blake3` | T1.1.2: decided, the pack footer hash; T1.1.7: derive key for the per-purpose keys; keyed mode in T1.1.4 |
| zstd | `github.com/klauspost/compress/zstd` | T1.1.1 |
| XChaCha20-Poly1305 | `golang.org/x/crypto/chacha20poly1305` | T1.1.1 |
| FastCDC | small in-house implementation (about 100 lines) or an existing package | T1.1.5 |
| inotify | `golang.org/x/sys/unix` directly; `fsnotify` hides queue overflow | T1.2.x |
| Property and model-based tests | `pgregory.net/rapid` | T1.1.x |
| Failpoints | a tiny in-house package enabled by a build tag; no code rewriting tool | T1.1.9 |
| Logging | `log/slog` (standard library) | T0.4 |
| Unicode normalization and case folding (names that macOS treats as one) | `golang.org/x/text` (`unicode/norm`, `cases`) | T1.10.4 |
| Keychain | `github.com/zalando/go-keyring` (Secret Service) | T1.1.7 |
| Shell parsing (Phase 2) | `mvdan.cc/sh/v3/syntax` | T2.6.1 |
| MCP server (Phase 3) | official Go SDK `github.com/modelcontextprotocol/go-sdk` | T3.5.1 |

## Consequences

- Good: faster iteration, simple concurrency, static binaries and trivial cross-compilation.
- Good: mature libraries for shell parsing (`mvdan.cc/sh`) and MCP (official Go SDK) settle two Phase 2-3 library choices up front; T2.6.1 still checks the parser's coverage.
- Cost: a garbage collector. Memory is held under the ceiling by the soft limit and by bounded caches, and RSS is measured in every benchmark.
- Cost: the soft limit only covers the Go heap. `modernc.org/sqlite` allocates its own memory outside it, so the SQLite page cache is bounded with `PRAGMA cache_size` and counted in the RSS budget.
- Cost: the race detector needs cgo. Tests run with `CGO_ENABLED=1 go test -race`; release binaries are built with `CGO_ENABLED=0`.
- Cost: no compiler-checked ownership. Data races are caught by `go test -race` in CI instead.
- Cost: pure Go SQLite is slower than the C library; spike S3 measures whether that matters at the group-commit rates we need.
