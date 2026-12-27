// "Rewindspace: Try the Restore Demo" (T1.7.7, phase 1 section 5.10), the
// restore demo of the walkthrough: in a temporary folder that it creates and
// protects itself, it saves demo.txt, deletes it, undoes the delete with
// restore.plan and restore.apply, checks the text, then unregisters the
// folder with its history and removes it. It never touches the user's own
// folders. A cleanup that the daemon could not finish (it dropped, or VS
// Code closed) is kept as pending and done at the next connection (T1.7.7
// review S1). Free of `vscode`; the extension passes callbacks for the UI.
import { mkdirSync, mkdtempSync, readFileSync, rmSync, unlinkSync, writeFileSync } from "node:fs";
import * as path from "node:path";

import { RpcError } from "./daemon/rpc";
import {
  ErrorCode,
  Method,
  type CheckpointBarrierParams,
  type CheckpointBarrierResult,
  type RestoreApplyParams,
  type RestoreApplyResult,
  type RestorePlanParams,
  type RestorePlanResult,
  type TimelineAction,
  type TimelineListParams,
  type TimelineListResult,
  type UnsupportedFilesystemData,
  type WorkspaceRegisterParams,
  type WorkspaceRegisterResult,
  type WorkspaceUnregisterParams,
  type WorkspaceUnregisterResult,
} from "./protocol";
import { registrationRefusal } from "./register";

export const DEMO_PREFIX = "rewindspace-demo-";
export const DEMO_FILE = "demo.txt";
export const DEMO_TEXT = "This line was saved, deleted and restored by the Rewindspace restore demo.\n";
/** How long the demo waits for an action to reach the Timeline, for the restored file and for the cleanup. */
export const DEMO_WAIT_MS = 20_000;
export const DEMO_POLL_MS = 250;
/** The T1.7.8 copy for a daemon that is not reachable. */
export const NOT_REACHABLE = "Rewindspace cannot reach its background service. Try again in a moment.";

/** The file operations of the demo, all inside the folder it creates. */
export interface DemoFs {
  /** Creates a new folder under parent whose name starts with prefix and returns its path. */
  mkdtemp(parent: string, prefix: string): string;
  write(file: string, text: string): void;
  /** The text of file, or undefined when it does not exist. */
  read(file: string): string | undefined;
  remove(file: string): void;
  removeTree(dir: string): void;
}

/** A demo workspace whose unregister and folder removal are not done yet. */
export interface DemoRecord {
  workspace_id: string;
  root: string;
}

/** The pending demo workspaces, kept across sessions (globalState). */
export interface DemoPending {
  list(): DemoRecord[];
  save(records: DemoRecord[]): Promise<void>;
}

/** The pending records in a stored value; anything else in it (another shape, an older version) is left out. */
export function demoRecords(v: unknown): DemoRecord[] {
  if (!Array.isArray(v)) return [];
  return v.filter(
    (r): r is DemoRecord =>
      typeof r === "object" &&
      r !== null &&
      typeof (r as Partial<DemoRecord>).workspace_id === "string" &&
      typeof (r as Partial<DemoRecord>).root === "string",
  );
}

export interface DemoDeps {
  request<R>(method: string, params: unknown, timeoutMs?: number): Promise<R>;
  connected(): boolean;
  /** The folder to create the demo folder in: os.tmpdir(), never one of the user's folders (review nit 6). */
  tempDir(): string;
  fs: DemoFs;
  pending: DemoPending;
  sleep(ms: number): Promise<void>;
  now(): number;
  progress(message: string): void;
  info(message: string): void;
  error(message: string): void;
}

export const nodeDemoFs: DemoFs = {
  mkdtemp: (parent, prefix) => {
    mkdirSync(parent, { recursive: true });
    return mkdtempSync(path.join(parent, prefix));
  },
  write: (file, text) => {
    writeFileSync(file, text);
  },
  read: (file) => {
    try {
      return readFileSync(file, "utf8");
    } catch (err) {
      if ((err as NodeJS.ErrnoException).code === "ENOENT") return undefined;
      throw err;
    }
  },
  remove: (file) => {
    unlinkSync(file);
  },
  removeTree: (dir) => {
    rmSync(dir, { recursive: true, force: true });
  },
};

type Step = "protect" | "save" | "delete" | "find" | "plan" | "restore" | "check";

const STEP_WORDS: Record<Step, string> = {
  protect: "protecting the demo folder",
  save: "saving demo.txt",
  delete: "deleting demo.txt",
  find: "finding the delete on the Timeline",
  plan: "planning the restore",
  restore: "restoring demo.txt",
  check: "checking demo.txt",
};

