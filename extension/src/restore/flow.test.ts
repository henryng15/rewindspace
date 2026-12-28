// The restore flow (T1.7.4) with a stand-in daemon: plan, preview, Choose
// files..., apply with progress, the result, a failed restore with Resume
// and Undo restore, the refusals, and the entry points of a risky
// notification.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { NotSentError, RpcError } from "../daemon/rpc";
import {
  type ActionRiskyParams,
  ErrorCode,
  type FileVersion,
  Method,
  type RestoreListResult,
  type RestorePlanResult,
  type RestoreProgressParams,
  type WorkspaceStatusResult,
} from "../protocol";
import { MAX_LINE_BYTES } from "../daemon/rpc";
import { RECORDS_KEPT, RESTORE_TIMEOUT_MS, RestoreFlow, type RestoreDeps, timing } from "./flow";
import { type ChooseItem, copyPath, restoreRow } from "./text";

const WS = "0123456789abcdef0123456789abcdef";
const now = new Date(2026, 11, 27, 18, 0, 0).getTime();
const at = (h: number, m: number, s = 0) => new Date(2026, 11, 27, h, m, s).getTime();
const action = { action_id: 3, started_at_ms: at(15, 41, 58) };

const plan = (over: Partial<RestorePlanResult> = {}): RestorePlanResult => ({
  plan_id: "p1",
  summary: { files: 1, bytes: 6, deletes: 1 },
  paused_action: false,
  items_preview: [
    { path: "f", change: "write" },
    { path: "g", change: "delete" },
  ],
  not_restorable: [],
  uncovered: [],
  ...over,
});

type Handler = (params: Record<string, unknown>) => unknown;

/** A stand-in daemon and UI: handlers by method, answers queued per prompt kind. */
function setup(handlers: Record<string, Handler | undefined> = {}) {
  const calls: { method: string; params: Record<string, unknown>; timeoutMs: number | undefined }[] = [];
  const confirms: { message: string; detail: string; buttons: string[] }[] = [];
  const infos: { message: string; buttons: string[] }[] = [];
  const errors: { message: string; buttons: string[] }[] = [];
  const reports: string[] = [];
  const titles: string[] = [];
  const answers = { confirm: [] as (string | undefined)[], info: [] as (string | undefined)[], error: [] as (string | undefined)[] };
  const chosen: { items: ChooseItem[]; answer: string[] | undefined }[] = [];
  const choose: (string[] | undefined)[] = [];
  const changed = vi.fn();
  const reveal = vi.fn();
  const showAction = vi.fn();
  const asks: { prompt: string; value: string }[] = [];
  const paths: (string | undefined)[] = [];
  const deps: RestoreDeps = {
    request: <R>(method: string, params: unknown, timeoutMs?: number): Promise<R> => {
      const p = params as Record<string, unknown>;
      calls.push({ method, params: p, timeoutMs });
      const h = handlers[method];
      if (h === undefined) return Promise.reject(new Error(`unexpected ${method}`));
      try {
        return Promise.resolve(h(p) as R);
      } catch (err) {
        return Promise.reject(err as Error);
      }
    },
    now: () => now,
    folderName: () => "app",
    maxFileMiB: () => 32,
    confirm: (message, detail, buttons) => {
      confirms.push({ message, detail, buttons });
      return Promise.resolve(answers.confirm.shift());
    },
    choose: (items) => {
      const answer = choose.shift();
      chosen.push({ items, answer });
      return Promise.resolve(answer);
    },
    progress: async (title, task) => {
      titles.push(title);
      await task((message) => reports.push(message));
    },
    info: (message, buttons) => {
      infos.push({ message, buttons });
      return Promise.resolve(answers.info.shift());
    },
    error: (message, buttons) => {
      errors.push({ message, buttons });
      return Promise.resolve(answers.error.shift());
    },
    changed,
    reveal,
    showAction,
    askPath: (prompt, value) => {
      asks.push({ prompt, value });
      return Promise.resolve(paths.shift());
    },
  };
  const flow = new RestoreFlow(deps);
  const methods = () => calls.map((c) => c.method);
  return {
    flow,
    deps,
    changed,
    reveal,
    showAction,
    calls,
    methods,
    confirms,
    infos,
    errors,
    reports,
    titles,
    answers,
    chosen,
    choose,
    asks,
    paths,
  };
}

/** The notification of a restore, for plan p1 and restore 7 unless given. */
function note(over: Partial<RestoreProgressParams>): RestoreProgressParams {
  return { workspace_id: WS, restore_id: 7, plan_id: "p1", state: "applying", done: 0, total: 2, ...over };
}

/** Lets the result notification and its button handlers run. */
const flush = () => new Promise((r) => setTimeout(r, 0));

let saved = { ...timing };
beforeEach(() => {
  saved = { ...timing };
  timing.reviewPollMs = 1;
});
afterEach(() => {
  Object.assign(timing, saved);
});

