import { describe, expect, it, vi } from "vitest";

import { CONNECTION_CLOSED, NotSentError, RpcError } from "./daemon/rpc";
import { ErrorCode, Method, type WorkspaceProbeResult } from "./protocol";
import { type Decision, type Folder, protectPrompt, Registrar, type RegisterDeps } from "./register";

const app: Folder = { name: "app", path: "/home/dev/app" };
const api: Folder = { name: "api", path: "/home/dev/api" };

const supported: WorkspaceProbeResult = {
  fs_type: "ext4",
  supported: true,
  estimate: { files: 3100, bytes: 47500000, dirs: 120, partial: false },
};

const PROTECT = "Protect this folder? About 3,100 files, 45.3 MiB.";
const SECRETS = "Protect secret files? They are stored encrypted on this machine only.";

interface Options {
  folders?: Folder[];
  probe?: WorkspaceProbeResult;
  /** Rejects the next probes, one error each. */
  probeErrors?: Error[];
  answers?: (message: string) => string | undefined;
  /** Replaces answers: a custom ask, for example one that never resolves. */
  ask?: (message: string) => Promise<string | undefined>;
  secretsSetting?: boolean | null;
  registerError?: Error;
  /** Rejects the next registrations, one error each. */
  registerErrors?: Error[];
  /** Rejects the next saves, one error each. */
  saveErrors?: Error[];
  decisions?: Record<string, Decision>;
}

/** A store of decisions shared across Registrars, as globalState is across sessions. */
function setup(o: Options = {}) {
  let store: Record<string, Decision> = { ...(o.decisions ?? {}) };
  const state = { folders: o.folders ?? [app], connected: true };
  const request = vi.fn((method: string, params: unknown) => {
    if (method === Method.WorkspaceProbe) {
      const err = o.probeErrors?.shift();
      return err === undefined ? Promise.resolve(o.probe ?? supported) : Promise.reject(err);
    }
    if (method === Method.WorkspaceRegister) {
      const err = o.registerErrors?.shift() ?? o.registerError;
      if (err !== undefined) return Promise.reject(err);
      const root = (params as { root: string }).root;
      return Promise.resolve({ workspace_id: `id:${root}` });
    }
    return Promise.reject(new Error(`unexpected ${method}`));
  });
  const deps = {
    folders: () => state.folders,
    connected: () => state.connected,
    request: request as unknown as RegisterDeps["request"],
    decisions: () => store,
    saveDecisions: vi.fn((d: Record<string, Decision>) => {
      const err = o.saveErrors?.shift();
      if (err !== undefined) return Promise.reject(err);
      store = { ...d };
      return Promise.resolve();
    }),
    protectSecrets: () => o.secretsSetting ?? null,
    ask: vi.fn(o.ask ?? ((message: string) => Promise.resolve(o.answers?.(message)))),
    warn: vi.fn(),
    error: vi.fn(),
    registered: vi.fn(() => Promise.resolve()),
  };
  return { deps, request, state, store: () => store, registrar: () => new Registrar(deps) };
}

function calls(request: ReturnType<typeof vi.fn>, method: string): unknown[] {
  return request.mock.calls.filter((c) => c[0] === method).map((c): unknown => c[1]);
}

const protectNo = (m: string) => (m === SECRETS ? "No" : "Protect");

