---
name: Rewindspace
description: Visual contract for the Rewindspace VS Code extension. It inherits the VS Code workbench and defines only semantic roles, icons and the few surfaces Rewindspace owns.
status: accepted
updated: 2026-12-24
sources:
  - ../00-product-overview.md
  - ../01-protection-guarantees.md
  - ../phases/phase-1-workspace-protection.md
  - ../phases/phase-2-agent-observability.md
  - ../phases/phase-3-context-change-feed.md
  - ../phases/phase-4-safe-execution.md
colors:
  # Values are VS Code theme color ids, not hex. The active theme (light, dark,
  # high contrast) owns the rendered value. Extension code uses
  # new ThemeColor('<id>'); a webview uses var(--vscode-<id with dots as dashes>).
  text: 'foreground'
  text-muted: 'descriptionForeground'
  text-disabled: 'disabledForeground'
  border: 'widget.border'
  focus: 'focusBorder'
  link: 'textLink.foreground'
  ok: 'testing.iconPassed'
  info: 'problemsInfoIcon.foreground'
  warning: 'problemsWarningIcon.foreground'
  error: 'problemsErrorIcon.foreground'
  added: 'gitDecoration.addedResourceForeground'
  modified: 'gitDecoration.modifiedResourceForeground'
  deleted: 'gitDecoration.deletedResourceForeground'
  draft: 'charts.purple'
  status-warning-bg: 'statusBarItem.warningBackground'
  status-warning-fg: 'statusBarItem.warningForeground'
  status-error-bg: 'statusBarItem.errorBackground'
  status-error-fg: 'statusBarItem.errorForeground'
  # Semantic roles. Components reference these, never the ids above directly.
  protected: '{colors.text}'
  catching-up: '{colors.info}'
  degraded: '{colors.warning}'
  paused: '{colors.text-disabled}'
  unprotected: '{colors.error}'
  restorable: '{colors.ok}'
  not-restorable: '{colors.error}'
  missed-version: '{colors.warning}'
  gap: '{colors.text-muted}'
  risky-action: '{colors.warning}'
  conflict: '{colors.warning}'
  confidence-certain: '{colors.text}'
  confidence-likely: '{colors.text}'
  confidence-possible: '{colors.text-muted}'
  confidence-unknown: '{colors.text-disabled}'
  stale-context: '{colors.warning}'
  draft-workspace: '{colors.draft}'
typography:
  # Webview only. Tree views, status bar and notifications use workbench fonts.
  body:
    fontFamily: 'var(--vscode-font-family)'
    fontSize: 'var(--vscode-font-size)'
    fontWeight: 'var(--vscode-font-weight)'
    lineHeight: '1.4'
  heading:
    fontFamily: 'var(--vscode-font-family)'
    fontSize: '1.3em'
    fontWeight: '600'
    lineHeight: '1.3'
  mono:
    fontFamily: 'var(--vscode-editor-font-family)'
    fontSize: 'var(--vscode-editor-font-size)'
    lineHeight: '1.4'
rounded:
  DEFAULT: 2px
spacing:
  '1': 4px
  '2': 8px
  '3': 12px
  '4': 16px
  '6': 24px
components:
  status-protected:
    icon: 'shield'
    foreground: '{colors.protected}'
  status-catching-up:
    icon: 'sync~spin'
    foreground: '{colors.protected}'
  status-degraded:
    icon: 'warning'
    background: '{colors.status-warning-bg}'
    foreground: '{colors.status-warning-fg}'
  status-paused:
    icon: 'debug-pause'
    foreground: '{colors.protected}'
  status-unprotected:
    icon: 'circle-slash'
    background: '{colors.status-error-bg}'
    foreground: '{colors.status-error-fg}'
  status-drafts:
    icon: 'beaker'
    foreground: '{colors.protected}'
  timeline-row:
    icon-risky: '{colors.risky-action}'
    description: '{colors.text-muted}'
  timeline-gap-row:
    icon: 'debug-disconnect'
    icon-color: '{colors.gap}'
  file-row-restorable:
    icon: 'pass'
    icon-color: '{colors.restorable}'
  file-row-not-restorable:
    icon: 'circle-slash'
    icon-color: '{colors.not-restorable}'
  file-row-missed:
    icon: 'eye-closed'
    icon-color: '{colors.missed-version}'
  report-panel:
    font: '{typography.body.fontFamily}'
    padding: '{spacing.4}'
    border: '{colors.border}'
    radius: '{rounded.DEFAULT}'
    focus-ring: '{colors.focus}'
---

## Brand & Style

Rewindspace is a **quiet, honest instrument** inside VS Code. It should look like a part of the workbench, the way the Source Control and Testing views do, not like a product with its own skin.