describe("Undo this action through the restore preview", () => {
  it("plans, previews with the plan's counts, applies with progress, says Restored, and offers Undo restore", async () => {
    const ref: { flow?: RestoreFlow } = {};
    const t = setup({
      [Method.RestorePlan]: () => plan(),
      [Method.RestoreApply]: () => {
        // A batch can be reported before restore.apply answers: the plan id names it.
        ref.flow?.progress(note({ done: 1 }));
        setTimeout(() => ref.flow?.progress(note({ state: "committed", done: 2 })), 0);
        return { restore_id: 7 };
      },
    });
    ref.flow = t.flow;
    t.answers.confirm.push("Restore 2 files");

    await t.flow.undoAction(WS, action);
    expect(t.calls[0]).toEqual({
      method: Method.RestorePlan,
      params: { workspace_id: WS, kind: "action_undo", action_id: 3 },
      timeoutMs: RESTORE_TIMEOUT_MS,
    });
    expect(t.confirms).toEqual([
      {
        message: "Restore 2 files to 15:41:58?",
        detail: "6 bytes will be written. 1 file will be deleted. The current state is saved first, so you can undo this restore.",
        buttons: ["Restore 2 files", "Choose files..."],
      },
    ]);
    expect(t.calls[1]).toEqual({
      method: Method.RestoreApply,
      params: { plan_id: "p1", conflict_policy: "skip" },
      timeoutMs: RESTORE_TIMEOUT_MS,
    });
    expect(t.titles).toEqual(["Restoring 2 files"]);
    expect(t.reports).toEqual(["1 of 2", "2 of 2"]);
    await flush();
    expect(t.infos).toEqual([{ message: "Restored 2 files.", buttons: ["Undo restore"] }]);
    const [r] = t.flow.records(WS);
    expect(r).toMatchObject({ ws: WS, restoreId: 7, state: "committed", done: 2, total: 2, words: "action", startedAt: now });
    // A batch redraws the rows; only the end lists the Timeline again, for the restore's action (review nit 6).
    expect(t.changed.mock.calls.filter(([relist]) => relist === true)).toHaveLength(1);
    expect(t.changed.mock.calls.at(-1)).toEqual([true]);
  });

  it("undoes the restore from the result notification through its own preview", async () => {
    const ref: { flow?: RestoreFlow } = {};
    let applies = 0;
    const t = setup({
      [Method.RestorePlan]: () => plan(),
      [Method.RestoreUndo]: () => plan({ plan_id: "u1", summary: { files: 2, bytes: 6, deletes: 0 } }),
      [Method.RestoreApply]: (p) => {
        applies++;
        const id = applies === 1 ? 7 : 8;
        setTimeout(() => ref.flow?.progress(note({ restore_id: id, plan_id: p.plan_id as string, state: "committed", done: 2 })), 0);
        return { restore_id: id };
      },
    });
    ref.flow = t.flow;
    t.answers.confirm.push("Restore 2 files", "Restore 2 files");
    t.answers.info.push("Undo restore");

    await t.flow.undoAction(WS, action);
    await vi.waitFor(() => {
      expect(t.infos).toHaveLength(2);
    });
    expect(t.calls.find((c) => c.method === Method.RestoreUndo)?.params).toEqual({ workspace_id: WS, restore_id: 7 });
    // The undo goes back to when the restore started; it has no Choose files... (a selection is of an action).
    expect(t.confirms[1]).toEqual({
      message: "Restore 2 files to 18:00:00?",
      detail: "6 bytes will be written. The current state is saved first, so you can undo this restore.",
      buttons: ["Restore 2 files"],
    });
    const [undo, first] = t.flow.records(WS);
    expect(undo).toMatchObject({ restoreId: 8, planId: "u1", words: "restore", state: "committed" });
    expect(first).toMatchObject({ restoreId: 7, undone: true });
    if (first === undefined) throw new Error("no first restore");
    expect(restoreRow(first, now).contextValue).toBe("restore");
  });

  it("re-plans the files picked in Choose files... and previews that plan", async () => {
    const t = setup({
      [Method.RestorePlan]: (p) =>
        p.kind === "selection"
          ? plan({ plan_id: "p2", summary: { files: 1, bytes: 6, deletes: 0 }, items_preview: [{ path: "f", change: "write" }] })
          : plan({ not_restorable: [{ path: "h", reason: "missed_version" }] }),
    });
    t.answers.confirm.push("Choose files...", undefined);
    t.choose.push(["f"]);

    await t.flow.undoAction(WS, action);
    expect(t.chosen[0]?.items).toEqual([
      { path: "f", description: "restore", pickable: true },
      { path: "g", description: "delete", pickable: true },
      { path: "h", description: "never captured", pickable: false },
    ]);
    expect(t.calls[1]?.params).toEqual({ workspace_id: WS, kind: "selection", action_id: 3, paths: ["f"] });
    expect(t.confirms[1]?.message).toBe("Restore 1 file to 15:41:58?");
    // Cancel at the preview applies nothing and keeps no row.
    expect(t.methods()).not.toContain(Method.RestoreApply);
    expect(t.flow.records(WS)).toEqual([]);
  });

  it("applies nothing when Choose files... is dismissed or nothing is picked", async () => {
    const t = setup({ [Method.RestorePlan]: () => plan() });
    t.answers.confirm.push("Choose files...", "Choose files...");
    t.choose.push(undefined, []);
    await t.flow.undoAction(WS, action);
    await t.flow.undoAction(WS, action);
    expect(t.methods()).toEqual([Method.RestorePlan, Method.RestorePlan]);
  });

  it("says when nothing can be restored, without a preview", async () => {
    const t = setup({
      [Method.RestorePlan]: () =>
        plan({ items_preview: [], summary: { files: 0, bytes: 0, deletes: 0 }, not_restorable: [{ path: "h", reason: "missed_version" }] }),
    });
    await t.flow.undoAction(WS, action);
    expect(t.confirms).toEqual([]);
    expect(t.infos).toEqual([
      { message: "Nothing to restore: 1 file cannot be restored. The Timeline lists the reason for each.", buttons: [] },
    ]);
  });
});

describe("skipped files", () => {
  it("lists the skipped files of a restore and shows them from Show skipped", async () => {
    const ref: { flow?: RestoreFlow } = {};
    const skipped = [
      { path: "src/auth.py", reason: "conflict" },
      { path: "data/big.bin", reason: "quota_reached" },
    ];
    const t = setup({
      [Method.RestorePlan]: () => plan({ summary: { files: 3, bytes: 6, deletes: 0 }, items_preview: [] }),
      [Method.RestoreApply]: () => {
        setTimeout(() => ref.flow?.progress(note({ state: "committed", done: 3, total: 3, skipped })), 0);
        return { restore_id: 7 };
      },
    });
    ref.flow = t.flow;
    // An empty preview list still restores when the summary counts files.
    t.answers.confirm.push("Restore 3 files");
    t.answers.info.push("Show skipped");
    await t.flow.undoAction(WS, action);
    await flush();
    expect(t.infos[0]).toEqual({
      message:
        "Restored 1 file. 1 was skipped because it changed after this action, 1 because its current state could not be saved first (history quota reached).",
      buttons: ["Show skipped", "Undo restore"],
    });
    const [r] = t.flow.records(WS);
    expect(r?.skipped).toEqual(skipped);
    await flush();
    expect(t.reveal).toHaveBeenCalledWith(r);
  });
});

