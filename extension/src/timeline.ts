// What the Timeline view shows (T1.7.2): the rows of DESIGN.md "Timeline
// row", the levels in words of EXPERIENCE.md, the filters and the pager.
// Free of `vscode`; timelineView.ts puts it in the tree.

import {
  type ActionFile,
  type ActionKind,
  Method,
  type ReportGap,
  type StatusCause,
  type TimelineAction,
  type TimelineFilter,
  type TimelineGapsParams,
  type TimelineGapsResult,
  TIMELINE_MAX_GAPS,
  type TimelineListParams,
  type TimelineListResult,
  type WorkspaceStatusResult,
} from "./protocol";
import { formatBytes } from "./purge";
import { reasonText as statusReason, stateWord } from "./status/text";

/** Protection levels of docs/01-protection-guarantees.md section 2. */
export type Level = 0 | 1 | 2 | 3;

/** User copy names a level in words; the codes L0 to L3 appear only in tooltips. */
export const LEVEL_WORDS: Record<Level, string> = {
  0: "not copied",
  1: "best-effort",
  2: "checkpoint",
  3: "verified copy",
};

/**
 * The level of an action (spec section 2): L0 when it was taken while
 * paused (nothing was read), L2 for a manual checkpoint whose barrier
 * returned barrier_ok = true, L1 for every other action, since Phase 1
 * integrates no source. A checkpoint without barrier_ok claims only L1.
 */
export function actionLevel(a: TimelineAction): Level {
  if (a.paused) return 0;
  return a.kind === "manual_checkpoint" && a.barrier_ok === true ? 2 : 1;
}

const DAYS = ["Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"];
const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
const DAY_MS = 24 * 3600_000;

const two = (n: number) => String(n).padStart(2, "0");
const hhmm = (d: Date) => `${two(d.getHours())}:${two(d.getMinutes())}`;

/** DESIGN times: `HH:MM` today, `Mon 15:42` within 7 days, `21 Dec 15:42` older (with the year when not this year). */
export function formatTime(ms: number, now: number): string {
  const d = new Date(ms);
  const today = new Date(now);
  today.setHours(0, 0, 0, 0);
  if (ms >= today.getTime()) return hhmm(d);
  const weekAgo = new Date(today);
  weekAgo.setDate(weekAgo.getDate() - 6);
  if (ms >= weekAgo.getTime()) return `${DAYS[d.getDay()] ?? ""} ${hhmm(d)}`;
  const year = d.getFullYear() === today.getFullYear() ? "" : ` ${String(d.getFullYear())}`;
  return `${String(d.getDate())} ${MONTHS[d.getMonth()] ?? ""}${year} ${hhmm(d)}`;
}

/** The full date with seconds, for tooltips. */
export function fullTime(ms: number): string {
  const d = new Date(ms);
  return `${DAYS[d.getDay()] ?? ""} ${String(d.getDate())} ${MONTHS[d.getMonth()] ?? ""} ${String(d.getFullYear())} ${hhmm(d)}:${two(d.getSeconds())}`;
}

const count = (n: number) => n.toLocaleString("en-US");
const plural = (n: number, one: string, many: string) => `${count(n)} ${n === 1 ? one : many}`;
const capitalize = (s: string) => s.charAt(0).toUpperCase() + s.slice(1);

/**
 * The protection summary of P1-FR-41: restorable files out of the action's
 * files; for an action taken while paused, those with a copy from before
 * the pause, never "restorable".
 */
export function protectionSummary(a: TimelineAction): string {
  const r = a.restorable;
  if (a.paused) {
    if (r === undefined) return "pre-pause copies not known yet";
    return `${count(r)} of ${count(a.files)} ${r === 1 ? "has" : "have"} a pre-pause copy`;
  }
  if (r === undefined) return "restorable not known yet";
  if (r === a.files) return a.files === 1 ? "restorable" : `all ${count(r)} restorable`;
  return `${count(r)} of ${count(a.files)} restorable`;
}

export interface KindWords {
  /** In the row label. */
  short: string;
  /** In the tooltip and the accessible label. */
  long: string;
  icon: string;
}

