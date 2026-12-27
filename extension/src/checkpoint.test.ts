import { readFileSync } from "node:fs";
import * as path from "node:path";

import { describe, expect, it, vi } from "vitest";

import { type CheckpointDeps, createCheckpoint } from "./checkpoint";
import { RpcError } from "./daemon/rpc";
import { type BarrierGap, type CheckpointCreateResult, ErrorCode, Method } from "./protocol";

const app = { name: "app", path: "/home/dev/app" };
const api = { name: "api", path: "/home/dev/api" };
const docs = { name: "docs", path: "/home/dev/docs" };
const ids: Record<string, string> = { [app.path]: "id-app", [api.path]: "id-api" };

/** The client timeout of checkpoint.create: well above the daemon's 5 s barrier and its store write (review B1). */
const TIMEOUT = 30_000;

const OK = { checkpoint_id: 7, seq: 42, barrier_ok: true, gaps: [] } satisfies CheckpointCreateResult;

function deps(
  o: {
    folders?: (typeof app)[];
    active?: string;
    picked?: typeof app;
    label?: string | undefined;
    result?: CheckpointCreateResult;
    fail?: Error;
  } = {},
) {
  const request = vi.fn((method: string) => {
    if (o.fail !== undefined) return Promise.reject(o.fail);
    if (method === Method.WorkspaceStatus) return Promise.resolve({ state: "paused", paused_at: 1 });
    if (method === Method.WorkspaceResume) return Promise.resolve({ state: "catching_up" });
    return Promise.resolve(o.result ?? OK);
  });
  const d = {
    folders: () => o.folders ?? [app],
    workspaceId: (p: string) => ids[p],
    connected: () => true,
    remembered: () => false,
    activeFolder: () => o.active,
    pick: vi.fn((folders: readonly (typeof app)[]) => Promise.resolve(o.picked ?? folders[0])),
    input: vi.fn(() => Promise.resolve("label" in o ? o.label : "before refactor")),
    request: request as unknown as CheckpointDeps["request"],
    info: vi.fn((_message: string, _buttons: readonly string[]) => Promise.resolve<string | undefined>(undefined)),
    warn: vi.fn(),
    error: vi.fn(),
    refresh: vi.fn(() => Promise.resolve()),
    progress: vi.fn((_title: string, task: () => Promise<CheckpointCreateResult>) => task()),
    inFlight: new Set<string>(),
  };
  return { d, request };
}

