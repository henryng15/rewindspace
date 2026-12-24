# AGENTS.md

Rules for any coding agent or human working in this repository.

## Commits

- **One line only:** `<type>(<scope>): <imperative summary>`. No body, no trailing period, at most 72 characters.
- **Types:** `feat`, `fix`, `docs`, `test`, `refactor`, `perf`, `build`, `ci`, `chore`, `style`.
- **Scope is optional.** Add it only when it helps: `store`, `capture`, `restore`, `gc`, `daemon`, `cli`, `ext`, `trace`, `mcp`, `sandbox`, `bench`, `ci`, `docs`.
- **Imperative mood:** "add pack compaction", not "added" or "adds".
- **One logical change per pull request.** It lands on `main` as one squashed commit whose message is the pull request title, so the title follows the commit format above. Do not mix a refactor with a behaviour change.
- **Never commit a red tree on `main`.** Once code exists (`cargo test`, `npm test`), the tip of every pull request builds and passes tests. A failing test is shown red during development (see Test first), then pushed together with the code that turns it green.
- **Never commit** secrets, `.env*` files, tokens, a Rewindspace store, benchmark corpora, `*.vsix` packages or build output.
- **Do not rewrite pushed history** on `main`.
- **Commit, push or open a pull request only when asked** by the repository owner. A request for a pull request also covers follow-up commits and pushes to that same branch, including review fixes. It never covers pushing to `main`, merging, or opening another pull request.

Examples:

```
feat(store): add append-only pack writer with fsync barrier
fix(capture): rescan subtree after inotify queue overflow
docs(phases): define phase 2 attribution confidence levels
```

## Plan before code

- **No plan, no code.** Every change traces to a task in `docs/phases/` (for example `T1.3.2`, columns `Task | Output | Done when`), a requirement id (`P1-FR-12`) or an ADR.
- **Missing plan:** add the task to the matching phase doc first, filling `Task`, `Output` and `Done when`, and name the test that proves it. Implement only after the owner approves. The approval is recorded in the pull request: an owner comment, or the owner's request quoted in the description.
- **Exempt from a phase task:** process and tooling changes the owner requests directly, review fixes inside an open pull request, dependency bumps, and typo or wording fixes. The pull request says which exemption applies and quotes the owner's request when there is one.
- **Unsure? Ask.** If a requirement, a guarantee, the scope or the expected behaviour is unclear, ask the owner. Do not guess and do not widen scope silently.

## Test first

- **Red before green.** Before implementing behaviour, write the test that states it and run it. The test must compile: add a stub first (`todo!()` in Rust, `throw new Error("not implemented")` in TypeScript). It must then fail on its assertion or on the stub. A compile error, a typo or an unrelated failure does not count as red.
- **Then implement** until the test passes, then refactor with the suite green.
- **Bug fixes start with a regression test** that reproduces the bug and fails on the current code. This includes bugs found in review.
- **Evidence:** paste the red run and the green run (command and the relevant output lines) into the pull request description. Evidence for later review rounds goes in a pull request comment.
- **Bootstrap tasks** with no behaviour to assert (scaffolding, build, packaging, CI, such as `T0.1`, `T0.2`, `T0.7`, `T0.8`): the task's `Done when` command is the proof. Run it and paste its output.
- **Docs-only changes** are exempt. Say so in the pull request.

## Pull requests and independent review

- **Never push to `main`.** `main` is protected: no direct push (admins included), no force push, linear history, squash merge only. Work on a branch named `<type>/<topic>`, for example `feat/pack-writer`, `fix/inotify-overflow`, `docs/phase-2-hooks`.
- **Pull request description:** what changed and why, the plan ids or exemption, the test evidence, risks and anything left out.
- **Independent review, started by the author agent.** After opening the pull request, and after each push that changes it, the author agent starts a reviewer agent with a fresh context, without waiting to be asked. Its prompt is exactly [docs/process/reviewer-prompt.md](docs/process/reviewer-prompt.md) plus the pull request number and the head commit. The author adds nothing else, so it cannot steer the review.
- **The reviewer is critical, not polite.** The prompt file defines what it checks. Among other things, it runs the new tests against the base commit and confirms they fail there. It posts one comment that starts with `## Independent review` and names the head commit it reviewed. It never edits, pushes, approves or merges. "No findings" is a valid result.
- **Reviewer failure:** if the reviewer errors or posts nothing, start it once more. If it fails again, tell the owner; do not merge without a review.
- **Every finding gets an answer:** a fix pushed to the branch, or a reply with the reason it is not a problem.
- **Ending the loop:** a re-review covers only the diff since the last reviewed commit. Nits never block. The owner settles disputes. After two review rounds, anything still open goes to the owner to decide.
- **Checks are green** means: until CI exists (task `T0.7`), the author's local test run pasted in the pull request plus the reviewer's own run. After `T0.7` lands, the required `ci` status check passes.
- **Merge:** only the owner merges, or the author agent on the owner's explicit go-ahead. It needs green checks, an `## Independent review` comment on the current head commit with no open blocking finding, and every finding answered.

## Other rules

- **English** for code, comments, docs and commit messages.
- **Plain hyphen only** in docs: no em dash, no `--` as punctuation.
- **Keep docs in sync:** when scope or a guarantee changes, update the matching file in `docs/` in the same commit.
- **The guarantee spec wins:** behaviour must match `docs/01-protection-guarantees.md`. Change the spec first, then the code.
