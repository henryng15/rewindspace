// The risky-action notification (P1-FR-46, P1-FR-93): its text and buttons
// from docs/design/EXPERIENCE.md, the rate limit and the Timeline badge.
// Free of `vscode`; the extension passes callbacks for the UI.

import type { ActionRiskyParams } from "../protocol";
import { formatBytes } from "../purge";
import type { ReportSection } from "./status";

/** What a button of the notification asks for. */
export type RiskyButton = "restore" | "show" | "why" | "resume" | "resumeAndReview";

export interface RiskyText {
  message: string;
  buttons: { label: string; button: RiskyButton }[];
}

/** At most this many notifications per workspace in any RATE_WINDOW_MS. */
export const RATE_LIMIT = 3;
export const RATE_WINDOW_MS = 60_000;
/** The actions remembered as notified, oldest dropped first. */
export const SEEN_MAX = 1000;

export interface RiskyDeps {
  now(): number;
  /** Shows a warning with the button labels; resolves the label pressed. */
  show(message: string, labels: string[]): Promise<string | undefined>;
  /** The Timeline view badge: risky actions not notified and not reviewed. */
  badge(count: number): void;
  act(button: RiskyButton, note: ActionRiskyParams): void;
  /** The paths of the window's workspace folders. */
  folders(): string[];
}

/** What a button does. */
export interface RiskyActDeps {
  resume(workspaceId: string): void;
  /** Reveals the action in the Timeline view (T1.7.2). */
  show(note: ActionRiskyParams): void;
  /** Opens the Protection Report at section (T1.7.5, T1.7.6). */
  report(section: ReportSection): void;
  /** Opens the restore preview of the action's undo (T1.7.4). */
  restore(note: ActionRiskyParams): void;
  /** Resumes protection, then opens the restore preview once the reconcile scan ends (T1.7.4). */
  review(note: ActionRiskyParams): void;
}

/** Acts on a button of the notification of note. */
export function riskyAct(button: RiskyButton, note: ActionRiskyParams, d: RiskyActDeps): void {
  switch (button) {
    case "resume":
      d.resume(note.workspace_id);
      return;
    case "resumeAndReview":
      d.review(note);
      return;
    case "restore":
      // Every restore goes through the preview (EXPERIENCE).
      d.restore(note);
      return;
    case "show":
      // The expanded row lists each file with why it cannot be restored.
      d.show(note);
      return;
    case "why":
      // Offered when none can be restored and some were never captured:
      // Coverage explains what is not protected (EXPERIENCE: Why and How
      // to fix, T1.7.6).
      d.report("coverage");
      return;
  }
}

/**
 * The paths of the workspace folders folders to match a risky action's root
 * against: each folder as given and as realpath resolves it, since the
 * daemon sends the real path of the root (a folder opened through a symlink
 * names another path).
 */
export function resolveFolders(folders: string[], realpath: (p: string) => string): string[] {
  const out: string[] = [];
  for (const f of folders) {
    out.push(f);
    try {
      const real = realpath(f);
      if (real !== f) out.push(real);
    } catch {
      // A folder that cannot be resolved is matched as given.
    }
  }
  return out;
}

/** Whether a window with the workspace folders folders shows the risky actions of the workspace at root. */
function inWindow(root: string, folders: string[]): boolean {
  return folders.some((f) => {
    const dir = f.endsWith("/") ? f.slice(0, -1) : f;
    return root === dir || root.startsWith(`${dir}/`);
  });
}

/** Who did it, by action kind. */
const SUBJECTS: Record<string, string> = {
  terminal_command: "Terminal command",
  git_op: "Git operation",
  editor_session: "Editor saves",
  external_burst: "External changes",
  restore: "Restore",
};

const count = (n: number) => n.toLocaleString("en-US");
const files = (n: number) => `${count(n)} ${n === 1 ? "file" : "files"}`;

