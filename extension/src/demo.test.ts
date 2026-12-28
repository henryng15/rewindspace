// The restore demo of the walkthrough (T1.7.7) with a fake daemon and a fake
// filesystem: the order of its steps, and the cleanup on every way out.
import { describe, expect, it } from "vitest";

import { RpcError } from "./daemon/rpc";
import {
  DEMO_FILE,
  DEMO_PREFIX,
  DEMO_TEXT,
  NOT_REACHABLE,
  type DemoDeps,
  type DemoRecord,
  DemoRunner,
  cleanPendingDemos,
  demoRecords,
  runDemo,
} from "./demo";
import { ErrorCode, Method, type TimelineAction } from "./protocol";

const ID = "0123456789abcdef0123456789abcdef";

function action(over: Partial<TimelineAction>): TimelineAction {
  return {
    action_id: 1,
    kind: "external_burst",
    label: "",
    started_seq: 1,
    ended_seq: 1,
    started_at_ms: 0,
    ended_at_ms: 0,
    files: 1,
    path: DEMO_FILE,
    created: 0,
    modified: 0,
    deleted: 0,
    bytes_changed: 10,
    risky: false, while_not_running: false,
    paused: false,
    ...over,
  };
}

interface Fake {
  deps: DemoDeps;
  log: string[];
  files: Map<string, string>;
  infos: string[];
  errors: string[];
  /** The pending demo workspaces (globalState in the extension). */
  pending: DemoRecord[];
  setPending(records: DemoRecord[]): void;
  /** Answers a method; the default answers follow a demo that works. */
  answer: Map<string, (params: Record<string, unknown>) => unknown>;
}

function fake(): Fake {
  const log: string[] = [];
  const files = new Map<string, string>();
  const infos: string[] = [];
  const errors: string[] = [];
  const store = { pending: [] as DemoRecord[] };
  let clock = 0;
  let dirs = 0;
  let created = false;
  let deleted = false;
  let lastFile = "";
  const answer = new Map<string, (params: Record<string, unknown>) => unknown>([
    [Method.WorkspaceRegister, () => ({ workspace_id: ID })],
    [Method.CheckpointBarrier, () => ({ checkpoint_id: 1, barrier_ok: true, duration_ms: 1, gaps: [] })],
    [
      Method.TimelineList,
      () => ({
        actions: [
          ...(deleted ? [action({ action_id: 2, deleted: 1 })] : []),
          ...(created ? [action({ action_id: 1, created: 1 })] : []),
        ],
      }),
    ],
    [
      Method.RestorePlan,
      () => ({
        plan_id: "p1",
        summary: { files: 1, bytes: 10, deletes: 0 },
        paused_action: false,
        items_preview: [{ path: DEMO_FILE, change: "write" }],
        not_restorable: [],
        uncovered: [],
      }),
    ],
    [
      Method.RestoreApply,
      () => {
        files.set(lastFile, DEMO_TEXT);
        return { restore_id: 7 };
      },
    ],
    [Method.WorkspaceUnregister, () => ({})],
  ]);
  const deps: DemoDeps = {
    request: <R>(method: string, params: unknown) => {
      const p = params as Record<string, unknown>;
      log.push(`${method} ${JSON.stringify(p)}`);
      try {
        return Promise.resolve(answer.get(method)?.(p) as R);
      } catch (err) {
        return Promise.reject(err as Error);
      }
    },
    connected: () => true,
    tempDir: () => "/tmp",
    pending: {
      list: () => [...store.pending],
      save: (records) => {
        log.push(`pending ${JSON.stringify(records.map((r) => r.workspace_id))}`);
        store.pending = [...records];
        return Promise.resolve();
      },
    },
    fs: {
      mkdtemp: (parent, prefix) => {
        dirs++;
        const dir = `${parent}/${prefix}${String(dirs)}`;
        log.push(`mkdtemp ${dir}`);
        return dir;
      },
      write: (file, text) => {
        log.push(`write ${file}`);
        lastFile = file;
        files.set(file, text);
        created = true;
      },
      read: (file) => files.get(file),
      remove: (file) => {
        log.push(`remove ${file}`);
        files.delete(file);
        deleted = true;
      },
      removeTree: (dir) => {
        log.push(`removeTree ${dir}`);
      },
    },
    sleep: (ms) => {
      clock += ms;
      return Promise.resolve();
    },
    now: () => clock,
    progress: () => undefined,
    info: (m) => infos.push(m),
    error: (m) => errors.push(m),
  };
  return {
    deps,
    log,
    files,
    infos,
    errors,
    answer,
    get pending() {
      return store.pending;
    },
    setPending: (records) => {
      store.pending = [...records];
    },
  };
}

