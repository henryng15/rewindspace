# ADR 0007 - macOS port: FSEvents, cgo in one package, arm64 first

- **Status:** accepted (owner approval of 2027-01-01, in chat); amends [ADR 0004](0004-linux-wsl2-first.md) (platform traits) and [ADR 0006](0006-go-daemon-and-cli.md) (no cgo)
- **Date:** 2027-01-01

## Context

The Linux beta is released, so [ADR 0004](0004-linux-wsl2-first.md) and spec section 6.4 allow the macOS port. The owner has no Mac, and the budget is zero. GitHub runners give real macOS on Apple silicon for free to a public repository. Spikes [S7](../spikes/S7.md) and [S8](../spikes/S8.md) measured what macOS offers there.

## Decision

- **FSEvents** is the watcher. It is treated as a hint: barriers and a periodic scan look at the files themselves.
- **cgo only in `internal/macos`.** Linux binaries stay pure Go and static (`CGO_ENABLED=0`).
- **Per-system files, no watcher interface.** One binary has one watcher.
- **macOS 15 or later, `darwin-arm64`, APFS** for the preview. Current VS Code needs macOS 15, and macOS 27 runs on Apple silicon only.
- **Ad-hoc signing, no notarization.** The extension installs the binaries; browser downloads are not an install method.

## Rejected

- **kqueue:** one file descriptor for each file and no names.
- **Endpoint Security:** needs an entitlement that Apple grants to paid accounts.
- **FSEvents without cgo** (calling system libraries from pure Go): callbacks arrive on foreign threads, which relies on Go runtime internals.
- **macOS in a virtual machine on the owner's PC:** the licence allows macOS only on Apple hardware.

## Consequences

- Good: no cost, and one daemon code base with small seams.
- Cost: macOS binaries must be built on a macOS runner, some promises are weaker than on Linux ([port plan](../phases/phase-1-macos.md), section 3), and folder permission prompts can be checked only on a real Mac.
