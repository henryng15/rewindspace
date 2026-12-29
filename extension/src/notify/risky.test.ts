import { describe, expect, it, vi } from "vitest";

import type { ActionRiskyParams } from "../protocol";
import { mkdirSync, mkdtempSync, realpathSync, rmSync, symlinkSync } from "node:fs";
import { tmpdir } from "node:os";
import * as path from "node:path";

import {
  RATE_WINDOW_MS,
  RiskyNotifier,
  SEEN_MAX,
  badgeTooltip,
  resolveFolders,
  riskyAct,
  riskyText,
  type RiskyDeps,
} from "./risky";

// 38.2 MiB, the size of the EXPERIENCE examples.
const BYTES = 40_055_603;

// Its started_seq is its action_id unless given: each action has its own.
function note(over: Partial<ActionRiskyParams> = {}): ActionRiskyParams {
  return {
    workspace_id: "ws1",
    root: "/home/dev/app",
    action_id: 17,
    kind: "terminal_command",
    label: "rm -rf dist/ data/",
    started_at_ms: 1766677200000,
    started_seq: over.started_seq ?? over.action_id ?? 17,
    update: false,
    change: "deleted",
    files: 214,
    bytes: BYTES,
    restorable: 198,
    not_restorable: { missed_version: 16 },
    paused: false,
    ...over,
  };
}

// A note of an action taken while paused, which has no action_id.
function pausedNote(over: Partial<ActionRiskyParams> = {}): ActionRiskyParams {
  const p = note({ paused: true, started_seq: 0, ...over });
  delete p.action_id;
  return p;
}

const labels = (p: ActionRiskyParams) => riskyText(p).buttons.map((b) => b.label);

describe("riskyText", () => {
  // The rows of docs/design/EXPERIENCE.md, notification patterns.
  it("matches the risky action rows of EXPERIENCE", () => {
    expect(riskyText(note()).message).toBe(
      "Terminal command deleted 214 files (38.2 MiB). 198 can be restored, 16 were never captured.",
    );
    expect(labels(note())).toEqual(["Restore 198 files", "Show"]);

    const all = note({ restorable: 214 });
    expect(riskyText(all).message).toBe("Terminal command deleted 214 files (38.2 MiB). All 214 can be restored.");
    expect(labels(all)).toEqual(["Restore 214 files", "Show"]);

    const none = note({ restorable: 0, not_restorable: { missed_version: 214 } });
    expect(riskyText(none).message).toBe("Terminal command deleted 214 files (38.2 MiB). None of them were captured.");
    expect(labels(none)).toEqual(["Show", "Why"]);
  });

  it("matches the paused rows of EXPERIENCE", () => {
    const paused = pausedNote({ restorable: 150 });
    expect(riskyText(paused).message).toBe(
      "Terminal command deleted 214 files (38.2 MiB) while protection was paused. 150 have a copy from before the pause; changes made after the pause were not saved.",
    );
    expect(riskyText(paused).buttons).toEqual([
      { label: "Resume and review 150 files", button: "resumeAndReview" },
      { label: "Show", button: "show" },
    ]);

    const none = pausedNote({ restorable: 0 });
    expect(riskyText(none).message).toBe(
      "Terminal command deleted 214 files (38.2 MiB) while protection was paused. None of them have a copy from before the pause.",
    );
    expect(riskyText(none).buttons).toEqual([
      { label: "Resume", button: "resume" },
      { label: "Show", button: "show" },
    ]);
  });

  it("names the buttons of the other rows", () => {
    expect(riskyText(note()).buttons).toEqual([
      { label: "Restore 198 files", button: "restore" },
      { label: "Show", button: "show" },
    ]);
    expect(riskyText(note({ restorable: 0 })).buttons).toEqual([
      { label: "Show", button: "show" },
      { label: "Why", button: "why" },
    ]);
  });

  it("says changed for an action risky by its size, and names each kind", () => {
    const changed = note({ kind: "git_op", label: "checkout: moving from main to fix", change: "changed", files: 3, bytes: 125829120, restorable: 3 });
    expect(riskyText(changed).message).toBe("Git operation changed 3 files (120.0 MiB). All 3 can be restored.");
    expect(riskyText(note({ kind: "external_burst", restorable: 214 })).message).toMatch(/^External changes deleted 214 files/);
    expect(riskyText(note({ kind: "editor_session", restorable: 214 })).message).toMatch(/^Editor saves deleted 214 files/);
  });

  it("writes one file and large numbers as EXPERIENCE does", () => {
    expect(riskyText(note({ files: 1, restorable: 1, bytes: 512 })).message).toBe(
      "Terminal command deleted 1 file (512 bytes). It can be restored.",
    );
    expect(riskyText(note({ files: 1, restorable: 0, bytes: 512, not_restorable: { missed_version: 1 } })).message).toBe(
      "Terminal command deleted 1 file (512 bytes). It was never captured.",
    );
    expect(riskyText(note({ files: 1204, restorable: 1203, not_restorable: { missed_version: 1 } })).message).toBe(
      "Terminal command deleted 1,204 files (38.2 MiB). 1,203 can be restored, 1 was never captured.",
    );
    expect(riskyText(note({ paused: true, restorable: 1 })).message).toContain(
      "1 has a copy from before the pause; changes made after the pause were not saved.",
    );
    expect(labels(note({ restorable: 1 }))).toEqual(["Restore 1 file", "Show"]);
  });
});