const KINDS: Record<ActionKind, KindWords> = {
  terminal_command: { short: "Terminal", long: "terminal command", icon: "terminal" },
  git_op: { short: "Git", long: "Git operation", icon: "source-control" },
  editor_session: { short: "Editor", long: "editor saves", icon: "edit" },
  external_burst: { short: "External", long: "external changes", icon: "files" },
  restore: { short: "Restore", long: "restore", icon: "reply" },
  manual_checkpoint: { short: "Checkpoint", long: "checkpoint", icon: "milestone" },
};

/** The words of a kind; a kind this extension does not know (a later daemon) reads as an action. */
export function kindWords(kind: string): KindWords {
  return (KINDS as Partial<Record<string, KindWords>>)[kind] ?? { short: "Action", long: "action", icon: "circle-outline" };
}

export interface ActionRow {
  label: string;
  description: string;
  /** Lines; the first is one sentence. */
  tooltip: string[];
  accessibility: string;
  icon: string;
  risky: boolean;
  expandable: boolean;
}

const basename = (p: string) => p.slice(p.lastIndexOf("/") + 1);
const dirname = (p: string) => (p.includes("/") ? p.slice(0, p.lastIndexOf("/")) : "");

/** What the action did, in the label: the masked command, reflog line or checkpoint label, else the file or the count. */
function subject(a: TimelineAction): string {
  if (a.label !== "") return a.label;
  if (a.path !== undefined && a.path !== "") return basename(a.path);
  return a.files > 0 ? plural(a.files, "file", "files") : "";
}

/** A row of the Timeline, as DESIGN.md "Timeline row". */
export function actionRow(a: TimelineAction, now: number): ActionRow {
  const kind = kindWords(a.kind);
  const time = formatTime(a.started_at_ms, now);
  const what = subject(a);
  const level = actionLevel(a);
  const words = LEVEL_WORDS[level];

  const counts = [
    a.created > 0 ? `+${count(a.created)}` : "",
    a.modified > 0 ? `~${count(a.modified)}` : "",
    a.deleted > 0 ? `-${count(a.deleted)}` : "",
  ]
    .filter((s) => s !== "")
    .join(" ");
  const bytes = a.bytes_changed > 0 ? formatBytes(a.bytes_changed) : "";
  // An action without files (a checkpoint) has no counts and no summary to give.
  const summary = a.files > 0 ? protectionSummary(a) : "";
  const description = [counts, bytes, summary, words].filter((s) => s !== "").join(" · ");

  const tooltip = [
    a.while_not_running
      ? `${CHANGED_NOT_RUNNING}, found at ${fullTime(a.started_at_ms)}.`
      : `${capitalize(kind.long)} at ${fullTime(a.started_at_ms)}.`,
  ];
  if (a.label !== "") tooltip.push(a.label);
  if (bytes !== "") tooltip.push(`Changed ${bytes}.`);
  tooltip.push(`Level L${String(level)}: ${words}.`);
  if (a.paused) tooltip.push("Protection was paused: changes made while paused were not saved.");
  if (a.risky) tooltip.push("Risky action.");

  const spoken = a.while_not_running
    ? [time, CHANGED_NOT_RUNNING.charAt(0).toLowerCase() + CHANGED_NOT_RUNNING.slice(1), what].filter((s) => s !== "")
    : [time, what === "" ? kind.long : `${kind.long} ${what}`];
  const did: [number, string][] = [
    [a.created, "created"],
    [a.modified, "modified"],
    [a.deleted, "deleted"],
  ];
  for (const [n, verb] of did) if (n > 0) spoken.push(`${verb} ${plural(n, "file", "files")}`);
  if (bytes !== "") spoken.push(bytes);
  if (a.files > 0) {
    const r = a.restorable;
    if (a.paused) {
      if (r !== undefined) {
        spoken.push(`${count(r)} of ${count(a.files)} ${r === 1 ? "has" : "have"} a copy from before the pause`);
      }
      spoken.push("changes made while paused were not saved");
    } else if (r !== undefined) {
      spoken.push(`${count(r)} of ${count(a.files)} can be restored`);
    }
  }
  spoken.push(words);
  if (a.risky) spoken.push("risky");

  return {
    label: [time, a.while_not_running ? CHANGED_NOT_RUNNING : kind.short, what].filter((s) => s !== "").join("  "),
    description,
    tooltip,
    accessibility: spoken.join(", "),
    icon: kind.icon,
    risky: a.risky,
    expandable: a.files > 0,
  };
}

