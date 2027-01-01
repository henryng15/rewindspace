# 04 - Roadmap

![Roadmap](diagrams/roadmap.svg)

Source: [diagrams/roadmap.d2](diagrams/roadmap.d2).

## 1. Phases at a glance

| Phase | Goal | Main engineering skill | Release | Plan |
|---|---|---|---|---|
| **0 - Foundation** | Repo, CI, IPC skeleton, packaging pipeline | Delivery, systems | Internal | [phase-0](phases/phase-0-foundation.md) |
| **1 - Workspace Protection** | Continuous protection, Timeline, diff, selective undo, security, budgets | **Data Infrastructure** | **Public beta** | [phase-1](phases/phase-1-workspace-protection.md) |
| **2 - Agent Observability** | Claude Code hooks, barrier, trace, attribution, step undo | **AI Infra: execution tracing** | Public update | [phase-2](phases/phase-2-agent-observability.md) |
| **3 - Context Change Feed** | MCP change feed, read receipts, stale-context alerts | **AI Infra: context management** | Public update | [phase-3](phases/phase-3-context-change-feed.md) |
| **4 - Safe Execution** | Draft workspaces, sandbox, accept/discard, forks, eval harness | **AI Infra: agent runtime** + Data | Advanced release | [phase-4](phases/phase-4-safe-execution.md) |

## 2. Dependencies

```mermaid
flowchart LR
  P0[Phase 0 Foundation] --> P1[Phase 1 Protection]
  P1 -->|journal, versions, restore engine| P2[Phase 2 Observability]
  P1 -->|durable events, cursors| P3[Phase 3 Change Feed]
  P2 -->|sessions, read events| P3
  P1 -->|object store, restore engine| P4[Phase 4 Safe Execution]
  P2 -->|trace of draft runs| P4
```

- Phase 3 needs Phase 2 for session identity and Read tool events.
- Phase 4 needs the restore engine (accept = journaled restore) and the object store (materialize drafts).
- macOS support can start any time after Phase 1 M1.2 (capture) is stable, in parallel with Phase 2. Plan: [Phase 1 on macOS](phases/phase-1-macos.md).

## 3. Effort estimate

Rough estimate for **one developer working part-time (~15-20 h/week)**. Re-estimate at the end of each milestone.

| Phase | Estimate | Biggest uncertainty |
|---|---|---|
| 0 | 1-1.5 weeks | Detached daemon spawn under VS Code Remote - WSL |
| 1 | 10-14 weeks | Capture correctness under churn, restore crash safety |
| 2 | 5-7 weeks | Hook payload stability across agent versions, attribution accuracy |
| 3 | 4-6 weeks | Mapping returned Read content to versions; agent adoption of MCP tools |
| 4 | 8-12 weeks | Sandbox details (agent credentials, toolchains), 3-way merge UX |

## 4. Release gates

| Release | Gate |
|---|---|
| Internal alpha (end of Phase 0) | Extension installs, daemon starts, hello round trip, CI green (unsigned VSIX) |
| **Public beta** (end of Phase 1) | Phase 1 exit criteria; guarantee spec published; benchmark report; privacy page; trademark check on the name |
| Update (Phase 2) | Attribution suite passes; hooks are fail-open and fast |
| Update (Phase 3) | MCP server passes the client compatibility matrix |
| Advanced release (Phase 4) | Sandbox escape suite passes; accept/discard crash tests pass |

## 5. Risk register (cross-phase)

| Risk | Impact | Likelihood | Mitigation | Owner phase |
|---|---|---|---|---|
| Agent vendors fix their checkpoint gaps | Value of Group 1 for that agent drops | Medium | Stay agent-neutral; cover terminal, editor, git and ignored files; move up to trace and drafts | All |
| "Just commit more" objection | Slow adoption | High | Lead with untracked/ignored file recovery and terminal-command undo, which Git cannot do | 1 |
| Capture misses versions under churn | Broken trust | Medium | Honest missed-version markers; barrier for integrated agents; publish loss-window benchmarks | 1-2 |
| Restore damages newer work | Fatal for trust | Low | Conflict rule, pre-restore checkpoint, fault tests | 1 |
| Resource use on small machines (WSL ~10 GiB) | Uninstalls | Medium | RSS ceiling, IO priority, quota, benchmarks on REF-WSL | 1 |
| Hook formats change | Integration breaks | Medium | Version-tolerant parsing, contract tests against recorded payloads, fail-open | 2-3 |
| Name conflict | Rebrand cost | Low | Trademark search before beta | 1 |
| Scope creep into orchestration | Delays, unfocused product | Medium | Non-goals in product overview; forks stay minimal | 4 |
