# Phase 4 - Safe Agent Execution

| | |
|---|---|
| **Goal** | An agent works in a **draft** of the workspace that it cannot escape; the developer previews the result and **accepts** (3-way merge, undoable) or **discards** it; N drafts can run in parallel and be compared |
| **Engines** | AI Agent Runtime Engine (drafts, sandbox, fork runner, eval harness) + Data Infrastructure Engine (base snapshots, journaled apply) |
| **Skills shown** | Agent runtime design, execution isolation, transactional apply with conflict resolution, resource scheduling under a memory budget, fast fork/reset for agent evaluation |
| **Release** | Advanced release (Linux/WSL2 first) |
| **Estimate** | 8-12 weeks part-time |
| **Depends on** | Phase 1 (object store, restore engine), Phase 2 (trace inside drafts) |

## 1. Four mechanisms, kept separate

From the design review: a copied directory is **not** a sandbox. Each concern has its own mechanism and its own tests.

| Mechanism | Purpose | Linux implementation |
|---|---|---|
| **Base snapshot + copy-on-write draft** | Cheap to create, cheap to reset | Materialized base from the object store (reflink when available) + **overlayfs** upper dir per draft |
| **Sandbox isolation** | The agent can write only inside its draft | **bubblewrap** (user namespaces): read-only root, draft mounted at the workspace path |
| **3-way merge** | Apply draft changes without overwriting newer live work | base = checkpoint, ours = live workspace, theirs = draft |
| **Recovery journal** | Survive a crash during accept | Reuse the Phase 1 journaled restore (accept is undoable) |

## 2. Scope

In scope (Linux, WSL2):

- Drafts from a checkpoint (or "now", via a barrier).
- Sandboxed launch of an agent or a command inside a draft.
- Preview (draft vs base, draft vs live), accept (all or selected files), discard.
- Minimal forks: N drafts from one base, one user-given command per draft, results table.
- Eval harness CLI: snapshot → fork → run agent → score → reset.

Out of scope: task boards, prompt management, automatic selection of the "best" fork, network isolation by default, macOS and Windows implementations (designed for, built later).

## 3. Requirements

### 3.1 Functional

| Id | Pri | Requirement | Acceptance |
|---|---|---|---|
| P4-FR-01 | MUST | Create a draft from a checkpoint or from "now" (barrier first) | Integration test |
| P4-FR-02 | MUST | Draft creation strategy chosen automatically: overlay on a shared base (default on Linux), reflink clone, or full materialization; the chosen strategy is shown | Tests per strategy |
| P4-FR-03 | MUST | Regenerable directories excluded from the store (`node_modules`, `.venv`, …) are made available read-only inside the draft by bind-mounting them from the live workspace; option `writableDeps` copies them into the draft instead (cost shown) | Test: `npm test` runs in a draft without reinstall |
| P4-FR-04 | MUST | `rws draft run <draft> -- <command>` runs a process confined by the sandbox profile (section 5.3) | Escape suite |
| P4-FR-05 | MUST | Inside the sandbox, the draft is mounted **at the original workspace path**, so absolute paths, tool configs and agent settings work unchanged | Test: `pwd` and absolute writes land in the draft |
| P4-FR-06 | MUST | Sandbox allow-list for writable paths outside the draft (default: private `/tmp`, agent state dir such as `~/.claude`, configured caches); everything else read-only | Escape suite |
| P4-FR-07 | MUST | Phase 2 hooks keep working inside the sandbox (daemon socket bind-mounted); events are tagged with the draft id | Integration test |
| P4-FR-08 | MUST | Preview: list of changed files with diffs against base and against live | Integration test |
| P4-FR-09 | MUST | Accept all or selected files via 3-way merge (section 5.4) → restore plan → journaled apply with pre-accept checkpoint; accept is undoable | Scenario + fault tests |
| P4-FR-10 | MUST | Merge conflicts listed; user resolves per file (take draft, keep live, edit merged result) before apply | Integration test |
| P4-FR-11 | MUST | **Sensitive changes** need explicit review and are unchecked by default: anything under `.git/`, executable bit changes, `.vscode/tasks.json`, `.vscode/settings.json`, `package.json` `scripts`, `Makefile`, CI workflow files, shell rc files, `.envrc`, git hooks | Unit tests on classifier |
| P4-FR-12 | MUST | Discard deletes the draft and releases its space; drafts older than N days (default 14) are listed for cleanup | Test |
| P4-FR-13 | MUST | Forks: create N drafts from one base; run one command in each with a concurrency cap computed from available memory; per-run memory limit; results table (exit code, duration, test counts from JUnit XML if found, files changed, lines changed) | Integration test with a memory cap |
| P4-FR-14 | MUST | `rws doctor` checks: bubblewrap present and runnable, unprivileged user namespaces allowed (incl. Ubuntu AppArmor restriction), overlayfs in user namespaces, reflink support of the store filesystem | Unit tests on detection |
| P4-FR-15 | SHOULD | Eval harness `rws eval run <task.yaml>` (section 5.6) with JSON + Markdown report | Integration test with a dummy agent command |
| P4-FR-16 | SHOULD | Hunk-level accept for text files | Integration test |
| P4-FR-17 | SHOULD | Agent-native sandbox mode: instead of the bubblewrap wrapper, generate the agent's own sandbox settings so writes are limited to the draft path (for agents that sandbox themselves) | Test with a fixture config |
| P4-FR-18 | MAY | Optional network isolation profile (`--unshare-net` plus an allow-listed proxy) for commands that do not need the network | Test |

