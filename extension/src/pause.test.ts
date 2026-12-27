import { readFileSync } from "node:fs";
import * as path from "node:path";

import { describe, expect, it, vi } from "vitest";

import { RpcError } from "./daemon/rpc";
import { pausedRefusal, pauseProtection, type PauseDeps, resumeProtection, showPausedRefusal } from "./pause";
import { ErrorCode, Method } from "./protocol";

const app = { name: "app", path: "/home/dev/app" };
const api = { name: "api", path: "/home/dev/api" };
const docs = { name: "docs", path: "/home/dev/docs" };
const ids: Record<string, string> = { [app.path]: "id-app", [api.path]: "id-api" };

const PAUSED = "Protection paused for app. New changes are not captured until you resume.";
const RESUMED = "Protection resumed for app. Checking for changes made while paused.";

function deps(
  o: {
    folders?: (typeof app)[];
    active?: string;
    picked?: typeof app;
    answer?: string;
    fail?: Error;
    notPaused?: boolean;
    disconnected?: boolean;
    remembered?: string[];
  } = {},
) {
  const request = vi.fn((method: string) => {
    if (o.fail !== undefined) return Promise.reject(o.fail);
    if (method === Method.WorkspaceStatus) {
      return Promise.resolve(o.notPaused === true ? { state: "protected" } : { state: "paused", paused_at: 1 });
    }
    return Promise.resolve({ state: method === Method.WorkspacePause ? "paused" : "catching_up" });
  });
  const d = {
    folders: () => o.folders ?? [app],
    workspaceId: (p: string) => ids[p],
    connected: () => o.disconnected !== true,
    remembered: (p: string) => o.remembered?.includes(p) ?? false,
    activeFolder: () => o.active,
    pick: vi.fn((folders: readonly (typeof app)[]) => Promise.resolve(o.picked ?? folders[0])),
    request: request as unknown as PauseDeps["request"],
    info: vi.fn((message: string) => Promise.resolve(message === PAUSED ? o.answer : undefined)),
    error: vi.fn(),
  };
  return { d, request };
}

