# AGENTS.md

Rules for any coding agent or human working in this repository.

## Commits

- **One line only:** `<type>(<scope>): <imperative summary>`. No body, no trailing period, at most 72 characters.
- **Types:** `feat`, `fix`, `docs`, `test`, `refactor`, `perf`, `build`, `ci`, `chore`, `style`.
- **Scope is optional.** Add it only when it helps: `store`, `capture`, `restore`, `gc`, `daemon`, `cli`, `ext`, `trace`, `mcp`, `sandbox`, `bench`, `ci`, `docs`.
- **Imperative mood:** "add pack compaction", not "added" or "adds".
- **One logical change per commit.** Code, its tests and its doc updates go together. Do not mix a refactor with a behaviour change.
- **Every commit builds and passes tests** once code exists (`cargo test`, `npm test`). A failing test is shown red during development (see Test first), but it is committed together with the code that turns it green.
- **Never commit** secrets, `.env*` files, tokens, a Rewindspace store, benchmark corpora, `*.vsix` packages or build output.
- **Do not rewrite pushed history** on `main`.
- **Commit, push or open a pull request only when asked** by the repository owner.

Examples:

```
feat(store): add append-only pack writer with fsync barrier
fix(capture): rescan subtree after inotify queue overflow
docs(phases): define phase 2 attribution confidence levels
```

## Plan before code

- **No plan, no code.** Every change must trace to a task or requirement id in `docs/phases/` (for example `T1.3.2`, `P1-FR-12`) or to an ADR.
- **Missing plan:** write it first. Add the task to the matching phase doc, with requirement, output and test, and get the owner's approval before implementing.
- **Unsure? Ask.** If a requirement, a guarantee, the scope or the expected behaviour is unclear, ask the owner. Do not guess and do not widen scope silently.

## Test first

- **Red before green.** Before implementing anything, write the test that states the expected behaviour, run it, and confirm it fails for the expected reason: the assertion, or the missing function the change adds. A test that fails on a typo or an unrelated error does not count.
- **Then implement** until the test passes, then refactor with the suite green.
- **Bug fixes start with a regression test** that reproduces the bug and fails on the current code.
- **Evidence:** paste the red run and the green run (command and the relevant output lines) into the pull request description.
- **Exempt:** docs-only and pure config changes where no test is meaningful. Say so in the pull request.

## Pull requests and independent review

- **Never push to `main`.** `main` is protected: every change lands through a pull request. Work on a branch named `<type>/<topic>`, for example `feat/pack-writer`, `fix/inotify-overflow`, `docs/phase-2-hooks`.
- **Pull request description:** what changed and why, the plan ids it implements, the test evidence, risks and anything left out.
- **Independent review, started by the author agent.** After opening the pull request, and again after each push that changes it, the author agent starts a separate reviewer agent with a fresh context, without waiting to be asked. The reviewer has not seen the implementation conversation; it gets only the pull request number, this file and the docs it chooses to read.
- **The reviewer is critical, not polite.** It looks for correctness bugs, breaks of `docs/01-protection-guarantees.md`, tests that would still pass without the change, missing failure and edge cases, doc drift and broken rules in this file. It ranks findings by severity, cites file and line, and posts them as one pull request comment (`gh pr comment`). It does not edit the branch, and "no findings" is a valid result.
- **Every finding gets an answer:** a fix pushed to the branch, or a reply with the reason it is not a problem. A fix triggers a new review.
- **Merge** only when checks are green, every finding is answered and the owner gives the go-ahead. Use rebase merge so `main` keeps one-line commits and no merge commits.

## Other rules

- **English** for code, comments, docs and commit messages.
- **Plain hyphen only** in docs: no em dash, no `--` as punctuation.
- **Keep docs in sync:** when scope or a guarantee changes, update the matching file in `docs/` in the same commit.
- **The guarantee spec wins:** behaviour must match `docs/01-protection-guarantees.md`. Change the spec first, then the code.
