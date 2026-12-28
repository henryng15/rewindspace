// The restore flow (T1.7.4): plan, preview, Choose files..., apply with
// progress, then the result with Undo restore, Show skipped and, for a
// failed restore, Resume. It keeps the restores this window started for
// their Timeline rows. Free of `vscode`; ui.ts passes the UI callbacks.

import { CONNECTION_CLOSED, NotSentError, RpcError, requestFits } from "../daemon/rpc";
import { type ResumeDeps, showPausedRefusal } from "../pause";
import {
  type ActionKind,
  type ActionRiskyParams,
  type FileVersion,
  ErrorCode,
  Method,
  type RestoreApplyParams,
  type RestoreApplyResult,
  type RestoreListParams,
  type RestoreListResult,
  type RestorePlanParams,
  type RestorePlanResult,
  type RestoreProgressParams,
  type RestoreUndoParams,
  type RestoreUndoResult,
  type TimelineListParams,
  type TimelineListResult,
  type WorkspaceStatusResult,
} from "../protocol";
import type { Request } from "../timeline";
import {
  DID_NOT_FINISH,
  DID_NOT_START,
  FINISHED_UNSEEN,
  LEFT_FAILED,
  NOT_SENT,
  type ChooseItem,
  type PreviewContext,
  type RestoreRecord,
  chooseItems,
  clock,
  copyPath,
  failedText,
  interruptedText,
  nothingText,
  previewText,
  progressMessage,
  progressTitle,
  resultText,
  rolledBackText,
} from "./text";

/** restore.plan hashes the disk and restore.apply takes the pre-restore checkpoint: both can take long. */
export const RESTORE_TIMEOUT_MS = 10 * 60_000;
/** The restores kept for the Timeline rows, oldest dropped first. */
export const RECORDS_KEPT = 20;
/** Resume and review: how often workspace.status is asked, and for how long, until the reconcile scan ends (provisional). */
export const timing = { reviewPollMs: 1000, reviewWaitMs: 10 * 60_000 };

export interface RestoreDeps {
  request: Request;
  now(): number;
  /** The name of the window's folder of a workspace id. */
  folderName(ws: string): string;
  maxFileMiB(ws: string): number;
  /** A modal warning; resolves the button pressed. */
  confirm(message: string, detail: string, buttons: string[]): Promise<string | undefined>;
  /** Choose files...: resolves the paths picked. */
  choose(items: ChooseItem[]): Promise<string[] | undefined>;
  /** A progress notification that cannot be cancelled; it closes when task ends. */
  progress(title: string, task: (report: (message: string, increment: number) => void) => Promise<void>): Promise<void>;
  info(message: string, buttons: string[]): Promise<string | undefined>;
  error(message: string, buttons: string[]): Promise<string | undefined>;
  /** The restore rows changed; relist: the Timeline lists its actions again (a restore ended). */
  changed(relist: boolean): void;
  /** Focuses the Timeline and reveals, expanded, the row of a restore. */
  reveal(r: RestoreRecord): void;
  /** Focuses the Timeline and reveals the action, when given. */
  showAction(ws: string, actionId?: number): void;
  /** Restore to a copy: asks the workspace-relative path of the copy, value suggested; undefined when dismissed. */
  askPath(prompt: string, value: string): Promise<string | undefined>;
}

/** A version of File History to restore (T1.7.3's RestoreTarget). */
export interface VersionTarget {
  ws: string;
  /** Workspace-relative. */
  path: string;
  version: FileVersion;
}

/** The action an undo starts from. */
export interface UndoTarget {
  action_id: number;
  started_at_ms: number;
}

/** The button of the preview that opens the QuickPick (EXPERIENCE "Restore preview"). */
export const CHOOSE_FILES = "Choose files...";

/** Choose files... with more paths than one request may carry (review B1). */
export const TOO_MANY_PICKED = "Too many files are picked to restore only those. Pick fewer files, or restore all of them.";

/** A running apply: how its notifications reach its progress notification. */
interface Running {
  report(message: string, increment: number): void;
  ended(): void;
}

