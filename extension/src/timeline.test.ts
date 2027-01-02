import { describe, expect, it } from "vitest";

import { type ActionFile, Method, type TimelineAction, type TimelineListParams, type TimelineListResult } from "./protocol";
import {
  LEVEL_WORDS,
  PAGE_SIZE,
  TimelinePager,
  actionLevel,
  actionRow,
  emptyFilterMessage,
  fileRow,
  formatTime,
  fullTime,
  protectionSummary,
  reasonLines,
  reasonText,
  toTimelineFilter,
} from "./timeline";

// Local times, so the tests do not depend on the machine's time zone.
const now = new Date(2026, 11, 27, 18, 0, 0).getTime();
const at = (d: number, h: number, m: number, s = 0) => new Date(2026, 11, d, h, m, s).getTime();

const action: TimelineAction = {
  action_id: 7,
  kind: "terminal_command",
  label: "rm -rf dist/ data/",
  started_seq: 10,
  ended_seq: 12,
  started_at_ms: at(27, 15, 42, 7),
  ended_at_ms: at(27, 15, 42, 9),
  files: 214,
  created: 0,
  modified: 0,
  deleted: 214,
  bytes_changed: 40_055_603,
  paused: false,
  risky: true, while_not_running: false,
  restorable: 198,
};

const paused: TimelineAction = { ...action, action_id: 8, paused: true, restorable: 150 };

const checkpoint: TimelineAction = {
  action_id: 9,
  kind: "manual_checkpoint",
  label: "before refactor",
  started_seq: 20,
  started_at_ms: at(27, 15, 40, 0),
  files: 0,
  created: 0,
  modified: 0,
  deleted: 0,
  bytes_changed: 0,
  paused: false,
  risky: false, while_not_running: false,
  restorable: 0,
};

/** The action without its protection summary: the daemon has not counted it yet. */
function unknownSummary(a: TimelineAction): TimelineAction {
  const rest = { ...a };
  delete rest.restorable;
  return rest;
}

describe("levels in words (EXPERIENCE voice, DESIGN timeline row)", () => {
  it("names each level", () => {
    expect(LEVEL_WORDS).toEqual({ 0: "not copied", 1: "best-effort", 2: "checkpoint", 3: "verified copy" });
  });

  it("gives an action taken while paused L0, a checkpoint whose barrier held L2 and any other action L1", () => {
    expect(actionLevel(paused)).toBe(0);
    // Spec section 2: L2 only when the barrier returned barrier_ok = true (review S3).
    expect(actionLevel({ ...checkpoint, barrier_ok: true })).toBe(2);
    expect(actionLevel({ ...checkpoint, barrier_ok: false })).toBe(1);
    expect(actionLevel(checkpoint)).toBe(1);
    expect(actionLevel(action)).toBe(1);
    for (const kind of ["git_op", "editor_session", "external_burst", "restore"] as const) {
      expect(actionLevel({ ...action, kind, risky: false, while_not_running: false })).toBe(1);
    }
    // Paused wins over the kind.
    expect(actionLevel({ ...paused, kind: "git_op" })).toBe(0);
  });
});

describe("times (DESIGN typography)", () => {
  it("shows HH:MM today, the weekday within 7 days and the date when older", () => {
    expect(formatTime(at(27, 9, 5), now)).toBe("09:05");
    expect(formatTime(at(25, 15, 42), now)).toBe("Fri 15:42");
    expect(formatTime(at(21, 15, 42), now)).toBe("Mon 15:42");
    expect(formatTime(at(20, 15, 42), now)).toBe("20 Dec 15:42");
    expect(formatTime(new Date(2025, 0, 3, 8, 0).getTime(), now)).toBe("3 Jan 2025 08:00");
  });

  it("shows the full date with seconds in tooltips", () => {
    expect(fullTime(at(27, 15, 42, 7))).toBe("Sun 27 Dec 2026 15:42:07");
  });
});

describe("protection summary (P1-FR-41)", () => {
  it("counts the restorable files out of the action's files", () => {
    expect(protectionSummary(action)).toBe("198 of 214 restorable");
    expect(protectionSummary({ ...action, restorable: 214 })).toBe("all 214 restorable");
    expect(protectionSummary({ ...action, files: 1, deleted: 1, restorable: 1 })).toBe("restorable");
    expect(protectionSummary({ ...action, restorable: 0 })).toBe("0 of 214 restorable");
    expect(protectionSummary({ ...action, files: 1204, restorable: 1203 })).toBe("1,203 of 1,204 restorable");
  });

  it("never says restorable for an action taken while paused", () => {
    expect(protectionSummary(paused)).toBe("150 of 214 have a pre-pause copy");
    expect(protectionSummary({ ...paused, files: 1, restorable: 1 })).toBe("1 of 1 has a pre-pause copy");
    expect(protectionSummary(unknownSummary(paused))).toBe("pre-pause copies not known yet");
  });

  it("says when the daemon has not counted it yet", () => {
    expect(protectionSummary(unknownSummary(action))).toBe("restorable not known yet");
  });
});

