# ADR 0001 - Rust daemon, TypeScript extension, separate processes

- **Status:** language choice superseded by [ADR 0006](0006-go-daemon-and-cli.md) (Go); the process split below still holds
- **Date:** 2026-12-23

## Context

Protection must keep running when VS Code reloads or closes, recovery must work without VS Code, and the capture path needs predictable latency and memory on small machines (REF-WSL has ~10 GiB for WSL, half used by VS Code).

## Decision

- A long-lived **daemon in Rust** (`rewindspaced`) owns capture, storage, restore and all agent-runtime features.
- A **CLI in Rust** (`rws`) for recovery, hooks and the MCP server.
- The **VS Code extension in TypeScript** is a thin client over JSON-RPC on a Unix socket.

## Consequences

- Good: no GC pauses in the capture path, small RSS, safe concurrency, crash isolation from the extension host.
- Good: recovery and agent hooks work without VS Code.
- Cost: per-platform binaries and target-specific VSIX packages (Phase 0 pipeline).
- Cost: a versioned IPC protocol to maintain (generated types reduce drift).

## Alternatives considered

- **All in the extension host (Node):** simplest, but dies with VS Code, competes with other extensions for the event loop, weaker control over fsync and memory.
- **Go daemon:** good fit too; Rust chosen for tighter memory control and the crypto/compression crate ecosystem.
