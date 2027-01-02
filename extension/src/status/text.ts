// The status texts of docs/design/DESIGN.md, status bar item, and
// docs/design/EXPERIENCE.md, status reasons (T1.7.5). Free of `vscode`.

import type { StatusCause, StatusReason, WorkspaceState, WorkspaceStatusResult } from "../protocol";
import { formatBytes } from "../purge";

/** A folder of the window with what the daemon said about it. */
export interface RootView {
  name: string;
  /** The folder as opened (`uri.fsPath`). */
  path: string;
  /** The daemon's status; undefined while the folder is not known to be registered. */
  status?: WorkspaceStatusResult | undefined;
  /** True while the folder's status no longer refreshes: shown as not reachable. */
  unreachable?: boolean;
}

/** What one folder shows. */
export interface RootSummary {
  name: string;
  path: string;
  state: WorkspaceState;
  /** The tooltip first line, for example `Rewindspace: Degraded. {reason}.` */
  line: string;
  /** `{reason}` of a Degraded or Unprotected folder. */
  reason?: string;
  /** The copy of the other causes that change a state, each without a final period. */
  more: string[];
  /** The extra tooltip lines of the causes that do not change the state. */
  notes: string[];
  /** False for a folder that is not registered (or not known to be). */
  registered: boolean;
  status?: WorkspaceStatusResult;
}

/** What the status bar item shows. */
export interface BarPresentation {
  text: string;
  /** Plain-text tooltip lines; the first is the one sentence of DESIGN. */
  lines: string[];
  /** The full sentence for screen readers. */
  label: string;
  background?: "warning" | "error";
  /** The command a click runs. */
  command: string;
}

export interface BarOptions {
  /** The size limit of the folder, for the over-size count. */
  maxFileMiB(path: string): number;
  /** The command that protects a folder; without it a click opens the report. */
  protectCommand?: string;
}

export const SHOW_REPORT = "rewindspace.showReport";

const DAYS = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];
const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
const DAY_MS = 24 * 60 * 60 * 1000;

/** Times as DESIGN writes them: `15:02` today, `Mon 15:42` within 7 days, `21 Dec 15:42` older. */
export function formatTime(ms: number, now: Date): string {
  const t = new Date(ms);
  const hm = `${String(t.getHours()).padStart(2, "0")}:${String(t.getMinutes()).padStart(2, "0")}`;
  const midnight = new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime();
  if (ms >= midnight) return hm;
  if (ms >= midnight - 6 * DAY_MS) return `${DAYS[t.getDay()] ?? ""} ${hm}`;
  return `${String(t.getDate())} ${MONTHS[t.getMonth()] ?? ""} ${hm}`;
}

const count = (n: number) => n.toLocaleString("en-US");

/** The state each cause sets; the causes not listed do not change the state. */
const CAUSE_STATE: Partial<Record<StatusCause, "degraded" | "unprotected">> = {
  unwatched_dirs: "degraded",
  backpressure: "degraded",
  capture_slow: "degraded",
  quota_near: "degraded",
  scrub_corrupt: "degraded",
  memory_ceiling: "degraded",
  unsupported_subtree: "degraded",
  quota_reached: "unprotected",
  folder_access_denied: "unprotected",
  store_permissions: "unprotected",
  store_disk_full: "unprotected",
  store_deleted: "unprotected",
  store_damaged: "unprotected",
  unsupported_fs: "unprotected",
  unregistered: "unprotected",
  disabled: "unprotected",
};

/** The state a cause sets, or undefined for a cause that does not change the state. */
export function causeState(cause: StatusCause): "degraded" | "unprotected" | undefined {
  return CAUSE_STATE[cause];
}