export interface GapRow {
  label: string;
  description: string;
  tooltip: string[];
  accessibility: string;
}

/** What a gap row and a labelled action say (provisional, 2026-12-28). */
const NOT_RUNNING = "Rewindspace was not running";
const CHANGED_NOT_RUNNING = `Changed while ${NOT_RUNNING}`;
// Holds for every downtime: a paused or disabled folder is not scanned, and the start scan may still run.
const DOWNTIME_LIMITS =
  "Rewindspace did not see changes made then as they happened. When it starts again with protection on, " +
  "it saves the state of each protected file at that time, not the edits in between; a file created and deleted " +
  "meanwhile is not in the history.";

/** The causes whose status sentence needs no count or size, so it can name a gap. */
const PLAIN_CAUSES: readonly StatusCause[] = [
  "capture_slow",
  "memory_ceiling",
  "folder_access_denied",
  "store_permissions",
  "store_disk_full",
  "store_deleted",
  "store_damaged",
  "unsupported_fs",
  "unregistered",
  "disabled",
];

/** A gap's reason: the status words when they need no numbers, else the reason id in words. */
function gapReason(reason: string): string {
  if (reason === "daemon_stopped" || reason === "daemon_down") return NOT_RUNNING;
  if (reason === "paused") return stateWord("paused");
  if (reason === "reconcile") return stateWord("catching_up");
  const cause = PLAIN_CAUSES.find((c) => c === reason);
  // These sentences read nothing of the status.
  const words = cause === undefined ? undefined : statusReason({ cause }, {} as WorkspaceStatusResult);
  return words ?? reasonText(reason);
}

/** A gap row of the Timeline (P1-FR-42, DESIGN.md "Gap rows"). */
export function gapRow(g: ReportGap, now: number): GapRow {
  const period = `Gap ${formatTime(g.from_ms, now)} - ${g.to_ms === undefined ? "now" : formatTime(g.to_ms, now)}`;
  const why = [gapReason(g.reason), g.scope ?? ""].filter((s) => s !== "").join(" · ");
  const down = g.reason === "daemon_stopped" || g.reason === "daemon_down";
  const range = `From ${fullTime(g.from_ms)} ${g.to_ms === undefined ? "until now" : `to ${fullTime(g.to_ms)}`}.`;
  return {
    label: period,
    description: why,
    tooltip: down ? [DOWNTIME_LIMITS] : [range, why],
    accessibility: `${period}, ${why}`,
  };
}

export interface FileRow {
  label: string;
  description: string;
  icon: "pass" | "circle-slash" | "eye-closed";
  change: ActionFile["change"];
}

/** Why a file cannot be restored, in words, by the reason ids of restore.Planner. */
const REASONS: Partial<Record<string, string>> = {
  over_size: "over the size limit",
  secret_file: "secret file",
  excluded: "excluded",
  permission_denied: "permission denied",
  missed_version: "never captured",
  corrupt: "copy failed verification",
  changed_by_other_action: "changed by a later action",
  absence_unknown: "not known to be new",
  history_expired: "older than the retention",
  no_copy_before_pause: "no copy from before the pause",
  gap_at_checkpoint: "not captured during a gap",
  unsupported_filesystem: "on an unsupported filesystem",
  is_directory: "now a folder",
  not_a_file: "not a regular file",
  parent_not_directory: "a parent is not a folder",
  cannot_check: "cannot be checked",
  bad_path: "invalid path",
  changed_since: "changed and cannot be saved",
  file_folder_swap: "a file and a folder swapped",
  destination_exists: "the destination exists",
  name_collision: "name differs only by case or Unicode form",
  // A Git objects folder while objects cannot be hard-linked (T1.4.8 review).
  git_objects_unprotected: "Git objects not protected, may not all come back",
  // Why apply skipped a file whose current state the pre-restore checkpoint could not save (T1.7.4).
  quota_reached: "history quota reached",
  store_disk_full: "history disk full",
  unstable: "still changing",
};