describe("a failed restore", () => {
  function failing() {
    const ref: { flow?: RestoreFlow } = {};
    let applies = 0;
    const t = setup({
      [Method.RestorePlan]: (p) => (p.kind === "resume" ? plan({ plan_id: "p9" }) : plan()),
      [Method.RestoreUndo]: () => plan({ plan_id: "u1" }),
      [Method.RestoreApply]: (p) => {
        applies++;
        if (applies === 1) {
          setTimeout(
            () => ref.flow?.progress(note({ state: "failed", done: 1, error: "items 1 to 1: write g: no space left on device" })),
            0,
          );
          return { restore_id: 7 };
        }
        if (p.plan_id === "p1") throw new RpcError(ErrorCode.InvalidParams, 'unknown plan_id "p1"');
        setTimeout(() => ref.flow?.progress(note({ plan_id: p.plan_id as string, state: "committed", done: 2 })), 0);
        return { restore_id: 7 };
      },
    });
    ref.flow = t.flow;
    t.answers.confirm.push("Restore 2 files");
    return t;
  }

  it("says where it stopped, with Resume, Undo restore and Show, and its row offers both", async () => {
    const t = failing();
    t.answers.error.push("Show");
    await t.flow.undoAction(WS, action);
    await flush();
    expect(t.errors).toEqual([
      {
        message: "Restore stopped at 1 of 2 files: the disk is full. Restored files stay restored; the rest are unchanged.",
        buttons: ["Resume", "Undo restore", "Show"],
      },
    ]);
    const [r] = t.flow.records(WS);
    expect(r).toMatchObject({ state: "failed", done: 1, restoreId: 7 });
    if (r === undefined) throw new Error("no restore");
    expect(restoreRow(r, now).contextValue).toBe("restore.failed");
    await flush();
    expect(t.reveal).toHaveBeenCalledWith(r);
  });

  it("resumes with a resume plan once the daemon dropped the plan, keeping the restore id", async () => {
    const t = failing();
    t.answers.error.push("Resume");
    await t.flow.undoAction(WS, action);
    await vi.waitFor(() => {
      expect(t.infos).toHaveLength(1);
    });
    expect(t.calls.filter((c) => c.method !== Method.RestorePlan || c.params.kind === "resume").map((c) => c.params)).toEqual([
      { plan_id: "p1", conflict_policy: "skip" },
      { plan_id: "p1", conflict_policy: "skip" },
      { workspace_id: WS, kind: "resume", restore_id: 7 },
      { plan_id: "p9", conflict_policy: "skip" },
    ]);
    // Resume goes on with the restore the user confirmed: no second preview.
    expect(t.confirms).toHaveLength(1);
    expect(t.infos[0]?.message).toBe("Restored 2 files.");
    expect(t.flow.records(WS)).toHaveLength(1);
    expect(t.flow.records(WS)[0]).toMatchObject({ state: "committed", restoreId: 7, planId: "p9" });
  });

  it("undoes a failed restore through the preview", async () => {
    const t = failing();
    t.answers.error.push("Undo restore");
    await t.flow.undoAction(WS, action);
    await vi.waitFor(() => {
      expect(t.confirms).toHaveLength(2);
    });
    expect(t.calls.find((c) => c.method === Method.RestoreUndo)?.params).toEqual({ workspace_id: WS, restore_id: 7 });
    expect(t.confirms[1]?.message).toBe("Restore 2 files to 18:00:00?");
  });
});

describe("refusals", () => {
  const pausedError = () => new RpcError(ErrorCode.WorkspacePaused, "workspace_paused", { workspace_id: WS, paused_at: at(15, 2) });
  const PAUSED = "Protection is paused for app. Resume it to restore files.";

  it("says protection is paused when restore.plan refuses, and Resume resumes it (showPausedRefusal, T1.7.8)", async () => {
    const t = setup({
      [Method.RestorePlan]: () => {
        throw pausedError();
      },
      [Method.WorkspaceStatus]: () => ({ state: "paused", reasons: [], paused_at: at(15, 2) }),
      [Method.WorkspaceResume]: () => ({ state: "catching_up" }),
    });
    t.answers.info.push("Resume");
    await t.flow.undoAction(WS, action);
    await vi.waitFor(() => {
      expect(t.methods()).toContain(Method.WorkspaceResume);
    });
    expect(t.infos[0]).toEqual({ message: PAUSED, buttons: ["Resume"] });
    expect(t.calls.find((c) => c.method === Method.WorkspaceResume)?.params).toEqual({ workspace_id: WS });
    expect(t.errors).toEqual([]);
  });

  it("says protection is paused when restore.apply, restore.undo or Resume of a failed restore is refused", async () => {
    let paused = false;
    const ref: { flow?: RestoreFlow } = {};
    const t = setup({
      [Method.RestorePlan]: () => plan(),
      [Method.RestoreApply]: () => {
        if (paused) throw pausedError();
        setTimeout(() => ref.flow?.progress(note({ state: "failed", done: 1, error: "no space left on device" })), 0);
        return { restore_id: 7 };
      },
      [Method.RestoreUndo]: () => {
        throw pausedError();
      },
    });
    ref.flow = t.flow;
    t.answers.confirm.push("Restore 2 files");
    await t.flow.undoAction(WS, action);
    await flush();
    const [r] = t.flow.records(WS);
    if (r === undefined) throw new Error("no restore");

    paused = true;
    await t.flow.resume(r); // apply refused
    await t.flow.undoRestore(r); // restore.undo refused
    t.answers.confirm.push("Restore 2 files");
    await t.flow.undoAction(WS, action); // a new apply refused
    expect(t.infos.map((i) => i.message)).toEqual([PAUSED, PAUSED, PAUSED]);
    // The failed restore keeps its row, Resume and Undo restore; the refused apply adds none.
    expect(t.flow.records(WS)).toHaveLength(1);
    expect(t.flow.records(WS)[0]?.state).toBe("failed");
  });

  it("says another restore runs, and keeps no row for a refused apply", async () => {
    const t = setup({
      [Method.RestorePlan]: () => plan(),
      [Method.RestoreApply]: () => {
        throw new RpcError(ErrorCode.RestoreInProgress, "restore_in_progress", { workspace_id: WS });
      },
    });
    t.answers.confirm.push("Restore 2 files");
    await t.flow.undoAction(WS, action);
    expect(t.infos).toEqual([{ message: "A restore of app is running. Try again when it ends.", buttons: [] }]);
    expect(t.flow.records(WS)).toEqual([]);
  });

  it("shows any other error", async () => {
    const t = setup({
      [Method.RestorePlan]: () => {
        throw new RpcError(ErrorCode.InternalError, "boom");
      },
    });
    await t.flow.undoAction(WS, action);
    expect(t.errors).toEqual([{ message: "Rewindspace could not restore: boom", buttons: [] }]);
  });
});

