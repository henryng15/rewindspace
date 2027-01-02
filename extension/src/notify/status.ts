// The Degraded and Unprotected notifications (T1.7.6): the copy and buttons
// of docs/design/EXPERIENCE.md, notification patterns and status reasons,
// each cause at most once per window session. Free of `vscode`.

import * as path from "node:path";

import type { DaemonState } from "../daemon/client";
import type { StatusCause, StatusReason, WorkspaceStatusResult } from "../protocol";
import { formatBytes } from "../purge";
import { causeState } from "../status/text";

/** What a button of a status notification asks for. */
export type StatusButton = "report" | "openStorage" | "restart" | "showLogs";

/** The section of the Protection Report a button opens (EXPERIENCE: Why and How to fix). */
export type ReportSection = "status" | "coverage" | "storage";

export interface StatusNote {
  /** The cause id, or `service_stopped` for the extension's own cause. */
  cause: string;
  severity: "warning" | "error";
  message: string;
  buttons: { label: string; button: StatusButton }[];
  /** Where a `report` button opens the Protection Report. */
  section: ReportSection;
}

const count = (n: number) => n.toLocaleString("en-US");

type Button = StatusNote["buttons"][number];
const WHY: Button = { label: "Why", button: "report" };
const HOW_TO_FIX: Button = { label: "How to fix", button: "report" };
const SHOW: Button = { label: "Show", button: "report" };
const LEARN_MORE: Button = { label: "Learn more", button: "report" };
const OPEN_STORAGE: Button = { label: "Open Storage", button: "openStorage" };

const warning = (cause: string, message: string, button: Button, section: ReportSection): StatusNote => ({
  cause,
  severity: "warning",
  message,
  buttons: [button],
  section,
});
const error = (cause: string, message: string, button: Button, section: ReportSection): StatusNote => ({
  ...warning(cause, message, button, section),
  severity: "error",
});

/**
 * The notification of the cause r of status s of the folder at root, or
 * undefined when EXPERIENCE gives none. A Degraded cause is a warning, an
 * Unprotected one an error. The report section follows EXPERIENCE (Why and
 * How to fix): Coverage for unwatched folders and folders on an unsupported
 * filesystem, which its Coverage table counts; Storage for the quota and the
 * disk; Status for every other cause.
 */