const CLOSE_RESTORE = "Close the restore";

const errorText = (err: unknown) => (err instanceof Error ? err.message : String(err));
const isEmpty = (plan: RestorePlanResult) => plan.items_preview.length === 0 && plan.summary.files + plan.summary.deletes === 0;

export class RestoreFlow {
  /** Newest last. */
  private readonly list: RestoreRecord[] = [];
  private readonly running = new Map<RestoreRecord, Running>();

  /** The restores the daemon connection was lost on, until how they ended is said. */
  private readonly interrupted = new Set<RestoreRecord>();

  constructor(readonly deps: RestoreDeps) {}

  records(ws: string): readonly RestoreRecord[] {
    return this.list.filter((r) => r.ws === ws).reverse();
  }

  async undoAction(ws: string, a: UndoTarget, pausedAt?: number): Promise<void> {
    const ctx: PreviewContext = { to: a.started_at_ms, now: this.deps.now(), words: "action", maxFileMiB: this.deps.maxFileMiB(ws) };
    if (pausedAt !== undefined) ctx.pausedAt = pausedAt;
    let params: RestorePlanParams | undefined = { workspace_id: ws, kind: "action_undo", action_id: a.action_id };
    let plan: RestorePlanResult | undefined;
    for (;;) {
      if (params !== undefined) {
        try {
          plan = await this.deps.request<RestorePlanResult>(Method.RestorePlan, params, RESTORE_TIMEOUT_MS);
        } catch (err) {
          this.refused(ws, err);
          return;
        }
      }
      if (plan === undefined) return;
      const answer = await this.preview(plan, ctx, true);
      if (answer !== CHOOSE_FILES) {
        if (answer) await this.apply(ws, plan, plan.paused_action ? "paused" : "action");
        return;
      }
      const items = chooseItems(plan, plan.paused_action ? "paused" : "action", ctx.maxFileMiB);
      const pickable = new Set(items.filter((i) => i.pickable).map((i) => i.path));
      const paths = (await this.deps.choose(items))?.filter((p) => pickable.has(p));
      if (paths === undefined || paths.length === 0) return;
      // Every file picked: the same plan again, with no selection request (review B1).
      if (new Set(paths).size === pickable.size) {
        params = undefined;
        continue;
      }
      params = { workspace_id: ws, kind: "selection", action_id: a.action_id, paths };
      if (!requestFits(Method.RestorePlan, params)) {
        await this.deps.info(TOO_MANY_PICKED, []);
        return;
      }
    }
  }

  async undoRestore(r: RestoreRecord): Promise<void> {
    if (r.restoreId === undefined) return;
    let plan: RestoreUndoResult;
    try {
      plan = await this.deps.request<RestoreUndoResult>(
        Method.RestoreUndo,
        { workspace_id: r.ws, restore_id: r.restoreId } satisfies RestoreUndoParams,
        RESTORE_TIMEOUT_MS,
      );
    } catch (err) {
      this.refused(r.ws, err);
      return;
    }
    const ctx: PreviewContext = { to: r.startedAt, now: this.deps.now(), words: "restore", maxFileMiB: this.deps.maxFileMiB(r.ws) };
    if (r.state === "failed" && isEmpty(plan)) {
      // An empty undo still closes the failed restore (section 5.7.8, review nit 4).
      const answer = await this.deps.confirm(
        "Close the failed restore?",
        "None of its files has a copy from before the restore, so nothing is written. It can no longer be resumed or undone.",
        [CLOSE_RESTORE],
      );
      if (answer === CLOSE_RESTORE) await this.apply(r.ws, plan, "restore", r);
      return;
    }
    if (await this.preview(plan, ctx, false)) await this.apply(r.ws, plan, "restore", r);
  }