describe("risky notification entry points", () => {
  const risky = (over: Partial<ActionRiskyParams> = {}): ActionRiskyParams => ({
    workspace_id: WS,
    root: "/home/dev/app",
    action_id: 3,
    kind: "terminal_command",
    label: "rm -rf dist/",
    started_at_ms: at(15, 41, 58),
    started_seq: 30,
    update: false,
    change: "deleted",
    files: 2,
    bytes: 6,
    restorable: 2,
    paused: false,
    ...over,
  });

  it("Restore opens the preview of the action's undo", async () => {
    const t = setup({ [Method.RestorePlan]: () => plan() });
    await t.flow.fromRisky(risky());
    expect(t.calls[0]?.params).toEqual({ workspace_id: WS, kind: "action_undo", action_id: 3 });
    expect(t.confirms[0]?.message).toBe("Restore 2 files to 15:41:58?");
  });

  it("Restore of an action still open says so and shows the Timeline", async () => {
    const t = setup();
    const n = risky();
    delete n.action_id;
    await t.flow.fromRisky(n);
    expect(t.calls).toEqual([]);
    expect(t.infos).toEqual([{ message: "The action is still running. Undo it from the Timeline once it ends.", buttons: [] }]);
    expect(t.showAction).toHaveBeenCalledWith(WS);
  });

  function reviewing(withAction: boolean) {
    const states: WorkspaceStatusResult["state"][] = ["paused", "catching_up", "catching_up", "protected"];
    const t = setup({
      [Method.WorkspaceStatus]: () => {
        const state = states.length > 1 ? states.shift() : states[0];
        return { state, reasons: [], ...(state === "paused" ? { paused_at: at(15, 2) } : {}) };
      },
      [Method.WorkspaceResume]: () => ({ state: "catching_up" }),
      [Method.RestorePlan]: () =>
        plan({
          paused_action: true,
          summary: { files: 2, bytes: 6, deletes: 0 },
          items_preview: [
            { path: "f", change: "write" },
            { path: "g", change: "write" },
          ],
          not_restorable: [{ path: "h", reason: "no_copy_before_pause" }],
        }),
    });
    const n = risky({ paused: true, started_seq: 0 });
    if (!withAction) delete n.action_id;
    return { t, n };
  }

  it("Resume and review resumes, waits for the reconcile scan, then opens the paused preview", async () => {
    const { t, n } = reviewing(true);
    await t.flow.reviewPaused(n);
    expect(t.methods()).toEqual([
      Method.WorkspaceStatus,
      Method.WorkspaceResume,
      Method.WorkspaceStatus,
      Method.WorkspaceStatus,
      Method.WorkspaceStatus,
      Method.RestorePlan,
    ]);
    expect(t.confirms[0]?.message).toBe("Bring back 2 files as they were before the pause (15:02)?");
    expect(t.confirms[0]?.detail).toMatch(/^Rewindspace did not save changes made while protection was paused\. 1 file has no copy/);
  });

  it("Resume and review of a note sent while the action was open finds its stored row, then opens its preview (T1.3.8)", async () => {
    const { t, n } = reviewing(false);
    const lists: Record<string, unknown>[] = [];
    // The resume stored the paused action; its row has the start the note gave.
    const row = { action_id: 9, kind: "terminal_command", started_at_ms: at(15, 41, 58), paused: true };
    t.deps.request = ((orig) =>
      <R>(method: string, params: unknown, timeoutMs?: number): Promise<R> => {
        if (method !== Method.TimelineList) return orig<R>(method, params, timeoutMs);
        lists.push(params as Record<string, unknown>);
        return Promise.resolve({ actions: [{ ...row, action_id: 8, paused: false }, row] } as R);
      })(t.deps.request);
    await t.flow.reviewPaused(n);
    expect(lists[0]).toMatchObject({
      workspace_id: WS,
      filter: { kinds: ["terminal_command"], since_ms: at(15, 41, 58), until_ms: at(15, 41, 58) + 1 },
    });
    expect(t.calls.find((c) => c.method === Method.RestorePlan)?.params).toEqual({
      workspace_id: WS,
      kind: "action_undo",
      action_id: 9,
    });
    expect(t.confirms[0]?.message).toBe("Bring back 2 files as they were before the pause (15:02)?");
    expect(t.showAction).not.toHaveBeenCalled();
  });

  it("Resume and review with no stored row for the note resumes, then shows the Timeline", async () => {
    const { t, n } = reviewing(false);
    t.deps.request = ((orig) =>
      <R>(method: string, params: unknown, timeoutMs?: number): Promise<R> =>
        method === Method.TimelineList ? Promise.resolve({ actions: [] } as R) : orig<R>(method, params, timeoutMs))(
      t.deps.request,
    );
    await t.flow.reviewPaused(n);
    expect(t.methods()).not.toContain(Method.RestorePlan);
    expect(t.methods()).toContain(Method.WorkspaceResume);
    expect(t.showAction).toHaveBeenCalledWith(WS);
  });
});