export function causeNote(r: StatusReason, s: WorkspaceStatusResult, root: string, of?: string): StatusNote | undefined {
  const n = r.count ?? 0;
  const one = n === 1;
  const c = r.cause;
  // In a multi-root window the folders that have the cause are named (T1.7.6 review nit 2).
  const where = of === undefined ? "" : ` of ${of}`;
  switch (c) {
    case "unwatched_dirs":
      return warning(
        c,
        one
          ? `Rewindspace cannot watch 1 folder${where} (inotify limit). It is checked every 30 s instead.`
          : `Rewindspace cannot watch ${count(n)} folders${where} (inotify limit). They are checked every 30 s instead.`,
        HOW_TO_FIX,
        "coverage",
      );
    case "backpressure":
      return warning(
        c,
        one
          ? `Rewindspace may have missed changes in 1 folder${where}. It is checked by scan until a full scan of it succeeds.`
          : `Rewindspace may have missed changes in ${count(n)} folders${where}. They are checked by scan until a full scan of each succeeds.`,
        WHY,
        "status",
      );
    case "capture_slow":
      return warning(c, "Capture is running behind. The newest changes may not be saved yet.", WHY, "status");
    case "quota_near":
      return warning(
        c,
        `Rewindspace history is near its quota: ${formatBytes(s.store_bytes)} of ${formatBytes(s.quota_bytes)}.`,
        OPEN_STORAGE,
        "storage",
      );
    case "scrub_corrupt":
      return warning(
        c,
        one
          ? "Rewindspace found 1 stored copy that failed verification. It cannot be restored."
          : `Rewindspace found ${count(n)} stored copies that failed verification. They cannot be restored.`,
        SHOW,
        "status",
      );
    case "memory_ceiling":
      // The ceiling is fixed in Phase 1 (P1-FR-73), as in the status reason.
      return warning(c, "Rewindspace reached its memory limit (256 MiB). Initial capture is paused.", WHY, "status");
    case "unsupported_subtree":
      return warning(
        c,
        one
          ? "Rewindspace cannot protect 1 folder in this workspace because it is on a filesystem it does not support. Move it, or exclude it to accept that it is not protected."
          : `Rewindspace cannot protect ${count(n)} folders in this workspace because they are on a filesystem it does not support. Move them, or exclude them to accept that they are not protected.`,
        WHY,
        "coverage",
      );
    case "quota_reached": {
      const q = formatBytes(s.quota_bytes);
      let message: string;
      if (n === 0) message = `Rewindspace history is over its ${q} quota. New changes are not captured.`;
      else if (one) message = `Rewindspace history reached its ${q} quota. New changes to the largest file are not captured.`;
      else message = `Rewindspace history reached its ${q} quota. New changes to the ${count(n)} largest files are not captured.`;
      return error(c, message, OPEN_STORAGE, "storage");
    }
    case "folder_access_denied":
      return error(
        c,
        `Rewindspace is not capturing changes in ${root}: macOS does not let it read this folder. Allow access in System Settings, Privacy & Security.`,
        WHY,
        "status",
      );
    case "store_permissions":
      return error(
        c,
        "Rewindspace is not capturing changes: a folder or file in its history store is open to other users or cannot be checked (wider than 0700 for folders or 0600 for files, owned by another user, a symbolic link, or a folder it cannot read). Nothing in it was changed.",
        WHY,
        "status",
      );
    case "store_disk_full":
      return error(
        c,
        "Rewindspace stopped capturing new changes: the disk holding its history is full. Existing history is kept.",
        OPEN_STORAGE,
        "storage",
      );
    case "store_damaged":
      return error(
        c,
        "Rewindspace is not capturing changes: its history store is damaged (store.toml is missing or not valid). Nothing in it was changed.",
        WHY,
        "status",
      );
    case "unsupported_fs":
      // The daemon does not send the class, so the copy of EXPERIENCE
      // unsupported filesystems cannot be picked (as for the status reason).
      return error(
        c,
        `Rewindspace cannot protect ${root}: this folder is on a filesystem Rewindspace does not support.`,
        LEARN_MORE,
        "status",
      );
    case "retention_shortened":
      return warning(
        c,
        `Rewindspace shortened history to ${one ? "1 day" : `${count(n)} days`} to stay under its ${formatBytes(s.quota_bytes)} quota.`,
        OPEN_STORAGE,
        "storage",
      );
    case "key_file":
      return warning(
        c,
        "Rewindspace stores its encryption key in a 0600 file because no OS keychain was found.",
        WHY,
        "status",
      );
    case "git_objects_unprotected":
      return warning(
        c,
        "Rewindspace cannot protect this repository's Git objects because it cannot hard-link them into its history store (for example, the store is on another filesystem). Your files and Git refs are still protected wherever the rest of the workspace is.",
        WHY,
        "status",
      );
    default:
      // store_deleted, unregistered, disabled, user_excluded and
      // workspace_unreadable have no notification here (EXPERIENCE; workspace_unreadable is told
      // when a registration is refused, T1.7.1).
      return undefined;
  }
}

/** The service stopped while the window used it (EXPERIENCE: Service not reachable or stopped). */
export const SERVICE_STOPPED: StatusNote = {
  cause: "service_stopped",
  severity: "error",
  message: "Rewindspace is not capturing changes: the background service stopped.",
  buttons: [
    { label: "Restart", button: "restart" },
    { label: "Show logs", button: "showLogs" },
  ],
  section: "status",
};

export interface StatusNotifyDeps {
  /** Shows a warning or an error with the button labels; resolves the label pressed. */
  show(severity: "warning" | "error", message: string, labels: string[]): Promise<string | undefined>;
  act(button: StatusButton, note: StatusNote): void;
  /** The notifications shown once and remembered across window sessions, by key (globalState). */
  memory: { has(key: string): boolean; add(key: string): void };
}

/** What the buttons do. */
export interface StatusActDeps {
  report(section: ReportSection): void;
  openStorage(): void;
  restart(): void;
  showLogs(): void;
}

/** Acts on a button of the notification note. */
export function statusAct(button: StatusButton, note: StatusNote, d: StatusActDeps): void {
  switch (button) {
    case "report":
      d.report(note.section);
      return;
    case "openStorage":
      d.openStorage();
      return;
    case "restart":
      d.restart();
      return;
    case "showLogs":
      d.showLogs();
      return;
  }
}

/** The severity of the causes that set each state. */
const SEVERITY: Partial<Record<WorkspaceStatusResult["state"], StatusNote["severity"]>> = {
  degraded: "warning",
  unprotected: "error",
};