describe("pauseProtection", () => {
  it("pauses the folder of a single-root window and shows the EXPERIENCE copy with Resume", async () => {
    const { d, request } = deps();
    await pauseProtection(d);
    expect(d.pick).not.toHaveBeenCalled();
    expect(request).toHaveBeenCalledTimes(1);
    expect(request).toHaveBeenCalledWith(Method.WorkspacePause, { workspace_id: "id-app" });
    expect(d.info).toHaveBeenCalledWith(PAUSED, ["Resume"]);
    expect(d.error).not.toHaveBeenCalled();
  });

  it("resumes the same folder when Resume is pressed", async () => {
    const { d, request } = deps({ answer: "Resume" });
    await pauseProtection(d);
    await vi.waitFor(() => {
      expect(d.info).toHaveBeenLastCalledWith(RESUMED, []);
    });
    expect(request).toHaveBeenCalledWith(Method.WorkspaceResume, { workspace_id: "id-app" });
  });

  it("resolves while the pause message is still open (review nit 6)", async () => {
    const { d, request } = deps();
    d.info.mockReturnValue(new Promise<undefined>(() => undefined));
    await pauseProtection(d);
    expect(request).toHaveBeenCalledWith(Method.WorkspacePause, { workspace_id: "id-app" });
    expect(d.info).toHaveBeenCalledWith(PAUSED, ["Resume"]);
  });

  it("acts on the folder of the active editor in a multi-root window without asking", async () => {
    const { d, request } = deps({ folders: [app, api], active: api.path });
    await pauseProtection(d);
    expect(d.pick).not.toHaveBeenCalled();
    expect(request).toHaveBeenCalledWith(Method.WorkspacePause, { workspace_id: "id-api" });
    expect(d.info).toHaveBeenCalledWith(
      "Protection paused for api. New changes are not captured until you resume.",
      ["Resume"],
    );
  });

  it("asks with a QuickPick of the registered folders in a multi-root window with no active editor", async () => {
    const { d, request } = deps({ folders: [app, docs, api], picked: api });
    await pauseProtection(d);
    expect(d.pick).toHaveBeenCalledWith([app, api], "Pause protection of which folder?");
    expect(request).toHaveBeenCalledWith(Method.WorkspacePause, { workspace_id: "id-api" });
  });

  it("asks when the active editor is in a folder that is not registered", async () => {
    const { d } = deps({ folders: [app, docs, api], active: docs.path });
    await pauseProtection(d);
    expect(d.pick).toHaveBeenCalledWith([app, api], "Pause protection of which folder?");
  });

  it("asks in a multi-root window even with one registered folder", async () => {
    const { d, request } = deps({ folders: [app, docs] });
    await pauseProtection(d);
    expect(d.pick).toHaveBeenCalledWith([app], "Pause protection of which folder?");
    expect(request).toHaveBeenCalledWith(Method.WorkspacePause, { workspace_id: "id-app" });
  });

  it("does nothing when the QuickPick is dismissed", async () => {
    const { d, request } = deps({ folders: [app, api] });
    d.pick.mockResolvedValueOnce(undefined);
    await pauseProtection(d);
    expect(request).not.toHaveBeenCalled();
    expect(d.info).not.toHaveBeenCalled();
  });

  it("says the background service is not reachable instead of no folder protected (review nit 4)", async () => {
    const { d, request } = deps({ folders: [docs], disconnected: true });
    await pauseProtection(d);
    await resumeProtection(d);
    expect(request).not.toHaveBeenCalled();
    expect(d.info).not.toHaveBeenCalled();
    expect(d.error).toHaveBeenCalledTimes(2);
    expect(d.error).toHaveBeenCalledWith("Rewindspace cannot reach its background service. Try again in a moment.");
  });

  it("says protection has not started yet for a folder answered Protect whose registration has not answered (review nit 4)", async () => {
    const { d, request } = deps({ folders: [docs], remembered: [docs.path] });
    await pauseProtection(d);
    expect(request).not.toHaveBeenCalled();
    expect(d.info).toHaveBeenCalledWith("Rewindspace has not started protecting the folders of this window yet.", []);
  });

  it("explains when no folder of the window is protected", async () => {
    for (const folders of [[docs], [], [docs, { name: "web", path: "/home/dev/web" }]]) {
      const { d, request } = deps({ folders });
      await pauseProtection(d);
      expect(request).not.toHaveBeenCalled();
      expect(d.pick).not.toHaveBeenCalled();
      expect(d.info).toHaveBeenCalledWith("Rewindspace does not protect any folder of this window.", []);
    }
  });

  it("explains a pause refused while a restore is applied", async () => {
    const fail = new RpcError(ErrorCode.RestoreApplying, "restore_applying", { workspace_id: "id-app", restore_id: 3 });
    const { d } = deps({ fail });
    await pauseProtection(d);
    expect(d.error).toHaveBeenCalledWith("Rewindspace cannot pause protection for app while a restore is being applied.");
    expect(d.info).not.toHaveBeenCalled();
  });

  it("explains a pause refused while a restore is starting (review S1)", async () => {
    const fail = new RpcError(ErrorCode.RestoreInProgress, "restore_in_progress", { workspace_id: "id-app" });
    const { d } = deps({ fail });
    await pauseProtection(d);
    expect(d.error).toHaveBeenCalledWith("Rewindspace cannot pause protection for app while a restore is being applied.");
    expect(d.info).not.toHaveBeenCalled();
  });

  it("shows any other failure", async () => {
    const { d } = deps({ fail: new Error("not connected to the background service") });
    await pauseProtection(d);
    expect(d.error).toHaveBeenCalledWith(
      "Rewindspace could not pause protection for app: not connected to the background service",
    );
    expect(d.info).not.toHaveBeenCalled();
  });
});

describe("resumeProtection", () => {
  it("resumes the folder of a single-root window and shows the EXPERIENCE copy", async () => {
    const { d, request } = deps();
    await resumeProtection(d);
    expect(request).toHaveBeenCalledWith(Method.WorkspaceResume, { workspace_id: "id-app" });
    expect(d.info).toHaveBeenCalledWith(RESUMED, []);
  });

  it("says the folder is not paused, and resumes nothing, when it is not (review nit 3)", async () => {
    const { d, request } = deps({ notPaused: true });
    await resumeProtection(d);
    expect(request).toHaveBeenCalledWith(Method.WorkspaceStatus, { workspace_id: "id-app" });
    expect(request).not.toHaveBeenCalledWith(Method.WorkspaceResume, expect.anything());
    expect(d.info).toHaveBeenCalledWith("Protection is not paused for app.", []);
  });

  it("resolves while the resume message is still open (review nit 6)", async () => {
    const { d, request } = deps();
    d.info.mockReturnValue(new Promise<undefined>(() => undefined));
    await resumeProtection(d);
    expect(request).toHaveBeenCalledWith(Method.WorkspaceResume, { workspace_id: "id-app" });
    expect(d.info).toHaveBeenCalledWith(RESUMED, []);
  });

  it("resumes the workspace it is given without asking (the Timeline's Paused row, review S2b)", async () => {
    const { d, request } = deps({ folders: [app, api] });
    await resumeProtection(d, "id-api");
    expect(d.pick).not.toHaveBeenCalled();
    expect(request).toHaveBeenCalledWith(Method.WorkspaceResume, { workspace_id: "id-api" });
    expect(d.info).toHaveBeenCalledWith("Protection resumed for api. Checking for changes made while paused.", []);
  });

  it("asks with a QuickPick in a multi-root window with no active editor", async () => {
    const { d, request } = deps({ folders: [app, api], picked: api });
    await resumeProtection(d);
    expect(d.pick).toHaveBeenCalledWith([app, api], "Resume protection of which folder?");
    expect(request).toHaveBeenCalledWith(Method.WorkspaceResume, { workspace_id: "id-api" });
  });

  it("shows a failure", async () => {
    const { d } = deps({ fail: new Error("boom") });
    await resumeProtection(d);
    expect(d.error).toHaveBeenCalledWith("Rewindspace could not resume protection for app: boom");
    expect(d.info).not.toHaveBeenCalled();
  });
});