describe("restore rows", () => {
  it("ends the progress and says the state is not known when the connection is lost", async () => {
    const ref: { flow?: RestoreFlow } = {};
    const t = setup({
      [Method.RestorePlan]: () => plan(),
      [Method.RestoreApply]: () => {
        setTimeout(() => ref.flow?.disconnected(), 0);
        return { restore_id: 7 };
      },
    });
    ref.flow = t.flow;
    t.answers.confirm.push("Restore 2 files");
    await t.flow.undoAction(WS, action);
    await flush();
    expect(t.flow.records(WS)[0]?.state).toBe("unknown");
    expect(t.infos).toEqual([]);
    expect(t.errors).toEqual([{ message: DID_NOT_FINISH, buttons: [] }]);
  });

  it("ignores the progress of restores this window did not start, and keeps the newest restores", async () => {
    let n = 0;
    const ref: { flow?: RestoreFlow } = {};
    const t = setup({
      [Method.RestorePlan]: () => plan({ plan_id: `p${String(++n)}` }),
      [Method.RestoreApply]: (p) => {
        const id = Number((p.plan_id as string).slice(1));
        setTimeout(() => ref.flow?.progress(note({ restore_id: id, plan_id: p.plan_id as string, state: "committed", done: 2 })), 0);
        return { restore_id: id };
      },
    });
    ref.flow = t.flow;
    t.flow.progress(note({ restore_id: 99, plan_id: "other", state: "committed" }));
    expect(t.flow.records(WS)).toEqual([]);
    for (let i = 0; i < RECORDS_KEPT + 2; i++) {
      t.answers.confirm.push("Restore 2 files");
      await t.flow.undoAction(WS, action);
    }
    const ids = t.flow.records(WS).map((r) => r.restoreId);
    expect(ids).toHaveLength(RECORDS_KEPT);
    expect(ids[0]).toBe(RECORDS_KEPT + 2);
    expect(t.flow.records("other")).toEqual([]);
  });
});

const DID_NOT_FINISH =
  "The Undo did not finish: Rewindspace stopped while restoring files. When it starts again, it finishes or undoes the restore where it can. The Timeline shows the result as a Restore action once it is done.";
const NOT_SENT = "The Undo did not start: Rewindspace could not reach the background service. No file was changed.";

