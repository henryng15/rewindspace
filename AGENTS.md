# AGENTS.md

Rules for any coding agent or human working in this repository.

## Commits

- **One line only:** `<type>(<scope>): <imperative summary>`. No body, no trailing period, at most 72 characters.
- **Types:** `feat`, `fix`, `docs`, `test`, `refactor`, `perf`, `build`, `ci`, `chore`, `style`.
- **Scope is optional.** Add it only when it helps: `store`, `capture`, `restore`, `gc`, `daemon`, `cli`, `ext`, `trace`, `mcp`, `sandbox`, `bench`, `ci`, `docs`.
- **Imperative mood:** "add pack compaction", not "added" or "adds".
- **One logical change per commit.** Code, its tests and its doc updates go together. Do not mix a refactor with a behaviour change.
- **Every commit builds and passes tests** once code exists (`cargo test`, `npm test`). Never commit a red tree on `main`.
- **Never commit** secrets, `.env*` files, tokens, a Rewindspace store, benchmark corpora, `*.vsix` packages or build output.
- **Do not rewrite pushed history** on `main`. Feature work goes on a branch (`feat/<topic>`, `fix/<topic>`) and lands through a pull request once CI exists.
- **Commit or push only when asked** by the repository owner.

Examples:

```
feat(store): add append-only pack writer with fsync barrier
fix(capture): rescan subtree after inotify queue overflow
docs(phases): define phase 2 attribution confidence levels
```

## Other rules

- **English** for code, comments, docs and commit messages.
- **Plain hyphen only** in docs: no em dash, no `--` as punctuation.
- **Keep docs in sync:** when scope or a guarantee changes, update the matching file in `docs/` in the same commit.
- **The guarantee spec wins:** behaviour must match `docs/01-protection-guarantees.md`. Change the spec first, then the code.
