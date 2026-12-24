# ADR 0005 - Reuse OS sandboxes; do not build isolation primitives

- **Status:** accepted
- **Date:** 2026-12-23

## Context

Phase 4 needs agents confined to a draft. Isolation is security-critical and easy to get wrong. The product's value is in drafts, preview, merge and journaled accept, not in a new sandbox.

## Decision

- Linux: **bubblewrap** (user namespaces) with a profile built by Rewindspace; overlayfs via bubblewrap's overlay options.
- macOS later: Seatbelt profiles. Windows later: to research.
- Agent-native sandboxes are supported as an alternative mode (generate their config) when nesting fails.
- Copy-on-write drafts are **never** described as isolation on their own.

## Consequences

- Good: battle-tested isolation, small attack surface of our own.
- Cost: depends on unprivileged user namespaces (blocked on some hardened systems); detected by `rws doctor`.
- Cost: per-agent allow-lists (credentials, caches) to maintain.