describe("a restore the daemon connection was lost on (T1.7.12)", () => {
  type Row = RestoreListResult["restores"][number];
  const row = (over: Partial<Row> = {}): Row => ({ restore_id: 7, state: "committed", created_at_ms: now + 10, ...over });
  const recovered = (over: Partial<NonNullable<Row["recovered"]>> = {}): NonNullable<Row["recovered"]> => ({
    outcome: "resumed",
    done: 2,
    total: 2,
    skipped: [],
    unreported: 0,
    ...over,
  });

  /** A restore whose connection is lost while it runs (answered) or before restore.apply answers. */
  async function interrupted(list: () => RestoreListResult, answered = true) {
    const ref: { flow?: RestoreFlow } = {};
    const t = setup({
      [Method.RestorePlan]: () => plan(),
      [Method.RestoreApply]: () => {
        if (!answered) throw new Error("connection to the background service closed");
        setTimeout(() => ref.flow?.disconnected(), 0);
        return { restore_id: 7 };
      },
      [Method.RestoreList]: list,
    });
    ref.flow = t.flow;
    t.answers.confirm.push("Restore 2 files");
    await t.flow.undoAction(WS, action);
    // The extension reports each state change of the lost connection.
    t.flow.disconnected();
    t.flow.disconnected();
    return t;
  }

  /** A daemon that started again after the restore was asked. */
  const restarted = (...restores: Row[]) => () => ({ daemon_started_at_ms: now + 1000, restores });

  for (const answered of [true, false]) {
    it(`says the Undo did not finish, once, ${answered ? "while it runs" : "when restore.apply gets no answer"}`, async () => {
      const t = await interrupted(restarted(), answered);
      expect(t.errors).toEqual([{ message: DID_NOT_FINISH, buttons: [] }]);
      expect(t.flow.records(WS)[0]?.state).toBe("unknown");
    });
  }

  it("says it was resumed, with the daemon's counts, and offers Show", async () => {
    const t = await interrupted(restarted(row({ recovered: recovered() })));
    t.answers.info.push("Show");
    await t.flow.connected();
    await flush();
    expect(t.calls.at(-1)).toMatchObject({ method: Method.RestoreList, params: { workspace_id: WS, since_ms: now } });
    expect(t.infos).toEqual([{ message: "A restore was interrupted. It was resumed: 2 of 2 files restored.", buttons: ["Show"] }]);
    expect(t.reveal).toHaveBeenCalledTimes(1);
    expect(t.flow.records(WS)[0]).toMatchObject({ state: "committed", restoreId: 7 });
    expect(t.changed).toHaveBeenLastCalledWith(true);
    // Said once.
    await t.flow.connected();
    expect(t.infos).toHaveLength(1);
  });

  it("does not claim a count when items were done before the interruption", async () => {
    const skipped = [{ path: "f", reason: "conflict" }];
    const t = await interrupted(restarted(row({ recovered: recovered({ done: 299, total: 300, skipped, unreported: 100 }) })));
    await t.flow.connected();
    expect(t.infos).toEqual([
      {
        message:
          "A restore was interrupted. It was resumed to the end of its 300 files. 1 file was skipped. Whether files were skipped before the interruption is not recorded.",
        buttons: ["Show"],
      },
    ]);
    const [r] = t.flow.records(WS);
    expect(r && restoreRow(r, now).label).toBe("Restore of 300 files finished");
  });

  it("says it was rolled back, to when, and what was left as it is", async () => {
    const skipped = [{ path: "f", reason: "too_large" }];
    const t = await interrupted(
      restarted(row({ state: "rolled_back", created_at_ms: now, recovered: recovered({ outcome: "rolled_back", done: 1, skipped }) })),
    );
    await t.flow.connected();
    expect(t.infos).toEqual([
      { message: "A restore was interrupted. It was rolled back to 18:00:00. 1 file was left as it is.", buttons: ["Show"] },
    ]);
    expect(t.flow.records(WS)[0]).toMatchObject({ state: "rolled_back", skipped });
  });

  it("says it did not start when the daemon restarted and recorded no restore", async () => {
    const t = await interrupted(restarted(), false);
    await t.flow.connected();
    expect(t.infos).toEqual([
      { message: "The Undo did not start before Rewindspace stopped. No file was changed.", buttons: [] },
    ]);
    expect(t.flow.records(WS)).toEqual([]);
  });

  it("says nothing while the same daemon may still be taking the checkpoint, and settles from restore.progress", async () => {
    const t = await interrupted(() => ({ daemon_started_at_ms: now - 1000, restores: [] }), false);
    await t.flow.connected();
    expect(t.infos).toEqual([]);
    expect(t.flow.records(WS)[0]?.state).toBe("unknown");
    t.flow.progress(note({ state: "committed", done: 2 }));
    expect(t.infos).toEqual([{ message: "Restored 2 files.", buttons: ["Undo restore"] }]);
    await t.flow.connected();
    expect(t.methods().filter((m) => m === Method.RestoreList)).toHaveLength(1);
  });

  it("says a restore left failed did not finish, and keeps Resume and Undo restore", async () => {
    const t = await interrupted(restarted(row({ state: "failed" })));
    await t.flow.connected();
    expect(t.errors.at(-1)).toEqual({
      message: "The Undo did not finish. Some files may be restored and others not.",
      buttons: ["Resume", "Undo restore", "Show"],
    });
    const [r] = t.flow.records(WS);
    expect(r).toMatchObject({ state: "failed", restoreId: 7 });
    // The daemon gave no count and no error for it, so the row claims neither.
    expect(r && restoreRow(r, now).label).toBe("Restore of 2 files did not finish");
  });

  it("asks again at the next connection when restore.list gets no answer", async () => {
    let lost = true;
    const t = await interrupted(() => {
      if (lost) throw new Error("connection to the background service closed");
      return restarted(row({ recovered: recovered() }))();
    });
    await t.flow.connected();
    expect(t.infos).toEqual([]);
    lost = false;
    await t.flow.connected();
    expect(t.infos).toHaveLength(1);
  });

  it("says the Undo finished, without a count, when the daemon does not say how", async () => {
    const t = await interrupted(restarted(row()));
    await t.flow.connected();
    expect(t.infos).toEqual([{ message: "The Undo finished. The Timeline shows it as a Restore action.", buttons: ["Show"] }]);
    const [r] = t.flow.records(WS);
    expect(r && restoreRow(r, now).label).toBe("Restore of 2 files finished");
  });

  for (const [who, startedAt] of [
    ["the same daemon", now - 1000],
    ["a restarted daemon", now + 1000],
  ] as const) {
    it(`does not take a later restore for one whose id it never got, from ${who}`, async () => {
      const t = await interrupted(() => ({ daemon_started_at_ms: startedAt, restores: [row({ restore_id: 9 })] }), false);
      await t.flow.connected();
      await flush();
      expect(t.infos).toEqual([]);
      const [r] = t.flow.records(WS);
      expect(r?.restoreId).toBeUndefined();
      expect(r && restoreRow(r, now)).toMatchObject({ contextValue: "restore.unknown" });
    });
  }

  /** The first restore.apply ends as first says; each later one commits. */
  function thenCommits(first: number, fail: () => Error, list: () => RestoreListResult) {
    const ref: { flow?: RestoreFlow } = {};
    let applies = 0;
    const t = setup({
      [Method.RestorePlan]: () => plan({ plan_id: `p${String(applies)}` }),
      [Method.RestoreApply]: (p) => {
        const id = ++applies;
        if (id === first) throw fail();
        setTimeout(() => ref.flow?.progress(note({ restore_id: id, plan_id: p.plan_id as string, state: "committed", done: 2 })), 0);
        return { restore_id: id };
      },
      [Method.RestoreList]: list,
    });
    ref.flow = t.flow;
    const undo = () => {
      t.answers.confirm.push("Restore 2 files");
      return t.flow.undoAction(WS, action);
    };
    return { ...t, undo };
  }

  const lost = () => new Error("connection to the background service closed");

  it("does not take the restore of another record", async () => {
    const t = thenCommits(2, lost, restarted(row({ restore_id: 1 })));
    await t.undo();
    await t.undo();
    await t.flow.connected();
    const [second, first] = t.flow.records(WS);
    expect(first).toMatchObject({ restoreId: 1 });
    expect(second).toMatchObject({ state: "unknown" });
    expect(second?.restoreId).toBeUndefined();
  });

  it("removes no other row when the restore that never started is no longer kept", async () => {
    const t = thenCommits(1, lost, restarted());
    for (let i = 0; i <= RECORDS_KEPT; i++) await t.undo();
    await t.flow.connected();
    expect(t.flow.records(WS)).toHaveLength(RECORDS_KEPT);
  });

  it("says at once that the Undo did not start when restore.apply was never sent", async () => {
    const t = thenCommits(1, () => new NotSentError("connection to the background service closed"), restarted());
    await t.undo();
    expect(t.errors).toEqual([]);
    expect(t.infos).toEqual([{ message: NOT_SENT, buttons: [] }]);
    expect(t.flow.records(WS)).toEqual([]);
    await t.flow.connected();
    expect(t.methods()).not.toContain(Method.RestoreList);
  });
});

