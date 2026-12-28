// What the restore UI says (T1.7.4): the preview, the progress, the result
// and failure notifications and the restore rows of the Timeline, with the
// copy of docs/design/EXPERIENCE.md and DESIGN.md. Every count is one the
// daemon's plan or restore.progress gave (spec section 9). Free of `vscode`.

import type { RestorePath, RestorePlanResult, RestoreRecovered, RestoreState } from "../protocol";
import { formatBytes } from "../purge";
import { formatTime, reasonText } from "../timeline";

/**
 * Which conflict wording a restore takes (EXPERIENCE "Conflict wording"):
 * an action undo says "changed after this action", the undo of an action
 * taken while paused "changed after protection was resumed", and any other
 * restore "changed since the plan or its last capture".
 */
export type Words = "action" | "paused" | "restore";

export interface PreviewContext {
  /** Unix milliseconds the files go back to: the action's start, or the start of the restore undone. */
  to: number;
  now: number;
  /** "action" or "restore"; a plan with paused_action reads "paused". */
  words: Exclude<Words, "paused">;
  /** When protection was paused, for the paused title; left out when not known. */
  pausedAt?: number;
  /** maxFileSizeMiB of the folder, for "over 32 MiB". */
  maxFileMiB: number;
  /** Restore to a copy (File History): the workspace-relative path of the copy. */
  copyTo?: string;
}

export interface PreviewText {
  message: string;
  detail: string;
  /** "Restore 198 files". */
  button: string;
}

/** The modal preview of a plan (EXPERIENCE "Restore preview" rows). */
export function previewText(plan: RestorePlanResult, c: PreviewContext): PreviewText {
  const words: Words = plan.paused_action ? "paused" : c.words;
  const n = itemCount(plan);
  const sorted = sortNotRestorable(plan.not_restorable);
  const { changed, noCopy } = sorted;
  // The kept line names "this action": the plan of a restore's undo keeps
  // its absence_unknown files among the others, with their reason.
  const ofAction = words !== "restore";
  const kept = ofAction ? sorted.kept : [];
  const other = ofAction ? sorted.other : [...sorted.other, ...sorted.kept];
  const out: string[] = [];
  let message: string;
  if (words === "paused") {
    const when = c.pausedAt === undefined ? "" : ` (${formatTime(c.pausedAt, c.now)})`;
    message = `Bring back ${files(n)} as ${n === 1 ? "it was" : "they were"} before the pause${when}?`;
    out.push("Rewindspace did not save changes made while protection was paused.");
  } else {
    message =
      c.copyTo === undefined
        ? `Restore ${files(n)} to ${clock(c.to, c.now)}?`
        : `Restore a copy from ${clock(c.to, c.now)} to ${c.copyTo}?`;
    if (plan.summary.files > 0) out.push(`${formatBytes(plan.summary.bytes)} will be written.`);
  }
  if (plan.summary.deletes > 0) out.push(`${files(plan.summary.deletes)} will be deleted.`);
  const changedLine =
    changed.length === 0 ? undefined : `${files(changed.length)} ${conflictWords(words, changed.length)} and will be skipped.`;
  if (words !== "paused" && changedLine !== undefined) out.push(changedLine);
  if (noCopy.length > 0) {
    const pause = words === "paused" ? " from before the pause" : "";
    out.push(`${files(noCopy.length)} ${noCopy.length === 1 ? "has" : "have"} no copy${pause}.`);
  }
  // A file that appeared during the action, which the undo would have to
  // delete: the daemon cannot prove it was not there before, so it stays
  // (spec section 5.7.5).
  if (kept.length > 0) {
    const one = kept.length === 1;
    out.push(
      `${files(kept.length)} that appeared during this action will be kept: Rewindspace cannot be sure ${one ? "it was" : "they were"} not there before.`,
    );
  }
  if (other.length > 0) out.push(`${files(other.length)} cannot be restored (${distinctReasons(other, c.maxFileMiB)}).`);
  if (words === "paused" && changedLine !== undefined) out.push(changedLine);
  out.push(undoPromise(plan.uncovered, c.maxFileMiB));
  return { message, detail: out.join(" "), button: `Restore ${files(n)}` };
}

/**
 * The path Restore to a copy suggests for version captured at `at`: the
 * file's name with the capture time before its extension, in its folder,
 * such as `src/auth-2026-12-27-154158.py`.
 */