/** A reason id of the restore planner or apply engine in words. */
export function reasonText(reason: string): string {
  return REASONS[reason] ?? reason.replaceAll("_", " ");
}

/** A file of an expanded action: its name, its folder and why it cannot be restored. */
export function fileRow(f: ActionFile): FileRow {
  const folder = dirname(f.path);
  const why = f.restorable ? "" : reasonText(f.reason ?? "");
  let icon: FileRow["icon"] = "pass";
  if (!f.restorable) icon = f.reason === "missed_version" ? "eye-closed" : "circle-slash";
  return {
    label: basename(f.path),
    description: [folder, why].filter((s) => s !== "").join(" · "),
    icon,
    change: f.change,
  };
}

/** The tooltip line with every reason the action's files cannot be restored, each with its count. */
export function reasonLines(files: readonly ActionFile[]): string[] {
  const counts = new Map<string, number>();
  for (const f of files) {
    if (f.restorable) continue;
    const why = reasonText(f.reason ?? "");
    counts.set(why, (counts.get(why) ?? 0) + 1);
  }
  if (counts.size === 0) return [];
  return [`Not restorable: ${[...counts].map(([why, n]) => `${count(n)} ${why}`).join(", ")}.`];
}

export type RangeId = "1h" | "24h" | "7d";

export const RANGES: Record<RangeId, { label: string; ms: number; words: string }> = {
  "1h": { label: "Last hour", ms: 3600_000, words: "in the last hour" },
  "24h": { label: "Last 24 hours", ms: DAY_MS, words: "in the last 24 h" },
  "7d": { label: "Last 7 days", ms: 7 * DAY_MS, words: "in the last 7 days" },
};

/** The kinds the filter offers, with their row words. */
export const FILTER_KINDS: { kind: ActionKind; label: string }[] = (Object.keys(KINDS) as ActionKind[]).map((k) => ({
  kind: k,
  label: KINDS[k].short,
}));

/** The filter the user set (P1-FR-43). The time range slides: it is measured from each request. */
export interface ViewFilter {
  path?: string;
  kinds?: ActionKind[];
  range?: RangeId;
}

export function toTimelineFilter(f: ViewFilter, now: number): TimelineFilter | undefined {
  const out: TimelineFilter = {};
  if (f.path !== undefined && f.path !== "") out.path = f.path;
  if (f.kinds !== undefined && f.kinds.length > 0) out.kinds = f.kinds;
  if (f.range !== undefined) out.since_ms = now - RANGES[f.range].ms;
  return Object.keys(out).length > 0 ? out : undefined;
}

/** EXPERIENCE "Filter matches nothing": `No actions match "src/**" in the last 24 h.` */
export function emptyFilterMessage(f: ViewFilter): string {
  const what: string[] = [];
  if (f.path !== undefined && f.path !== "") what.push(`"${f.path}"`);
  if (f.kinds !== undefined && f.kinds.length > 0) what.push(f.kinds.map((k) => kindWords(k).short).join(" or "));
  const when = f.range === undefined ? "" : ` ${RANGES[f.range].words}`;
  return what.length > 0 ? `No actions match ${what.join(", ")}${when}.` : `No actions${when}.`;
}

/** Actions per timeline.list page (P1-FR-47). */
export const PAGE_SIZE = 200;

export type Request = <R>(method: string, params: unknown, timeoutMs?: number) => Promise<R>;

/** Newest first: started_seq, then id, as timeline.list orders them. */
const newestFirst = (x: TimelineAction, y: TimelineAction) => y.started_seq - x.started_seq || y.action_id - x.action_id;

/**
 * The loaded actions of one workspace. It holds the pages loaded so far and
 * asks for one page of PAGE_SIZE at a time, so the tree never holds more
 * than the user asked to see. A page covers the started_seq range
 * [next_before_seq, before_seq) whole (the daemon never splits ties), so a
 * page asked again replaces what was loaded in its range: new actions
 * appear, filled summaries update, and removed actions (a purge) go.
 * Requests run one at a time.
 */
export class TimelinePager {
  error: string | undefined;
  /** The gaps of the loaded time range, newest start first (T1.7.11). */
  gaps: readonly ReportGap[] = [];
  /** Older gaps than these exist in that range. */
  moreGaps = false;
  private list: TimelineAction[] = [];
  /** The before_seq of the next older page; undefined once everything is loaded. */
  private next: number | undefined;
  private isLoaded = false;
  private queue: Promise<unknown> = Promise.resolve();