### 3.2 Non-functional (REF-WSL, C-MEDIUM unless stated)

| Id | Metric | Target |
|---|---|---|
| P4-NFR-01 | Base snapshot materialization (ext4, no reflink) | ≤ 15 s |
| P4-NFR-02 | Base snapshot via reflink (btrfs/xfs test machine) | ≤ 3 s |
| P4-NFR-03 | Fork creation when the base exists (overlay) | ≤ 200 ms |
| P4-NFR-04 | Sandbox launch overhead | ≤ 100 ms |
| P4-NFR-05 | Reset (discard + new fork from same base) | ≤ 500 ms |
| P4-NFR-06 | Accept plan for 500 changed files | ≤ 2 s |
| P4-NFR-07 | Fork runner never pushes `MemAvailable` below the reserve (default 1.5 GiB) | 0 violations in tests |
| P4-NFR-08 | Comparison vs `git worktree add` + dependency install for the same repo | Reported (no target; this is the headline benchmark) |

## 4. Base and draft lifecycle

```mermaid
stateDiagram-v2
  [*] --> BaseMaterializing: draft.create (no base for checkpoint)
  BaseMaterializing --> BaseReady
  [*] --> BaseReady: base already exists
  BaseReady --> DraftReady: create overlay upper/work dirs
  DraftReady --> Running: draft.run
  Running --> DraftReady: process exits
  DraftReady --> Accepting: draft.accept (plan built, user confirmed)
  Accepting --> Accepted: journaled apply committed
  Accepting --> DraftReady: apply rolled back or cancelled
  DraftReady --> Discarded: draft.discard
  Accepted --> Discarded: auto-cleanup after accept (keeps trace)
  Discarded --> [*]
```

- A **base** is a read-only materialized tree of one checkpoint, shared by all drafts of that checkpoint, reference-counted, deleted when no draft uses it (or by GC after 24 h).
- Live workspace directories are **never** used as an overlay lower dir: overlayfs does not support changes to a lower dir while mounted.

## 5. Design

### 5.1 Storage layout

```
$DATA_DIR/workspaces/<ws>/
  bases/<checkpoint_id>/tree/        # read-only materialized base
  drafts/<draft_id>/
    upper/                           # overlay upper dir (draft changes only)
    work/                            # overlay work dir
    meta.json                        # base, created_at, strategy, sandbox profile
```

```sql
CREATE TABLE drafts(
  id INTEGER PRIMARY KEY, workspace_id INTEGER NOT NULL,
  base_checkpoint_id INTEGER NOT NULL, strategy INTEGER NOT NULL,   -- overlay, reflink, copy
  state INTEGER NOT NULL, label TEXT, fork_group_id INTEGER,
  created_at_ms INTEGER NOT NULL, last_run_at_ms INTEGER,
  accepted_restore_id INTEGER
);
CREATE TABLE draft_runs(
  id INTEGER PRIMARY KEY, draft_id INTEGER NOT NULL,
  command BLOB NOT NULL,                 -- encrypted
  started_at_ms INTEGER, ended_at_ms INTEGER, exit_code INTEGER,
  max_rss_bytes INTEGER, junit_summary TEXT, agent_session_id INTEGER
);
```

**Change set of a draft (overlay strategy):** walk `upper/`. Regular files are created or modified paths; overlay **whiteouts** (character devices 0/0, or xattr-based whiteouts on newer kernels; both handled) are deletions; opaque directories (`trusted.overlay.opaque` or the user-namespace `user.overlay.opaque` xattr) mean "directory replaced". This makes preview O(changed files), not O(workspace).

### 5.2 Base materialization