- **Posture:** inherit the VS Code workbench. This file defines only deltas: semantic roles mapped to theme colors, Codicon choices, status bar text, row anatomy and one report webview.
- **No brand palette.** The only brand asset is the activity bar icon: one monochrome SVG rewind glyph (two left-pointing triangles over a folder outline), drawn on a 24 px grid, filled with `currentColor` so VS Code masks it per theme.
- **Honesty is the style.** The visual system must never look more reassuring than the protection level allows. **Quiet when protected, loud only when something is wrong.** The overall state is never green. Green appears only as the `pass` icon on a file row that has a verified (L3) copy.
- `DESIGN.md` and [EXPERIENCE.md](EXPERIENCE.md) win over any mock or sketch. [01-protection-guarantees.md](../01-protection-guarantees.md) wins over both.

## Colors

All color values are **VS Code theme color ids** (see frontmatter). The theme decides the pixels, so light, dark and high-contrast themes work without extra code.

- **Two tiers only:** theme ids (`text`, `warning`, `added`, ...) and semantic roles (`protected`, `degraded`, ...). Components use roles.
- **Color is never the only signal.** Every colored state also has its own Codicon and its own words. A user with a monochrome or high-contrast theme loses nothing.
- **Status bar backgrounds:** VS Code allows only `statusBarItem.warningBackground` and `statusBarItem.errorBackground` for extension items. **Degraded** uses warning, **Unprotected** uses error, every other state uses the default status bar colors.

| Role | Theme id | Used for | Not used for |
|---|---|---|---|
| **protected** | `foreground` | Protected status, normal rows | Any "success" emphasis |
| **catching-up** | `problemsInfoIcon.foreground` | Ingest and reconcile progress icons | Text |
| **degraded** | `problemsWarningIcon.foreground` | Degraded icons in trees and report | Risky actions (they have their own role) |
| **paused** | `disabledForeground` | Paused state icon | Unprotected (paused is a user choice) |
| **unprotected** | `problemsErrorIcon.foreground` | Unprotected state, L0 items | Conflicts |
| **restorable** | `testing.iconPassed` | Icon of a file row that has a verified (L3) copy | Text, status bar, whole rows |
| **not-restorable** | `problemsErrorIcon.foreground` | File row with no durable copy (excluded, too large, never captured) | |
| **missed-version** | `problemsWarningIcon.foreground` | "Newer change not captured" markers | |
| **gap** | `descriptionForeground` | Gap rows on the Timeline | |
| **risky-action** | `problemsWarningIcon.foreground` | Icon of a risky Timeline row | Row text or background |
| **conflict** | `problemsWarningIcon.foreground` | Conflict rows after a restore | |
| **added / modified / deleted** | `gitDecoration.*ResourceForeground` | File decorations on file rows, set by Rewindspace's own decoration provider from the action's change kind | Action rows |
| **confidence-*** (Phase 2) | `foreground` to `disabledForeground` | Fades as attribution confidence drops | Hiding the actor |
| **stale-context** (Phase 3) | `problemsWarningIcon.foreground` | Stale alert annotations | |
| **draft-workspace** (Phase 4) | `charts.purple` | Draft icons, so "where am I writing" is visible | Anything in the live workspace |

## Typography

- **Native surfaces** (trees, status bar, notifications, QuickPick, diff editor) use workbench fonts. Rewindspace sets no font.
- **Report webview** uses `{typography.body}` for text, `{typography.heading}` for section titles (sentence case, one level only), `{typography.mono}` for paths, commands and hashes.
- **Numbers:** `en-US` grouping (`1,204`), binary units (`KiB`, `MiB`, `GiB`). Measured sizes from 10 KiB up: one decimal below 100 units (`38.2 MiB`, `1.2 GiB`), whole numbers from 100 up (`340 MiB`). Configured limits show as set (`32 MiB`, `5 GiB`).
- **Times:** 24 h. `HH:MM` for today, `Mon 15:42` within 7 days, `21 Dec 15:42` older. Tooltips and the report show the full date with seconds.

## Layout & Spacing

- Trees, status bar and notifications follow VS Code layout. Rewindspace adds no padding, separators or custom row heights.
- The report webview uses a 4 px scale (`{spacing.1}` to `{spacing.6}`), one column, max width 720 px, `{spacing.4}` page padding, `{spacing.6}` between sections.

## Elevation & Depth

- **None.** No shadows. Separation comes from `{colors.border}` (`widget.border`) and spacing. In high-contrast themes add `--vscode-contrastBorder` outlines on cards and tables.

## Shapes

- `{rounded.DEFAULT}` (2 px) on webview buttons, inputs and tables, matching VS Code buttons. No pills, no circles except Codicons.

## Components

### Icon set (Codicons)

Use these icons and no others for these meanings. `circle-slash` always means "no copy", on every surface.

