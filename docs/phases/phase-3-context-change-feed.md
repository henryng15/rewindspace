# Phase 3 - Context Change Feed

| | |
|---|---|
| **Goal** | Agents can ask "what changed since I last looked?", and Rewindspace warns when an agent is about to write based on content that is no longer current |
| **Engine** | AI Agent Runtime Engine (change feed, read receipts, stale detector) over the Phase 1 journal and Phase 2 sessions |
| **Skills shown** | Context management for agents, version consistency across concurrent writers, incremental queries, MCP server design, measured impact on agent behaviour |
| **Release** | Public update |
| **Estimate** | 4-6 weeks part-time |
| **Depends on** | Phase 1 (durable events, sequence numbers), Phase 2 (sessions, tool calls, hook pipeline) |

## 1. Problem, precisely

- An agent's knowledge of a file is **the content it received**, at the moment it received it. That content can go stale when the developer, another agent, a formatter or the agent's own Bash command changes the file.
- Today agents either **re-read whole files** (token cost; community reports this as the largest token bucket, see [market evidence](../research/market-evidence.md#5-agent-context-cost)) or **act on stale content** (wrong edits, failed edits, confusion).
- Rewindspace already knows every durable version and who made it. Phase 3 exposes that to agents.

**What Phase 3 can and cannot know** (from the review of the earlier plan):

- It **can** know: agent session S received version `A` of lines 10-60 of `auth.py`, and the workspace now holds version `B`.
- It **cannot** know: whether S is still reasoning from `A`. Alerts are therefore phrased as facts about versions, not as claims about the agent's beliefs.

## 2. Verified integration surface

Checked against the Claude Code hooks reference on 2026-12-23. Re-verify at phase start.

| Fact | Use |
|---|---|
| `PostToolBatch` receives `tool_calls[]` whose `tool_response` is **the same content the model receives**; for `Read` that is line-number-prefixed text | Source of read receipts (what the model actually saw) |
| `PostToolUse` passes the tool's structured output object instead | Not used for receipts |
| `Read` input: `file_path` (absolute), optional `offset`, `limit` | Receipt line range |
| Files referenced with `@` in a prompt are inserted without a tool call, so no hook fires | Receipts miss them; documented limitation |
| `PreToolUse` can return `additionalContext`, or `permissionDecision` with a reason | Stale alerts (warn / ask / deny) |
| `additionalContext` and similar strings are capped at 10,000 characters | Alert text budget |

## 3. Scope

In scope:

- **Read receipts** for Claude Code sessions.
- **Stale context detection** before writes, with `off` / `warn` (default) / `ask` / `block` modes.
- **MCP server** (`rws mcp`, stdio) with change-feed and version-status tools.
- **Multi-agent awareness**: what other sessions are doing in the same workspace.
- **Client compatibility**: Claude Code first; Codex, VS Code (Copilot agent mode) and Cursor as MCP clients.
- **Impact experiment** with a published report.

Out of scope: semantic code search, embeddings, summarisation with a model, any LLM call.

## 4. Requirements

### 4.1 Functional

| Id | Pri | Requirement | Acceptance |
|---|---|---|---|
| P3-FR-01 | MUST | Record a read receipt for every successful `Read` in a Claude Code session: session, tool call, path, line range, normalized content hash, per-line hashes, matched version (or `unmatched`), time | Unit tests with recorded `PostToolBatch` payloads |
| P3-FR-02 | MUST | The agent's own successful `Write` / `Edit` also updates its known version of the file (it knows what it wrote) | Test |
| P3-FR-03 | MUST | Version matching: map receipt content to a durable version (section 5.2); if the newest captured version does not match, run a targeted single-path barrier and retry once | Tests including the race where the file changes between read and capture |
| P3-FR-04 | MUST | Stale detection on `PreToolUse` for `Edit`, `Write`, `NotebookEdit`, and Bash commands whose targets the blast-radius analyser can resolve | Scenario tests |
| P3-FR-05 | MUST | A file is **stale for session S** when the current durable version differs from S's last known version and the difference was not made by S. Changes outside S's read line range are reported as lower severity ("changed outside the lines you read") | Unit tests |
| P3-FR-06 | MUST | Modes: `off`, `warn` (inject `additionalContext`, never block), `ask` (`permissionDecision: ask` with reason), `block` (`deny` with reason telling the agent to re-read or call `rws_read_delta`) | Integration tests per mode |
| P3-FR-07 | MUST | Alert text contains: path, who changed it, when, line stats, whether the change overlaps the lines the agent read; never more than 2,000 characters | Unit test |
| P3-FR-08 | MUST | MCP server `rws mcp` over stdio with tools in section 5.4; JSON Schema for inputs and outputs | MCP inspector test; contract tests |
| P3-FR-09 | MUST | Change feed returns only **durable** events, from a consistent snapshot (one SQLite read transaction), ordered by sequence, with an opaque cursor | Property test: no event is skipped or duplicated across paged calls under concurrent writes |
| P3-FR-10 | MUST | Output budgets: default 16 KiB per tool response, configurable; truncation is explicit (`truncated: true`, counts of omitted items) | Test |
| P3-FR-11 | MUST | Secret-pattern files and excluded files never appear with content in feed responses; they appear as "changed (content not shared)" if in scope | Test |
| P3-FR-12 | MUST | MCP session identity: map an MCP server process to the agent session (section 5.5); when mapping fails, tools still work with explicit cursors and say "session unknown" | Tests for both paths |
| P3-FR-13 | MUST | "Connect MCP" command for Claude Code (user scope) with preview and removal | Integration test |
| P3-FR-14 | SHOULD | Same registration for Codex, VS Code (`.vscode/mcp.json` or user MCP config) and Cursor, each verified | Compatibility matrix filled |
| P3-FR-15 | SHOULD | Multi-agent awareness tool: other active sessions in this workspace and the files they touched in the last N minutes | Scenario A-04-style test |
| P3-FR-16 | SHOULD | Timeline shows stale alerts as annotations on the tool call that triggered them, with the decision taken | Integration test |
| P3-FR-17 | MAY | Receipts from Codex if its interface exposes read results | Depends on Phase 2 S8 |

### 4.2 Non-functional

| Id | Requirement | Target |
|---|---|---|
| P3-NFR-01 | `rws_changes_since` latency for ≤ 1,000 changed versions | p95 ≤ 50 ms |
| P3-NFR-02 | Stale check added to PreToolUse | p95 ≤ 10 ms on top of the barrier |
| P3-NFR-03 | Receipt ingestion | ≥ 200 receipts/s, async, never on the critical path |
| P3-NFR-04 | Receipt storage | ≤ 200 bytes per receipt plus 8 bytes per line hash; receipts expire with retention |
| P3-NFR-05 | Stale detection precision on the scenario suite | 100% of `block`-mode denials are true staleness; recall ≥ 95% for Edit/Write targets |

## 5. Design

### 5.1 Read receipt

```sql
CREATE TABLE read_receipts(
  id INTEGER PRIMARY KEY,
  session_id INTEGER NOT NULL, tool_call_id INTEGER,
  path_id INTEGER NOT NULL,
  line_start INTEGER NOT NULL, line_count INTEGER NOT NULL,
  content_hash BLOB NOT NULL,              -- keyed BLAKE3 of normalized lines
  line_hashes BLOB,                         -- packed 8-byte hashes, for overlap checks
  version_id INTEGER,                       -- matched version, NULL if unmatched
  source INTEGER NOT NULL,                  -- read | own_write | own_edit
  at_ms INTEGER NOT NULL, seq INTEGER NOT NULL
);
CREATE INDEX receipts_session_path ON read_receipts(session_id, path_id, seq);
```

**Normalization** of the model-visible `Read` text (rules confirmed against the recorded corpus in T3.1.1):

- Strip the line-number prefix (`<n>\t`) and keep `n` to get the exact line range.
- Detect truncation markers (very long lines, partial reads) and mark those lines as **partial**: they match on prefix only.
- Ignore any system reminder or notice text appended by the tool, by recognizing its known markers.

### 5.2 Version matching

```mermaid
flowchart TD
  R[Receipt: path p, lines a..b, line hashes] --> C1{Newest durable version of p<br/>has same hashes for a..b?}
  C1 -- yes --> M[Matched: version_id = newest]
  C1 -- no --> C2{Any durable version of p<br/>within the last 60 s matches?}
  C2 -- yes --> M2[Matched older version<br/>file already changed after the read]
  C2 -- no --> B[Targeted barrier on p<br/>then check newest again]
  B --> C3{Matches?}
  C3 -- yes --> M
  C3 -- no --> U[Unmatched: keep hashes only<br/>staleness checked by hash comparison]
```

- Unmatched receipts still work for staleness: compare the receipt's line hashes with the current version's lines.
- Line hashes per version are computed lazily (on first receipt for that version) and cached in memory, not stored.

### 5.3 Stale detection

On `PreToolUse` for a writing tool targeting path `p` in session `S`:

1. `known` = newest receipt of `(S, p)` (from a read or from S's own write).
2. If none: no alert (the agent may be creating the file, or it never read it; Claude Code may enforce its own rules).
3. `current` = newest durable version of `p` (after the barrier that already runs for this tool call).
4. If `current` equals `known.version` (or the hashes match): not stale.
5. Else find the versions between them and their actors (Phase 2 attribution). If all were made by `S`: not stale (S's own Bash, for example). Otherwise: **stale**.
6. **Overlap:** compare changed line ranges with the receipt's range: `overlapping` or `outside read range`.
7. Apply the mode. Example `warn` text:

```
Rewindspace: src/auth.py changed after you read it.
- Changed by: user (VS Code) at 15:31:08, +12 -3 lines, overlapping lines 40-58 you read.
- Your last read: lines 1-120 at 15:29:44.
Re-read the file or call rws_read_delta(path="src/auth.py") before editing.
```

Note to verify at phase start: Claude Code may already refuse an `Edit` when the file changed since its last `Read`. If so, Rewindspace's alert adds the **who / what / where** and covers the cases that check misses: Bash-based edits (`sed -i`, scripts), other agents, and partial reads.

### 5.4 MCP tools

All tools are read-only. Names are prefixed to avoid collisions.

| Tool | Input | Output |
|---|---|---|
| `rws_changes_since` | `cursor?` (opaque), `paths?` (globs), `detail` (`summary` \| `diff`), `max_bytes?` | `cursor`, `changes[]` `{path, change, by, confidence, at, lines_added, lines_removed, diff?}`, `gaps[]`, `truncated`, `omitted` |
| `rws_file_status` | `path` | `{current_version, current_at, your_last_read?: {lines, at, version}, stale, changed_by[], overlap}` |
| `rws_read_delta` | `path`, `since?` (`your_last_read` default, or version id) | Unified diff from that version to current, with line numbers; full content if no base is known and the file is small |
| `rws_who_changed` | `path`, `since?` | Versions with actors and confidence |
| `rws_workspace_activity` | `minutes?` (default 15) | Other active sessions: agent, last activity, files touched |

**Cursor:** base64 of `{workspace_id, seq, store_epoch}`. If `store_epoch` differs (store purged or rebuilt) the tool returns `cursor_expired` with a fresh cursor and a summary.

**Default cursor:** when `cursor` is omitted and the session is known, "since this session's previous `rws_changes_since` call, or its start".

**Relevance ordering under a byte budget:**

1. Files S read or wrote, newest change first.
2. Files in the same directories as those.
3. Everything else, as counts per directory.

Diffs are produced from durable versions with a Myers diff and limited context (3 lines); binary files are summarized.

### 5.5 Session identity for MCP

An MCP stdio server is a child of the agent process; so are hook processes.

1. Each hook call records `(session_id, agent_pid)` where `agent_pid` is the nearest ancestor of the hook process whose executable is the agent (resolved from `/proc/<pid>/exe` and cmdline).
2. `rws mcp` resolves its own nearest agent ancestor the same way and asks the daemon for the session bound to that pid.
3. If several sessions share a pid over time (`/clear`, resume), the newest `SessionStart` for that pid wins.
4. If resolution fails, tools work in **explicit-cursor mode** and say so in every response.

This mapping must be validated against real Claude Code process trees at phase start (spike S9).

### 5.6 IPC methods added

| Method | Purpose |
|---|---|
| `feed.changes_since` | Backing call for the MCP tool |
| `feed.file_status` | Same |
| `feed.read_delta` | Same |
| `feed.who_changed` | Same |
| `feed.activity` | Same |
| `context.receipt` | Ingest receipts (from the hook pipeline) |
| `context.check_stale` | Called inside `agent.event` for PreToolUse |
| `session.resolve_pid` | MCP identity mapping |

## 6. Impact experiment (AI-infrastructure evidence)

The goal is to show, with numbers, what the change feed and alerts do to agent behaviour. Results are published even if they are weak.

**Setup**

- 3 sample repositories (small Python service, TypeScript web app, mixed repo), each with a test suite.
- 12 tasks, each with a scripted **concurrent actor**: a process that edits files the agent is likely to touch, at a fixed point during the task (simulating a teammate or a second agent).
- Conditions:
  - **A** baseline (Rewindspace capture only);
  - **B** stale alerts in `warn` mode;
  - **C** alerts + MCP feed tools available.
- 3 runs per task per condition. Same model and settings per run, recorded.

**Metrics** (all from Rewindspace data and the agent transcript):

| Metric | Source |
|---|---|
| Task success (tests pass, concurrent edit preserved) | Test command + diff check |
| Writes on stale content | Receipts vs versions |
| Concurrent edits overwritten | Versions + attribution |
| Input tokens and `Read` calls | Transcript usage fields, trace |
| Wall time | Trace |

**Cost control:** runs use the owner's existing agent subscription with a run cap, or a local model through an MCP-capable agent (results labelled by model). No paid API is required for the product.

**Output:** `docs/writeups/context-feed-experiment.md` with method, raw numbers and limitations.

## 7. Work breakdown

| Id | Task | Output | Done when |
|---|---|---|---|
| T3.1.1 | Record `PostToolBatch` payloads for Read in many shapes (full, offset/limit, long lines, binary, notebooks, images) | `tests/fixtures/claude/read/` | ≥ 50 cases |
| T3.1.2 | Receipt normalizer and parser | `internal/feed/receipt.go` | Fixture tests |
| T3.1.3 | Hook pipeline: add `PostToolBatch` handling to receipts | daemon | Integration test |
| T3.2.1 | Version matcher with targeted barrier | `internal/feed/match.go` | Race tests |
| T3.2.2 | Line-hash cache per version | `internal/feed/lines.go` | Memory test |
| T3.3.1 | Stale detector, overlap computation, modes, alert text | `internal/feed/stale.go` | Unit + scenario tests |
| T3.4.1 | Feed queries with snapshot reads and cursors | `internal/feed/query.go` | Property test P3-FR-09 |
| T3.4.2 | Diff rendering with budgets and relevance ordering | `internal/feed/render.go` | Tests |
| T3.5.1 | Spike S9: agent process tree and pid mapping | `docs/spikes/S9-mcp-identity.md` | Written |
| T3.5.2 | `rws mcp` stdio server (official Go MCP SDK `modelcontextprotocol/go-sdk`, confirmed in T3.5.1) | `cmd/rws/mcp.go` | MCP inspector passes |
| T3.5.3 | Installers for Claude Code, then Codex, VS Code, Cursor | extension + CLI | Compatibility matrix |
| T3.6.1 | Timeline annotations for alerts | extension | Integration test |
| T3.7.1 | Scenario suite (section 8.2) | `tests/scenarios/context/` | Green |
| T3.8.1 | Impact experiment and write-up | `docs/writeups/` | Published |
| T3.9.1 | Benchmarks P3-NFR-01..04 | `bench/results/` | Measured |
| T3.9.2 | User docs: "Agent context", MCP setup per client | `docs/user/` | Reviewed |

## 8. Test plan

### 8.1 Layers

- Unit: normalizer, matcher, overlap, alert text, cursor encoding.
- Property: feed pagination under concurrent writes never skips or duplicates; cursors are monotonic.
- Contract: MCP tool schemas validated; responses within budget for 1, 1k and 100k changes.
- Integration: real `rws mcp` with an MCP inspector client.

### 8.2 Scenarios

| Id | Scenario | Expected |
|---|---|---|
| C-01 | Agent reads file, user edits overlapping lines, agent edits | Stale `overlapping` alert |
| C-02 | Agent reads lines 1-50, user edits line 300, agent edits | Lower-severity "outside read range" |
| C-03 | Agent reads, runs `sed -i` itself, then edits | Not stale (own change) |
| C-04 | Two sessions: S1 reads, S2 edits, S1 edits | Stale with actor = S2 |
| C-05 | File changes between Read and capture | Targeted barrier resolves; receipt matched to the older version; later edit flagged stale |
| C-06 | `@`-referenced file (no Read hook) then edit | No receipt, no alert; documented |
| C-07 | Formatter on save rewrites the file after agent's own Edit | Stale with actor = user (editor), low severity |
| C-08 | Feed paging while 10k changes are being written | No skip, no duplicate |
| C-09 | Secret file changed | Appears without content |
| C-10 | MCP server pid mapping fails | Explicit-cursor mode, clear message |

## 9. Deliverables

- Read receipts and stale alerts for Claude Code.
- `rws mcp` server with five tools, installers for at least Claude Code and one other client.
- Compatibility matrix (`docs/user/mcp-clients.md`).
- Impact experiment write-up with raw data.
- Benchmarks for feed latency and stale-check overhead.

## 10. Exit criteria

- [ ] All MUST requirements pass.
- [ ] P3-NFR targets met or revised with evidence.
- [ ] Scenario suite C-01..C-10 green.
- [ ] Experiment run and published.
- [ ] No alert in `block` mode was a false positive during two weeks of dogfooding.

## 11. Risks

| Risk | Mitigation |
|---|---|
| Built-in agent checks make alerts redundant for Edit | Focus on Bash edits, other agents, partial reads, and the who/what/where detail |
| Agents ignore MCP tools | Alerts work without MCP; measure tool usage in the experiment; tune tool descriptions |
| Model-visible Read format changes | Normalizer driven by fixtures; unmatched receipts still work by hash |
| Token savings smaller than hoped (agents still re-read before Edit) | Report honestly; value also comes from stale-write prevention |
| pid mapping unreliable (wrappers, containers) | Explicit-cursor mode; session hint parameter as fallback |

## 12. Open questions

- Should receipts also come from `Grep` results (which show file lines)? Possibly as weak receipts.
- Should `block` ever be the default? Only if the experiment shows clear wins and zero false positives.