const paused = new RpcError(ErrorCode.WorkspacePaused, "workspace_paused", { workspace_id: "id-app", paused_at: 1 });

describe("pausedRefusal", () => {
  it("gives the EXPERIENCE copy of a checkpoint and of a restore refused while paused", () => {
    expect(pausedRefusal(paused, "checkpoint", "app")).toBe("Protection is paused for app, so no checkpoint was created.");
    expect(pausedRefusal(paused, "restore", "app")).toBe("Protection is paused for app. Resume it to restore files.");
  });

  it("gives nothing for any other error", () => {
    expect(pausedRefusal(new RpcError(ErrorCode.RestoreInProgress, "restore_in_progress"), "restore", "app")).toBeUndefined();
    expect(pausedRefusal(new Error("workspace_paused"), "checkpoint", "app")).toBeUndefined();
    expect(pausedRefusal(undefined, "checkpoint", "app")).toBeUndefined();
  });
});

describe("showPausedRefusal", () => {
  it("shows the copy with Resume, which resumes the workspace of the error", async () => {
    const { d, request } = deps();
    d.info.mockResolvedValueOnce("Resume");
    expect(showPausedRefusal(paused, "restore", "app", d)).toBe(true);
    expect(d.info).toHaveBeenCalledWith("Protection is paused for app. Resume it to restore files.", ["Resume"]);
    await vi.waitFor(() => {
      expect(d.info).toHaveBeenLastCalledWith(RESUMED, []);
    });
    expect(request).toHaveBeenCalledWith(Method.WorkspaceResume, { workspace_id: "id-app" });
  });

  it("resumes nothing when the message is dismissed", async () => {
    const { d, request } = deps();
    expect(showPausedRefusal(paused, "checkpoint", "app", d)).toBe(true);
    expect(d.info).toHaveBeenCalledWith("Protection is paused for app, so no checkpoint was created.", ["Resume"]);
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(request).not.toHaveBeenCalled();
  });

  it("shows nothing and returns false for any other error", () => {
    const { d } = deps();
    expect(showPausedRefusal(new Error("boom"), "restore", "app", d)).toBe(false);
    expect(d.info).not.toHaveBeenCalled();
    expect(d.error).not.toHaveBeenCalled();
  });
});

describe("package.json (T1.7.8)", () => {
  it("contributes Pause Protection and Resume Protection", () => {
    const pkg = JSON.parse(readFileSync(path.join(import.meta.dirname, "..", "package.json"), "utf8")) as {
      contributes?: { commands?: unknown[] };
    };
    expect(pkg.contributes?.commands ?? []).toContainEqual({
      command: "rewindspace.pauseProtection",
      title: "Pause Protection",
      category: "Rewindspace",
    });
    expect(pkg.contributes?.commands ?? []).toContainEqual({
      command: "rewindspace.resumeProtection",
      title: "Resume Protection",
      category: "Rewindspace",
      icon: "$(debug-continue)",
    });
  });

  it("puts Resume Protection inline on the Timeline's Paused row (review S2b)", () => {
    const pkg = JSON.parse(readFileSync(path.join(import.meta.dirname, "..", "package.json"), "utf8")) as {
      contributes?: { menus?: Record<string, unknown[]> };
    };
    expect(pkg.contributes?.menus?.["view/item/context"] ?? []).toContainEqual({
      command: "rewindspace.resumeProtection",
      when: "view == rewindspace.timeline && viewItem == paused",
      group: "inline",
    });
  });
});