export function copyPath(path: string, at: number): string {
  const slash = path.lastIndexOf("/");
  const dir = path.slice(0, slash + 1);
  const name = path.slice(slash + 1);
  // A leading dot starts a name (.env), not an extension.
  const dot = name.lastIndexOf(".");
  const [stem, ext] = dot > 0 ? [name.slice(0, dot), name.slice(dot)] : [name, ""];
  const d = new Date(at);
  const stamp = `${String(d.getFullYear())}-${two(d.getMonth() + 1)}-${two(d.getDate())}-${two(d.getHours())}${two(d.getMinutes())}${two(d.getSeconds())}`;
  return `${dir}${stem}-${stamp}${ext}`;
}

/** Why a path typed for Restore to a copy is refused, or undefined. */
export function copyPathProblem(value: string): string | undefined {
  const parts = value.trim().split("/");
  const inside = value.trim() !== "" && !value.startsWith("/") && parts.every((p) => p !== "" && p !== "." && p !== "..");
  return inside ? undefined : "Enter a path inside the folder, such as src/name-copy.py.";
}

/** What a plan with no item says instead of a preview. */
export function nothingText(plan: RestorePlanResult): string {
  const k = plan.not_restorable.length;
  if (k === 0) return "Nothing to restore: the files already hold that content.";
  return `Nothing to restore: ${files(k)} cannot be restored. The Timeline lists the reason for each.`;
}

/** The title of the progress notification: "Restoring 198 files". */
export function progressTitle(total: number): string {
  return `Restoring ${files(total)}`;
}

/** The message of the progress notification: "120 of 198". */
export function progressMessage(done: number, total: number): string {
  return `${count(done)} of ${count(total)}`;
}

/** The notification of a committed restore: "Restored 198 files." and the skipped ones. */
export function resultText(total: number, skipped: readonly RestorePath[], words: Words): string {
  const head = `Restored ${files(Math.max(0, total - skipped.length))}.`;
  if (skipped.length === 0) return head;
  const conflicts = skipped.filter((s) => s.reason === "conflict");
  const notSaved = skipped.filter((s) => NOT_SAVED.has(s.reason));
  const other = skipped.filter((s) => s.reason !== "conflict" && !NOT_SAVED.has(s.reason));
  const clauses: string[] = [];
  const subject = (k: number) => (clauses.length === 0 ? `${count(k)} ${k === 1 ? "was" : "were"} skipped` : count(k));
  if (conflicts.length > 0) {
    const k = conflicts.length;
    clauses.push(`${subject(k)} because ${k === 1 ? "it" : "they"} ${conflictWords(words, k)}`);
  }
  if (notSaved.length > 0) {
    const k = notSaved.length;
    clauses.push(
      `${subject(k)} because ${k === 1 ? "its" : "their"} current state could not be saved first (${distinctReasons(notSaved, 0)})`,
    );
  }
  if (other.length > 0) {
    const k = other.length;
    clauses.push(`${subject(k)} because ${k === 1 ? "it" : "they"} could not be restored (${distinctReasons(other, 0)})`);
  }
  return `${head} ${clauses.join(", ")}.`;
}

/** Why a restore failed, in words, from the error of restore.progress. */
export function failureReason(error: string | undefined): string {
  if (error === undefined || error.trim() === "") return "unknown error";
  const e = error.toLowerCase();
  if (e.includes("no space left on device") || e.includes("enospc")) return "the disk is full";
  if (e.includes("disk quota exceeded") || e.includes("edquot")) return "the disk quota is reached";
  if (e.includes("input/output error") || e.includes("eio")) return "the disk reported a write error";
  if (e.includes("read-only file system") || e.includes("erofs")) return "the disk is read-only";
  if (e.includes("permission denied") || e.includes("eacces")) return "permission denied";
  return error.trim();
}

/** The notification of a failed restore (EXPERIENCE "Restore failed"). */
export function failedText(done: number, total: number, error: string | undefined): string {
  return `Restore stopped at ${count(done)} of ${files(total)}: ${failureReason(error)}. Restored files stay restored; the rest are unchanged.`;
}

/** The daemon connection was lost during restore.apply or a running restore (T1.7.12). */
export const DID_NOT_FINISH =
  "The Undo did not finish: Rewindspace stopped while restoring files. When it starts again, it finishes or undoes the restore where it can, and says what it did.";

/** The daemon started again and recorded no restore: it records one before it changes a file. */
export const DID_NOT_START = "The Undo did not start before Rewindspace stopped. No file was changed.";

/** restore.apply was never written to the service. */
export const NOT_SENT = "The Undo did not start: Rewindspace could not reach the background service. No file was changed.";

/** A restore found failed after the connection was lost. */
export const LEFT_FAILED = "The Undo did not finish. Some files may be restored and others not.";