describe("action rows (DESIGN timeline row)", () => {
  it("shows the time, kind and command, then counts, bytes, summary and level", () => {
    const row = actionRow(action, now);
    expect(row.label).toBe("15:42  Terminal  rm -rf dist/ data/");
    expect(row.description).toBe("-214 · 38.2 MiB · 198 of 214 restorable · best-effort");
    expect(row.icon).toBe("terminal");
    expect(row.risky).toBe(true);
    expect(row.expandable).toBe(true);
    expect(row.accessibility).toBe(
      "15:42, terminal command rm -rf dist/ data/, deleted 214 files, 38.2 MiB, 198 of 214 can be restored, best-effort, risky",
    );
    expect(row.tooltip).toEqual([
      "Terminal command at Sun 27 Dec 2026 15:42:07.",
      "rm -rf dist/ data/",
      "Changed 38.2 MiB.",
      "Level L1: best-effort.",
      "Risky action.",
    ]);
  });

  it("shows a `· not copied` row for an action taken while paused", () => {
    const row = actionRow({ ...paused, risky: false, while_not_running: false }, now);
    expect(row.description).toBe("-214 · 38.2 MiB · 150 of 214 have a pre-pause copy · not copied");
    expect(row.tooltip).toContain("Protection was paused: changes made while paused were not saved.");
    expect(row.tooltip).toContain("Level L0: not copied.");
    expect(row.accessibility).toBe(
      "15:42, terminal command rm -rf dist/ data/, deleted 214 files, 38.2 MiB, 150 of 214 have a copy from before the pause, changes made while paused were not saved, not copied",
    );
  });

  it("shows a `· checkpoint` row only for a checkpoint whose barrier held (review S3)", () => {
    const row = actionRow({ ...checkpoint, barrier_ok: true }, now);
    expect(row.label).toBe("15:40  Checkpoint  before refactor");
    expect(row.description).toBe("checkpoint");
    expect(row.icon).toBe("milestone");
    expect(row.expandable).toBe(false);
    expect(row.tooltip).toContain("Level L2: checkpoint.");
    expect(row.accessibility).toBe("15:40, checkpoint before refactor, checkpoint");

    // Without barrier_ok it claims no more than L1.
    const plain = actionRow(checkpoint, now);
    expect(plain.description).toBe("best-effort");
    expect(plain.tooltip).toContain("Level L1: best-effort.");
    expect(plain.tooltip).not.toContain("Level L2: checkpoint.");
    expect(plain.accessibility).toBe("15:40, checkpoint before refactor, best-effort");
  });

  it("omits zero counts and names the file or the count when there is no label", () => {
    const edit: TimelineAction = {
      ...action,
      kind: "editor_session",
      label: "",
      path: "src/auth.py",
      files: 1,
      created: 0,
      modified: 1,
      deleted: 0,
      bytes_changed: 2048,
      risky: false, while_not_running: false,
      restorable: 1,
    };
    expect(actionRow(edit, now).label).toBe("15:42  Editor  auth.py");
    expect(actionRow(edit, now).description).toBe("~1 · 2.0 KiB · restorable · best-effort");
    const burst: TimelineAction = { ...edit, kind: "external_burst", files: 12, created: 3, modified: 8, deleted: 1 };
    delete burst.path;
    expect(actionRow(burst, now).label).toBe("15:42  External  12 files");
    expect(actionRow(burst, now).description).toBe("+3 ~8 -1 · 2.0 KiB · 1 of 12 restorable · best-effort");
    expect(actionRow({ ...burst, kind: "git_op", label: "checkout: moving from main to fix" }, now)).toMatchObject({
      label: "15:42  Git  checkout: moving from main to fix",
      icon: "source-control",
    });
    expect(actionRow({ ...burst, kind: "restore" }, now).icon).toBe("reply");
    expect(actionRow({ ...burst, kind: "editor_session" }, now).icon).toBe("edit");
    expect(actionRow(burst, now).icon).toBe("files");
  });
});