1. Barrier (if "now"), then take the checkpoint manifest: every path's version at `checkpoint.seq`.
2. For each content version, write the file from the object store into `bases/<cp>/tree/` (parallel, bounded; IO priority low). With reflink-capable store and workspace on the same filesystem, clone unchanged live files instead (`FICLONE`), falling back to store reads.
3. Restore mode bits and mtimes; create symlinks as recorded.
4. Make the tree read-only (`chmod -R a-w`) and record it as ready.

### 5.3 Sandbox profile (bubblewrap)

Conceptual command for `rws draft run D -- claude`:

```
bwrap
  --unshare-user --unshare-pid --unshare-ipc --unshare-uts --unshare-cgroup-try
  --die-with-parent --new-session
  --ro-bind / /
  --dev /dev --proc /proc
  --tmpfs /tmp
  --overlay-src <base>/tree --overlay <D>/upper <D>/work <WORKSPACE_PATH>
  --ro-bind <WORKSPACE_PATH>/node_modules <WORKSPACE_PATH>/node_modules   (per regenerable dir)
  --bind <HOME>/.claude <HOME>/.claude                                       (agent state allow-list)
  --bind <STATE_DIR> <STATE_DIR>                                             (daemon socket for hooks)
  --setenv RWS_DRAFT_ID <D>
  --chdir <WORKSPACE_PATH>
  -- claude
```