/**
 * The causes that do not change the state but have a notification, shown
 * once per folder and remembered across window sessions (orchestrator
 * decision of 2026-12-27: EXPERIENCE says `once` for them, not once per
 * session); retention_shortened once for each new number of days.
 */
const REMEMBERED = new Set<string>(["key_file", "git_objects_unprotected", "retention_shortened"]);

/** The causes counted per folder whose multi-root note adds up every folder that has it, and names them. */
const GROUPED = new Set<string>(["unwatched_dirs", "backpressure"]);

type Folder = { name?: string; path: string; status?: WorkspaceStatusResult | undefined };

/** `a`, `a and b`, `a, b and c`. */
function names(list: string[]): string {
  return list.length <= 1 ? (list[0] ?? "") : `${list.slice(0, -1).join(", ")} and ${list.at(-1) ?? ""}`;
}

/** The note of cause for every Degraded folder of folders that has it, with their counts added up. */
function groupedNote(cause: StatusCause, folders: readonly Folder[], s: WorkspaceStatusResult, root: string): StatusNote {
  let total = 0;
  const named: string[] = [];
  for (const g of folders) {
    const r = g.status?.state === "degraded" ? g.status.reasons.find((x) => x.cause === cause) : undefined;
    if (r === undefined) continue;
    total += r.count ?? 0;
    named.push(g.name ?? path.basename(g.path));
  }
  return causeNote({ cause, count: total }, s, root, names(named)) as StatusNote;
}

/** An Unprotected folder with no cause id: capture stopped, root gone, a failed store write (decision of 2026-12-27). */
function noCauseNote(name: string): StatusNote {
  return error("no_cause", `Rewindspace: New changes are not captured in ${name}.`, WHY, "status");
}

/**
 * Shows the notification of each Degraded or Unprotected cause at most once
 * per window session (EXPERIENCE), across the folders of the window: only
 * the causes that set the folder's current state, so a Degraded cause of an
 * Unprotected or Paused folder waits until the folder is Degraded. An
 * Unprotected folder with no cause id is told once per session per folder;
 * the causes of REMEMBERED once per folder, in any state, for good.
 */
export class StatusNotifier {
  /** The keys shown in this window session. */
  private readonly shown = new Set<string>();
  private state: DaemonState | undefined;

  constructor(private readonly deps: StatusNotifyDeps) {}

  /** The folders of the window with their current status (undefined while not known). */
  update(folders: readonly Folder[]): void {
    for (const f of folders) {
      const s = f.status;
      if (s === undefined) continue;
      const severity = SEVERITY[s.state];
      for (const r of s.reasons) {
        const note = causeNote(r, s, f.path);
        if (note === undefined) continue;
        if (REMEMBERED.has(r.cause)) {
          const key = r.cause === "retention_shortened" ? `${f.path}\0${r.cause}\0${String(r.count ?? 0)}` : `${f.path}\0${r.cause}`;
          if (this.deps.memory.has(key)) continue;
          this.deps.memory.add(key);
          this.show(note);
        } else if (note.severity !== severity) {
          continue;
        } else if (r.cause === "unsupported_fs") {
          // Its copy names the folder: once per folder.
          this.once(`${r.cause}\0${f.path}`, note);
        } else if (folders.length > 1 && GROUPED.has(r.cause)) {
          if (!this.shown.has(r.cause)) this.once(r.cause, groupedNote(r.cause, folders, s, f.path));
        } else {
          this.once(note.cause, note);
        }
      }
      if (s.state === "unprotected" && !s.reasons.some((r) => causeState(r.cause) === "unprotected")) {
        this.once(`no_cause\0${f.path}`, noCauseNote(f.name ?? f.path));
      }
    }
  }

  /**
   * The connection state: the service stopping while connected is the
   * Unprotected cause of the extension. A start that fails is not: the
   * client reports it with its exit code.
   */
  connection(state: DaemonState): void {
    const was = this.state;
    this.state = state;
    if (was === "connected" && state === "not running") this.once(SERVICE_STOPPED.cause, SERVICE_STOPPED);
  }

  /** Shows note unless key was shown in this window session. */
  private once(key: string, note: StatusNote): void {
    if (this.shown.has(key)) return;
    this.shown.add(key);
    this.show(note);
  }

  private show(note: StatusNote): void {
    void this.deps
      .show(
        note.severity,
        note.message,
        note.buttons.map((b) => b.label),
      )
      .then((label) => {
        const pressed = note.buttons.find((b) => b.label === label);
        if (pressed !== undefined) this.deps.act(pressed.button, note);
      });
  }
}
