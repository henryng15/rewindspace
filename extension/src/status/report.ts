// The Protection Report page (DESIGN.md, report webview; P1-FR-92): plain
// HTML with a strict CSP and no script, except one script with the page's
// nonce that scrolls to a section when the page is opened at one (T1.7.6).
// Free of `vscode`.

import type { ReportSection } from "../notify/status";
import { formatBytes } from "../purge";
import { stateWord, worst, type RootSummary } from "./text";

export interface ReportOptions {
  /** The nonce of the page's one style element. */
  nonce: string;
  retentionDays(path: string): number;
  maxFileMiB(path: string): number;
  /** The section to scroll to when the page opens (T1.7.6: Why, How to fix). */
  section?: ReportSection;
}

const ESCAPES: Record<string, string> = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" };
const esc = (t: string) => t.replace(/[&<>"']/g, (c) => ESCAPES[c] ?? c);
const count = (n: number) => n.toLocaleString("en-US");

/** A table with one header row; every cell is escaped. */
function table(head: string[], rows: string[][]): string {
  const th = head.map((h) => `<th scope="col">${esc(h)}</th>`).join("");
  const tr = rows.map((r) => `<tr>${r.map((c) => `<td>${esc(c)}</td>`).join("")}</tr>`).join("");
  return `<table><thead><tr>${th}</tr></thead><tbody>${tr}</tbody></table>`;
}

/** The line without `Rewindspace: ` and without the state word the State column already gives. */
function details(r: RootSummary): string {
  const t = r.line.replace(/^Rewindspace: /, "");
  const word = `${stateWord(r.state)}. `;
  return t.startsWith(word) ? t.slice(word.length) : t;
}

/** Days of retention, and why when the quota shortened it (T1.5.3, cause retention_shortened). */
export function retention(r: RootSummary, days: number): { days: number; shortened: boolean } {
  const short = r.status?.reasons.find((x) => x.cause === "retention_shortened")?.count;
  return short === undefined || short === 0 ? { days, shortened: false } : { days: short, shortened: true };
}

export const daysText = (n: number) => (n === 1 ? "1 day" : `${count(n)} days`);

const STYLE = `
body { font-family: var(--vscode-font-family); font-size: var(--vscode-font-size); color: var(--vscode-foreground); max-width: 720px; padding: 16px; }
h2 { font-size: 1.15em; font-weight: 600; margin: 24px 0 8px; }
table { border-collapse: collapse; width: 100%; }
th, td { text-align: left; padding: 4px 8px; border-bottom: 1px solid var(--vscode-panel-border); }
ul { padding-left: 20px; }
`;

/** The report of the folders of the window, worst first in the Status line. */
export function reportHtml(roots: readonly RootSummary[], opts: ReportOptions): string {
  const w = worst(roots);
  const multi = roots.length > 1;
  const named = (r: RootSummary, t: string) => (multi ? `${r.name}: ${t}` : t);
  const notes = roots.flatMap((r) => [...r.more, ...r.notes].map((t) => named(r, `${t}.`)));
  const known = roots.filter((r) => r.status !== undefined && r.registered);

  const parts: string[] = [];
  parts.push(`<h2 id="status">Status</h2>`);
  if (w !== undefined) parts.push(`<p aria-live="polite">${esc(w.line)}</p>`);
  parts.push(table(["Folder", "State", "Details"], roots.map((r) => [r.name, stateWord(r.state), details(r)])));
  if (notes.length > 0) parts.push(`<ul>${notes.map((n) => `<li>${esc(n)}</li>`).join("")}</ul>`);

  const none = `<p>No folder of this window is protected.</p>`;
  parts.push(`<h2 id="coverage">Coverage</h2>`);
  if (known.length === 0) {
    parts.push(none);
  } else {
    // Every folder of a multi-root window may have its own size limit;
    // the header names the first folder's.
    const mib = opts.maxFileMiB(known[0]?.path ?? "");
    parts.push(
      table(
        [
          "Folder",
          "Excluded by rule (folders)",
          `Over ${String(mib)} MiB (files)`,
          "Unwatched folders",
          "Unsupported filesystem (folders)",
        ],
        known.map((r) => {
          const s = r.status;
          const unsupported = s?.reasons.find((x) => x.cause === "unsupported_subtree")?.count ?? 0;
          return [
            r.name,
            count(s?.unprotected.excluded ?? 0),
            count(s?.unprotected.oversize ?? 0),
            count(s?.unprotected.unwatched_dirs ?? 0),
            count(unsupported),
          ];
        }),
      ),
    );
  }

  parts.push(`<h2 id="gaps">Gaps</h2>`);
  parts.push(
    known.length === 0
      ? none
      : table(["Folder", "Gaps in the last 24 h"], known.map((r) => [r.name, count(r.status?.gaps_recent ?? 0)])),
  );

  parts.push(`<h2 id="storage">Storage</h2>`);
  parts.push(
    known.length === 0
      ? none
      : table(
          ["Folder", "Used", "Quota", "Retention"],
          known.map((r) => {
            const s = r.status;
            const ret = retention(r, opts.retentionDays(r.path));
            return [
              r.name,
              formatBytes(s?.store_bytes ?? 0),
              s === undefined || s.quota_bytes === 0 ? "not set" : formatBytes(s.quota_bytes),
              ret.shortened ? `${daysText(ret.days)}, shortened to stay under the quota` : daysText(ret.days),
            ];
          }),
        ),
  );

  const n = esc(opts.nonce);
  // Opened at a section: one script with the nonce scrolls to it, since a
  // webview cannot be opened at a fragment.
  const script = opts.section === undefined ? "" : ` script-src 'nonce-${n}';`;
  const scroll =
    opts.section === undefined
      ? []
      : [`<script nonce="${n}">document.getElementById("${opts.section}").scrollIntoView();</script>`];
  return [
    `<!DOCTYPE html>`,
    `<html lang="en">`,
    `<head>`,
    `<meta charset="utf-8">`,
    `<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'nonce-${n}';${script}">`,
    `<title>Protection Report</title>`,
    `<style nonce="${n}">${STYLE}</style>`,
    `</head>`,
    `<body>`,
    ...parts,
    ...scroll,
    `</body>`,
    `</html>`,
  ].join("\n");
}