describe("T1.7.4 review", () => {
  it("re-shows the plan when every file is picked in Choose files..., without a selection (B1)", async () => {
    const t = setup({ [Method.RestorePlan]: () => plan() });
    t.answers.confirm.push("Choose files...", "Restore 2 files");
    t.choose.push(["f", "g"]);
    await t.flow.undoAction(WS, action);
    expect(t.calls.filter((c) => c.method === Method.RestorePlan)).toHaveLength(1);
    expect(t.confirms[1]?.message).toBe("Restore 2 files to 15:41:58?");
    expect(t.calls.at(-1)).toMatchObject({ method: Method.RestoreApply, params: { plan_id: "p1" } });
  });

  it("asks to pick fewer files when the selection is longer than a request may be (B1)", async () => {
    const long = (c: string) => c.repeat(MAX_LINE_BYTES / 2);
    const t = setup({
      [Method.RestorePlan]: () =>
        plan({
          summary: { files: 3, bytes: 6, deletes: 0 },
          items_preview: [
            { path: long("a"), change: "write" },
            { path: long("b"), change: "write" },
            { path: "c", change: "write" },
          ],
        }),
    });
    t.answers.confirm.push("Choose files...");
    t.choose.push([long("a"), long("b")]);
    await t.flow.undoAction(WS, action);
    expect(t.calls.map((c) => c.method)).toEqual([Method.RestorePlan]);
    expect(t.infos).toEqual([
      { message: "Too many files are picked to restore only those. Pick fewer files, or restore all of them.", buttons: [] },
    ]);
  });

  it("matches progress by plan id, so a restore id given again after a purge ends its own restore (S2)", async () => {
    const ref: { flow?: RestoreFlow } = {};
    let n = 0;
    const t = setup({
      [Method.RestorePlan]: () => plan({ plan_id: `p${String(++n)}` }),
      [Method.RestoreApply]: (p) => {
        setTimeout(() => ref.flow?.progress(note({ restore_id: 1, plan_id: p.plan_id as string, state: "committed", done: 2 })), 0);
        return { restore_id: 1 };
      },
    });
    ref.flow = t.flow;
    t.answers.confirm.push("Restore 2 files", "Restore 2 files");
    await t.flow.undoAction(WS, action);
    // The history was purged in another window: the daemon numbers restores from 1 again.
    await t.flow.undoAction(WS, action);
    await flush();
    expect(t.flow.records(WS).map((r) => [r.planId, r.restoreId, r.state])).toEqual([
      ["p2", 1, "committed"],
      ["p1", 1, "committed"],
    ]);
    expect(t.infos.map((i) => i.message)).toEqual(["Restored 2 files.", "Restored 2 files."]);
  });

  it("drops the restore rows of a purged workspace (S2)", async () => {
    const ref: { flow?: RestoreFlow } = {};
    const t = setup({
      [Method.RestorePlan]: () => plan(),
      [Method.RestoreApply]: () => {
        setTimeout(() => ref.flow?.progress(note({ restore_id: 1, state: "committed", done: 2 })), 0);
        return { restore_id: 1 };
      },
    });
    ref.flow = t.flow;
    t.answers.confirm.push("Restore 2 files");
    await t.flow.undoAction(WS, action);
    expect(t.flow.records(WS)).toHaveLength(1);
    t.flow.forget(WS);
    expect(t.flow.records(WS)).toEqual([]);
    expect(t.changed).toHaveBeenLastCalledWith(false);
  });

  it("keeps the row as state not known when restore.apply gets no answer, and a late notification settles it (S3)", async () => {
    const t = setup({
      [Method.RestorePlan]: () => plan(),
      [Method.RestoreApply]: () => {
        throw new Error("restore.apply timed out after 600000 ms");
      },
    });
    t.answers.confirm.push("Restore 2 files");
    await t.flow.undoAction(WS, action);
    const [r] = t.flow.records(WS);
    expect(r).toMatchObject({ planId: "p1", state: "unknown" });
    expect(t.errors).toEqual([
      {
        message:
          "Rewindspace lost track of the restore (restore.apply timed out after 600000 ms). Refresh the Timeline to see whether it was applied.",
        buttons: [],
      },
    ]);
    t.flow.progress(note({ state: "committed", done: 2 }));
    expect(t.flow.records(WS)[0]).toMatchObject({ state: "committed", restoreId: 7 });
  });

  it("applies an empty Undo restore plan of a failed restore after asking, which closes it (nit 4)", async () => {
    const ref: { flow?: RestoreFlow } = {};
    let applies = 0;
    const empty = plan({ plan_id: "u1", items_preview: [], summary: { files: 0, bytes: 0, deletes: 0 } });
    const t = setup({
      [Method.RestorePlan]: () => plan(),
      [Method.RestoreUndo]: () => empty,
      [Method.RestoreApply]: (p) => {
        applies++;
        const id = applies === 1 ? 7 : 8;
        const end =
          applies === 1
            ? note({ state: "failed", done: 1, error: "no space left on device" })
            : note({ restore_id: 8, plan_id: p.plan_id as string, state: "committed", done: 0, total: 0 });
        setTimeout(() => ref.flow?.progress(end), 0);
        return { restore_id: id };
      },
    });
    ref.flow = t.flow;
    t.answers.confirm.push("Restore 2 files", "Close the restore");
    await t.flow.undoAction(WS, action);
    await flush();
    const [failed] = t.flow.records(WS);
    if (failed === undefined) throw new Error("no restore");
    await t.flow.undoRestore(failed);
    expect(t.confirms[1]).toEqual({
      message: "Close the failed restore?",
      detail:
        "None of its files has a copy from before the restore, so nothing is written. It can no longer be resumed or undone.",
      buttons: ["Close the restore"],
    });
    expect(t.calls.at(-1)).toMatchObject({ method: Method.RestoreApply, params: { plan_id: "u1" } });
    expect(failed.state).toBe("rolled_back");
    expect(restoreRow(failed, now).contextValue).toBe("restore");

    // A committed restore with nothing to undo still says so, and applies nothing.
    const done = { ...failed, state: "committed" as const, undone: false };
    const before = t.calls.length;
    await t.flow.undoRestore(done);
    expect(t.calls.slice(before).map((c) => c.method)).toEqual([Method.RestoreUndo]);
    expect(t.infos.at(-1)?.message).toBe("Nothing to restore: the files already hold that content.");
  });

  it("says when Resume and review stops waiting for the check of changes made while paused (nit 5)", async () => {
    timing.reviewWaitMs = 0;
    const t = setup({
      [Method.WorkspaceStatus]: () => ({ state: "catching_up", reasons: [] }),
      [Method.WorkspaceResume]: () => ({ state: "catching_up" }),
    });
    await t.flow.reviewPaused({
      workspace_id: WS,
      root: "/home/dev/app",
      action_id: 3,
      kind: "terminal_command",
      label: "",
      started_at_ms: at(15, 41, 58),
      started_seq: 0,
      update: false,
      change: "deleted",
      files: 2,
      bytes: 6,
      restorable: 2,
      paused: true,
    });
    expect(t.methods()).not.toContain(Method.RestorePlan);
    expect(t.infos).toEqual([
      {
        message:
          "Protection is resumed for app, but the check for changes made while paused has not ended. Undo the action from the Timeline once it ends.",
        buttons: [],
      },
    ]);
    expect(t.showAction).toHaveBeenCalledWith(WS, 3);
  });
});