  async resume(r: RestoreRecord): Promise<void> {
    if (r.restoreId === undefined || r.state !== "failed") return;
    const restoreId = r.restoreId;
    await this.run(r, async () => {
      try {
        return await this.applyPlan(r.planId);
      } catch (err) {
        // The daemon dropped the plan (30 min, a restart): a resume plan names the failed restore.
        if (!(err instanceof RpcError) || err.code !== ErrorCode.InvalidParams) throw err;
        const plan = await this.deps.request<RestorePlanResult>(
          Method.RestorePlan,
          { workspace_id: r.ws, kind: "resume", restore_id: restoreId } satisfies RestorePlanParams,
          RESTORE_TIMEOUT_MS,
        );
        r.planId = plan.plan_id;
        return await this.applyPlan(plan.plan_id);
      }
    });
  }

  /** Restore This Version and Restore to a copy of File History (T1.7.3): plan kind file or to_copy, then the preview. */
  async restoreVersion(t: VersionTarget, toCopy: boolean): Promise<void> {
    const v = t.version;
    const ctx: PreviewContext = { to: v.captured_at_ms, now: this.deps.now(), words: "restore", maxFileMiB: this.deps.maxFileMiB(t.ws) };
    let params: RestorePlanParams = { workspace_id: t.ws, kind: "file", version_id: v.version_id };
    if (toCopy) {
      const prompt = `Restore ${t.path} from ${clock(v.captured_at_ms, ctx.now)} to a new file at`;
      const dest = (await this.deps.askPath(prompt, copyPath(t.path, v.captured_at_ms)))?.trim();
      if (dest === undefined || dest === "") return;
      params = { workspace_id: t.ws, kind: "to_copy", version_id: v.version_id, dest };
      ctx.copyTo = dest;
    }
    let plan: RestorePlanResult;
    try {
      plan = await this.deps.request<RestorePlanResult>(Method.RestorePlan, params, RESTORE_TIMEOUT_MS);
    } catch (err) {
      this.refused(t.ws, err);
      return;
    }
    if (ctx.copyTo !== undefined && isEmpty(plan) && plan.not_restorable.some((n) => n.reason === "destination_exists")) {
      await this.deps.info(`${ctx.copyTo} already exists. Restore to a copy needs a new path.`, []);
      return;
    }
    if (await this.preview(plan, ctx, false)) await this.apply(t.ws, plan, "restore");
  }

  async fromRisky(note: ActionRiskyParams): Promise<void> {
    if (note.action_id === undefined) {
      this.deps.showAction(note.workspace_id);
      await this.deps.info("The action is still running. Undo it from the Timeline once it ends.", []);
      return;
    }
    await this.undoAction(note.workspace_id, { action_id: note.action_id, started_at_ms: note.started_at_ms });
  }

  async reviewPaused(note: ActionRiskyParams): Promise<void> {
    const ws = note.workspace_id;
    const status = () => this.deps.request<WorkspaceStatusResult>(Method.WorkspaceStatus, { workspace_id: ws });
    // The pause time names the copies the preview brings back; resuming clears it.
    const pausedAt = (await status().catch(() => undefined))?.paused_at;
    try {
      await this.deps.request(Method.WorkspaceResume, { workspace_id: ws });
    } catch (err) {
      await this.deps.error(`Rewindspace could not resume protection for ${this.deps.folderName(ws)}: ${errorText(err)}`, []);
      return;
    }
    // Restores are refused while paused, and a paused action's plan needs the
    // reconcile scan of the resume (section 5.7.2): no daemon signal says it
    // ended, so ask the status until it is no longer catching up (provisional).
    const end = this.deps.now() + timing.reviewWaitMs;
    for (;;) {
      const st = await status().catch(() => undefined);
      if (st !== undefined && st.state !== "catching_up" && st.state !== "paused") break;
      if (this.deps.now() >= end) {
        this.deps.showAction(ws, note.action_id);
        await this.deps.info(
          `Protection is resumed for ${this.deps.folderName(ws)}, but the check for changes made while paused has not ended. Undo the action from the Timeline once it ends.`,
          [],
        );
        return;
      }
      await new Promise((r) => setTimeout(r, timing.reviewPollMs));
    }
    // A note sent while the action was open has no id: the resume stored the
    // action (T1.3.8), and its row has the start and kind the note gave.
    const actionId = note.action_id ?? (await this.pausedRow(note));
    if (actionId === undefined) {
      this.deps.showAction(ws);
      return;
    }
    await this.undoAction(ws, { action_id: actionId, started_at_ms: note.started_at_ms }, pausedAt);
  }