/** Runs the demo; true when demo.txt came back with its text. It always cleans up what it created. */
export async function runDemo(d: DemoDeps): Promise<boolean> {
  if (!d.connected()) {
    d.error(NOT_REACHABLE);
    return false;
  }
  let step: Step = "protect";
  let root: string | undefined;
  let id: string | undefined;
  let failure: string | undefined;
  // A message that stands alone, without the cleanup sentence when the cleanup worked.
  let plain = false;
  try {
    d.progress("Protecting a temporary folder");
    root = d.fs.mkdtemp(d.tempDir(), DEMO_PREFIX);
    id = await register(d, root);
    await barrier(d, id);
    const file = path.join(root, DEMO_FILE);

    step = "save";
    d.progress("Saving demo.txt");
    d.fs.write(file, DEMO_TEXT);
    await barrier(d, id);
    // The delete must be an action of its own, so the demo waits for the save's.
    await waitAction(d, id, (a) => a.path === DEMO_FILE && a.created > 0);

    step = "delete";
    d.progress("Deleting demo.txt");
    d.fs.remove(file);
    await barrier(d, id);

    step = "find";
    d.progress("Finding the delete on the Timeline");
    const deleted = await waitAction(d, id, (a) => a.path === DEMO_FILE && a.deleted > 0);

    step = "plan";
    d.progress("Planning the restore");
    const plan = await d.request<RestorePlanResult>(Method.RestorePlan, {
      workspace_id: id,
      kind: "action_undo",
      action_id: deleted.action_id,
    } satisfies RestorePlanParams);
    if (!plan.items_preview.some((i) => i.path === DEMO_FILE && i.change === "write")) {
      const why = plan.not_restorable.find((p) => p.path === DEMO_FILE)?.reason;
      throw new Error(why === undefined ? "the plan does not restore demo.txt" : `demo.txt cannot be restored (${why})`);
    }

    step = "restore";
    d.progress("Restoring demo.txt");
    await d.request<RestoreApplyResult>(Method.RestoreApply, {
      plan_id: plan.plan_id,
      conflict_policy: "skip",
    } satisfies RestoreApplyParams);

    step = "check";
    const deadline = d.now() + DEMO_WAIT_MS;
    let text = d.fs.read(file);
    while (text !== DEMO_TEXT && d.now() < deadline) {
      await d.sleep(DEMO_POLL_MS);
      text = d.fs.read(file);
    }
    if (text === undefined) throw new Error("demo.txt is not back");
    if (text !== DEMO_TEXT) throw new Error("demo.txt came back with other text");
  } catch (err) {
    const known = knownFailure(d, err, step, root ?? "");
    plain = known !== undefined;
    failure = known ?? `The restore demo stopped while ${STEP_WORDS[step]}: ${reason(err)}.`;
  }

  d.progress("Removing the temporary folder");
  const left = await cleanUp(d, root, id);
  const tail = cleanupSentence(left, root ?? "");
  if (failure !== undefined) {
    d.error(plain && tail === undefined ? failure : `${failure} ${tail ?? "The temporary demo folder was removed."}`);
    return false;
  }
  if (tail !== undefined) d.error(tail);
  d.info(
    `Restore demo done: demo.txt was saved, deleted, then restored with the same text.${tail === undefined ? " The temporary demo folder was removed." : ""}`,
  );
  return true;
}

/**
 * The copy for a failure the user can act on, which stands alone: the
 * service not reachable (T1.7.8), the temporary folder's filesystem or the
 * store refused by registration (the registrar's copy, review S2), protection
 * of the demo folder paused (review nit 8), or another restore running.
 */
function knownFailure(d: DemoDeps, err: unknown, step: Step, root: string): string | undefined {
  if (!(err instanceof RpcError)) return d.connected() ? undefined : NOT_REACHABLE;
  if (step === "protect") {
    if (err.code === ErrorCode.UnsupportedFilesystem) {
      const why = (err.data as Partial<UnsupportedFilesystemData> | undefined)?.reason ?? "its filesystem is not supported";
      // The first sentence: the copy's advice to move the project is not for the demo.
      return `The restore demo cannot run on this system's temporary folder: ${why.split(". ")[0]?.replace(/\.$/, "") ?? why}.`;
    }
    const refusal = registrationRefusal(err, root);
    if (refusal !== undefined) return refusal.text;
  }
  if (err.code === ErrorCode.WorkspacePaused) return "The restore demo stopped: protection is paused for the demo folder.";
  if (err.code === ErrorCode.RestoreInProgress) return "The restore demo stopped: another restore of the demo folder is running.";
  return undefined;
}

/**
 * Registers the demo folder with secret files excluded (the quiet default:
 * the demo never asks the secret question), and keeps it as pending until
 * its cleanup is done, so a cleanup lost with the connection or with VS Code
 * is done at the next connection (review S1).
 */
async function register(d: DemoDeps, root: string): Promise<string> {
  const r = await d.request<WorkspaceRegisterResult>(Method.WorkspaceRegister, {
    root,
    protect_secrets: false,
  } satisfies WorkspaceRegisterParams);
  await d.pending.save([...d.pending.list(), { workspace_id: r.workspace_id, root }]);
  return r.workspace_id;
}