// T1.7.14: each reason a file cannot be restored is counted on its own.
describe("riskyText reasons", () => {
  const head = "Terminal command deleted 214 files (38.2 MiB).";
  const message = (restorable: number, not_restorable: Record<string, number>, files = 214) =>
    riskyText(note({ files, restorable, not_restorable })).message;

  it("says each group on its own after the restorable count", () => {
    expect(message(198, { missed_version: 11, changed_by_other_action: 3, corrupt: 1, history_expired: 1 })).toBe(
      `${head} 198 can be restored, 11 were never captured, 3 were changed by another action since, 2 cannot be restored. Show tells why.`,
    );
    expect(message(213, { changed_by_other_action: 1 })).toBe(
      `${head} 213 can be restored, 1 was changed by another action since.`,
    );
    expect(message(211, { corrupt: 3 })).toBe(`${head} 211 can be restored, 3 cannot be restored. Show tells why.`);
  });

  it("says why none can be restored", () => {
    expect(message(0, { changed_by_other_action: 214 })).toBe(`${head} All 214 were changed by another action since.`);
    expect(message(0, { absence_unknown: 214 })).toBe(`${head} None of them can be restored. Show tells why.`);
    expect(message(0, { missed_version: 200, changed_by_other_action: 10, corrupt: 4 })).toBe(
      `${head} None of them can be restored: 200 were never captured, 10 were changed by another action since, 4 cannot be restored. Show tells why.`,
    );
    const one = (why: string) => riskyText(note({ files: 1, bytes: 512, restorable: 0, not_restorable: { [why]: 1 } })).message;
    expect(one("changed_by_other_action")).toBe(
      "Terminal command deleted 1 file (512 bytes). It was changed by another action since.",
    );
    expect(one("corrupt")).toBe("Terminal command deleted 1 file (512 bytes). It cannot be restored. Show tells why.");
  });

  // The daemon sends restorable 0 and no reasons when its count failed.
  it("claims no reason it was not given", () => {
    const p = note({ restorable: 0 });
    delete p.not_restorable;
    expect(riskyText(p).message).toBe(`${head} None of them can be restored. Show tells why.`);
  });
});

// Review of PR 184: Why opens Coverage, which explains only missed files.
describe("riskyText Why button", () => {
  const none = (not_restorable: Record<string, number>) => labels(note({ restorable: 0, not_restorable }));

  it("is offered with none restorable only when some files were never captured", () => {
    expect(none({ changed_by_other_action: 214 })).toEqual(["Show"]);
    expect(none({ history_expired: 214 })).toEqual(["Show"]);
    expect(none({ changed_by_other_action: 200, corrupt: 14 })).toEqual(["Show"]);
    expect(none({ missed_version: 1, changed_by_other_action: 213 })).toEqual(["Show", "Why"]);
  });
});

