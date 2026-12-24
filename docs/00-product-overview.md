# 00 - Product Overview

> **Rewindspace** is a VS Code extension, backed by a local daemon, that lets developers and AI coding agents change code, try ideas and recover the workspace safely, without committing all the time.

![Architecture](diagrams/architecture.svg)

## 1. The name

- **Rewind + workspace:** a workspace you can rewind to any protected point.
- Checked free on 2026-12-23: GitHub repositories, VS Code Marketplace, Open VSX, npm, crates.io and PyPI had no product called `rewindspace`.
- Trademark status is **not verified**. Do a trademark search before the public beta.

## 2. Problem

AI coding agents now run shell commands on developer machines: `rm -rf`, `sed -i`, `git checkout .`, `git reset --hard`, build-tool cleans. When one of them goes wrong:

- **Uncommitted work is lost.** Git only protects what was committed.
- **Untracked and ignored files are lost.** New files, `.env`, local data, generated assets: Git never had them.
- **Agent checkpoints do not cover it.** Claude Code's own docs state that files changed only by Bash are not tracked by `/rewind`, subagent edits are not restored, and restoring can discard external changes ([source](https://code.claude.com/docs/en/checkpointing#limitations)). Copilot Chat has a reported "checkpoint restore intermittently fails - data loss risk" issue ([#262313](https://github.com/microsoft/vscode/issues/262313)).
- **Nobody can say what happened.** Which turn, which tool call, which command changed which file is not visible in one place.

As agents run longer and in parallel, two more problems appear:

- **Stale context:** an agent edits a file based on a version it read before another agent or the developer changed it.
- **No safe place to try:** agents work directly in the real workspace, so every experiment is a risk.

Evidence is collected in [research/market-evidence.md](research/market-evidence.md).

## 3. Who it is for

| Persona | Situation | What they get |
|---|---|---|
| **Solo developer using an agent** | Uses Claude Code, Codex or Copilot agent mode daily, commits a few times a day | An undo button for anything, including terminal commands |
| **Student or beginner** | Small projects, rarely commits, trusts the agent | Protection without learning Git discipline first |
| **Power user running parallel agents** | 2-5 agent sessions at once | Trace of who changed what, stale-context alerts, draft workspaces |
| **Team lead / company** (later) | Rolling out agents to a team | Local audit trail of agent actions, policy for risky commands |

## 4. Product pillars

The product is **one extension, two engines, four feature groups**.

| Group | Engine | Phase | One-line purpose |
|---|---|---|---|
| **1. Workspace Protection & Recovery** | Data Infrastructure | 1 | Every file version that was captured durably can be restored |
| **2. AI Agent Observability** | AI Agent Runtime | 2 | See what each agent did, step by step, and undo one step |
| **3. Context Change Feed** | AI Agent Runtime | 3 | Agents ask "what changed since I last looked" instead of re-reading |
| **4. Safe Agent Execution** | AI Agent Runtime + Data | 4 | Agents work in a draft workspace; you accept or discard |

### Group 1 - Workspace Protection & Recovery (core)

| Feature | What it does |
|---|---|
| Continuous Protection | Captures file changes asynchronously from any source, in the background |
| Timeline | Groups changes into actions: terminal command, git operation, editor session, burst of external changes |
| Visual Diff | Opens any version against the current file in the native VS Code diff editor |
| Selective Undo | Restores one file, a set of files or a whole action |
| Workspace Restore | Restores the workspace to a checkpoint |
| Conflict Detection | Never overwrites a change that is newer than the restore plan expected |
| Crash Recovery | A restore interrupted by a crash is resumed or rolled back on restart |
| Security | Local-first, encrypted at rest, explicit opt-in for secret files, purge |
| Resource Management | Disk quota, CPU and IO limits, retention policy, honest status |

### Group 2 - AI Agent Observability

| Feature | What it does |
|---|---|
| Agent Session Tracking | Records Claude Code sessions first, then Codex |
| Synchronous Barrier | Before an integrated tool call runs, all pending changes become durable |
| Execution Trace | Session → turn → tool call → effects on files |
| Change Attribution | Says who changed a file (developer, which agent, unknown) with a confidence level |
| Execution Metrics | Duration, tool calls, failures, files touched, per session |
| Step-level Undo | Undoes one tool call or one turn when no later change conflicts |

### Group 3 - Context Change Feed

| Feature | What it does |
|---|---|
| Incremental Change Feed | MCP tool returns only changes since a cursor |
| Read Receipts | Records which content (by hash and line range) an agent actually received |
| Stale Context Alerts | Warns or blocks when an agent writes a file that changed since it read it |
| MCP Integration | Agents can query workspace history and version state |