| Meaning | Codicon | Meaning | Codicon |
|---|---|---|---|
| Protected | `shield` | Terminal command action | `terminal` |
| Catching up | `sync~spin` | Git operation action | `source-control` |
| Degraded | `warning` | Editor session action | `edit` |
| Paused | `debug-pause` | External burst action | `files` |
| Unprotected, not restorable | `circle-slash` | Restore action | `reply` |
| Verified copy exists (L3) | `pass` | Manual checkpoint | `milestone` |
| Missed version | `eye-closed` | Gap | `debug-disconnect` |
| Tombstone (deleted) | `trash` | Binary file | `file-binary` |
| Secret file (redacted) | `lock` | Reveal secret diff | `eye` |
| Conflict | `warning` | Loading a page | view progress bar, no icon |
| **Diff** (inline) | `diff` | **Undo / Restore** (inline) | `discard` |
| Restore to a copy | `save-as` | Create checkpoint (view title) | `milestone` |
| Filter (view title) | `filter` | Free space now | `clear-all` |
| Agent actor (P2) | `robot` | User actor (P2) | `account` |
| Unknown actor (P2) | `question` | Stale context (P3) | `clock` |
| Draft workspace (P4) | `beaker` | Sensitive change (P4) | `report` |

### Status bar item

One item, left side, priority after Source Control. Click runs **Rewindspace: Show Protection Report**. Multi-root workspaces show the **worst** state across roots; the tooltip lists each root. Order, worst first: **Unprotected > Degraded > Paused > Catching up > Protected**. This is a design choice (spec section 7 defines the states but no order): faults rank above the user's own pause, and catching up ends on its own.

| State | Exact text | Color | Tooltip first line |
|---|---|---|---|
| **Protected** | `$(shield) Protected · 0.3 s` | default | `Rewindspace: Protected. Changes become durable in about 0.3 s (p99).` |
| **Catching up** | `$(sync~spin) Catching up 62%` | default | `Rewindspace: Catching up. 12,400 of 20,000 files captured. Files not yet captured cannot be restored.` |
| **Degraded** | `$(warning) Degraded` | `{components.status-degraded}` | `Rewindspace: Degraded. {reason}.` |
| **Paused** | `$(debug-pause) Paused` | default | `Rewindspace: Paused at 15:02. New changes are not captured until you run Resume Protection.` |
| **Unprotected** | `$(circle-slash) Unprotected` | `{components.status-unprotected}` | `Rewindspace: Unprotected. {reason}.` |