describe("createCheckpoint", () => {
  it("asks for a label and passes it to checkpoint.create for the folder of a single-root window", async () => {
    const { d, request } = deps();
    await createCheckpoint(d);
    expect(d.pick).not.toHaveBeenCalled();
    expect(d.input).toHaveBeenCalledWith("Label of the checkpoint of app (optional)", "For example: before the refactor");
    expect(request).toHaveBeenCalledTimes(1);
    expect(request).toHaveBeenCalledWith(Method.CheckpointCreate, { workspace_id: "id-app", label: "before refactor" }, TIMEOUT);
  });

  it("waits well past the daemon's 5 s barrier for checkpoint.create (review B1)", async () => {
    const { d, request } = deps();
    await createCheckpoint(d);
    const call = request.mock.calls[0] as unknown[] | undefined;
    expect(call?.[0]).toBe(Method.CheckpointCreate);
    expect(call?.[2]).toBe(TIMEOUT);
  });

  it("names the level checkpoint when the barrier held, and refreshes the Timeline", async () => {
    const { d } = deps();
    await createCheckpoint(d);
    expect(d.info).toHaveBeenCalledWith('Created checkpoint "before refactor" for app. Level: checkpoint.', []);
    expect(d.warn).not.toHaveBeenCalled();
    expect(d.error).not.toHaveBeenCalled();
    expect(d.refresh).toHaveBeenCalledTimes(1);
  });

  it("takes an empty label, and one of white space only, as no label", async () => {
    for (const label of ["", "   "]) {
      const { d, request } = deps({ label });
      await createCheckpoint(d);
      expect(request).toHaveBeenCalledWith(Method.CheckpointCreate, { workspace_id: "id-app", label }, TIMEOUT);
      expect(d.info).toHaveBeenCalledWith("Created a checkpoint for app. Level: checkpoint.", []);
    }
  });

  it("does nothing when the InputBox is dismissed", async () => {
    const { d, request } = deps({ label: undefined });
    await createCheckpoint(d);
    expect(request).not.toHaveBeenCalled();
    expect(d.info).not.toHaveBeenCalled();
    expect(d.refresh).not.toHaveBeenCalled();
  });

  it("acts on the folder of the active editor in a multi-root window without asking", async () => {
    const { d, request } = deps({ folders: [app, api], active: api.path });
    await createCheckpoint(d);
    expect(d.pick).not.toHaveBeenCalled();
    expect(d.input).toHaveBeenCalledWith("Label of the checkpoint of api (optional)", "For example: before the refactor");
    expect(request).toHaveBeenCalledWith(Method.CheckpointCreate, { workspace_id: "id-api", label: "before refactor" }, TIMEOUT);
  });

  it("asks with a QuickPick of the registered folders in a multi-root window with no active editor", async () => {
    const { d, request } = deps({ folders: [app, docs, api], picked: api });
    await createCheckpoint(d);
    expect(d.pick).toHaveBeenCalledWith([app, api], "Create a checkpoint of which folder?");
    expect(request).toHaveBeenCalledWith(Method.CheckpointCreate, { workspace_id: "id-api", label: "before refactor" }, TIMEOUT);
  });

  it("asks nothing more when the QuickPick is dismissed", async () => {
    const { d, request } = deps({ folders: [app, api] });
    d.pick.mockResolvedValueOnce(undefined);
    await createCheckpoint(d);
    expect(d.input).not.toHaveBeenCalled();
    expect(request).not.toHaveBeenCalled();
  });

  it("explains when no folder of the window is protected, as Pause Protection does", async () => {
    const { d, request } = deps({ folders: [docs] });
    await createCheckpoint(d);
    expect(d.input).not.toHaveBeenCalled();
    expect(request).not.toHaveBeenCalled();
    expect(d.info).toHaveBeenCalledWith("Rewindspace does not protect any folder of this window.", []);
  });

  it("names the level best-effort and lists the gaps in the Barrier gap copy when the barrier did not hold", async () => {
    const gaps: BarrierGap[] = [
      { path: "secret", reason: "permission_denied" },
      { path: "deep/tree", reason: "scan_failed" },
      { path: "mnt/share", reason: "unsupported_filesystem", fs_type: "fuse" },
      { path: "build/out.log", reason: "young" },
      { reason: "timeout" },
    ];
    const { d } = deps({ result: { ...OK, barrier_ok: false, gaps } });
    await createCheckpoint(d);
    expect(d.info).not.toHaveBeenCalled();
    expect(d.warn).toHaveBeenCalledWith(
      'Created checkpoint "before refactor" for app. Level: best-effort. ' +
        "Checkpoint incomplete: secret could not be read (permission denied). " +
        "Checkpoint incomplete: deep/tree could not be scanned. " +
        "Checkpoint incomplete: mnt/share is on an unsupported filesystem (fuse). " +
        "Checkpoint incomplete: build/out.log changed moments ago and could not be checked again in time. " +
        "Checkpoint incomplete: the workspace was not fully checked in time.",
    );
    expect(d.refresh).toHaveBeenCalledTimes(1);
  });

  it("names the folder for a gap on its root (review nit 1)", async () => {
    const gaps: BarrierGap[] = [
      { path: ".", reason: "scan_failed" },
      { path: ".", reason: "unsupported_filesystem", fs_type: "fuse" },
    ];
    const { d } = deps({ label: "", result: { ...OK, barrier_ok: false, gaps } });
    await createCheckpoint(d);
    expect(d.warn).toHaveBeenCalledWith(
      "Created a checkpoint for app. Level: best-effort. " +
        "Checkpoint incomplete: app could not be scanned. " +
        "Checkpoint incomplete: app is on an unsupported filesystem (fuse).",
    );
  });

  it("shows progress while checkpoint.create runs (review nit 2)", async () => {
    const { d, request } = deps();
    d.progress.mockImplementationOnce(async (_title: string, task: () => Promise<CheckpointCreateResult>) => {
      expect(request).not.toHaveBeenCalled();
      const r = await task();
      expect(request).toHaveBeenCalledTimes(1);
      return r;
    });
    await createCheckpoint(d);
    expect(d.progress).toHaveBeenCalledWith("Creating a checkpoint of app...", expect.any(Function));
    expect(request).toHaveBeenCalledTimes(1);
  });

  it("ignores a second run for the same folder while one is in flight, not one for another folder (review nit 2)", async () => {
    const { d, request } = deps({ folders: [app, api] });
    let finish: (r: CheckpointCreateResult) => void = () => undefined;
    request.mockImplementationOnce(
      () =>
        new Promise<CheckpointCreateResult>((resolve) => {
          finish = resolve;
        }),
    );
    const first = createCheckpoint(d);
    await vi.waitFor(() => {
      expect(request).toHaveBeenCalledTimes(1);
    });
    // app again: ignored before the label is asked.
    await createCheckpoint(d);
    expect(d.input).toHaveBeenCalledTimes(1);
    expect(request).toHaveBeenCalledTimes(1);
    // api: created.
    d.pick.mockResolvedValueOnce(api);
    await createCheckpoint(d);
    expect(request).toHaveBeenLastCalledWith(Method.CheckpointCreate, { workspace_id: "id-api", label: "before refactor" }, TIMEOUT);
    finish(OK);
    await first;
    // Once it is done, app can be checkpointed again.
    await createCheckpoint(d);
    expect(request).toHaveBeenCalledTimes(3);
    expect(request).toHaveBeenLastCalledWith(Method.CheckpointCreate, { workspace_id: "id-app", label: "before refactor" }, TIMEOUT);
  });

  it("lists at most 5 gaps, then and {n} more", async () => {
    const gaps: BarrierGap[] = Array.from({ length: 7 }, (_, i) => ({ path: `d${String(i)}`, reason: "scan_failed" }));
    const { d } = deps({ label: "", result: { ...OK, barrier_ok: false, gaps } });
    await createCheckpoint(d);
    expect(d.warn).toHaveBeenCalledWith(
      "Created a checkpoint for app. Level: best-effort. " +
        [0, 1, 2, 3, 4].map((i) => `Checkpoint incomplete: d${String(i)} could not be scanned.`).join(" ") +
        " and 2 more.",
    );
  });

  it("shows the paused refusal with Resume, which resumes the folder, and refreshes nothing", async () => {
    const fail = new RpcError(ErrorCode.WorkspacePaused, "workspace_paused", { workspace_id: "id-app", paused_at: 1 });
    const { d, request } = deps({ fail });
    d.info.mockImplementationOnce(() => Promise.resolve("Resume"));
    await createCheckpoint(d);
    expect(d.info).toHaveBeenCalledWith("Protection is paused for app, so no checkpoint was created.", ["Resume"]);
    expect(d.error).not.toHaveBeenCalled();
    expect(d.refresh).not.toHaveBeenCalled();
    await vi.waitFor(() => {
      expect(request).toHaveBeenCalledWith(Method.WorkspaceStatus, { workspace_id: "id-app" });
    });
  });

  it("shows the daemon's reason when it refuses the label", async () => {
    const fail = new RpcError(ErrorCode.InvalidParams, "label holds a control character");
    const { d } = deps({ label: "a\u0007b", fail });
    await createCheckpoint(d);
    expect(d.error).toHaveBeenCalledWith("Rewindspace could not create a checkpoint for app: label holds a control character");
    expect(d.info).not.toHaveBeenCalled();
    expect(d.refresh).not.toHaveBeenCalled();
  });

  it("resolves while its message is still open", async () => {
    const { d } = deps();
    d.info.mockReturnValue(new Promise<undefined>(() => undefined));
    await createCheckpoint(d);
    expect(d.info).toHaveBeenCalledWith('Created checkpoint "before refactor" for app. Level: checkpoint.', []);
    expect(d.refresh).toHaveBeenCalledTimes(1);
  });
});

describe("package.json (T1.7.9)", () => {
  it("contributes Create Checkpoint", () => {
    const pkg = JSON.parse(readFileSync(path.join(import.meta.dirname, "..", "package.json"), "utf8")) as {
      contributes?: { commands?: unknown[] };
    };
    expect(pkg.contributes?.commands ?? []).toContainEqual({
      command: "rewindspace.createCheckpoint",
      title: "Create Checkpoint",
      category: "Rewindspace",
    });
  });
});
