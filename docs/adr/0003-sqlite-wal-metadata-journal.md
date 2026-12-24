# ADR 0003 - SQLite (WAL, synchronous=FULL) for metadata and journals

- **Status:** accepted
- **Date:** 2026-12-23

## Context

Metadata must be crash-consistent, queryable (Timeline, history, feed cursors), and cheap to operate. Writes come in bursts.

## Decision

- One SQLite database per workspace, `journal_mode=WAL`, `synchronous=FULL` for transactions that make versions durable.
- **Group commit**: one transaction per batch (≤ 20 ms window or 256 versions).
- Single writer task; read-only connections for queries.

## Consequences

- Good: proven crash safety, transactions across versions/objects/events, SQL for queries.
- Good: per-workspace files keep blast radius small and make purge simple.
- Cost: write throughput bounded by fsync rate; group commit and spike S3 tune it.
- Cost: paths stored in plaintext (documented); whole-database encryption (SQLCipher) is a later option.

## Alternatives considered

- **RocksDB / sled / redb:** faster writes, but less queryable and more tuning; not needed at expected rates.
- **Custom log only:** maximum control, but rebuilding indexes and queries is a large cost for little gain.