describe("File History restore (T1.7.3 seam)", () => {
  const version: FileVersion = {
    version_id: 41,
    seq: 410,
    kind: "content",
    size: 6,
    mode: 0o100644,
    mtime_ms: at(15, 41, 58),
    captured_at_ms: at(15, 41, 58),
    object_id: "a".repeat(64),
    restorable: true,
  };
  const target = { ws: WS, path: "src/auth.py", version };
  const one = (path: string) =>
    plan({ plan_id: "f1", summary: { files: 1, bytes: 6, deletes: 0 }, items_preview: [{ path, change: "write" }] });

  it("Restore This Version plans kind file, previews, applies and offers Undo restore", async () => {
    const ref: { flow?: RestoreFlow } = {};
    const t = setup({
      [Method.RestorePlan]: () => one("src/auth.py"),
      [Method.RestoreApply]: (p) => {
        setTimeout(() => ref.flow?.progress(note({ plan_id: p.plan_id as string, state: "committed", done: 1, total: 1 })), 0);
        return { restore_id: 7 };
      },
    });
    ref.flow = t.flow;
    t.answers.confirm.push("Restore 1 file");
    await t.flow.restoreVersion(target, false);
    expect(t.calls[0]).toEqual({
      method: Method.RestorePlan,
      params: { workspace_id: WS, kind: "file", version_id: 41 },
      timeoutMs: RESTORE_TIMEOUT_MS,
    });
    expect(t.confirms).toEqual([
      {
        message: "Restore 1 file to 15:41:58?",
        detail: "6 bytes will be written. The current state is saved first, so you can undo this restore.",
        buttons: ["Restore 1 file"],
      },
    ]);
    expect(t.calls[1]?.params).toEqual({ plan_id: "f1", conflict_policy: "skip" });
    await flush();
    expect(t.infos).toEqual([{ message: "Restored 1 file.", buttons: ["Undo restore"] }]);
    expect(t.flow.records(WS)[0]).toMatchObject({ planId: "f1", restoreId: 7, state: "committed", words: "restore" });
    expect(t.asks).toEqual([]);
  });

  it("Restore to a copy asks the path, plans kind to_copy with it, and previews the copy", async () => {
    const t = setup({ [Method.RestorePlan]: () => one("src/auth-copy.py") });
    t.paths.push("src/auth-copy.py");
    await t.flow.restoreVersion(target, true);
    expect(t.asks).toEqual([
      { prompt: "Restore src/auth.py from 15:41:58 to a new file at", value: copyPath("src/auth.py", at(15, 41, 58)) },
    ]);
    expect(t.calls[0]?.params).toEqual({ workspace_id: WS, kind: "to_copy", version_id: 41, dest: "src/auth-copy.py" });
    expect(t.confirms[0]).toEqual({
      message: "Restore a copy from 15:41:58 to src/auth-copy.py?",
      detail: "6 bytes will be written. The current state is saved first, so you can undo this restore.",
      buttons: ["Restore 1 file"],
    });
    // The preview was dismissed: nothing applied.
    expect(t.methods()).toEqual([Method.RestorePlan]);
  });

  it("Restore to a copy says when the path already exists, without a preview", async () => {
    const t = setup({
      [Method.RestorePlan]: () =>
        plan({
          plan_id: "c1",
          summary: { files: 0, bytes: 0, deletes: 0 },
          items_preview: [],
          not_restorable: [{ path: "src/auth-copy.py", reason: "destination_exists" }],
        }),
    });
    t.paths.push("src/auth-copy.py");
    await t.flow.restoreVersion(target, true);
    expect(t.confirms).toEqual([]);
    expect(t.infos).toEqual([{ message: "src/auth-copy.py already exists. Restore to a copy needs a new path.", buttons: [] }]);
  });

  it("Restore to a copy does nothing when the path is dismissed", async () => {
    const t = setup();
    t.paths.push(undefined);
    await t.flow.restoreVersion(target, true);
    expect(t.calls).toEqual([]);
  });

  it("says protection is paused when the file or copy plan is refused (showPausedRefusal)", async () => {
    const t = setup({
      [Method.RestorePlan]: () => {
        throw new RpcError(ErrorCode.WorkspacePaused, "workspace_paused", { workspace_id: WS, paused_at: at(15, 0) });
      },
    });
    await t.flow.restoreVersion(target, false);
    t.paths.push("src/auth-copy.py");
    await t.flow.restoreVersion(target, true);
    expect(t.infos.map((i) => [i.message, i.buttons])).toEqual([
      ["Protection is paused for app. Resume it to restore files.", ["Resume"]],
      ["Protection is paused for app. Resume it to restore files.", ["Resume"]],
    ]);
    expect(t.confirms).toEqual([]);
  });
});
