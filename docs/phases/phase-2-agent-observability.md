# Phase 2 - AI Agent Observability

| | |
|---|---|
| **Goal** | Know what each agent did, step by step, with a barrier before every risky step, and undo exactly one step |
| **Engine** | AI Agent Runtime Engine (ingestion, trace, attribution) on top of the Phase 1 journal and restore engine |
| **Skills shown** | Agent event ingestion, execution tracing, causal correlation across sources, low-latency synchronous hooks, fail-open design |
| **Release** | Public update |
| **Estimate** | 5-7 weeks part-time |
| **Depends on** | Phase 1 (journal, versions, actions, barrier API, restore engine) |

## 1. Why this phase matters

- Phase 1 can say "214 files deleted by an external burst at 15:42". Phase 2 says "**Claude Code, session 'refactor auth', turn 14, tool call `Bash: rm -rf tests/ patches/ plan/`** deleted 214 files; undo this step".
- The **barrier** turns L1 (best-effort) into **L2** for integrated agents: the state right before each risky tool call is fully durable.
- This is the first AI-infrastructure layer: a normalized trace model for agent execution.

## 2. Verified integration surface (Claude Code)

Checked against the official hooks reference on 2026-12-23 ([code.claude.com/docs/en/hooks](https://code.claude.com/docs/en/hooks)). Re-verify at the start of the phase; fields marked with a version need that version or later.

| Fact | Use in Rewindspace |
|---|---|
| Common input fields: `session_id`, `prompt_id` (per user prompt), `transcript_path`, `cwd`, `permission_mode`, `hook_event_name`, `model`; `agent_id` / `agent_type` inside subagents | Session, turn and subagent identity |
| `PreToolUse` input: `tool_name`, `tool_input`, `tool_use_id`. For `Write`, `Edit`, `Read`, `tool_input.file_path` is always absolute | Barrier, explicit file targets, pre/post pairing |
| `PostToolUse` input adds `tool_response`; failed calls go to `PostToolUseFailure` (and some managed PostToolUse hooks also see failures) | Result, status, duration |
| Bash `PostToolUse` may include `tool_response.bashEditDiff` (`changedFiles`, `createdFiles`, `deletedFiles`, `shared`, `skipped`), best effort, public beta, excludes Git-ignored files | Attribution **hint**, never the source of truth |
| `PostToolBatch` fires once after parallel tool calls resolve | Close a batch of overlapping tool calls |
| `SessionStart`, `SessionEnd`, `UserPromptSubmit`, `Stop`, `SubagentStart`, `SubagentStop`, `PreCompact`, `PostCompact` | Session and turn boundaries |
| PreToolUse decisions via `hookSpecificOutput.permissionDecision` (`allow` / `deny` / `ask` / `defer`) and `permissionDecisionReason`; exit code 2 blocks | Optional blocking on a failed barrier (`barrier_ok = false`, spec 2.2) and on blast-radius policy |
| Default command hook timeout 600 s; a timed-out PreToolUse hook does **not** block unless `onFailure: "block"` | Our hook enforces its own short timeout and is fail-open by default |
| `async: true` hooks do not block and cannot change the result | Use for PostToolUse ingestion |
| `SessionEnd` hooks share a 1.5 s budget | Session end handler must be tiny |

## 3. Scope

In scope:

- Claude Code integration (install, ingest, barrier, trace, attribution, step undo).
- Codex integration at the level its current interface allows (section 5.8).
- Agent-aware Timeline, session detail view, per-session metrics.
- Pre-execution blast-radius check for shell commands (SHOULD).
- Trace export to OpenTelemetry (MAY, off by default).
- From Phase 1 (T1.2.14): the "copy Git objects" opt-in of spec section 1.5, which protects `.git/` objects by copy when the store is on another filesystem than the workspace (disk cost shown). Phase 1 reports them as `git_objects_unprotected` instead.

Out of scope: MCP server (Phase 3), drafts and sandbox (Phase 4), Copilot or Cursor agent identity beyond what terminal and editor events show.

Deferred from Phase 1 with a task: the RSS ceiling setting (T1.5.4, spec section 5), task T2.11.1 (owner decision of 2026-12-26 (in chat)). Phase 1 keeps the ceiling fixed at 256 MiB.

Deferred from Phase 1, with no task yet (owner decision of 2026-12-25, issue #93): linking the history kept by unregister (P1-FR-08, T1.2.17) to a moved or re-registered root, a user action of spec section 8.

## 4. Requirements

### 4.1 Functional

| Id | Pri | Requirement | Acceptance |
|---|---|---|---|
| P2-FR-01 | MUST | "Connect Claude Code" command shows the exact hook entries it will add to `~/.claude/settings.json`, asks to confirm, writes them atomically, keeps a backup, and can remove them again | Integration test on a fixture settings file |
| P2-FR-02 | MUST | `rws hook claude` reads hook JSON from stdin, forwards it to the daemon, prints a valid JSON response (or nothing) and exits 0 within its own budget | Latency test; contract tests with recorded payloads |
| P2-FR-03 | MUST | **Fail-open:** if the daemon is down, the payload is invalid or the budget is exceeded, the hook exits 0 with no decision and the event is spooled to a local file for later ingestion | Kill-daemon test |
| P2-FR-04 | MUST | Fast exit for sessions whose `cwd` is not inside a registered workspace | Test: < 15 ms p95 |
| P2-FR-05 | MUST | **Barrier** on `PreToolUse` for `Bash`, `PowerShell`, `Edit`, `Write`, `NotebookEdit` and file-writing MCP tools listed in settings; not for `Read`, `Grep`, `Glob`, `WebFetch`, `WebSearch` | Unit test on matcher; integration test |
| P2-FR-06 | MUST | Barrier failure policy `proceed` (default) or `block` (setting `rewindspace.barrier.onTimeout`), as spec section 2.2, for every `barrier_ok = false` whatever its reason; `proceed` records the barrier's gaps on the tool call | Tests for each reason: a slow barrier failpoint (`timeout`), a mode-000 folder (`permission_denied`), a failing scan (`scan_failed`); `block` returns the stop reason |
| P2-FR-07 | MUST | Trace model: session → turn (`prompt_id`) → tool call (`tool_use_id`) → effects; subagents as child nodes (`agent_id`) | Unit tests on trace builder with recorded sessions |
| P2-FR-08 | MUST | Pre/post pairing by `tool_use_id`; unpaired pre events closed as `unknown_end` after session end or 10 min | Test |
| P2-FR-09 | MUST | Attribution of every fs version during agent activity with actor and confidence (section 5.4) | Scenario suite accuracy targets |
| P2-FR-10 | MUST | Step-level undo: one tool call, one turn, one subagent, or the whole session, with the Phase 1 conflict rule | Scenario tests |
| P2-FR-11 | MUST | Timeline shows agent sessions as expandable actions with turn and tool-call children; filter "by agent" | Integration test |
| P2-FR-12 | MUST | Session detail view: prompt summary (first 200 chars, redacted), turns, tool calls with status, duration, files changed; buttons Diff / Undo step | Integration test |
| P2-FR-13 | MUST | Execution metrics per session: wall time, tool calls by type, failures, files created / modified / deleted, bytes changed, barrier p95, gaps | Unit test on aggregation |
| P2-FR-14 | MUST | Tool inputs, prompts and responses stored encrypted; secrets masked in UI; Read tool responses not stored (only their hash, used in Phase 3) | Unit tests |
| P2-FR-15 | MUST | Risky tool call notification names the agent, the session and the command | Scenario test |
| P2-FR-16 | SHOULD | **Blast-radius check** on Bash before execution (section 5.6), policy `off` / `warn` (default) / `ask` | Unit tests with command fixtures |
| P2-FR-17 | SHOULD | Codex integration per section 5.8 | Integration test with recorded Codex data |
| P2-FR-18 | SHOULD | Backfill: import a past Claude Code session from its transcript to attach labels to existing Timeline actions (no barrier, attribution `possible` at most) | Test with a fixture transcript |
| P2-FR-19 | MAY | OTLP export of traces (GenAI semantic conventions), localhost only, off by default | Test against an OTel collector in Docker |

### 4.2 Non-functional

| Id | Requirement | Target |
|---|---|---|
| P2-NFR-01 | Hook overhead for non-barrier events (end-to-end process spawn to exit) | p95 ≤ 15 ms |
| P2-NFR-02 | Hook overhead for barrier events on an idle workspace | p95 ≤ 150 ms, p99 ≤ 1 s (inherits P1-NFR-05) |
| P2-NFR-03 | Daemon ingestion throughput | ≥ 500 hook events/s |
| P2-NFR-04 | Attribution accuracy on the labelled suite | 100% of `certain` labels correct; ≥ 95% of versions get `certain` or `likely` with the correct actor in single-agent scenarios; ≥ 80% in two-agent scenarios |
| P2-NFR-05 | Extra store growth from trace data | ≤ 5% of content store size on the dogfooding month |

## 5. Design

### 5.1 Hook installation

Entries added to `~/.claude/settings.json` (user scope, so project repos are not modified):

```json
{
  "hooks": {
    "PreToolUse": [
      { "matcher": "Bash|PowerShell|Edit|Write|NotebookEdit",
        "hooks": [{ "type": "command", "command": "rws hook claude", "timeout": 10 }] }
    ],
    "PostToolUse": [
      { "matcher": "*", "hooks": [{ "type": "command", "command": "rws hook claude", "async": true }] }
    ],
    "PostToolUseFailure": [
      { "matcher": "*", "hooks": [{ "type": "command", "command": "rws hook claude", "async": true }] }
    ],
    "PostToolBatch":   [{ "hooks": [{ "type": "command", "command": "rws hook claude", "async": true }] }],
    "UserPromptSubmit":[{ "hooks": [{ "type": "command", "command": "rws hook claude", "async": true }] }],
    "Stop":            [{ "hooks": [{ "type": "command", "command": "rws hook claude", "async": true }] }],
    "SessionStart":    [{ "hooks": [{ "type": "command", "command": "rws hook claude", "async": true }] }],
    "SessionEnd":      [{ "hooks": [{ "type": "command", "command": "rws hook claude", "async": true }] }],
    "SubagentStart":   [{ "hooks": [{ "type": "command", "command": "rws hook claude", "async": true }] }],
    "SubagentStop":    [{ "hooks": [{ "type": "command", "command": "rws hook claude", "async": true }] }]
  }
}
```

- `Read` is added in Phase 3 (PostToolUse already covers it with `*`).
- The installer merges with existing hooks, never replaces them, and tags its entries (`"command": "rws hook claude"` is the marker) for clean removal.
- `rws` must be on `PATH` (Phase 0 "Add rws to PATH"). The installer checks it.

### 5.2 Hook handler path

```mermaid
sequenceDiagram
  participant CC as Claude Code
  participant H as rws hook claude
  participant D as Daemon
  CC->>H: stdin JSON (PreToolUse, Bash)
  H->>H: parse, check cwd in registered workspace (cached list in STATE_DIR)
  H->>D: agent.event {payload, needs_barrier: true, budget_ms: 5000}
  D->>D: open tool_call, run checkpoint.barrier
  D->>D: optional blast-radius check
  D-->>H: {decision: none | ask | deny, reason?, barrier_ok}
  H-->>CC: stdout JSON hookSpecificOutput (only if a decision), exit 0
  Note over CC: tool runs
  CC->>H: stdin JSON (PostToolUse, async)
  H->>D: agent.event {payload}
  D->>D: close tool_call, attribute effects
```

- The hook keeps a **hard budget** (default 5.5 s total, below the 10 s configured timeout). On budget exhaustion it prints nothing and exits 0 (fail-open), unless the user chose `block`.
- **Spool:** if the daemon cannot be reached, the payload is appended to `$STATE_DIR/spool/claude-<date>.jsonl` (`0600`) and ingested on the next daemon start, marked `late`.

### 5.3 Trace data model

```sql
CREATE TABLE agent_sessions(
  id INTEGER PRIMARY KEY, agent TEXT NOT NULL,          -- 'claude-code', 'codex'
  external_id TEXT NOT NULL,                             -- session_id
  workspace_id INTEGER, cwd TEXT, model TEXT,
  started_at_ms INTEGER, ended_at_ms INTEGER,
  action_id INTEGER,                                     -- Timeline action of kind agent_session
  UNIQUE(agent, external_id)
);
CREATE TABLE agent_turns(
  id INTEGER PRIMARY KEY, session_id INTEGER NOT NULL,
  external_id TEXT,                                      -- prompt_id
  prompt BLOB,                                           -- encrypted, truncated to 4 KiB
  started_seq INTEGER, ended_seq INTEGER, action_id INTEGER
);
CREATE TABLE tool_calls(
  id INTEGER PRIMARY KEY, session_id INTEGER NOT NULL, turn_id INTEGER,
  external_id TEXT,                                      -- tool_use_id
  agent_scope TEXT,                                      -- agent_id for subagents, NULL for main
  tool_name TEXT NOT NULL,
  input BLOB,                                            -- encrypted tool_input (Write content replaced by its hash)
  status INTEGER,                                        -- running, ok, failed, unknown_end
  pre_seq INTEGER, post_seq INTEGER,
  pre_at_ms INTEGER, post_at_ms INTEGER,
  barrier_checkpoint_id INTEGER, barrier_ok INTEGER,
  hint BLOB,                                             -- encrypted bashEditDiff summary
  action_id INTEGER
);
CREATE TABLE attributions(
  version_id INTEGER PRIMARY KEY,
  actor TEXT NOT NULL,                                   -- user | agent:claude-code:<session> | unknown
  tool_call_id INTEGER, confidence INTEGER NOT NULL,     -- 3 certain, 2 likely, 1 possible, 0 unknown
  evidence INTEGER NOT NULL                              -- bitmask, section 5.4
);
```

`Write` content and `Edit` strings are **not** stored in `tool_calls.input`: the file versions already hold the content. Only hashes and lengths are kept.

### 5.4 Attribution algorithm

For each version `v` (path `p`, sequence `s`), collect evidence:

| Bit | Evidence | Strength |
|---|---|---|
| E1 | `v` falls inside an open window `[pre_seq, post_seq]` of tool call `t` with `t.tool_input.file_path == p` (Edit/Write/NotebookEdit) | strong |
| E2 | `p` is listed in `t`'s `bashEditDiff` (`shared != true`) | medium (hint) |
| E3 | Exactly one tool call that can write is open in this workspace when `v` happened | medium |
| E4 | `p` is under the tool call's `cwd` | weak |
| E5 | VS Code reported a save of `p` by the editor within 200 ms of `v` | strong for `user` (unless an agent tool call also explicitly targets `p`) |
| E6 | A VS Code terminal command (shell integration) was running in that window | medium for `user` or `unknown` |

Decision rules (first match wins):

1. E1 → `certain`, actor = the tool call's agent.
2. E5 and no E1 → `certain`, actor = `user`.
3. E3 and (E2 or E4) and no E6 → `likely`, actor = the open tool call.
4. E2 with `shared = true`, or several open tool calls with E4 → `possible`, actor = the most specific candidate, others listed.
5. Otherwise → `unknown`.

Versions captured by the **barrier** of tool call `t` belong to **before** `t`, never to `t`.

### 5.5 Step-level undo

- **Undo tool call `t`:** build a Phase 1 action-undo plan restricted to versions attributed to `t` with confidence ≥ `likely`. Versions with `possible` are shown as optional checkboxes, unchecked by default.
- **Undo turn / subagent / session:** union of their tool calls, in reverse order, collapsed per path to "state before the first step".
- Conflict rule unchanged: a path changed after the step by someone else is a conflict.
- Base state for the plan is the **barrier checkpoint** of the first tool call when `barrier_ok = true`; that is what makes step undo L2-strong.

### 5.6 Blast-radius check (SHOULD)

- Parse `tool_input.command` with the POSIX/Bash parser `mvdan.cc/sh/v3/syntax` ([ADR 0006](../adr/0006-go-daemon-and-cli.md)). Recognize, without executing anything:
  - `rm` with `-r`/`-R`/`-f`, `find … -delete`, `git clean -f[dx]`, `git reset --hard`, `git checkout -- .` / `git checkout .`, `git restore .`, `git stash` (moves work), `mv` over existing paths, `truncate`, `> file` redirections.
- Resolve literal paths against `cwd`. Commands with variables, globs over unknown sets, `eval`, subshells or scripts are classified **opaque**: no prediction, barrier only.
- For predictable commands compute: files affected, how many are in protected scope, how many are **unprotected** (excluded, oversize, outside workspace).
- Policy (default `warn`):
  - `warn`: return `additionalContext` telling the agent what will be affected and that N files are unprotected; never block.
  - `ask`: return `permissionDecision: "ask"` when unprotected files would be deleted or paths outside the workspace are targeted.
  - `off`.
- This check is **advisory**. It never claims to understand all shell semantics; opaque commands are labelled as such.

### 5.7 UI

- Timeline row for a session: `Claude Code · "refactor auth" · 14 turns · 63 tool calls · 41 files · 2 risky`.
- Expanding: turns (first line of prompt, redacted) → tool calls (`Bash rm -rf …` with status icon, duration, file counts, protection level badge `L2` or `L1`).
- Inline actions per node: **Diff**, **Undo this step**, **Undo from here** (this step and all later steps of the session).
- Session detail panel (webview is acceptable here because it is a read-mostly report): metrics table, failures list, gaps.
- Notification: "**Claude Code** (session refactor-auth, turn 14) ran `rm -rf tests/ patches/ plan/ ~/`: 214 workspace files deleted, all restorable; paths outside the workspace are not protected." [Undo step] [Show]

### 5.8 Codex and other agents

Codex's extension points must be re-checked at phase start. Plan by capability:

| If Codex offers… | Then Rewindspace does… | Level |
|---|---|---|
| A pre-execution hook with tool input | Same as Claude Code: barrier + trace | L2 |
| Only post-turn notifications or session logs (e.g. rollout files under `~/.codex/sessions`) | Tail the log, build the trace after the fact, attribute with E3/E4 only | L1, `likely` at best |
| Nothing | Changes appear as external bursts | L1, `unknown` |

Copilot agent mode and Cursor: terminal commands that run in VS Code terminals are captured by shell integration (Phase 1) and labelled as terminal actions; edits appear as editor saves or external changes. No agent identity is claimed.

### 5.9 IPC methods added

| Method | Purpose |
|---|---|
| `agent.event` | Ingest one hook payload, optionally run barrier and blast-radius check, return decision |
| `agent.sessions` | List sessions with metrics (paged) |
| `agent.session` | One session tree |
| `agent.tool_call` | One tool call with attributed versions |
| `agent.undo.plan` | Build plan for tool call / turn / subagent / session / from-here |
| `agent.integrations` | Installed integrations and their health (last event time, errors) |
| `agent.install` / `agent.uninstall` | Preview and apply settings changes |

## 6. Work breakdown

| Id | Task | Output | Done when |
|---|---|---|---|
| T2.1.1 | Record a corpus of real hook payloads (owner's sessions, secrets removed) for every event type in section 2 | `tests/fixtures/claude/` | ≥ 30 sessions, all event types present |
| T2.1.2 | Version-tolerant payload parser (unknown fields kept, missing optional fields tolerated) | `internal/trace/claude.go` | Contract tests over the corpus |
| T2.2.1 | `rws hook claude` with budget, fail-open, spool, cwd fast-path | `cmd/rws` | P2-FR-02..04, P2-NFR-01 |
| T2.2.2 | Installer with preview, merge, backup, uninstall | daemon + extension | P2-FR-01 |
| T2.3.1 | Trace builder (sessions, turns, tool calls, subagents, pairing, batch close) | `internal/trace/builder.go` | Unit tests |
| T2.3.2 | Barrier wiring and failure policy | daemon | P2-FR-05, 06 |
| T2.4.1 | Attribution engine with evidence bits | `internal/trace/attr.go` | Unit tests per rule |
| T2.4.2 | Labelled scenario suite (section 7.2) and accuracy report generator | `tests/scenarios/attribution/` | Report produced |
| T2.5.1 | Step-level undo plans | `internal/restore` | Scenario tests |
| T2.6.1 | Check that `mvdan.cc/sh` parses every command form we need; write up gaps | `docs/spikes/S7-shell-parser.md` | Written |
| T2.6.2 | Blast-radius analyser and policies | `internal/trace/blast.go` | Fixture tests (≥ 100 commands) |
| T2.7.1 | Timeline agent nodes, session detail, notifications | extension | Integration tests |
| T2.7.2 | Metrics aggregation | daemon | Unit tests |
| T2.8.1 | Codex capability check and integration per section 5.8 | `docs/spikes/S8-codex.md` + code | Integration test with recorded data |
| T2.8.2 | Transcript backfill (SHOULD) | `internal/trace/backfill.go` | Fixture test |
| T2.9.1 | OTLP export (MAY) | `internal/trace/otel.go` | Collector test |
| T2.10.1 | Benchmarks: hook latency, ingestion throughput, store growth | `bench/results/` | P2-NFR measured |
| T2.10.2 | Docs: user guide "Agents", privacy update, integration troubleshooting | `docs/user/` | Reviewed |
| T2.11.1 | RSS ceiling setting, deferred from T1.5.4 (owner decision of 2026-12-26 (in chat)): a daemon-wide setting for the RSS ceiling of spec section 5, default 256 MiB, with a validated range; the soft memory limit follows it (three quarters) | daemon settings, `internal/daemon/resources.go`, architecture section 8 | A test sets a lower ceiling and shows the ingest held and `memory_ceiling` reported at it, and the soft limit logged at three quarters of it |

## 7. Test plan

### 7.1 Layers

- Contract tests: every recorded payload parses; unknown fields do not break parsing.
- Unit: trace builder, pairing, attribution rules, blast-radius classification.
- Integration: hook process ↔ daemon, fail-open with daemon down, spool replay.
- Fault: daemon killed between PreToolUse and PostToolUse; spool replay produces a consistent trace with `late` markers.

### 7.2 Labelled attribution scenarios

A **scenario** is a script that replays hook payloads with precise timing while performing the real filesystem effects, plus ground-truth labels for every resulting version.

| Id | Scenario | Ground truth focus |
|---|---|---|
| A-01 | Single agent: Edit, Write, Bash `sed -i` | E1 and E3 paths |
| A-02 | Single agent + user editing another file in VS Code at the same time | E5 vs E1 |
| A-03 | Single agent + user running a command in a VS Code terminal at the same time | E6 handling, `possible` vs `likely` |
| A-04 | Two Claude sessions in the same workspace, overlapping Bash calls | `shared` hints, `possible` labels |
| A-05 | Subagent edits inside a parent turn | `agent_id` scoping |
| A-06 | Parallel tool calls in one batch | PostToolBatch closing |
| A-07 | `npm run build` writing 500 files | Bulk attribution, performance |
| A-08 | Agent runs `git checkout .` | Git runs that move no ref (no `git_op`, Phase 1 section 5.6) |
| A-09 | Hook daemon down mid-session, spool replay | `late` events |
| A-10 | Background Bash (`run_in_background: true`) writing for 60 s after PostToolUse | Effects after the window → `possible` |

Accuracy report: per scenario, confusion matrix of actor × confidence. Targets in P2-NFR-04.

### 7.3 Real-agent smoke tests (manual, before release)

- Owner runs 5 real Claude Code sessions on real projects with the integration on, including one destructive command in a throwaway repo; checks trace, undo step, notifications.

## 8. Deliverables

- Claude Code integration (installer, hook handler, barrier, trace, attribution, step undo).
- Codex integration at the level allowed by its interface, with a written capability note.
- Agent-aware Timeline and session view.
- Blast-radius check (if SHOULD lands).
- Attribution accuracy report and hook latency benchmark.
- Write-up: "Tracing coding agents with hooks: correlating tool calls with filesystem effects".

## 9. Exit criteria

- [ ] All MUST requirements pass.
- [ ] P2-NFR-01..04 measured and met (or revised with evidence).
- [ ] Fail-open verified: no agent session is blocked or slowed beyond budget when the daemon is down.
- [ ] Two weeks of dogfooding with the integration on, no data-loss or wrong-undo bug open.

## 10. Risks

| Risk | Mitigation |
|---|---|
| Hook schema changes between Claude Code versions | Version-tolerant parser, recorded corpus refreshed each release, integration health indicator |
| Hooks slow the agent | Async for everything except PreToolUse on writing tools; cwd fast-path; budgets; benchmarks |
| Background commands keep writing after PostToolUse | Treat late effects as `possible`; keep tool call "soft-open" for background commands until their process ends if detectable |
| Users dislike editing global Claude settings | Preview, backup, one-click uninstall; project-local option (`.claude/settings.local.json`) |
| Attribution mistakes reduce trust | Confidence levels always visible; `certain` only with strong evidence; undo uses `likely` and above by default |

## 11. Open questions

- Should the barrier also run on `Agent` (subagent spawn) tool calls? Measure the cost first.
- Is per-process attribution (fanotify with pid, or eBPF) worth a privileged helper later? It would turn most `likely` into `certain`.
- Does Claude Code's own "file changed since read" check (if present in the current version) make some Phase 3 alerts redundant? Verify and adjust Phase 3.