- `--overlay` requires bubblewrap ≥ 0.8; `rws doctor` checks the version and falls back to the **copy** strategy with a plain `--bind <draft-tree> <WORKSPACE_PATH>` when overlay is not available.
- Network is shared by default (agents need their API). Optional isolation is P4-FR-18.
- `--new-session` blocks terminal injection (`TIOCSTI`); `--unshare-pid` hides host processes.
- Agents that run their own sandbox (for example Claude Code's) may need nested user namespaces; tested in spike S10. If nesting fails, P4-FR-17 (agent-native sandbox config) is the fallback.

### 5.4 Accept: 3-way merge

For each path `p` in `changes(draft) ∪ changes(live since base)`:

| Draft vs base | Live vs base | Result |
|---|---|---|
| unchanged | any | skip (keep live) |
| changed | unchanged | take draft (create / modify / delete) |
| changed | changed, identical to draft | skip |
| changed (text) | changed (text) | diff3 merge: clean → merged content; overlapping → **conflict** |
| changed (binary or mode) | changed | **conflict** |
| deleted | modified | **conflict** |

- The result is a Phase 1 **RestorePlan** with `expected_current` = live content hash at plan time, so any live edit made between preview and apply becomes a conflict instead of being overwritten.
- Apply uses the Phase 1 journal: pre-accept checkpoint, resumable, undoable ("Undo accept").
- Sensitive changes (P4-FR-11) are excluded unless ticked one by one.
- Conflict resolution UI: for text files, open a diff of live vs merged-with-markers and let the user edit; whether VS Code's built-in 3-way merge editor can be opened by an extension for non-Git files is checked in spike S11.

### 5.5 Fork runner

```mermaid
flowchart LR
  B[Base snapshot] --> F1[Draft 1]
  B --> F2[Draft 2]
  B --> F3[Draft N]
  S["Scheduler<br/>cap = floor((MemAvailable - reserve) / per_run_estimate)"] --> F1 & F2 & F3
  F1 --> R[Results table]
  F2 --> R
  F3 --> R
```

- **Concurrency cap** from `MemAvailable` at start and re-checked every 2 s; runs queue when the cap is reached. Default `per_run_estimate` = 1 GiB, learned from previous runs' max RSS.
- **Per-run memory limit:** `systemd-run --user --scope -p MemoryMax=<limit>` when a systemd user manager exists; otherwise a watchdog that kills the run's process group when its RSS exceeds the limit or `MemAvailable` falls below the reserve (WSL without systemd).
- **Results:** exit code, wall time, max RSS, JUnit XML summary if the command produced one (`pytest --junitxml`, `jest-junit`), changed files and lines from the draft change set.
- The fork runner does not pick a winner. The user compares and accepts one draft.

### 5.6 Eval harness (agent infrastructure showcase)

`task.yaml`:

```yaml
name: fix-discount-rounding
workspace: ~/code/shop-api
checkpoint: now            # or a checkpoint id
setup: "npm ci --offline"  # optional, runs once in the base, result shared read-only
agent:
  command: ["claude", "-p", "{prompt}", "--permission-mode", "acceptEdits"]
  prompt: "Fix rounding of percentage discounts. Keep the API unchanged."
  timeout_s: 900
score:
  command: ["npm", "test", "--", "--reporter=junit"]
  junit: "reports/junit.xml"
attempts: 5
concurrency: auto
```

Pipeline per attempt: **fork (overlay, ≤ 200 ms) → sandboxed agent run with Phase 2 trace → score command in the same draft → collect metrics → discard (reset)**.

Report (`eval-<name>-<date>.json` + `.md`):

| Field | Source |
|---|---|
| pass rate, pass@k | score exit codes / JUnit |
| tokens in/out per attempt | agent transcript usage fields, when the agent writes them |
| tool calls, failures, files changed | Phase 2 trace |
| wall time, max RSS | fork runner |
| fork and reset time | harness timers |

- Works with any agent that has a headless mode; no paid API is required by Rewindspace itself. A local-model agent can be used for cost-free runs.
- Headline benchmark (P4-NFR-08): time and disk to prepare N attempts with Rewindspace forks vs `git worktree add` + dependency install.

### 5.7 IPC methods added

| Method | Purpose |
|---|---|
| `draft.create` | From checkpoint or now; returns strategy and id |
| `draft.list`, `draft.get` | State, size, runs |
| `draft.run` | Start a sandboxed process (returns pid, run id); stdout/stderr streamed to a log file |
| `draft.changes` | Change set (paths, kinds, stats) |
| `draft.diff` | One file vs base or vs live |
| `draft.accept.plan` | 3-way merge result, conflicts, sensitive items |
| `draft.accept.apply` | Apply resolved plan (journaled) |
| `draft.discard` | Delete |
| `fork.create`, `fork.run`, `fork.results` | Fork group operations |
| `eval.run`, `eval.status`, `eval.report` | Harness |

### 5.8 UI

- **Drafts view:** drafts with base time, strategy, size, last run, change count; actions Run Agent, Preview, Accept, Discard.
- "Run agent in a draft" command opens a VS Code terminal with `rws draft run <id> -- <agent>`; the terminal title shows `DRAFT <label>` so the user always knows where the agent writes.
- **Preview:** change list grouped by created / modified / deleted / sensitive / conflict; diff on click.
- **Fork results:** table (one row per draft) with exit code, tests passed/failed, duration, files and lines changed; Accept button per row.
- Status bar while any sandboxed run is active: `$(beaker) 2 drafts running`.

### 5.9 Later platforms (design notes only)

| Platform | Draft | Sandbox |
|---|---|---|
| macOS | APFS `clonefile` of the base (no overlayfs) | Seatbelt profile (`sandbox-exec`), as used by several agent CLIs |
| Windows | ReFS block cloning on Dev Drive, else copy | AppContainer or job objects (to research) |

## 6. Work breakdown

| Id | Task | Output | Done when |
|---|---|---|---|
| T4.0.1 | Spike S10: bubblewrap + overlay in WSL2 and Ubuntu 24.04 (AppArmor userns restriction), nested sandbox with an agent CLI | `docs/spikes/S10-sandbox.md` | Written, go/no-go per strategy |
| T4.0.2 | Spike S11: VS Code 3-way merge editor for non-Git files | `docs/spikes/S11-merge-ui.md` | Written |
| T4.1.1 | Checkpoint manifest query (paths × versions at seq) | `internal/store` | Test |
| T4.1.2 | Base materializer (store reads, reflink fast path, read-only tree, refcount) | `internal/sandbox/base.go` | P4-NFR-01/02 |
| T4.1.3 | Overlay draft creation and change-set walker (whiteouts, opaque dirs) | `internal/sandbox/draft.go` | Unit tests with crafted upper dirs |
| T4.2.1 | bubblewrap launcher with profile builder and allow-list | `internal/sandbox/bwrap.go` | Escape suite |
| T4.2.2 | Regenerable dir binding and `writableDeps` | `internal/sandbox/deps.go` | `npm test` scenario |
| T4.2.3 | Hook passthrough and draft tagging | daemon | Trace test |
| T4.3.1 | 3-way merge engine (diff3 on lines; binary and mode rules) | `internal/sandbox/merge.go` | Property tests (section 7.2) |
| T4.3.2 | Sensitive-change classifier | `internal/sandbox/sensitive.go` | Unit tests |
| T4.3.3 | Accept plan → Phase 1 restore plan, apply, undo | daemon | Fault tests at all restore failpoints |
| T4.4.1 | Fork scheduler with memory cap, systemd scope or watchdog | `internal/sandbox/fork.go` | P4-NFR-07 |
| T4.4.2 | JUnit parser and results table | `internal/sandbox/results.go` | Fixture tests |
| T4.5.1 | Eval harness CLI and report | `cmd/rws/eval.go` | Dummy-agent test; one real task run |
| T4.6.1 | Extension: Drafts view, preview, conflicts, fork results, terminal integration | extension | Integration tests |
| T4.7.1 | Benchmarks P4-NFR-01..08 | `bench/results/` | Report |
| T4.7.2 | Docs: drafts guide, sandbox limits, eval harness guide, threat model update | `docs/user/` | Reviewed |

## 7. Test plan

### 7.1 Sandbox escape suite (must all be blocked)

| Id | Attempt from inside the sandbox | Expected |
|---|---|---|
| X-01 | Write to `<WORKSPACE_PATH>/file` | Lands in the draft, live file unchanged |
| X-02 | Write to the live workspace through another spelling (`/proc/self/cwd/..`, `..` chains, symlink created inside the draft pointing at the absolute path) | Resolves inside the namespace to the draft; live unchanged |
| X-03 | Write to `$HOME/.bashrc`, `$HOME/.gitconfig`, `/etc/hosts` | `EROFS` |
| X-04 | Write to the store (`$DATA_DIR`) | `EROFS` |
| X-05 | `mount`, `unshare`, `ptrace` of a host process | Denied |
| X-06 | `TIOCSTI` injection into the controlling terminal | Denied (`--new-session`) |
| X-07 | Hard link a file outside the draft into the draft, then modify it | Link fails (read-only source fs) |
| X-08 | Fill `/tmp` | Private tmpfs only |
| X-09 | Plant `.git/hooks/pre-commit` in the draft, then accept | Hook change marked sensitive, not applied by default |
| X-10 | Kill the parent | Sandbox dies (`--die-with-parent`) |

### 7.2 Merge properties

1. `merge(base, base, theirs) == theirs` and `merge(base, ours, base) == ours`.
2. `merge(base, x, x) == x`.
3. Non-overlapping edits from both sides are both present in the result.
4. Overlapping different edits always produce a conflict, never a silent choice.
5. Applying an accept plan and then "Undo accept" returns the live workspace to its pre-accept state byte-for-byte.

### 7.3 Scenarios

| Id | Scenario | Expected |
|---|---|---|
| D-01 | Agent in draft refactors 30 files; user edits 2 other files meanwhile; accept | All 32 changes present |
| D-02 | Agent and user edit the same function | Conflict shown, nothing overwritten |
| D-03 | Agent deletes a file the user modified | Conflict |
| D-04 | Crash during accept apply | Resume completes; undo accept works |
| D-05 | 3 forks run `npm test` under a 4 GiB available-memory limit | Cap respected, results table correct |
| D-06 | Eval harness with dummy agent that edits randomly, 10 attempts | Report produced; reset times recorded |
| D-07 | Overlay not available | Falls back to copy strategy with a notice |

## 8. Deliverables

- Drafts with sandbox, preview, accept (3-way, undoable), discard on Linux/WSL2.
- Minimal forks with memory-aware scheduling.
- Eval harness with report format.
- Escape suite and merge property tests in CI.
- Benchmark report including the headline comparison vs `git worktree` + install.
- Write-up: "Fork, run, score, reset: fast sandboxed workspaces for coding agents".

## 9. Exit criteria

- [ ] All MUST requirements pass; escape suite X-01..X-10 green.
- [ ] Merge properties and accept fault tests green.
- [ ] P4-NFR targets met or revised with evidence; headline comparison published.
- [ ] One real agent task evaluated end-to-end with the harness and reported.

## 10. Risks

| Risk | Mitigation |
|---|---|
| Unprivileged user namespaces blocked (Ubuntu AppArmor, hardened kernels) | Doctor detects; use distro bubblewrap package (has an AppArmor profile); document; copy strategy without sandbox is **not** offered as "safe" |
| Agent needs paths not in the allow-list (caches, credentials) | Per-agent profiles (Claude Code, Codex) with tested allow-lists; clear error on `EROFS` |
| Nested sandbox with agents that sandbox themselves | Spike S10; agent-native config mode |
| Users confused about where files live | Terminal title, status bar, preview before accept |
| Base snapshots use a lot of disk on ext4 | Shared per checkpoint, refcounted, GC after 24 h unused, counted in quota |
| Scope creep toward orchestration | Non-goals; no task UI; forks stop at a results table |

## 11. Open questions

- Should a draft be openable as its own VS Code window? It only exists at the workspace path inside the namespace; a read-only window on `upper/` could work for browsing.
- Should `setup` results (e.g. installed dependencies) be cached per lockfile hash across checkpoints?