  constructor(
    private readonly request: Request,
    readonly workspaceId: string,
    private readonly filter: () => TimelineFilter | undefined,
  ) {}

  get loaded(): boolean {
    return this.isLoaded;
  }

  get actions(): readonly TimelineAction[] {
    return this.list;
  }

  get hasMore(): boolean {
    return this.next !== undefined;
  }

  /** Some loaded action has no protection summary yet. */
  get missingSummaries(): boolean {
    return this.list.some((a) => a.restorable === undefined && a.files > 0);
  }

  /** Asks for the newest page again (the first load included). */
  refresh(): Promise<void> {
    return this.run(async () => {
      const page = await this.fetch(undefined);
      const low = page.next_before_seq;
      const newest = this.list[0]?.started_seq;
      if (low !== undefined && (newest === undefined || low > newest)) {
        // The page does not reach the newest action loaded (more than a
        // page arrived since), so the actions between them were never
        // fetched: start again from this page, and Load older actions
        // continues below it.
        this.list = [...page.actions];
        this.next = low;
      } else {
        // The page overlaps what is loaded, or holds the whole history:
        // together they cover everything from the cursor up.
        this.merge(page, undefined);
        if (low === undefined) this.next = undefined;
      }
      await this.fetchGaps();
      this.isLoaded = true;
    });
  }

  /** Loads the next older page. */
  loadMore(): Promise<void> {
    return this.run(async () => {
      const before = this.next;
      if (before === undefined) return;
      const page = await this.fetch(before);
      this.merge(page, before);
      this.next = page.next_before_seq;
      await this.fetchGaps();
    });
  }

  /**
   * Asks again for the page that starts at the newest loaded action without
   * a summary: the daemon fills the summaries of a page it was asked for in
   * the background (phase 1 section 5.7.9).
   */
  fillSummaries(): Promise<void> {
    return this.run(async () => {
      const missing = this.list.find((a) => a.restorable === undefined && a.files > 0);
      if (missing === undefined) return;
      const before = missing.started_seq + 1;
      this.merge(await this.fetch(before), before);
    });
  }

  private run(task: () => Promise<void>): Promise<void> {
    const next = this.queue.then(task, task);
    this.queue = next.catch(() => undefined);
    return next;
  }

  private async fetch(before: number | undefined): Promise<TimelineListResult> {
    const params: TimelineListParams = { workspace_id: this.workspaceId, limit: PAGE_SIZE };
    if (before !== undefined) params.before_seq = before;
    const filter = this.filter();
    if (filter !== undefined) params.filter = filter;
    try {
      const page = await this.request<TimelineListResult>(Method.TimelineList, params);
      this.error = undefined;
      return page;
    } catch (err) {
      this.error = err instanceof Error ? err.message : String(err);
      throw err;
    }
  }

  /**
   * Asks for the gaps of the time the loaded actions cover: since the
   * oldest one while older pages exist, else since the filter's range.
   * A failure keeps the gaps had before (none on the first load): the
   * actions loaded, and the next refresh asks again.
   */
  private async fetchGaps(): Promise<void> {
    const oldest = this.list.reduce((min, a) => Math.min(min, a.started_at_ms), Infinity);
    const since = this.next !== undefined && oldest !== Infinity ? oldest : (this.filter()?.since_ms ?? 0);
    const params: TimelineGapsParams = { workspace_id: this.workspaceId, since_ms: since, limit: TIMELINE_MAX_GAPS };
    try {
      const res = await this.request<TimelineGapsResult>(Method.TimelineGaps, params);
      this.gaps = res.gaps;
      this.moreGaps = res.more;
    } catch {
      // Not the Timeline's error: see above.
    }
  }

  private merge(page: TimelineListResult, before: number | undefined): void {
    const low = page.next_before_seq ?? -Infinity;
    const high = before ?? Infinity;
    const kept = this.list.filter((a) => a.started_seq < low || a.started_seq >= high);
    this.list = [...kept, ...page.actions].sort(newestFirst);
  }
}