describe("badgeTooltip", () => {
  it("counts the risky actions not reviewed", () => {
    expect(badgeTooltip(2)).toBe("2 risky actions not reviewed");
    expect(badgeTooltip(1)).toBe("1 risky action not reviewed");
  });
});

function notifier(folders = ["/home/dev/app"]) {
  let now = 1_000_000;
  const shown: string[] = [];
  let pressed: string | undefined;
  let hold = false;
  let pick: (label: string | undefined) => void = () => undefined;
  const badge = vi.fn();
  const act = vi.fn();
  const d: RiskyDeps = {
    now: () => now,
    show: (message: string) => {
      shown.push(message);
      if (hold) return new Promise((resolve) => (pick = resolve));
      return Promise.resolve(pressed);
    },
    badge,
    act,
    folders: () => folders,
  };
  return {
    n: new RiskyNotifier(d),
    d: { badge, act },
    shown,
    advance: (ms: number) => (now += ms),
    press: (label: string | undefined) => (pressed = label),
    // The next notification waits for pick to be pressed.
    hold: () => (hold = true),
    pick: (label: string | undefined) => {
      pick(label);
    },
  };
}

describe("RiskyNotifier", () => {
  // The test of P1-FR-46.
  it("shows 3 of 5 risky actions within 60 s, counts 2 on the badge, and notifies again 61 s after the first", () => {
    const { n, d, shown, advance } = notifier();
    for (let i = 0; i < 5; i++) {
      n.notify(note({ action_id: 100 + i }));
      advance(10_000);
    }
    expect(shown).toHaveLength(3);
    expect(n.badge).toBe(2);
    expect(d.badge).toHaveBeenLastCalledWith(2);

    advance(61_000 - 50_000); // 61 s after the first
    n.notify(note({ action_id: 200 }));
    expect(shown).toHaveLength(4);
    expect(n.badge).toBe(2);

    n.timelineOpened();
    expect(n.badge).toBe(0);
    expect(d.badge).toHaveBeenLastCalledWith(0);
  });

  it("uses a sliding window over the notifications shown", () => {
    const { n, shown, advance } = notifier();
    n.notify(note({ action_id: 1 }));
    advance(30_000);
    n.notify(note({ action_id: 2 }));
    n.notify(note({ action_id: 3 }));
    advance(RATE_WINDOW_MS - 30_000 - 1); // the first is still in the window
    n.notify(note({ action_id: 4 }));
    expect(shown).toHaveLength(3);
    advance(1);
    n.notify(note({ action_id: 5 }));
    expect(shown).toHaveLength(4);
  });

  it("limits each workspace on its own", () => {
    const { n, shown } = notifier();
    for (let i = 0; i < 3; i++) n.notify(note({ action_id: 1 + i, workspace_id: "a" }));
    for (let i = 0; i < 3; i++) n.notify(note({ action_id: 10 + i, workspace_id: "b" }));
    expect(shown).toHaveLength(6);
    expect(n.badge).toBe(0);
  });

  it("notifies an action at most once", () => {
    const { n, shown } = notifier();
    n.notify(note({ action_id: 7 }));
    n.notify(note({ action_id: 7 }));
    const paused = pausedNote();
    n.notify(paused);
    n.notify({ ...paused });
    expect(shown).toHaveLength(2);
    expect(n.badge).toBe(0);
  });

  it("passes the button pressed on", async () => {
    const { n, d, press } = notifier();
    press("Restore 198 files");
    const p = note();
    n.notify(p);
    await vi.waitFor(() => {
      expect(d.act).toHaveBeenCalledWith("restore", p);
    });
    press(undefined);
    n.notify(note({ action_id: 18 }));
    await Promise.resolve();
    expect(d.act).toHaveBeenCalledTimes(1);
  });

  it("shows a note only in a window whose folders hold its root", () => {
    const { n, shown } = notifier(["/home/dev/app", "/srv/x/"]);
    n.notify(note({ action_id: 1, root: "/home/dev/app" }));
    n.notify(note({ action_id: 2, root: "/home/dev/app/pkg" }));
    n.notify(note({ action_id: 3, root: "/srv/x" }));
    n.notify(note({ action_id: 4, root: "/home/dev/apple" }));
    n.notify(note({ action_id: 5, root: "/home/dev" }));
    n.notify(note({ action_id: 6, root: "/other" }));
    expect(shown).toHaveLength(3);
    expect(n.badge).toBe(0);
    const none = notifier([]);
    none.n.notify(note());
    expect(none.shown).toHaveLength(0);
  });

  it("takes an update in place of its note without showing it again", async () => {
    const { n, d, shown, hold, pick } = notifier();
    hold();
    const open = note({ started_seq: 40 });
    delete open.action_id;
    n.notify(open);
    const update = note({ action_id: 9, started_seq: 40, update: true, files: 230 });
    n.notify(update);
    expect(shown).toHaveLength(1);
    pick("Show");
    await vi.waitFor(() => {
      expect(d.act).toHaveBeenCalledWith("show", update);
    });
  });

  it("shows an update whose first note it did not get", () => {
    const { n, shown } = notifier();
    n.notify(note({ action_id: 9, started_seq: 40, update: true }));
    expect(shown).toHaveLength(1);
  });

  it(`forgets the oldest action past ${String(SEEN_MAX)}`, () => {
    const { n, shown, advance } = notifier();
    for (let i = 1; i <= SEEN_MAX + 1; i++) {
      n.notify(note({ action_id: i }));
      advance(RATE_WINDOW_MS);
    }
    expect(shown).toHaveLength(SEEN_MAX + 1);
    n.notify(note({ action_id: SEEN_MAX + 1 }));
    expect(shown).toHaveLength(SEEN_MAX + 1);
    n.notify(note({ action_id: 1 }));
    expect(shown).toHaveLength(SEEN_MAX + 2);
  });
});