  /** The id of the stored row of a paused action that note names, if listed. */
  private async pausedRow(note: ActionRiskyParams): Promise<number | undefined> {
    const params: TimelineListParams = {
      workspace_id: note.workspace_id,
      limit: 10,
      filter: { kinds: [note.kind as ActionKind], since_ms: note.started_at_ms, until_ms: note.started_at_ms + 1 },
    };
    const list = await this.deps.request<TimelineListResult>(Method.TimelineList, params).catch(() => undefined);
    return list?.actions.find((a) => a.paused && a.started_at_ms === note.started_at_ms)?.action_id;
  }

  progress(p: RestoreProgressParams): void {
    // Plan ids are unique; restore ids start again after a purge (review S2).
    const r = this.list.find((x) => x.ws === p.workspace_id && x.planId === p.plan_id);
    if (r === undefined || (r.state !== "applying" && r.state !== "unknown")) return;
    r.restoreId = p.restore_id;
    const before = r.done;
    r.state = p.state;
    r.done = p.done;
    r.total = p.total;
    delete r.stoppedUnseen;
    const run = this.running.get(r);
    run?.report(progressMessage(p.done, p.total), p.total > 0 ? ((p.done - before) / p.total) * 100 : 0);
    if (p.state !== "applying") {
      r.skipped = p.skipped ?? [];
      if (p.error !== undefined) r.error = p.error;
      else delete r.error;
      run?.ended();
    }
    // A batch redraws the rows; the end lists the Timeline again for the restore's action (review nit 6).
    this.deps.changed(p.state !== "applying");
    // Its run ended when the connection was lost, so say the result here.
    if (p.state !== "applying" && this.interrupted.delete(r)) this.finished(r);
  }

  /** The history of a workspace was purged: its restore ids start again, so its rows go (review S2). */
  forget(ws: string): void {
    for (let i = this.list.length - 1; i >= 0; i--) {
      const r = this.list[i];
      if (r?.ws !== ws) continue;
      this.list.splice(i, 1);
      this.interrupted.delete(r);
      this.running.get(r)?.ended();
      this.running.delete(r);
    }
    this.deps.changed(false);
  }

  disconnected(): void {
    for (const [r, run] of this.running) {
      if (r.state === "applying" || r.state === "unknown") this.interrupt(r);
      run.ended();
    }
  }

  /** Asks the daemon how the restores a lost connection interrupted ended (T1.7.12). */
  async connected(): Promise<void> {
    for (const r of [...this.interrupted]) await this.settle(r);
  }

  // Internals

  /** Drops the row of r, if RECORDS_KEPT has not already. */
  private remove(r: RestoreRecord): void {
    const i = this.list.indexOf(r);
    if (i !== -1) this.list.splice(i, 1);
  }

  /** Says, once, that the connection was lost on the restore of r. */
  private interrupt(r: RestoreRecord): void {
    r.state = "unknown";
    if (this.interrupted.has(r)) return;
    this.interrupted.add(r);
    this.deps.changed(false);
    void this.deps.error(DID_NOT_FINISH, []);
  }