/** A restore that ended, with no word from the daemon on how: the answer was lost. */
export const FINISHED_UNSEEN = "The Undo finished. The Timeline shows it as a Restore action.";

/** A restore the daemon's start resumed or rolled back (EXPERIENCE "Interrupted restore found at start"). */
export function interruptedText(rec: RestoreRecovered): string {
  const k = rec.skipped.length;
  const head = "A restore was interrupted. It was resumed";
  const skipped = k === 0 ? "" : ` ${files(k)} ${k === 1 ? "was" : "were"} skipped.`;
  if (rec.unreported === 0) {
    return `${head}: ${count(rec.done)} of ${files(rec.total)} restored.${skipped}`;
  }
  return `${head} to the end of its ${files(rec.total)}.${skipped} Whether files were skipped before the interruption is not recorded.`;
}

/** The same, rolled back to `to`, the time the restore was recorded; `left` items stayed as they were. */
export function rolledBackText(to: number, now: number, left: number): string {
  const kept = left === 0 ? "" : ` ${files(left)} ${left === 1 ? "was left as it is" : "were left as they are"}.`;
  return `A restore was interrupted. It was rolled back to ${clock(to, now)}.${kept}`;
}

/** A restore started from this window, as its Timeline row shows it. */
export interface RestoreRecord {
  ws: string;
  planId: string;
  /** Set once restore.apply answers. */
  restoreId?: number;
  words: Words;
  total: number;
  done: number;
  /** "unknown": the background service did not answer (a lost connection, a timeout) while it ran. */
  state: RestoreState | "unknown";
  skipped: RestorePath[];
  error?: string;
  /** Unix milliseconds restore.apply was called: the time Undo restore goes back to. */
  startedAt: number;
  /** An Undo restore of it started. */
  undone: boolean;
  /** Resumed after an interruption that lost which of its first items were skipped. */
  countUnknown?: boolean;
  /** Found failed after a lost connection: how far it went, and why it stopped, are not known. */
  stoppedUnseen?: boolean;
}

export interface RestoreRow {
  label: string;
  description: string;
  tooltip: string;
  accessibility: string;
  icon: string;
  /** A theme color id for the icon. */
  color?: string;
  /** restore.failed (Resume, Undo restore), restore.committed (Undo restore), restore.unknown (Refresh) or restore. */
  contextValue: "restore" | "restore.committed" | "restore.failed" | "restore.unknown";
}

/** The Timeline row of a restore (DESIGN "Restore rows"). */
export function restoreRow(r: RestoreRecord, now: number): RestoreRow {
  const time = formatTime(r.startedAt, now);
  const restored = Math.max(0, r.total - r.skipped.length);
  let label: string;
  let icon = "reply";
  let color: string | undefined;
  let contextValue: RestoreRow["contextValue"] = "restore";
  switch (r.state) {
    case "applying":
      label = `Restoring ${count(r.done)} of ${files(r.total)}`;
      icon = "sync~spin";
      break;
    case "committed":
      label = r.countUnknown ? `Restore of ${files(r.total)} finished` : `Restored ${files(restored)}`;
      if (!r.undone && restored > 0) contextValue = "restore.committed";
      break;
    case "failed":
      label = r.stoppedUnseen
        ? `Restore of ${files(r.total)} did not finish`
        : `Restore stopped at ${count(r.done)} of ${files(r.total)}: ${failureReason(r.error)}`;
      color = "problemsErrorIcon.foreground";
      if (!r.undone) contextValue = "restore.failed";
      break;
    case "rolled_back":
      label = `Restore of ${files(r.total)} rolled back`;
      break;
    case "unknown":
      label = `Restore of ${files(r.total)}: state not known, the background service did not answer`;
      contextValue = "restore.unknown";
      break;
  }
  const description = r.skipped.length > 0 ? `${time} · ${count(r.skipped.length)} skipped` : time;
  const row: RestoreRow = {
    label,
    description,
    tooltip: r.skipped.length > 0 ? `${label}. ${count(r.skipped.length)} skipped.` : `${label}.`,
    accessibility: `${time}, ${label.charAt(0).toLowerCase()}${label.slice(1)}`,
    icon,
    contextValue,
  };
  if (color !== undefined) row.color = color;
  return row;
}

/** A skipped file under a restore row: `src/auth.py  changed after this action, skipped`. */
export function skippedRow(s: RestorePath, words: Words): { label: string; description: string } {
  let why: string;
  if (s.reason === "conflict") why = conflictWords(words, 1);
  else if (NOT_SAVED.has(s.reason)) why = `current state could not be saved (${reasonText(s.reason)})`;
  else why = reasonText(s.reason);
  return { label: s.path, description: `${why}, skipped` };
}

