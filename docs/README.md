# Documentation

Read in this order:

| # | Document | What it answers |
|---|---|---|
| 0 | [Product overview](00-product-overview.md) | What Rewindspace is, for whom, the four feature groups, non-goals |
| 1 | [Protection guarantees](01-protection-guarantees.md) | **The contract**: what is protected, at which level, what the UI may claim |
| 2 | [Architecture](02-architecture.md) | Processes, components, storage format, schema, IPC, repo layout |
| 3 | [Engineering standards](03-engineering-standards.md) | Testing, benchmarks, CI/CD, release, security, Definition of Done |
| 4 | [Roadmap](04-roadmap.md) | Phases, dependencies, estimates, release gates, risks |

Phase plans (requirements, design, tasks, tests, exit criteria):

| Phase | Plan | Main skill |
|---|---|---|
| 0 | [Foundation](phases/phase-0-foundation.md) | Delivery, systems |
| 1 | [Workspace Protection & Recovery](phases/phase-1-workspace-protection.md) | Data Infrastructure |
| 1 on macOS | [Port plan](phases/phase-1-macos.md) (proposed) | Systems |
| 2 | [AI Agent Observability](phases/phase-2-agent-observability.md) | AI Infra: execution tracing |
| 3 | [Context Change Feed](phases/phase-3-context-change-feed.md) | AI Infra: context management |
| 4 | [Safe Agent Execution](phases/phase-4-safe-execution.md) | AI Infra: agent runtime |

User docs: [User guide](user/guide.md) (install, protect a folder, status, Timeline, commands), [Guarantees](user/guarantees.md) (what Rewindspace promises, in plain words), [Limitations](user/limitations.md) (what it cannot do or does not do yet, devcontainer setups not verified), [Privacy](user/privacy.md) (what is stored, where, encryption, deletion).

Design system: [design/DESIGN.md](design/DESIGN.md) and [design/EXPERIENCE.md](design/EXPERIENCE.md) (VS Code native UI, theme tokens, exact copy). Planning tool: the BMAD Method, installed in `_bmad/` (its scripts need `uv`). Its working output goes to `_bmad-output/`, which git ignores: it is a draft until it is copied into a phase task or an ADR. The plan of record is always `docs/phases/`. Decisions: [adr/](adr/). Spike reports: [spikes/](spikes/). Process: [process/reviewer-prompt.md](process/reviewer-prompt.md) (the fixed prompt for independent pull request review). Evidence: [research/market-evidence.md](research/market-evidence.md). Diagrams: [diagrams/](diagrams/) (D2 sources + sketch SVG).

Requirement ids: `P<phase>-FR-<n>` (functional), `P<phase>-NFR-<n>` (non-functional). Task ids: `T<phase>.<milestone>.<n>`. Spike ids: `S<n>`. Scenario ids: `S-`, `A-`, `C-`, `D-`, `X-` per phase.