describe("Registrar", () => {
  it("probes, offers, asks the secret question, registers and remembers (P1-FR-01, P1-FR-04)", async () => {
    const { deps, request, store, registrar } = setup({ answers: protectNo });
    const r = registrar();
    await r.sync();

    expect(calls(request, Method.WorkspaceProbe)).toEqual([{ root: app.path }]);
    expect(deps.ask).toHaveBeenNthCalledWith(1, PROTECT, ["Protect", "Not now", "Never"]);
    expect(deps.ask).toHaveBeenNthCalledWith(2, SECRETS, ["Yes", "No"]);
    expect(calls(request, Method.WorkspaceRegister)).toEqual([{ root: app.path, protect_secrets: false }]);
    expect(store()).toEqual({ [app.path]: { decision: "protect", protectSecrets: false } });
    expect(deps.registered).toHaveBeenCalledWith(app, `id:${app.path}`);
    expect(r.workspaceId(app.path)).toBe(`id:${app.path}`);
  });

  it("registers with protect_secrets true after Yes", async () => {
    const { request, store, registrar } = setup({ answers: (m) => (m === SECRETS ? "Yes" : "Protect") });
    await registrar().sync();

    expect(calls(request, Method.WorkspaceRegister)).toEqual([{ root: app.path, protect_secrets: true }]);
    expect(store()[app.path]).toEqual({ decision: "protect", protectSecrets: true });
  });

  it("keeps secret files excluded when the secret question is dismissed (spec 1.4)", async () => {
    const { request, store, registrar } = setup({ answers: (m) => (m === SECRETS ? undefined : "Protect") });
    await registrar().sync();

    expect(calls(request, Method.WorkspaceRegister)).toEqual([{ root: app.path, protect_secrets: false }]);
    expect(store()[app.path]).toEqual({ decision: "protect", protectSecrets: false });
  });

  it("does not ask the secret question when rewindspace.protectSecrets is set", async () => {
    const { deps, request, registrar } = setup({ answers: () => "Protect", secretsSetting: true });
    await registrar().sync();

    expect(deps.ask).toHaveBeenCalledTimes(1);
    expect(calls(request, Method.WorkspaceRegister)).toEqual([{ root: app.path, protect_secrets: true }]);
  });

  it("registers a folder answered Protect earlier without asking again", async () => {
    const { deps, request, registrar } = setup({
      decisions: { [app.path]: { decision: "protect", protectSecrets: true } },
    });
    const r = registrar();
    await r.sync();

    expect(deps.ask).not.toHaveBeenCalled();
    expect(calls(request, Method.WorkspaceProbe)).toEqual([]);
    expect(calls(request, Method.WorkspaceRegister)).toEqual([{ root: app.path, protect_secrets: true }]);
    expect(deps.registered).toHaveBeenCalledWith(app, `id:${app.path}`);
  });

  it("never offers a folder answered Never again", async () => {
    const first = setup({ answers: () => "Never" });
    await first.registrar().sync();
    expect(first.store()).toEqual({ [app.path]: { decision: "never" } });
    expect(calls(first.request, Method.WorkspaceRegister)).toEqual([]);

    const next = setup({ decisions: first.store() });
    await next.registrar().sync();
    expect(next.deps.ask).not.toHaveBeenCalled();
    expect(next.request).not.toHaveBeenCalled();
  });

  it.each([["Not now"], [undefined]])("offers again in the next session after %s, not in this one", async (answer) => {
    const { deps, request, store, registrar } = setup({ answers: () => answer });
    const r = registrar();
    await r.sync();
    await r.sync(); // a reconnect in the same session
    expect(deps.ask).toHaveBeenCalledTimes(1);
    expect(store()).toEqual({});
    expect(calls(request, Method.WorkspaceRegister)).toEqual([]);

    await registrar().sync(); // the next session
    expect(deps.ask).toHaveBeenCalledTimes(2);
  });

  it("does not offer twice when sync runs again during the prompt", async () => {
    const { deps, request, registrar } = setup({ answers: protectNo });
    const r = registrar();
    await Promise.all([r.sync(), r.sync()]);

    expect(deps.ask).toHaveBeenCalledTimes(2); // the folder prompt and the secret prompt
    expect(calls(request, Method.WorkspaceProbe)).toHaveLength(1);
    // The second sync may also register the folder just answered: harmless, same id.
    expect(calls(request, Method.WorkspaceRegister).length).toBeGreaterThanOrEqual(1);
    for (const p of calls(request, Method.WorkspaceRegister)) expect(p).toEqual({ root: app.path, protect_secrets: false });
  });

  it("keeps syncing after a sync failed (review S1)", async () => {
    const { deps, state, registrar } = setup({ answers: () => "Never", saveErrors: [new Error("globalState is gone")] });
    const r = registrar();
    await expect(r.sync()).rejects.toThrow("globalState is gone");

    state.folders = [app, api];
    await r.sync();
    expect(deps.ask.mock.calls.map((c) => c[0])).toEqual([
      PROTECT,
      "Protect the folder api? About 3,100 files, 45.3 MiB.",
    ]);
  });

  it.each([
    ["an error of the daemon, shown", true, new RpcError(ErrorCode.InternalError, "walk failed"), 1],
    ["a lost connection, not shown", false, new Error("not connected to the background service"), 0],
  ] as const)("offers a folder whose probe failed at the next sync: %s (review S2, nit 5)", async (_name, connected, err, errors) => {
    const { deps, state, registrar } = setup({ answers: () => "Not now", probeErrors: [err] });
    const r = registrar();
    state.connected = connected;
    await r.sync();
    expect(deps.ask).not.toHaveBeenCalled();
    expect(deps.error).toHaveBeenCalledTimes(errors);
    if (errors > 0) expect(deps.error).toHaveBeenCalledWith("Rewindspace could not check app: walk failed");

    state.connected = true;
    await r.sync();
    expect(deps.ask).toHaveBeenCalledWith(PROTECT, ["Protect", "Not now", "Never"]);
  });

  it("registers the folders answered Protect while a prompt waits, also at a reconnect (review S3)", async () => {
    const { deps, request, registrar } = setup({
      folders: [api, app],
      decisions: { [app.path]: { decision: "protect", protectSecrets: false } },
      ask: () => new Promise<string | undefined>(() => undefined), // never answered
    });
    const r = registrar();
    void r.sync();
    await vi.waitFor(() => {
      expect(deps.registered).toHaveBeenCalledWith(app, `id:${app.path}`);
    });
    expect(deps.ask).toHaveBeenCalledTimes(1);

    void r.sync(); // a reconnect while the prompt still waits
    await vi.waitFor(() => {
      expect(deps.registered).toHaveBeenCalledTimes(2);
    });
    expect(calls(request, Method.WorkspaceRegister)).toEqual([
      { root: app.path, protect_secrets: false },
      { root: app.path, protect_secrets: false },
    ]);
    expect(deps.ask).toHaveBeenCalledTimes(1);
  });

  it("shows no error for a registration lost with the connection, and registers at the reconnect (review nit 5)", async () => {
    const { deps, state, registrar } = setup({
      decisions: { [app.path]: { decision: "protect", protectSecrets: false } },
      registerErrors: [new Error("not connected to the background service")],
    });
    const r = registrar();
    state.connected = false;
    await r.sync();
    expect(deps.error).not.toHaveBeenCalled();
    expect(deps.registered).not.toHaveBeenCalled();

    state.connected = true;
    await r.sync();
    expect(deps.registered).toHaveBeenCalledWith(app, `id:${app.path}`);
  });

  // The connection closes under a call before the client leaves "connected":
  // the rpc rejects its pending calls on the socket close, and the client sets
  // its state only after that, or never once it is disposed (issue #182).
  it("shows no error for a registration the closing connection rejects while still connected (issue #182)", async () => {
    const { deps, registrar } = setup({
      decisions: { [app.path]: { decision: "protect", protectSecrets: false } },
      registerErrors: [new Error(CONNECTION_CLOSED)],
    });
    const r = registrar();
    await r.sync();
    expect(deps.error).not.toHaveBeenCalled();
    expect(deps.registered).not.toHaveBeenCalled();

    await r.sync();
    expect(deps.registered).toHaveBeenCalledWith(app, `id:${app.path}`);
  });

  it("shows no error for a probe the closing connection rejects while still connected, and offers at the next sync (issue #182)", async () => {
    const { deps, registrar } = setup({ probeErrors: [new NotSentError(CONNECTION_CLOSED)], answers: protectNo });
    const r = registrar();
    await r.sync();
    expect(deps.error).not.toHaveBeenCalled();
    expect(deps.ask).not.toHaveBeenCalled();

    await r.sync();
    expect(deps.ask).toHaveBeenCalledWith(PROTECT, ["Protect", "Not now", "Never"]);
  });

  // A disposed client still says connected but sends nothing more: the next
  // folder's call is not sent (review S1 of PR 186).
  it("shows no error for the next registrations after the connection closed under a disposed client (review S1)", async () => {
    const { deps, registrar } = setup({
      folders: [app, api],
      decisions: {
        [app.path]: { decision: "protect", protectSecrets: false },
        [api.path]: { decision: "protect", protectSecrets: false },
      },
      registerErrors: [new Error(CONNECTION_CLOSED), new NotSentError("not connected to the background service")],
    });
    await registrar().sync();
    expect(deps.error).not.toHaveBeenCalled();
    expect(deps.registered).not.toHaveBeenCalled();
  });

  it("still shows a timed-out registration while connected", async () => {
    const { deps, registrar } = setup({
      decisions: { [app.path]: { decision: "protect", protectSecrets: false } },
      registerErrors: [new Error("workspace.register timed out after 30000 ms")],
    });
    await registrar().sync();
    expect(deps.error).toHaveBeenCalledWith("Rewindspace could not protect app: workspace.register timed out after 30000 ms");
  });

  it("explains a refused filesystem once per session and does not offer it (P1-FR-02)", async () => {
    const reason =
      "WSL does not report file changes on Windows drives. Move the project into the Linux filesystem, for example ~/projects.";
    const win: Folder = { name: "app", path: "/mnt/c/work/app" };
    const { deps, request, registrar } = setup({
      folders: [win],
      probe: { fs_type: "9p", supported: false, reason },
    });
    const r = registrar();
    await r.sync();
    await r.sync();

    expect(deps.ask).not.toHaveBeenCalled();
    expect(deps.warn).toHaveBeenCalledTimes(1);
    expect(deps.warn).toHaveBeenCalledWith(`Rewindspace cannot protect /mnt/c/work/app: ${reason}`);
    expect(calls(request, Method.WorkspaceRegister)).toEqual([]);
  });

  it("says why a denied folder cannot be checked, and probes it again at the next sync (spec 7)", async () => {
    const { deps, request, registrar } = setup({ answers: protectNo });
    request.mockRejectedValue(new RpcError(ErrorCode.FolderAccessDenied, "folder_access_denied", { root: app.path }));
    const r = registrar();
    await r.sync();
    await r.sync();

    expect(calls(request, Method.WorkspaceProbe)).toHaveLength(2);
    expect(deps.warn).toHaveBeenCalledTimes(1);
    expect(deps.warn).toHaveBeenCalledWith(
      `Rewindspace cannot protect ${app.path}: macOS does not let it read this folder. Allow access in System Settings, Privacy & Security.`,
    );
    expect(deps.error).not.toHaveBeenCalled();
  });

  it("asks for each root of a multi-root workspace in turn, naming the folder", async () => {
    const { deps, request, registrar } = setup({ folders: [app, api], answers: protectNo });
    await registrar().sync();

    expect(deps.ask.mock.calls.map((c) => c[0])).toEqual([
      "Protect the folder app? About 3,100 files, 45.3 MiB.",
      SECRETS,
      "Protect the folder api? About 3,100 files, 45.3 MiB.",
      SECRETS,
    ]);
    expect(calls(request, Method.WorkspaceRegister)).toEqual([
      { root: app.path, protect_secrets: false },
      { root: api.path, protect_secrets: false },
    ]);
  });

  it.each([
    [
      new RpcError(ErrorCode.UnsupportedFilesystem, "unsupported", {
        root: "/mnt/c/app",
        fs_type: "9p",
        reason: "WSL does not report file changes on Windows drives.",
      }),
      "warn",
      "Rewindspace cannot protect /mnt/c/app: WSL does not report file changes on Windows drives.",
    ],
    [
      new RpcError(ErrorCode.StoreDamaged, "damaged", { reason: "workspace_unreadable" }),
      "warn",
      "Rewindspace cannot protect this folder yet: a workspace database in its history store cannot be read. Folders already protected are not affected.",
    ],
    [
      new RpcError(ErrorCode.StoreDamaged, "damaged", { reason: "store_toml_missing" }),
      "error",
      "Rewindspace is not capturing changes: its history store is damaged (store.toml is missing or not valid). Nothing in it was changed.",
    ],
    [
      new RpcError(ErrorCode.StorePermissions, "refused", { path: "/home/dev/.local/share/rewindspace/workspaces" }),
      "error",
      "Rewindspace refused its history store: /home/dev/.local/share/rewindspace/workspaces is open to other users or cannot be checked. Nothing in it was changed.",
    ],
    [
      new RpcError(ErrorCode.FolderAccessDenied, "folder_access_denied", { root: "/Users/dev/Documents/app" }),
      "warn",
      "Rewindspace cannot protect /Users/dev/Documents/app: macOS does not let it read this folder. Allow access in System Settings, Privacy & Security.",
    ],
    [new RpcError(ErrorCode.InternalError, "disk write failed"), "error", "Rewindspace could not protect app: disk write failed"],
  ] as const)("shows a refused registration once per session (%#)", async (err, kind, message) => {
    const { deps, registrar } = setup({
      decisions: { [app.path]: { decision: "protect", protectSecrets: false } },
      registerError: err,
    });
    const r = registrar();
    await r.sync();
    await r.sync();

    expect(deps[kind]).toHaveBeenCalledTimes(1);
    expect(deps[kind]).toHaveBeenCalledWith(message);
    expect(deps.registered).not.toHaveBeenCalled();
    expect(r.workspaceId(app.path)).toBeUndefined();
  });

  it("keeps the answer to Protect when the registration fails, so a later sync retries", async () => {
    const { store, registrar } = setup({
      answers: protectNo,
      registerError: new RpcError(ErrorCode.InternalError, "disk write failed"),
    });
    await registrar().sync();

    expect(store()).toEqual({ [app.path]: { decision: "protect", protectSecrets: false } });
  });

  it("remembers a protectSecrets value the daemon accepted for the next registration", async () => {
    const { request, store, registrar } = setup({
      decisions: { [app.path]: { decision: "protect", protectSecrets: false } },
    });
    const r = registrar();
    await r.sync();
    await r.rememberSecrets(app.path, true);
    expect(store()[app.path]).toEqual({ decision: "protect", protectSecrets: true });

    await r.sync();
    expect(calls(request, Method.WorkspaceRegister).at(-1)).toEqual({ root: app.path, protect_secrets: true });
  });

  it("forgets the workspace id of a folder that left the window", async () => {
    const { registrar } = setup({ decisions: { [app.path]: { decision: "protect", protectSecrets: false } } });
    const r = registrar();
    await r.sync();
    r.forget(app.path);

    expect(r.workspaceId(app.path)).toBeUndefined();
  });
});

describe("protectPrompt", () => {
  it("writes the EXPERIENCE copy, with lower bounds for a cut walk", () => {
    expect(protectPrompt(app, false, 3100, 47500000, false)).toBe(PROTECT);
    expect(protectPrompt(app, false, 20000, 356515840, true)).toBe(
      "Protect this folder? More than 20,000 files, 340.0 MiB so far.",
    );
    expect(protectPrompt(app, false, 1, 12, false)).toBe("Protect this folder? About 1 file, 12 bytes.");
    expect(protectPrompt(api, true, 3100, 47500000, false)).toBe("Protect the folder api? About 3,100 files, 45.3 MiB.");
  });
});