/** The notification text and buttons of an action.risky. */
export function riskyText(p: ActionRiskyParams): RiskyText {
  const subject = SUBJECTS[p.kind] ?? "An action";
  const head = `${subject} ${p.change} ${files(p.files)} (${formatBytes(p.bytes)})`;
  const r = p.restorable;
  if (p.paused) {
    if (r === 0) {
      return {
        message: `${head} while protection was paused. None of them have a copy from before the pause.`,
        buttons: [
          { label: "Resume", button: "resume" },
          { label: "Show", button: "show" },
        ],
      };
    }
    return {
      message: `${head} while protection was paused. ${count(r)} ${r === 1 ? "has" : "have"} a copy from before the pause; changes made after the pause were not saved.`,
      buttons: [
        { label: `Resume and review ${files(r)}`, button: "resumeAndReview" },
        { label: "Show", button: "show" },
      ],
    };
  }
  // The files undo would not restore, by why (T1.7.14). Every file not
  // named as missed or changed is "other", also when no reason came.
  const missed = p.not_restorable?.["missed_version"] ?? 0;
  const changed = p.not_restorable?.["changed_by_other_action"] ?? 0;
  const other = p.files - r - missed - changed;
  const were = (n: number) => (n === 1 ? "was" : "were");
  const reasons = [
    missed > 0 ? `${count(missed)} ${were(missed)} never captured` : "",
    changed > 0 ? `${count(changed)} ${were(changed)} changed by a later action` : "",
    other > 0 ? `${count(other)} cannot be restored` : "",
  ]
    .filter((s) => s !== "")
    .join(", ");
  const why = other > 0 ? " Show tells why." : "";
  if (r === 0) {
    const one = p.files === 1;
    let none: string;
    if (missed === p.files) none = one ? "It was never captured." : "None of them were captured.";
    else if (changed === p.files) {
      none = `${one ? "It was" : `All ${count(changed)} were`} changed by a later action.`;
    } else if (other === p.files) none = `${one ? "It cannot" : "None of them can"} be restored.${why}`;
    else none = `None of them can be restored: ${reasons}.${why}`;
    return {
      message: `${head}. ${none}`,
      // Why opens Coverage, which explains only files never captured.
      buttons: missed > 0
        ? [
            { label: "Show", button: "show" },
            { label: "Why", button: "why" },
          ]
        : [{ label: "Show", button: "show" }],
    };
  }
  let tail: string;
  if (r < p.files) {
    tail = `${count(r)} can be restored, ${reasons}.${why}`;
  } else {
    tail = p.files === 1 ? "It can be restored." : `All ${count(r)} can be restored.`;
  }
  return {
    message: `${head}. ${tail}`,
    buttons: [
      { label: `Restore ${files(r)}`, button: "restore" },
      { label: "Show", button: "show" },
    ],
  };
}

/** The badge tooltip: "2 risky actions not reviewed". */
export function badgeTooltip(n: number): string {
  return `${count(n)} risky ${n === 1 ? "action" : "actions"} not reviewed`;
}

/**
 * Shows each risky action once, at most RATE_LIMIT per workspace in any
 * RATE_WINDOW_MS (a sliding window over the notifications shown); the
 * others only raise the badge, which clears when the Timeline view opens.
 */
export class RiskyNotifier {
  private count = 0;
  private readonly shown = new Map<string, number[]>();
  /** The actions notified, oldest first, with their latest note: a button acts on it. */
  private readonly seen = new Map<string, ActionRiskyParams>();

  constructor(private readonly deps: RiskyDeps) {}

  get badge(): number {
    return this.count;
  }

  notify(p: ActionRiskyParams): void {
    if (!inWindow(p.root, this.deps.folders())) return;
    // started_seq names an action from its first note on, an update
    // included; one taken while paused has none, and its update repeats
    // its start, so its start and kind name it well enough.
    const key =
      p.started_seq > 0
        ? `${p.workspace_id}:${String(p.started_seq)}`
        : `${p.workspace_id}:p:${p.kind}@${String(p.started_at_ms)}`;
    if (this.seen.has(key)) {
      // An update is kept for the buttons, not shown again.
      if (p.update) this.seen.set(key, p);
      return;
    }
    this.seen.set(key, p);
    if (this.seen.size > SEEN_MAX) {
      const oldest = this.seen.keys().next();
      if (oldest.done !== true) this.seen.delete(oldest.value);
    }
    const now = this.deps.now();
    const times = (this.shown.get(p.workspace_id) ?? []).filter((t) => now - t < RATE_WINDOW_MS);
    if (times.length >= RATE_LIMIT) {
      this.shown.set(p.workspace_id, times);
      this.count++;
      this.deps.badge(this.count);
      return;
    }
    times.push(now);
    this.shown.set(p.workspace_id, times);
    const text = riskyText(p);
    void this.deps
      .show(
        text.message,
        text.buttons.map((b) => b.label),
      )
      .then((label) => {
        const pressed = text.buttons.find((b) => b.label === label);
        if (pressed !== undefined) this.deps.act(pressed.button, this.seen.get(key) ?? p);
      });
  }

  /** The Timeline view was opened: the badge clears. */
  timelineOpened(): void {
    this.count = 0;
    this.deps.badge(0);
  }
}
