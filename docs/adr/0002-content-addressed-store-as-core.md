# ADR 0002 - Own content-addressed pack store as the core; reflink only as an optimization

- **Status:** accepted
- **Date:** 2026-12-23

## Context

The first target, WSL2, stores the Linux filesystem as ext4 in a virtual disk: no reflink. Reflink also cannot share blocks across filesystems. Filesystem snapshots (btrfs, ZFS, APFS) are not available everywhere and are not per-file.

## Decision

- The core store is **filesystem-independent**: content-addressed objects (keyed BLAKE3), zstd, XChaCha20-Poly1305, appended to immutable packs, indexed in SQLite.
- **Reflink / block cloning** (btrfs, xfs, APFS, ReFS Dev Drive) is used only where available, for Phase 4 base snapshots and drafts, never as a requirement.
- **Plain copy** is the last fallback.

## Consequences

- Good: same guarantees on every supported filesystem; dedup across files and versions; encryption at rest.
- Good: packs are self-describing, so the index can be rebuilt (`rws fsck --reindex`).
- Cost: we own pack format, compaction and scrubbing (this is also the Data Infrastructure showcase).
- Cost: restoring needs decode work; mitigated by parallel restore and `syncfs`.

## Alternatives considered

- **Git objects as the store (shadow repo):** familiar, but slow for many small writes, no encryption, `git gc` behaviour hard to control, packfiles not designed for continuous ingest.
- **One file per version (copy):** trivial, but no dedup, inode explosion, no encryption.
- **restic/borg as a library:** designed for periodic backups, not sub-second continuous capture with a journal.