/** `{reason}` of a cause that changes the state, or undefined for one that does not. */
export function reasonText(r: StatusReason, s: WorkspaceStatusResult): string | undefined {
  const n = r.count ?? 0;
  const one = n === 1;
  switch (r.cause) {
    case "unwatched_dirs":
      return one
        ? "1 folder has no live watch and is checked every 30 s"
        : `${count(n)} folders have no live watch and are checked every 30 s`;
    case "backpressure":
      return one
        ? "1 folder is checked by scan until a full scan of it succeeds"
        : `${count(n)} folders are checked by scan until a full scan of each succeeds`;
    case "capture_slow":
      return "Capture is running behind. The newest changes may not be saved yet";
    case "quota_near":
      return `History uses ${formatBytes(s.store_bytes)} of ${formatBytes(s.quota_bytes)}`;
    case "scrub_corrupt":
      return one
        ? "1 stored copy failed verification and cannot be restored"
        : `${count(n)} stored copies failed verification and cannot be restored`;
    case "memory_ceiling":
      // The ceiling is fixed in Phase 1 (P1-FR-73, internal/daemon/resources.go).
      return "Memory limit reached (256 MiB), initial capture is paused";
    case "quota_reached": {
      const q = formatBytes(s.quota_bytes);
      if (n === 0) return `History quota exceeded (${q}), new changes are not captured`;
      return one
        ? `History quota reached (${q}), new changes to the largest file are not captured`
        : `History quota reached (${q}), new changes to the ${count(n)} largest files are not captured`;
    }
    case "folder_access_denied":
      return "macOS does not let Rewindspace read this folder. New changes are not captured";
    case "store_permissions":
      return "The history store is not used: a folder or file in it is open to other users or cannot be checked";
    case "store_disk_full":
      return "The disk holding the history is full";
    case "store_deleted":
      return "The history store was deleted. Earlier history is gone";
    case "store_damaged":
      return "The history store is damaged: its store.toml is missing or not valid. Nothing in it was changed";
    case "unregistered":
      return "This folder is no longer protected. Its earlier history is kept";
    case "disabled":
      return "Protection is turned off for this folder (rewindspace.enabled). New changes are not captured";
    case "unsupported_fs":
      // The daemon does not send the class or the mount point yet, so the
      // copy of EXPERIENCE unsupported filesystems cannot be picked.
      return "This folder is on a filesystem Rewindspace does not support";
    case "unsupported_subtree": {
      const items = r.items ?? [];
      let names = items.map((i) => `${i.path} (${i.detail})`).join(", ");
      if (n > items.length) names += ` and ${count(n - items.length)} more`;
      return one
        ? `1 folder is on a filesystem Rewindspace does not support and is not protected: ${names}`
        : `${count(n)} folders are on a filesystem Rewindspace does not support and are not protected: ${names}`;
    }
    default:
      return undefined;
  }
}

/** The extra tooltip line of a cause that does not change the state, or undefined. */
export function noteText(r: StatusReason): string | undefined {
  switch (r.cause) {
    case "user_excluded": {
      const n = r.count ?? 0;
      return n === 1
        ? "1 folder is excluded by your rules and is not protected"
        : `${count(n)} folders are excluded by your rules and are not protected`;
    }
    case "key_file":
      return "Encryption key is in a 0600 file: no OS keychain found";
    case "git_objects_unprotected":
      return "Git objects are not protected: Rewindspace cannot hard-link them into its history store";
    case "workspace_unreadable":
      return "A workspace database in the history store cannot be read, so new folders cannot be protected until it can";
    default:
      return undefined;
  }
}

const WORDS: Record<WorkspaceState, string> = {
  protected: "Protected",
  catching_up: "Catching up",
  degraded: "Degraded",
  paused: "Paused",
  unprotected: "Unprotected",
};

/** The word of a state, as the status bar writes it. */
export function stateWord(state: WorkspaceState): string {
  return WORDS[state];
}

const NOT_PROTECTED = "This folder is not protected";
const UNREACHABLE = "Background service not reachable";

/** What one folder shows; reachable is false while the background service does not answer. */
export function summarize(root: RootView, serviceReachable: boolean, now: Date): RootSummary {
  const reachable = serviceReachable && root.unreachable !== true;
  const base = { name: root.name, path: root.path, more: [], notes: [] };
  const s = root.status;
  if (!reachable || s === undefined) {
    const reason = reachable ? NOT_PROTECTED : UNREACHABLE;
    return {
      ...base,
      state: "unprotected",
      line: `Rewindspace: Unprotected. ${reason}.`,
      reason,
      registered: s !== undefined,
    };
  }
  const primary =
    s.state === "degraded" || s.state === "unprotected" ? s.reasons.find((r) => CAUSE_STATE[r.cause] === s.state) : undefined;
  const more: string[] = [];
  const notes: string[] = [];
  for (const r of s.reasons) {
    if (r === primary) continue;
    const t = CAUSE_STATE[r.cause] === undefined ? undefined : reasonText(r, s);
    if (t !== undefined) more.push(t);
    const note = noteText(r);
    if (note !== undefined) notes.push(note);
  }
  const sum: RootSummary = { ...base, state: s.state, line: "", more, notes, registered: true, status: s };
  switch (s.state) {
    case "protected":
      sum.line = `Rewindspace: Protected. Changes become durable in about ${(s.lag_ms_p99 / 1000).toFixed(1)} s (p99).`;
      break;
    case "catching_up":
      sum.line =
        s.ingest === undefined
          ? "Rewindspace: Catching up. Files not yet captured cannot be restored."
          : `Rewindspace: Catching up. ${count(s.ingest.files_protected)} of ${count(s.ingest.files_total)} files captured. Files not yet captured cannot be restored.`;
      break;
    case "paused": {
      const at = s.paused_at === undefined ? "" : ` at ${formatTime(s.paused_at, now)}`;
      sum.line = `Rewindspace: Paused${at}. New changes are not captured until you run Resume Protection.`;
      break;
    }
    case "degraded":
    case "unprotected": {
      // Unprotected with no cause id: the capture stopped, the root is gone
      // or a write to the store failed (provisional copy).
      const fallback = s.state === "degraded" ? "Some changes may not be captured" : "New changes are not captured";
      sum.reason = (primary === undefined ? undefined : reasonText(primary, s)) ?? fallback;
      sum.line = `Rewindspace: ${WORDS[s.state]}. ${sum.reason}.`;
      break;
    }
  }
  return sum;
}