async function barrier(d: DemoDeps, id: string): Promise<void> {
  await d.request<CheckpointBarrierResult>(
    Method.CheckpointBarrier,
    { workspace_id: id, timeout_ms: 0 } satisfies CheckpointBarrierParams,
    10_000,
  );
}

/** Polls the Timeline until an action matches; the Timeline lists an action once it closes. */
async function waitAction(d: DemoDeps, id: string, match: (a: TimelineAction) => boolean): Promise<TimelineAction> {
  const deadline = d.now() + DEMO_WAIT_MS;
  for (;;) {
    const page = await d.request<TimelineListResult>(Method.TimelineList, {
      workspace_id: id,
      limit: 50,
    } satisfies TimelineListParams);
    const found = page.actions.find(match);
    if (found !== undefined) return found;
    if (d.now() >= deadline) throw new Error(`it did not reach the Timeline within ${String(DEMO_WAIT_MS / 1000)} s`);
    await d.sleep(DEMO_POLL_MS);
  }
}

/** What the cleanup could not do: undefined fields went fine. */
interface Left {
  /** Why the workspace is still registered with its history. */
  history?: string;
  /** Why the folder is still on disk. */
  folder?: string;
}

/**
 * Unregisters the demo workspace and deletes its history, waiting while a
 * restore of it is still being applied, then removes the folder. A workspace
 * it could not unregister stays pending for the next connection.
 */
async function cleanUp(d: DemoDeps, root: string | undefined, id: string | undefined): Promise<Left> {
  const left: Left = {};
  if (id !== undefined) {
    const deadline = d.now() + DEMO_WAIT_MS;
    for (;;) {
      try {
        await d.request<WorkspaceUnregisterResult>(Method.WorkspaceUnregister, {
          workspace_id: id,
          keep_history: false,
        } satisfies WorkspaceUnregisterParams);
        await d.pending.save(d.pending.list().filter((r) => r.workspace_id !== id));
        break;
      } catch (err) {
        const busy =
          err instanceof RpcError && (err.code === ErrorCode.RestoreApplying || err.code === ErrorCode.RestoreInProgress);
        if (!busy || d.now() >= deadline) {
          left.history = reason(err);
          break;
        }
        await d.sleep(DEMO_POLL_MS);
      }
    }
  }
  if (root !== undefined) {
    try {
      d.fs.removeTree(root);
    } catch (err) {
      left.folder = reason(err);
    }
  }
  return left;
}

/** The sentence for what the cleanup left, or undefined when it left nothing (review S1). */
function cleanupSentence(left: Left, root: string): string | undefined {
  if (left.history !== undefined && left.folder !== undefined) {
    return `Rewindspace could not remove the temporary demo folder ${root} or its history yet, and tries again when it next reaches its background service.`;
  }
  if (left.history !== undefined) {
    return "The temporary demo folder was removed; its history is deleted when Rewindspace next reaches its background service.";
  }
  if (left.folder !== undefined) return `Rewindspace could not remove the temporary demo folder ${root}: ${left.folder}.`;
  return undefined;
}

/**
 * Finishes the cleanup of the demo workspaces left pending by a run that
 * lost the daemon or VS Code (review S1): unregisters each with its history
 * and removes its folder. A workspace the daemon no longer knows (-32602) is
 * done; any other failure keeps it for the next connection. Only a folder
 * named by the demo is removed.
 */
export async function cleanPendingDemos(d: Pick<DemoDeps, "request" | "fs" | "pending">): Promise<void> {
  const records = d.pending.list();
  if (records.length === 0) return;
  const keep: DemoRecord[] = [];
  for (const r of records) {
    try {
      await d.request<WorkspaceUnregisterResult>(Method.WorkspaceUnregister, {
        workspace_id: r.workspace_id,
        keep_history: false,
      } satisfies WorkspaceUnregisterParams);
    } catch (err) {
      if (!(err instanceof RpcError && err.code === ErrorCode.InvalidParams)) {
        keep.push(r);
        continue;
      }
    }
    if (path.basename(r.root).startsWith(DEMO_PREFIX)) {
      try {
        d.fs.removeTree(r.root);
      } catch {
        // Left in the temporary folder, which the system clears.
      }
    }
  }
  await d.pending.save(keep);
}

/** One demo at a time (review nit 10): start gives undefined while a run is going on. */
export class DemoRunner {
  private busy = false;

  get running(): boolean {
    return this.busy;
  }

  start<T>(work: () => Promise<T>): Promise<T> | undefined {
    if (this.busy) return undefined;
    this.busy = true;
    return work().finally(() => {
      this.busy = false;
    });
  }
}

function reason(err: unknown): string {
  return (err instanceof Error ? err.message : String(err)).replace(/\.$/, "");
}
