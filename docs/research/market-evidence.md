# Market Evidence

Collected on 2026-12-23 from Reddit, Hacker News, GitHub issues, Stack Overflow, the VS Code Marketplace and official docs. Numbers are as seen on that date. Not checked: Product Hunt and a dedicated Open VSX search (only name availability was checked there).

## 1. Agents destroy work that Git cannot bring back

| Source | Signal |
|---|---|
| [r/ClaudeAI: Claude CLI deleted my entire home directory](https://www.reddit.com/r/ClaudeAI/comments/1pgxckk/) | 1,927 upvotes, 669 comments; command was `rm -rf tests/ patches/ plan/ ~/` |
| [r/ClaudeAI: Claude Code permanently deleted 112 of my files](https://www.reddit.com/r/ClaudeAI/comments/1ygrqqp/claude_code_permanently_deleted_112_of_my_files/) | Dec 2026 |
| [r/claude: Claude just deleted my data without my permission](https://www.reddit.com/r/claude/comments/1xyxy6o/) | 95 comments |
| [r/ClaudeCode: snapshot only the files an agent command touches?](https://www.reddit.com/r/ClaudeCode/comments/1yoh7ic/) | "a sed or a one-liner mangling dozens of files between commits, with 2 hours of uncommitted work gone" |
| [r/cursor: lost work to an AI agent that git couldn't bring back?](https://www.reddit.com/r/cursor/comments/1xr2n3n/) | "commits only cover tracked files, not new or ignored files" |
| [claude-code #10077](https://github.com/anthropics/claude-code/issues/10077), [#107274](https://github.com/anthropics/claude-code/issues/107274), [#64355](https://github.com/anthropics/claude-code/issues/64355), [#12851](https://github.com/anthropics/claude-code/issues/12851) | Home directory deleted; 12+ months of git history lost; repository deleted; request to restore "backup before delete" |
| [vscode #262313](https://github.com/microsoft/vscode/issues/262313) | Copilot Chat checkpoint restore intermittently fails, data-loss risk |
| [codex #9203](https://github.com/openai/codex/issues/9203) | "Please make /undo back", 109 comments |
| [Show HN: Claude-File-Recovery](https://news.ycombinator.com/item?id=47182387) | 99 points; recovers files from session transcripts |

**Counter-signal (important):** many replies say "just use git properly" or "stage before running the agent". Positioning must lead with what Git cannot do: untracked/ignored files, terminal commands, step-level undo.

## 2. Built-in checkpoints have documented gaps

[Claude Code checkpointing, Limitations](https://code.claude.com/docs/en/checkpointing#limitations):

- "A file that only Bash commands changed isn't tracked and stays as it is."
- Subagent edits are not restored.
- Restoring can discard changes made by you or another session after the checkpoint.

## 3. Parallel agents break shared runtime state

| Source | Signal |
|---|---|
| [r/ClaudeCode: worktrees solved file conflicts, the test environment was harder](https://www.reddit.com/r/ClaudeCode/comments/1wyc4g4/) | "worktrees isolate the files, nothing isolates the runtime. five agents, five branches, one localhost:3000, one db" |
| [r/CodingAgents: Git worktrees are a terrible solution for parallel AI agents](https://www.reddit.com/r/CodingAgents/comments/1ynpy7l/) | Dec 2026 |
| [r/ChatGPTCoding: clone the build cache instead of rebuilding it](https://www.reddit.com/r/ChatGPTCoding/comments/1xvx4j6/) | Cost of preparing parallel workspaces |
| [vibe-kanban](https://github.com/BloopAI/vibe-kanban) | 29k stars: strong demand for running agents in parallel |
| [Show HN: Superset](https://news.ycombinator.com/item?id=46368739) | 96 points, 90 comments |

## 4. Background processes and attribution are lost

| Source | Signal |
|---|---|
| [claude-code #78525](https://github.com/anthropics/claude-code/issues/78525) | Background Bash tasks lost or duplicated |
| [claude-code #80885](https://github.com/anthropics/claude-code/issues/80885) | Orphaned background processes |

## 5. Agent context cost

| Source | Signal |
|---|---|
| [r/accelerate: Google says agents spend 40-60% of tokens finding code](https://www.reddit.com/r/accelerate/comments/1yqbu1y/) | 747 upvotes (claim quoted in the post, not verified at the primary source) |
| [r/opencode: most token spend was re-reading files](https://www.reddit.com/r/opencode/comments/1ym0ivf/) | "re-read a file only when its hash changed" helped |
| [r/vibecoding: 9.45 million tokens in one day reading whole files](https://www.reddit.com/r/vibecoding/comments/1yhppq0/) | |
| [r/claudeskills: each sub agent loads 60K tokens](https://www.reddit.com/r/claudeskills/comments/1yopc8j/) | |

## 6. Competitors and adjacent tools (Marketplace installs on 2026-12-23)

| Tool | Installs / stars | Notes |
|---|---|---|
| Local History (`xyz.local-history`) | 1,063,405 | Demand for local history; editor-save based |
| Checkpoints (`micnil.vscode-checkpoints`) | 247,333 | Manual snapshots |
| Agent Change Guard | 101 | Early agent change tracker |
| ChangeKeeper | 26 | Early |
| Claude Mission Control | 16 | Early |
| [claude-file-recovery](https://github.com/hjtenklooster/claude-file-recovery) | 112 stars | Transcript-based recovery |
| [workz](https://github.com/rohansx/workz), [worktree-compose](https://github.com/mostafasudo/worktree-compose) | 96, 60 stars | Per-worktree runtime isolation |
| Name-space neighbours: `UndoBase/UndoLog` ("ACID for agent actions"), `undoline`, `agentundo`, `unwreck` | small | Same problem space, very early; differentiate on guarantees, trace and drafts |

## 7. What this means for the product

- The pain is **real, recent and growing** with agent adoption.
- Existing answers are **agent-specific** (checkpoints) or **editor-save based** (local history).
- Many tiny projects are attacking it: the differentiator must be **engineering quality made visible**: a published guarantee spec, fault-injection results, benchmarks, and the agent-runtime layers (trace, context feed, drafts) that small tools do not attempt.