  /** Says how the interrupted restore of r ended, when restore.list can tell. */
  private async settle(r: RestoreRecord): Promise<void> {
    let list: RestoreListResult;
    try {
      list = await this.deps.request<RestoreListResult>(Method.RestoreList, {
        workspace_id: r.ws,
        since_ms: r.startedAt,
      } satisfies RestoreListParams);
    } catch {
      return; // the next connection asks again
    }
    // A restore.progress or another call settled it meanwhile.
    if (!this.interrupted.has(r)) return;
    const restarted = list.daemon_started_at_ms > r.startedAt;
    // restore.list names no plan, so without the id restore.apply answered no
    // row can be proven ours: another window or rws may have recorded it. The
    // row stays "state not known", with no Undo restore.
    if (r.restoreId === undefined) {
      // The same daemon may still be taking the pre-restore checkpoint. An
      // earlier one records a restore before it changes any file.
      if (!restarted || list.restores.some((x) => x.created_at_ms < list.daemon_started_at_ms)) return;
      this.interrupted.delete(r);
      this.remove(r);
      this.deps.changed(false);
      void this.deps.info(DID_NOT_START, []);
      return;
    }
    const row = list.restores.find((x) => x.restore_id === r.restoreId);
    if (row === undefined) return;
    // Still applying: its restore.progress, or the next connection, settles it.
    if (row.state === "applying") return;
    this.interrupted.delete(r);
    r.state = row.state;
    const rec = row.recovered;
    if (rec !== undefined) {
      r.total = rec.total;
      r.skipped = rec.skipped;
    }
    // With no recovered, the daemon did not say what was skipped.
    if (rec === undefined ? row.state === "committed" : rec.unreported > 0) r.countUnknown = true;
    if (row.state === "failed") r.stoppedUnseen = true;
    if (row.state === "committed") r.done = r.total;
    this.deps.changed(true);
    if (row.state === "failed") {
      this.offer(r, this.deps.error(LEFT_FAILED, ["Resume", "Undo restore", "Show"]));
      return;
    }
    let text = FINISHED_UNSEEN;
    if (row.state === "rolled_back") text = rolledBackText(row.created_at_ms, this.deps.now(), rec?.skipped.length ?? 0);
    else if (rec !== undefined) text = interruptedText(rec);
    this.offer(r, this.deps.info(text, ["Show"]));
  }

  /** Shows the preview of plan; resolves the button pressed, or undefined. */
  private async preview(plan: RestorePlanResult, ctx: PreviewContext, choose: boolean): Promise<string | undefined> {
    if (isEmpty(plan)) {
      await this.deps.info(nothingText(plan), []);
      return undefined;
    }
    const t = previewText(plan, ctx);
    const buttons = choose ? [t.button, CHOOSE_FILES] : [t.button];
    const answer = await this.deps.confirm(t.message, t.detail, buttons);
    return answer === t.button || answer === CHOOSE_FILES ? answer : undefined;
  }

  private applyPlan(planId: string): Promise<RestoreApplyResult> {
    return this.deps.request<RestoreApplyResult>(
      Method.RestoreApply,
      { plan_id: planId, conflict_policy: "skip" } satisfies RestoreApplyParams,
      RESTORE_TIMEOUT_MS,
    );
  }

  /** Applies a confirmed plan as a new restore of this window; undone is the restore an Undo restore reverts. */
  private async apply(ws: string, plan: RestorePlanResult, words: RestoreRecord["words"], undone?: RestoreRecord): Promise<void> {
    const r: RestoreRecord = {
      ws,
      planId: plan.plan_id,
      words,
      total: Math.max(plan.items_preview.length, plan.summary.files + plan.summary.deletes),
      done: 0,
      state: "applying",
      skipped: [],
      startedAt: this.deps.now(),
      undone: false,
    };
    // Kept before the call: a batch can be reported before restore.apply answers.
    this.list.push(r);
    const outcome = await this.run(r, async () => {
      const res = await this.applyPlan(plan.plan_id);
      if (undone !== undefined) {
        undone.undone = true;
        // Its undo started: the daemon closed a failed restore (section 5.7.8).
        if (undone.state === "failed") undone.state = "rolled_back";
      }
      return res;
    });
    if (outcome === "refused") {
      this.remove(r);
      this.deps.changed(false);
      return;
    }
    while (this.list.length > RECORDS_KEPT) this.list.shift();
  }