describe("riskyAct", () => {
  const deps = () => ({ resume: vi.fn(), show: vi.fn(), report: vi.fn(), restore: vi.fn(), review: vi.fn() });

  it("resumes for Resume, and resumes then reviews for Resume and review (T1.7.4)", () => {
    const d = deps();
    const n = pausedNote();
    riskyAct("resume", n, d);
    riskyAct("resumeAndReview", n, d);
    expect(d.resume.mock.calls).toEqual([["ws1"]]);
    expect(d.review.mock.calls).toEqual([[n]]);
    expect(d.restore).not.toHaveBeenCalled();
  });

  it("shows the action in the Timeline for show (T1.7.2)", () => {
    const d = deps();
    const n = note();
    riskyAct("show", n, d);
    expect(d.show.mock.calls).toEqual([[n]]);
    expect(d.report).not.toHaveBeenCalled();
    expect(d.restore).not.toHaveBeenCalled();
  });

  it("opens the Protection Report at Coverage for Why, which explains never-captured files (T1.7.6)", () => {
    const d = deps();
    riskyAct("why", note({ restorable: 0 }), d);
    expect(d.report).toHaveBeenCalledWith("coverage");
    expect(d.show).not.toHaveBeenCalled();
  });

  it("opens the restore preview for Restore (T1.7.4)", () => {
    const d = deps();
    const n = note();
    riskyAct("restore", n, d);
    expect(d.restore.mock.calls).toEqual([[n]]);
    expect(d.resume).not.toHaveBeenCalled();
    expect(d.show).not.toHaveBeenCalled();
    expect(d.report).not.toHaveBeenCalled();
  });
});

describe("resolveFolders", () => {
  it("matches the real path of a folder opened through a symlink", () => {
    const tmp = mkdtempSync(path.join(tmpdir(), "rws-risky-"));
    try {
      const real = path.join(tmp, "data", "app");
      mkdirSync(real, { recursive: true });
      symlinkSync(path.join(tmp, "data"), path.join(tmp, "code"));
      const opened = path.join(tmp, "code", "app");
      const folders = resolveFolders([opened, path.join(tmp, "missing")], (p) => realpathSync.native(p));
      expect(folders).toContain(opened);
      expect(folders).toContain(realpathSync.native(real));
      expect(folders).toContain(path.join(tmp, "missing"));
      const { n, shown } = notifier(folders);
      n.notify(note({ root: realpathSync.native(real) }));
      expect(shown).toHaveLength(1);
    } finally {
      rmSync(tmp, { recursive: true, force: true });
    }
  });
});