/** A row of the Choose files... QuickPick (EXPERIENCE "Pickers"). */
export interface ChooseItem {
  path: string;
  description: string;
  /** Not-restorable files are listed with their reason and cannot be picked. */
  pickable: boolean;
}

/** The rows of Choose files...: the plan's items, then the files that cannot be restored. */
export function chooseItems(plan: RestorePlanResult, words: Words, maxFileMiB: number): ChooseItem[] {
  const uncovered = new Map(plan.uncovered.map((u) => [u.path, u.reason]));
  const out: ChooseItem[] = plan.items_preview.map((it) => {
    const reason = uncovered.get(it.path);
    const what = it.change === "delete" ? "delete" : "restore";
    return {
      path: it.path,
      description:
        reason === undefined ? what : `${what} · current state cannot be saved first (${reasonWords(reason, maxFileMiB)})`,
      pickable: true,
    };
  });
  for (const nr of plan.not_restorable) {
    out.push({
      path: nr.path,
      description: CHANGED.has(nr.reason) ? conflictWords(words, 1) : reasonWords(nr.reason, maxFileMiB),
      pickable: false,
    });
  }
  return out;
}

const count = (n: number) => n.toLocaleString("en-US");
const files = (n: number) => `${count(n)} ${n === 1 ? "file" : "files"}`;
const two = (n: number) => String(n).padStart(2, "0");

/** A time with seconds: `15:41:58` today, `Sat 15:41:58` within 7 days, `21 Dec 15:41:58` older. */
export function clock(ms: number, now: number): string {
  return `${formatTime(ms, now)}:${two(new Date(ms).getSeconds())}`;
}

/** Not restorable because the file changed after the point the plan expected (EXPERIENCE "Conflict wording"). */
const CHANGED = new Set(["changed_by_other_action", "changed_since"]);
/** Not restorable because no copy of the wanted state is kept. */
const NO_COPY = new Set([
  "missed_version",
  "corrupt",
  "history_expired",
  "no_copy_before_pause",
  "gap_at_checkpoint",
  "over_size",
  "secret_file",
  "excluded",
  "quota_reached",
  "store_disk_full",
  "unstable",
]);
/** Skipped by apply because the pre-restore checkpoint could not save the current state (EXPERIENCE "Skipped, not saved"). */
const NOT_SAVED = new Set(["quota_reached", "store_disk_full", "unstable", "over_size", "secret_file", "excluded"]);

function sortNotRestorable(paths: readonly RestorePath[]) {
  const changed: RestorePath[] = [];
  const noCopy: RestorePath[] = [];
  const kept: RestorePath[] = [];
  const other: RestorePath[] = [];
  for (const p of paths) {
    if (CHANGED.has(p.reason)) changed.push(p);
    else if (NO_COPY.has(p.reason)) noCopy.push(p);
    else if (p.reason === "absence_unknown") kept.push(p);
    else other.push(p);
  }
  return { changed, noCopy, kept, other };
}

/** "changed after this action", by wording; one file reads "its last capture". */
function conflictWords(words: Words, n: number): string {
  switch (words) {
    case "action":
      return "changed after this action";
    case "paused":
      return "changed after protection was resumed";
    case "restore":
      return `changed since the plan or ${n === 1 ? "its" : "their"} last capture`;
  }
}

function reasonWords(reason: string, maxFileMiB: number): string {
  return reason === "over_size" && maxFileMiB > 0 ? `over ${String(maxFileMiB)} MiB` : reasonText(reason);
}

/** The distinct reasons of paths in words, in order of first use. */
function distinctReasons(paths: readonly RestorePath[], maxFileMiB: number): string {
  return [...new Set(paths.map((p) => reasonWords(p.reason, maxFileMiB)))].join(", ");
}

/** The undo promise only when the pre-restore checkpoint covers every item (EXPERIENCE "Undo promise"). */
function undoPromise(uncovered: readonly RestorePath[], maxFileMiB: number): string {
  const k = uncovered.length;
  if (k === 0) return "The current state is saved first, so you can undo this restore.";
  const why = distinctReasons(uncovered, maxFileMiB);
  return k === 1
    ? `The current state is saved first, except 1 file that cannot be saved (${why}). Changes to that file cannot be undone.`
    : `The current state is saved first, except ${count(k)} files that cannot be saved (${why}). Changes to those ${count(k)} cannot be undone.`;
}

/** Items of a plan: the files it writes and those it deletes. */
function itemCount(plan: RestorePlanResult): number {
  return Math.max(plan.items_preview.length, plan.summary.files + plan.summary.deletes);
}