  /**
   * Runs one restore.apply of r under a progress notification until its last
   * restore.progress, then shows the result. "refused": the daemon refused
   * the call; "lost": the call got no answer (a timeout, a closed
   * connection), so the daemon may still apply it and r stays as state not
   * known (review S3). Either is said. A call
   * never written to the service counts as refused.
   */
  private async run(r: RestoreRecord, call: () => Promise<RestoreApplyResult>): Promise<"started" | "refused" | "lost"> {
    const failedBefore = r.state === "failed";
    r.state = "applying";
    this.deps.changed(false);
    const out: { outcome: "started" | "refused" | "lost" } = { outcome: "started" };
    await this.deps.progress(progressTitle(r.total), async (report) => {
      let ended: () => void = () => undefined;
      const end = new Promise<void>((resolve) => (ended = resolve));
      this.running.set(r, { report, ended });
      try {
        const res = await call();
        r.restoreId = res.restore_id;
      } catch (err) {
        this.running.delete(r);
        // Never written to the service, so no restore was started.
        if (err instanceof NotSentError) {
          out.outcome = "refused";
          this.interrupted.delete(r);
          if (failedBefore) r.state = "failed";
          this.deps.changed(false);
          void this.deps.info(NOT_SENT, []);
          return;
        }
        const closed = err instanceof Error && err.message === CONNECTION_CLOSED;
        if (err instanceof RpcError) {
          out.outcome = "refused";
          if (failedBefore) r.state = "failed";
          this.refused(r.ws, err);
          return;
        }
        // Its last restore.progress came before the error: it ended.
        if (r.state !== "applying" && r.state !== "unknown") return;
        out.outcome = "lost";
        // Said here when the call fails before disconnected() is called.
        if (closed || this.interrupted.has(r)) {
          this.interrupt(r);
          return;
        }
        // A late restore.progress still settles it.
        r.state = "unknown";
        this.deps.changed(false);
        void this.deps.error(
          `Rewindspace lost track of the restore (${errorText(err)}). Refresh the Timeline to see whether it was applied.`,
          [],
        );
        return;
      }
      if (r.state === "applying") await end;
      this.running.delete(r);
    });
    if (out.outcome === "started") this.finished(r);
    return out.outcome;
  }

  /** The notification of a restore that ended (EXPERIENCE Restore done, with conflicts, failed). */
  private finished(r: RestoreRecord): void {
    let shown: Promise<string | undefined> | undefined;
    if (r.state === "committed") {
      const restored = r.total - r.skipped.length;
      const buttons = [...(r.skipped.length > 0 ? ["Show skipped"] : []), ...(restored > 0 ? ["Undo restore"] : [])];
      shown = this.deps.info(resultText(r.total, r.skipped, r.words), buttons);
    } else if (r.state === "failed") {
      shown = this.deps.error(failedText(r.done, r.total, r.error), ["Resume", "Undo restore", "Show"]);
    }
    if (shown !== undefined) this.offer(r, shown);
  }

  /** Does what the button pressed on a notification about r says. */
  private offer(r: RestoreRecord, shown: Promise<string | undefined>): void {
    const act = (answer: string | undefined) => {
      if (answer === "Undo restore") return this.undoRestore(r);
      if (answer === "Resume") return this.resume(r);
      if (answer === "Show skipped" || answer === "Show") this.deps.reveal(r);
      return undefined;
    };
    void shown.then(act).catch((err: unknown) => {
      void this.deps.error(`Rewindspace could not restore: ${errorText(err)}`, []);
    });
  }

  /** Says why a restore call of plan, apply, undo or Resume failed: paused, another restore running, or the error. */
  private refused(ws: string, err: unknown): void {
    const name = this.deps.folderName(ws);
    // The T1.7.8 message, with Resume, for every restore command refused while paused.
    const resumeDeps: ResumeDeps = {
      request: (method, params) => this.deps.request(method, params),
      info: (message, buttons) => this.deps.info(message, [...buttons]),
      error: (message) => void this.deps.error(message, []),
    };
    if (showPausedRefusal(err, "restore", name, resumeDeps)) return;
    if (err instanceof RpcError && err.code === ErrorCode.RestoreInProgress) {
      void this.deps.info(`A restore of ${name} is running. Try again when it ends.`, []);
      return;
    }
    void this.deps.error(`Rewindspace could not restore: ${errorText(err)}`, []);
  }
}
