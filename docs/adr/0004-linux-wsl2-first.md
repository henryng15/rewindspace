# ADR 0004 - Linux and WSL2 first; macOS and Windows native later

- **Status:** accepted
- **Date:** 2026-12-23
- **Amended by:** [ADR 0007](0007-macos-port.md) (per-system files replace the platform traits)

## Context

The owner develops on Windows with WSL2. inotify semantics are well documented. Each platform's watcher (inotify, FSEvents, ReadDirectoryChangesW) and sandbox (bubblewrap, Seatbelt, AppContainer) differ a lot.

## Decision

- Phase 1-4 ship on **Linux x86_64 and WSL2** (Linux filesystem only, `/mnt/<drive>` refused).
- Platform-specific code stays behind traits (`Watcher`, `Cloner`, `Sandbox`) from day one.
- macOS port starts after Phase 1 capture is stable; Windows native after that. ReFS Dev Drive block cloning keeps Windows viable for Phase 4 later.

## Consequences

- Good: one platform to get right first, on the owner's own machine (dogfooding).
- Cost: excludes macOS users at beta, a large share of developers. Accepted to keep the beta reliable.