### Group 4 - Safe Agent Execution

| Feature | What it does |
|---|---|
| Draft Workspace | A copy of the workspace at a checkpoint, cheap to create |
| Sandbox | The agent process can write only inside its draft |
| Preview | Diff of the draft against its base and against the live workspace |
| Accept / Discard | Accept applies changes through a 3-way merge and a journaled restore; discard deletes the draft |
| Minimal Forks | N drafts from one checkpoint, one user-given command per draft, results compared |
| Eval Harness (optional) | snapshot → fork → run agent → score → reset, for measuring agent setups |

## 5. Explicit non-goals

- **No rollback of anything outside registered workspaces:** databases, external APIs, Git remotes, cloud resources, the rest of the machine.
- **No promise to recover every intermediate version.** Only versions that were captured durably are restorable. See [01-protection-guarantees.md](01-protection-guarantees.md).
- **Not a backup product.** No cloud sync by default. Optional encrypted remote copy is a later paid feature, not core.
- **Not an agent orchestrator.** No task boards, no prompt routing, no "assign work to agents" UI.
- **Not an AI assistant.** No chat, no LLM calls in core functionality, no paid AI API required.
- **Not inference or model serving infrastructure.**

## 6. Engineering showcase

| Domain | Where it shows | Phase |
|---|---|---|
| **Data Infrastructure** (primary) | Content-addressed store, packs, crash-consistent metadata, journaled restore, GC, scrubbing | 1 |
| **AI Infrastructure: agent infrastructure** (primary by the end) | Event ingestion, execution tracing, causal attribution, context versioning, sandboxed transactional execution, eval harness | 2-4 |
| Systems / backend | Rust daemon, IPC protocol, OS watchers, process supervision | 0-4 |
| Performance | Published benchmarks: ingest, capture latency, restore, draft creation | 1-4 |
| Reliability | Fault injection, power-loss simulation, property-based tests | 1-4 |
| Delivery | CI matrix, signed per-platform VSIX, Marketplace + Open VSX releases | 0-4 |

## 7. Success metrics

Product (measured only with opt-in, anonymous counts, or from Marketplace stats):

- Installs and 30-day retention.
- **Restores per active user per week** (the real value signal).
- Share of risky-action notifications that lead to a restore.

Engineering (measured by our own benchmarks, published in `bench/results/`):

- Capture latency p99, barrier latency p95, restore time, idle CPU and RSS, store size ratio.
- Attribution accuracy on the labelled scenario suite.
- Zero data-corruption findings in the fault-injection suite at each release.

## 8. Competition in one table

| Alternative | Gap Rewindspace fills |
|---|---|
| Git | Only committed, tracked files |
| Agent checkpoints (Claude Code, Copilot, Cursor) | Bound to one agent; Bash-only changes and other sources not covered |
| Local History extensions (1M+ installs) | Built around editor saves, no action grouping, no agent awareness |
| Checkpoints extension (247k installs) | Manual snapshots |
| Small agent-undo extensions (under 200 installs) | Early, single-agent, no guarantees spec |
| Time Machine / system backup | Hourly granularity, whole disk, no actions |
| Agent sandboxes (E2B, Daytona, agent-native sandboxes) | Restrict access but give no preview, accept, discard or merge inside a local workspace |

## 9. Business model hypothesis

- **Free:** local protection, 7-day retention, one machine.
- **Pro (individual):** longer retention, more workspaces, encrypted copy to the user's own S3/R2 bucket.
- **Team / Enterprise:** agent activity audit log export, policy for risky commands, central configuration.

This is a hypothesis to test after the public beta, not a Phase 1 requirement.

## 10. Glossary

| Term | Meaning |
|---|---|
| **Workspace** | A registered root folder that Rewindspace protects |
| **Version** | One captured state of one file (content or deletion tombstone) |
| **Object** | Encrypted, compressed content stored once, addressed by keyed hash |
| **Pack** | Append-only file holding many objects |
| **Event** | One observed thing: fs change, terminal command, git operation, agent tool call |
| **Action** | A group of events shown as one Timeline row |
| **Checkpoint** | A sequence number at which every earlier observed change is durable |
| **Barrier** | A synchronous request: make everything observed so far durable, then return |
| **Durable** | Content and metadata are on stable storage (fsync completed) |
| **Gap** | A time range where protection was reduced, recorded and shown |
| **Draft** | A workspace copy where an agent works in Phase 4 |