describe("file rows (DESIGN timeline row children)", () => {
  const file = (f: Partial<ActionFile>): ActionFile => ({
    path: "src/auth.py",
    change: "deleted",
    restorable: true,
    ...f,
  });

  it("shows the name, the folder and the reason when the file cannot be restored", () => {
    expect(fileRow(file({}))).toEqual({ label: "auth.py", description: "src", icon: "pass", change: "deleted" });
    expect(fileRow(file({ path: "README.md", change: "created" }))).toEqual({
      label: "README.md",
      description: "",
      icon: "pass",
      change: "created",
    });
    expect(fileRow(file({ restorable: false, reason: "excluded" }))).toEqual({
      label: "auth.py",
      description: "src · excluded",
      icon: "circle-slash",
      change: "deleted",
    });
    expect(fileRow(file({ restorable: false, reason: "missed_version" }))).toMatchObject({
      description: "src · never captured",
      icon: "eye-closed",
    });
    expect(fileRow(file({ restorable: false, reason: "corrupt" })).description).toBe("src · copy failed verification");
    expect(fileRow(file({ restorable: false, reason: "no_copy_before_pause" })).description).toBe(
      "src · no copy from before the pause",
    );
    expect(fileRow(file({ restorable: false, reason: "some_new_reason" })).description).toBe("src · some new reason");
  });

  it("counts every reason a file cannot be restored, for the tooltip", () => {
    expect(
      reasonLines([
        file({}),
        file({ path: "a", restorable: false, reason: "excluded" }),
        file({ path: "b", restorable: false, reason: "missed_version" }),
        file({ path: "c", restorable: false, reason: "excluded" }),
      ]),
    ).toEqual(["Not restorable: 2 excluded, 1 never captured."]);
    expect(reasonLines([file({})])).toEqual([]);
  });

  it("says why two names that macOS treats as one file are left alone (T1.10.4)", () => {
    expect(reasonText("name_collision")).toBe("name differs only by case or Unicode form");
  });

  it("says that a Git objects folder may not come back in full (T1.4.8)", () => {
    expect(reasonText("git_objects_unprotected")).toBe("Git objects not protected, may not all come back");
  });
});

describe("filters (P1-FR-43)", () => {
  it("turns the view filter into the timeline.list filter", () => {
    expect(toTimelineFilter({}, now)).toBeUndefined();
    expect(toTimelineFilter({ path: "src/**", kinds: ["git_op"], range: "24h" }, now)).toEqual({
      path: "src/**",
      kinds: ["git_op"],
      since_ms: now - 24 * 3600_000,
    });
    expect(toTimelineFilter({ range: "1h" }, now)).toEqual({ since_ms: now - 3600_000 });
    expect(toTimelineFilter({ range: "7d" }, now)).toEqual({ since_ms: now - 7 * 24 * 3600_000 });
  });

  it("says what matched nothing (EXPERIENCE filter matches nothing)", () => {
    expect(emptyFilterMessage({ path: "src/**", range: "24h" })).toBe('No actions match "src/**" in the last 24 h.');
    expect(emptyFilterMessage({ kinds: ["terminal_command", "git_op"] })).toBe("No actions match Terminal or Git.");
    expect(emptyFilterMessage({ range: "1h" })).toBe("No actions in the last hour.");
    expect(emptyFilterMessage({ path: "*.go", kinds: ["restore"], range: "7d" })).toBe(
      'No actions match "*.go", Restore in the last 7 days.',
    );
  });
});

/** A fake timeline.list over actions sorted newest first, with the daemon's paging rule (ties never split). */
function fakeList(all: () => TimelineAction[], calls: TimelineListParams[]) {
  return <R>(method: string, params: unknown): Promise<R> => {
    if (method === Method.TimelineGaps) return Promise.resolve({ gaps: [], more: false } as R);
    const p = params as TimelineListParams;
    calls.push(p);
    const rows = all().filter((a) => p.before_seq === undefined || a.started_seq < p.before_seq);
    let n = Math.min(p.limit, rows.length);
    while (n < rows.length && n > 0 && rows[n]?.started_seq === rows[n - 1]?.started_seq) n++;
    const page = rows.slice(0, n);
    const res: TimelineListResult = { actions: page };
    const last = page.at(-1);
    if (n < rows.length && last !== undefined) res.next_before_seq = last.started_seq;
    return Promise.resolve(res as R);
  };
}

const make = (seq: number, extra: Partial<TimelineAction> = {}): TimelineAction => ({
  ...action,
  action_id: seq,
  started_seq: seq,
  ...extra,
});