- **`{reason}`** comes from the [status reasons table](EXPERIENCE.md#status-reasons), one row per cause, picked by the cause id in `workspace.status.reasons`. The Paused time comes from `paused_at`.
- **Lag** after `Protected` is the current p99 capture lag, one decimal, in seconds. The daemon decides when lag breaks Protected; the extension only displays it.
- **Unregistered folder** shows `$(circle-slash) Unprotected` with tooltip `This folder is not protected. Click to protect it.` and click runs **Protect This Folder**.
- **Before the daemon answers:** show nothing for up to 2 s after activation, then `Unprotected` with reason `Background service not reachable`. Never show Protected from cached state.
- **Phase 0 texts** (P0-FR-07 `connected` / `starting` / `not running`) were an internal-alpha interim; T1.7.5 replaced them with this section. The details T1.7.5 chose (refresh, multi-root tooltip, copy for an Unprotected folder with no cause id and for `unsupported_fs`) are in its row in the [Phase 1 plan](../phases/phase-1-workspace-protection.md) (provisional).
- **Tooltip** (MarkdownString) below the first line: last durable time, store usage (`1.2 GiB of 5 GiB`), unprotected counts by reason (`16 excluded · 3 over 32 MiB · secret files not protected`), then a `Show Protection Report` link.
- **Phase 4:** a second item `$(beaker) 2 drafts running`, shown only while a sandboxed run is active; click focuses the Drafts view.

### Timeline row (Tree View item)

Rows are **actions**, newest first, paged by 200. Click on an action row **expands** it; click on a file row **opens the diff**.

```
[kind icon]  15:42  Terminal  rm -rf dist/ data/      -214 · 38.2 MiB · 198 of 214 restorable · best-effort   [diff] [discard]
 icon         label: time, kind, summary              description                     inline actions
```

| Part | Rule |
|---|---|
| **Icon** | Kind icon. Colored `{colors.risky-action}` when the action is risky, default otherwise |
| **Label** | `{time}  {Kind}  {summary}`. Summary is the masked command line, the git log label (`checkout: moving from main to fix`), the file name, or `{n} files` |
| **Description** | Changed counts `+{created} ~{modified} -{deleted}` (zeros omitted), bytes changed, the protection summary (`all 229 restorable` or `198 of 214 restorable`; for an action taken while paused `150 of 214 have a pre-pause copy`, never `restorable`), then the level in words (`· not copied` for L0, `· best-effort` for L1, `· checkpoint` for L2, `· verified copy` for L3). Never omit the summary or the level |
| **Inline actions** | `$(diff)` Diff and `$(discard)` Undo. Both also in the context menu and the Command Palette |
| **Tooltip** | Full date and time, full command, cwd, bytes changed, the level (L0 to L3), and every not-restorable reason with its count. For an action taken while paused, the line `Protection was paused: changes made while paused were not saved` |
| **Accessible label** | Full sentence: `15:42, terminal command rm -rf dist/ data/, deleted 214 files, 38.2 MiB, 198 of 214 can be restored, best-effort, risky`. For an action taken while paused: `..., 150 of 214 have a copy from before the pause, changes made while paused were not saved, not copied, risky`, never `can be restored` |

- **Children** of an action are file rows: icon `pass`, `circle-slash` or `eye-closed`; label is the file name; description is the folder path plus the reason when not restorable (`excluded`, `over 32 MiB`, `never captured`). File rows use a `rewindspace:` URI as `resourceUri`, and Rewindspace registers its own `FileDecorationProvider` for that scheme. It sets the added, modified or deleted color and badge from the action's change kind, so Git decorations of the real file never apply.
- **Gap rows** sit inline between actions: `$(debug-disconnect) Gap 14:02 - 14:31  Rewindspace was not running`. Not expandable. The actions found when it started again read `Changed while Rewindspace was not running` in place of their kind.
- **Restore rows** use `reply` and list skipped conflicts as children: `$(warning) src/auth.py  changed since the plan or its last capture, skipped` (`changed after this action, skipped` for an action undo, `changed after protection was resumed, skipped` for an action taken while paused). A file whose current state could not be saved first reads `$(warning) data/big.bin  current state could not be saved (history quota reached), skipped`. A failed restore row reads `Restore stopped at 120 of 198 files: the disk is full` with inline `Resume` and `Undo restore`.
- **File History view** rows: `{time}  {Modified | Created | Deleted | Not captured}` with description `{size} · L3`. A missed marker reads `Not captured: newer change at 15:41:55`.
- **Storage view** rows: `Used 1.2 GiB of 5 GiB`, `Retention 7 days`, then top paths by history size. `Free space now` is a view title action.

### Report webview

The **only** Phase 1 webview: the Protection Report. Phase 2 reuses the same shell for the session detail panel.

- Built from VS Code primitives: `--vscode-*` variables only, Codicons via `@vscode/codicons` CSS, native-looking buttons (`--vscode-button-background`, `--vscode-button-foreground`, radius `{rounded.DEFAULT}`).
- Sections in order: **Status** (state, reason, last durable time), **Coverage** (in scope, protected, excluded by rule, over size, unwatched folders, folders on an unsupported filesystem), **Gaps** (last 7 days), **Storage**. Each number links to the matching filtered Timeline or setting.
- Strict CSP, no remote content, `{colors.focus}` focus ring, all controls reachable with Tab.

### Phase 2 to 4 additions

- **Attribution badge (P2):** appended to the row description. Certain: `· Claude Code`. Likely: `· Claude Code (likely)`. Possible: `· possibly Claude Code`. Unknown: `· source unknown`. Actor icon `robot`, `account` or `question`; text color follows `confidence-*`. Tool call rows add the level badge `· L2` or `· L1`.
- **Session row (P2):** `Claude Code · "refactor auth" · 14 turns · 63 tool calls · 41 files · 2 risky`.
- **Stale-context marker (P3):** child row under the tool call: `$(clock) Stale: src/auth.py changed after the agent read it · warned` (decision word: `warned`, `asked`, `blocked`).
- **Draft state (P4):** Drafts view rows `$(beaker) {label}` with description `from 15:40 · overlay · 12 changes`. Terminal title `DRAFT {label}`. Preview groups: created, modified, deleted, **sensitive** (`report` icon, unchecked by default), conflict.

## Do's and Don'ts

| Do | Don't |
|---|---|
| Use native Tree View, status bar, notifications, QuickPick and the diff editor | Build custom panels for things a tree or QuickPick can show |
| Map every color to a theme color id | Hard-code hex, invent a brand palette, or set tree row backgrounds |
| Pair every color with a Codicon and words | Rely on color alone, or on hover-only information |
| Keep Protected visually quiet | Use green, check marks or "safe" for the overall state |
| Show counts and the restorable part on every action row | Show "-214" without what can be restored |
| Spin only for catching up and restore in progress | Animate anything else |
| Keep one webview (the report) | Add a webview for the Timeline, File History or Storage |