/** Worst first (DESIGN, status bar item). */
const RANK: Record<WorkspaceState, number> = { unprotected: 0, degraded: 1, paused: 2, catching_up: 3, protected: 4 };

/** The worst folder: the first one in window order among those in the worst state. */
export function worst(roots: readonly RootSummary[]): RootSummary | undefined {
  let w: RootSummary | undefined;
  for (const r of roots) if (w === undefined || RANK[r.state] < RANK[w.state]) w = r;
  return w;
}

function barText(r: RootSummary): string {
  const s = r.status;
  switch (r.state) {
    case "protected":
      return `$(shield) Protected · ${((s?.lag_ms_p99 ?? 0) / 1000).toFixed(1)} s`;
    case "catching_up": {
      const i = s?.ingest;
      if (i === undefined || i.files_total === 0) return "$(sync~spin) Catching up";
      return `$(sync~spin) Catching up ${String(Math.floor((i.files_protected / i.files_total) * 100))}%`;
    }
    case "degraded":
      return "$(warning) Degraded";
    case "paused":
      return "$(debug-pause) Paused";
    case "unprotected":
      return "$(circle-slash) Unprotected";
  }
}

const period = (t: string) => `${t}.`;

/** The lines below the first for one folder: other causes, notes, usage, over-size count. */
function detailLines(r: RootSummary, maxFileMiB: number): string[] {
  const out = [...r.more, ...r.notes].map(period);
  const s = r.status;
  if (s === undefined) return out;
  // quota_near already says it (as {reason} or among the other causes).
  const quotaNear = s.reasons.some((x) => x.cause === "quota_near");
  if (s.quota_bytes > 0 && !quotaNear) out.push(`History uses ${formatBytes(s.store_bytes)} of ${formatBytes(s.quota_bytes)}.`);
  const over = s.unprotected.oversize;
  if (over > 0) {
    out.push(
      over === 1
        ? `1 file over ${String(maxFileMiB)} MiB is not protected.`
        : `${count(over)} files over ${String(maxFileMiB)} MiB are not protected.`,
    );
  }
  return out;
}

/** The status bar item for the folders of the window; undefined when no folder is open. */
export function presentBar(
  roots: readonly RootView[],
  reachable: boolean,
  now: Date,
  opts: BarOptions,
): BarPresentation | undefined {
  const sums = roots.map((r) => summarize(r, reachable, now));
  const w = worst(sums);
  if (w === undefined) return undefined;
  const p: BarPresentation = { text: barText(w), lines: [w.line], label: w.line, command: SHOW_REPORT };
  if (w.state === "degraded") p.background = "warning";
  if (w.state === "unprotected") p.background = "error";
  if (reachable && !w.registered && opts.protectCommand !== undefined) {
    p.lines = ["This folder is not protected. Click to protect it."];
    p.label = `${w.line} Click to protect it.`;
    p.command = opts.protectCommand;
  }
  if (!reachable) return p;
  if (sums.length === 1) {
    p.lines.push(...detailLines(w, opts.maxFileMiB(w.path)));
  } else {
    // Multi-root: one line per folder (provisional layout).
    for (const r of sums) p.lines.push(`${r.name}: ${r.line.replace(/^Rewindspace: /, "")}`);
  }
  return p;
}