const root = `/tmp/${DEMO_PREFIX}1`;

describe("restore demo (T1.7.7)", () => {
  it("saves, deletes, undoes the delete, checks the text, then unregisters and removes the folder", async () => {
    const f = fake();
    expect(await runDemo(f.deps)).toBe(true);
    expect(f.log).toEqual([
      `mkdtemp ${root}`,
      `${Method.WorkspaceRegister} {"root":"${root}","protect_secrets":false}`,
      `pending ["${ID}"]`,
      `${Method.CheckpointBarrier} {"workspace_id":"${ID}","timeout_ms":0}`,
      `write ${root}/${DEMO_FILE}`,
      `${Method.CheckpointBarrier} {"workspace_id":"${ID}","timeout_ms":0}`,
      `${Method.TimelineList} {"workspace_id":"${ID}","limit":50}`,
      `remove ${root}/${DEMO_FILE}`,
      `${Method.CheckpointBarrier} {"workspace_id":"${ID}","timeout_ms":0}`,
      `${Method.TimelineList} {"workspace_id":"${ID}","limit":50}`,
      `${Method.RestorePlan} {"workspace_id":"${ID}","kind":"action_undo","action_id":2}`,
      `${Method.RestoreApply} {"plan_id":"p1","conflict_policy":"skip"}`,
      `${Method.WorkspaceUnregister} {"workspace_id":"${ID}","keep_history":false}`,
      `pending []`,
      `removeTree ${root}`,
    ]);
    expect(f.pending).toEqual([]);
    expect(f.infos).toEqual([
      "Restore demo done: demo.txt was saved, deleted, then restored with the same text. The temporary demo folder was removed.",
    ]);
    expect(f.errors).toEqual([]);
  });

  it("waits for the restored file and polls the Timeline until the action is listed", async () => {
    const f = fake();
    let lists = 0;
    const list = f.answer.get(Method.TimelineList);
    f.answer.set(Method.TimelineList, (p) => (++lists < 3 ? { actions: [] } : list?.(p)));
    let reads = 0;
    const read = f.deps.fs.read.bind(f.deps.fs);
    f.deps.fs.read = (file) => (++reads < 4 ? undefined : read(file));
    expect(await runDemo(f.deps)).toBe(true);
    expect(lists).toBeGreaterThanOrEqual(4);
    expect(reads).toBe(4);
  });

  it("cleans up and names the step when a call fails", async () => {
    const f = fake();
    f.answer.set(Method.RestorePlan, () => {
      throw new RpcError(ErrorCode.InternalError, "disk full");
    });
    expect(await runDemo(f.deps)).toBe(false);
    expect(f.log.slice(-3)).toEqual([
      `${Method.WorkspaceUnregister} {"workspace_id":"${ID}","keep_history":false}`,
      `pending []`,
      `removeTree ${root}`,
    ]);
    expect(f.errors).toEqual([
      "The restore demo stopped while planning the restore: disk full. The temporary demo folder was removed.",
    ]);
    expect(f.infos).toEqual([]);
  });

  it("fails when demo.txt does not come back, or comes back with other text, and still cleans up", async () => {
    const gone = fake();
    gone.answer.set(Method.RestoreApply, () => ({ restore_id: 7 }));
    expect(await runDemo(gone.deps)).toBe(false);
    expect(gone.errors).toEqual([
      "The restore demo stopped while checking demo.txt: demo.txt is not back. The temporary demo folder was removed.",
    ]);
    expect(gone.log.at(-1)).toBe(`removeTree ${root}`);

    const other = fake();
    other.answer.set(Method.RestoreApply, () => {
      other.files.set(`${root}/${DEMO_FILE}`, "other\n");
      return { restore_id: 7 };
    });
    expect(await runDemo(other.deps)).toBe(false);
    expect(other.errors[0]).toMatch(/^The restore demo stopped while checking demo.txt: demo.txt came back with other text\./);
  });

  it("fails when the plan does not restore demo.txt, with the daemon's reason", async () => {
    const f = fake();
    f.answer.set(Method.RestorePlan, () => ({
      plan_id: "p1",
      summary: { files: 0, bytes: 0, deletes: 0 },
      paused_action: false,
      items_preview: [],
      not_restorable: [{ path: DEMO_FILE, reason: "never_captured" }],
      uncovered: [],
    }));
    expect(await runDemo(f.deps)).toBe(false);
    expect(f.log).not.toContain(`${Method.RestoreApply} {"plan_id":"p1","conflict_policy":"skip"}`);
    expect(f.errors[0]).toMatch(/^The restore demo stopped while planning the restore: demo.txt cannot be restored \(never_captured\)\./);
  });

  it("times out when the delete never reaches the Timeline, and cleans up", async () => {
    const f = fake();
    f.answer.set(Method.TimelineList, () => ({ actions: [] }));
    expect(await runDemo(f.deps)).toBe(false);
    expect(f.errors[0]).toMatch(/^The restore demo stopped while saving demo.txt: it did not reach the Timeline within 20 s\./);
    expect(f.log.at(-1)).toBe(`removeTree ${root}`);
  });

  it("says the service is not reachable and creates nothing", async () => {
    const f = fake();
    f.deps.connected = () => false;
    expect(await runDemo(f.deps)).toBe(false);
    expect(f.log).toEqual([]);
    expect(f.errors).toEqual([NOT_REACHABLE]);
  });

  it("unregisters again while the restore is still being applied", async () => {
    const f = fake();
    let tries = 0;
    f.answer.set(Method.WorkspaceUnregister, () => {
      if (++tries < 3) throw new RpcError(ErrorCode.RestoreApplying, "restore applying");
      return {};
    });
    expect(await runDemo(f.deps)).toBe(true);
    expect(tries).toBe(3);
    expect(f.errors).toEqual([]);
  });

  it("gives the reason when registration refuses the temporary folder's filesystem, and creates nothing else", async () => {
    const f = fake();
    // The daemon's real error (internal/daemon/register.go): a bare code, the copy in the data.
    f.answer.set(Method.WorkspaceRegister, (p) => {
      throw new RpcError(ErrorCode.UnsupportedFilesystem, "unsupported_filesystem", {
        root: p.root,
        fs_type: "tmpfs",
        reason:
          "Rewindspace has not been tested on tmpfs and cannot promise that it sees every change there. Move the project to an ext4, btrfs or xfs folder, for example ~/projects.",
      });
    });
    expect(await runDemo(f.deps)).toBe(false);
    expect(f.log).toEqual([
      `mkdtemp ${root}`,
      `${Method.WorkspaceRegister} {"root":"${root}","protect_secrets":false}`,
      `removeTree ${root}`,
    ]);
    expect(f.errors).toEqual([
      "The restore demo cannot run on this system's temporary folder: Rewindspace has not been tested on tmpfs and cannot promise that it sees every change there.",
    ]);
    expect(f.pending).toEqual([]);
  });

  it("gives the registrar's copy for a damaged store or a store open to other users", async () => {
    const damaged = fake();
    damaged.answer.set(Method.WorkspaceRegister, () => {
      throw new RpcError(ErrorCode.StoreDamaged, "store_damaged", { reason: "store_toml_missing" });
    });
    expect(await runDemo(damaged.deps)).toBe(false);
    expect(damaged.errors).toEqual([
      "Rewindspace is not capturing changes: its history store is damaged (store.toml is missing or not valid). Nothing in it was changed.",
    ]);
    expect(damaged.log.at(-1)).toBe(`removeTree ${root}`);

    const open = fake();
    open.answer.set(Method.WorkspaceRegister, () => {
      throw new RpcError(ErrorCode.StorePermissions, "store_permissions", { path: "/home/u/.local/share/rewindspace" });
    });
    expect(await runDemo(open.deps)).toBe(false);
    expect(open.errors).toEqual([
      "Rewindspace refused its history store: /home/u/.local/share/rewindspace is open to other users or cannot be checked. Nothing in it was changed.",
    ]);
  });

  it("says the demo stopped when protection of the demo folder is paused, without offering to resume it", async () => {
    const f = fake();
    f.answer.set(Method.RestorePlan, () => {
      throw new RpcError(ErrorCode.WorkspacePaused, "workspace_paused", { workspace_id: ID });
    });
    expect(await runDemo(f.deps)).toBe(false);
    expect(f.errors).toEqual(["The restore demo stopped: protection is paused for the demo folder."]);
    expect(f.log.at(-1)).toBe(`removeTree ${root}`);
  });

  it("keeps the workspace pending when the daemon drops mid-run, and the next connection finishes the cleanup", async () => {
    const f = fake();
    let up = true;
    f.deps.connected = () => up;
    const request = f.deps.request.bind(f.deps);
    f.deps.request = <R>(method: string, params: unknown) => {
      if (!up) return Promise.reject(new Error("not connected to the background service"));
      if (method === Method.RestorePlan) {
        up = false;
        return Promise.reject(new Error("the connection closed"));
      }
      return request<R>(method, params);
    };
    expect(await runDemo(f.deps)).toBe(false);
    expect(f.errors).toEqual([
      `${NOT_REACHABLE} The temporary demo folder was removed; its history is deleted when Rewindspace next reaches its background service.`,
    ]);
    expect(f.log.at(-1)).toBe(`removeTree ${root}`);
    expect(f.pending).toEqual([{ workspace_id: ID, root }]);

    up = true;
    f.log.length = 0;
    await cleanPendingDemos(f.deps);
    expect(f.log).toEqual([
      `${Method.WorkspaceUnregister} {"workspace_id":"${ID}","keep_history":false}`,
      `removeTree ${root}`,
      `pending []`,
    ]);
  });

  it("says the history is deleted later when unregister fails, and the folder when its removal fails", async () => {
    const history = fake();
    history.answer.set(Method.WorkspaceUnregister, () => {
      throw new RpcError(ErrorCode.InternalError, "remove workspace: no space left on device");
    });
    expect(await runDemo(history.deps)).toBe(true);
    expect(history.errors).toEqual([
      "The temporary demo folder was removed; its history is deleted when Rewindspace next reaches its background service.",
    ]);
    expect(history.infos).toEqual(["Restore demo done: demo.txt was saved, deleted, then restored with the same text."]);
    expect(history.pending).toEqual([{ workspace_id: ID, root }]);

    const folder = fake();
    folder.deps.fs.removeTree = () => {
      throw new Error("EACCES: permission denied");
    };
    expect(await runDemo(folder.deps)).toBe(true);
    expect(folder.errors).toEqual([`Rewindspace could not remove the temporary demo folder ${root}: EACCES: permission denied.`]);
    expect(folder.pending).toEqual([]);
  });

  it("cleans pending workspaces: done when unregistered or unknown, kept on any other failure, removing only demo folders", async () => {
    const f = fake();
    const other = "fedcba9876543210fedcba9876543210";
    const gone = "00000000000000000000000000000000";
    f.setPending([
      { workspace_id: ID, root },
      { workspace_id: other, root: "/tmp/rewindspace-demo-2" },
      { workspace_id: gone, root: "/home/u/project" },
    ]);
    f.answer.set(Method.WorkspaceUnregister, (p) => {
      if (p.workspace_id === other) throw new RpcError(ErrorCode.RestoreApplying, "restore_applying");
      if (p.workspace_id === gone) throw new RpcError(ErrorCode.InvalidParams, `workspace_id ${gone} is not registered`);
      return {};
    });
    f.log.length = 0;
    await cleanPendingDemos(f.deps);
    expect(f.log).toEqual([
      `${Method.WorkspaceUnregister} {"workspace_id":"${ID}","keep_history":false}`,
      `removeTree ${root}`,
      `${Method.WorkspaceUnregister} {"workspace_id":"${other}","keep_history":false}`,
      `${Method.WorkspaceUnregister} {"workspace_id":"${gone}","keep_history":false}`,
      `pending ["${other}"]`,
    ]);
  });

  it("runs one demo at a time", async () => {
    const runner = new DemoRunner();
    let finish: (v: boolean) => void = () => undefined;
    const first = runner.start(() => new Promise<boolean>((resolve) => (finish = resolve)));
    expect(first).toBeDefined();
    expect(runner.running).toBe(true);
    expect(runner.start(() => Promise.resolve(true))).toBeUndefined();
    finish(true);
    expect(await first).toBe(true);
    expect(runner.running).toBe(false);
    // A run that fails frees the runner too.
    await expect(runner.start(() => Promise.reject(new Error("boom")))).rejects.toThrow("boom");
    expect(runner.running).toBe(false);
    expect(await runner.start(() => Promise.resolve(false))).toBe(false);
  });

  it("reads only well-formed pending records from the stored value", () => {
    expect(demoRecords(undefined)).toEqual([]);
    expect(demoRecords({ "/home/u/app": { decision: "protect" } })).toEqual([]);
    expect(demoRecords([{ workspace_id: ID, root }, { workspace_id: 1 }, null, "x"])).toEqual([{ workspace_id: ID, root }]);
  });
});