describe("TimelinePager (P1-FR-47: pages of 200)", () => {
  it("loads the first page of 200, then older pages on demand", async () => {
    const all = Array.from({ length: 450 }, (_, i) => make(450 - i));
    const calls: TimelineListParams[] = [];
    const pager = new TimelinePager(fakeList(() => all, calls), "ws", () => undefined);
    expect(pager.loaded).toBe(false);
    await pager.refresh();
    expect(PAGE_SIZE).toBe(200);
    expect(calls).toEqual([{ workspace_id: "ws", limit: 200 }]);
    expect(pager.actions.map((a) => a.started_seq).slice(0, 2)).toEqual([450, 449]);
    expect(pager.actions).toHaveLength(200);
    expect(pager.hasMore).toBe(true);
    await pager.loadMore();
    expect(calls[1]).toEqual({ workspace_id: "ws", limit: 200, before_seq: 251 });
    await pager.loadMore();
    expect(pager.actions).toHaveLength(450);
    expect(pager.hasMore).toBe(false);
    await pager.loadMore();
    expect(calls).toHaveLength(3);
  });

  it("passes the filter", async () => {
    const calls: TimelineListParams[] = [];
    const pager = new TimelinePager(fakeList(() => [], calls), "ws", () => ({ path: "src/*" }));
    await pager.refresh();
    expect(calls).toEqual([{ workspace_id: "ws", limit: 200, filter: { path: "src/*" } }]);
    expect(pager.loaded).toBe(true);
    expect(pager.actions).toEqual([]);
  });

  it("adds new actions on refresh, keeps older loaded pages and fills their summaries on request", async () => {
    let all = Array.from({ length: 300 }, (_, i) => unknownSummary(make(300 - i)));
    const calls: TimelineListParams[] = [];
    const pager = new TimelinePager(fakeList(() => all, calls), "ws", () => undefined);
    await pager.refresh();
    await pager.loadMore();
    expect(pager.actions).toHaveLength(300);
    all = [make(302), make(301), ...all.map((a) => ({ ...a, restorable: 3 }))];
    await pager.refresh();
    expect(pager.actions).toHaveLength(302);
    expect(pager.actions[0]?.started_seq).toBe(302);
    expect(pager.actions[2]?.restorable).toBe(3);
    // Older pages keep their place and the cursor; their summaries fill on request.
    expect(pager.actions[301]?.started_seq).toBe(1);
    expect(pager.actions[301]?.restorable).toBeUndefined();
    expect(pager.hasMore).toBe(false);
    expect(pager.missingSummaries).toBe(true);
    await pager.fillSummaries();
    expect(pager.actions[301]?.restorable).toBe(3);
    expect(pager.missingSummaries).toBe(false);
  });

  it("fetches every action when more than a page arrived between refreshes (review B1)", async () => {
    let all = Array.from({ length: 300 }, (_, i) => make(300 - i));
    const pager = new TimelinePager(fakeList(() => all, []), "ws", () => undefined);
    await pager.refresh();
    expect(pager.actions).toHaveLength(200);
    all = [...Array.from({ length: 300 }, (_, i) => make(600 - i)), ...all];
    await pager.refresh();
    while (pager.hasMore) await pager.loadMore();
    expect(pager.actions.map((a) => a.started_seq)).toEqual(Array.from({ length: 600 }, (_, i) => 600 - i));
  });

  it("offers older actions again when more than a page arrived after everything was loaded (review B1)", async () => {
    let all = Array.from({ length: 5 }, (_, i) => make(5 - i));
    const pager = new TimelinePager(fakeList(() => all, []), "ws", () => undefined);
    await pager.refresh();
    expect(pager.hasMore).toBe(false);
    all = [...Array.from({ length: 250 }, (_, i) => make(255 - i)), ...all];
    await pager.refresh();
    expect(pager.hasMore).toBe(true);
    while (pager.hasMore) await pager.loadMore();
    expect(pager.actions.map((a) => a.started_seq)).toEqual(Array.from({ length: 255 }, (_, i) => 255 - i));
  });

  it("drops actions that are gone from a page's range (a purge)", async () => {
    let all = Array.from({ length: 5 }, (_, i) => make(5 - i));
    const pager = new TimelinePager(fakeList(() => all, []), "ws", () => undefined);
    await pager.refresh();
    expect(pager.actions).toHaveLength(5);
    all = [];
    await pager.refresh();
    expect(pager.actions).toEqual([]);
    expect(pager.hasMore).toBe(false);
  });

  it("keeps the error of a failed load and clears it on the next success", async () => {
    let fail = true;
    const pager = new TimelinePager(
      <R>(): Promise<R> => (fail ? Promise.reject(new Error("socket closed")) : Promise.resolve({ actions: [] } as R)),
      "ws",
      () => undefined,
    );
    await expect(pager.refresh()).rejects.toThrow("socket closed");
    expect(pager.error).toBe("socket closed");
    expect(pager.loaded).toBe(false);
    fail = false;
    await pager.refresh();
    expect(pager.error).toBeUndefined();
    expect(pager.loaded).toBe(true);
  });
});
