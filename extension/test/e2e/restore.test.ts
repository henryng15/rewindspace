// The restore flow in a real VS Code (T1.7.4): Undo this action on a
// Timeline row goes through the preview, restores the file, and adds a
// restore row whose Undo restore brings the change back. The modal preview
// cannot be answered from a test, so the test answers it through the
// flow's deps (the test seam ExtensionApi.restore). runTest.ts points the
// XDG directories and the session bus into a temporary folder.
import * as assert from "node:assert/strict";
import { existsSync, readFileSync, writeFileSync } from "node:fs";
import * as path from "node:path";

import { describe, it } from "mocha";
import * as vscode from "vscode";

import { daemonPaths } from "../../src/daemon/paths";
import { RpcClient, RpcError } from "../../src/daemon/rpc";
import { connectSocket } from "../../src/daemon/spawn";
import type { ExtensionApi } from "../../src/extension";
import { Method, PROTOCOL_VERSION } from "../../src/protocol";

async function until<T>(what: string, ms: number, f: () => Promise<T | undefined>): Promise<T> {
  const deadline = Date.now() + ms;
  for (;;) {
    const v = await f();
    if (v !== undefined) return v;
    if (Date.now() > deadline) throw new Error(`timed out after ${String(ms)} ms waiting for ${what}`);
    await new Promise((resolve) => setTimeout(resolve, 250));
  }
}

async function registered(root: string): Promise<boolean> {
  const sock = await connectSocket(daemonPaths(process.env).socket);
  if (sock === undefined) return false;
  const rpc = new RpcClient(sock);
  try {
    await rpc.request(Method.Hello, { client: "vscode", client_version: "0.0.0-e2e", protocol: PROTOCOL_VERSION });
    await rpc.request(Method.HistoryPurgePrepare, { root });
    return true;
  } catch (err) {
    if (err instanceof RpcError) return false;
    throw err;
  } finally {
    rpc.close();
  }
}

/** checkpoint.barrier of workspace ws: every change so far is stored. */
async function barrier(ws: string): Promise<void> {
  const sock = await connectSocket(daemonPaths(process.env).socket);
  assert.ok(sock, "the daemon socket");
  const rpc = new RpcClient(sock);
  try {
    await rpc.request(Method.Hello, { client: "vscode", client_version: "0.0.0-e2e", protocol: PROTOCOL_VERSION });
    await rpc.request(Method.CheckpointBarrier, { workspace_id: ws, timeout_ms: 10_000 }, 15_000);
  } finally {
    rpc.close();
  }
}

const label = (item: vscode.TreeItem) => (typeof item.label === "string" ? item.label : (item.label?.label ?? ""));
const holds = (file: string, content: string) => () =>
  Promise.resolve(existsSync(file) && readFileSync(file, "utf8") === content ? true : undefined);

describe("Restore", () => {
  it("undoes an action from its Timeline row through the preview, then undoes the restore", async function () {
    this.timeout(120_000);
    const ext = vscode.extensions.getExtension<ExtensionApi | undefined>("henryng15.rewindspace");
    assert.ok(ext, "the extension is installed");
    const api = await ext.activate();
    assert.ok(api, "activate returns the extension API");
    const folder = vscode.workspace.workspaceFolders?.[0]?.uri.fsPath;
    assert.ok(folder, "a folder is open");
    await vscode.commands.executeCommand("rewindspace.timeline.focus");
    await vscode.workspace
      .getConfiguration("rewindspace")
      .update("protectSecrets", false, vscode.ConfigurationTarget.Global);
    await until("the folder registered", 30_000, async () => {
      if (await registered(folder)) return true;
      await vscode.commands.executeCommand("notification.acceptPrimaryAction");
      return undefined;
    });

    // Answer the modal preview with its first button, and every other prompt with nothing.
    const confirms: string[] = [];
    const infos: string[] = [];
    api.restore.deps.confirm = (message, _detail, buttons) => {
      confirms.push(message);
      return Promise.resolve(buttons[0]);
    };
    api.restore.deps.info = (message) => {
      infos.push(message);
      return Promise.resolve(undefined);
    };

    const file = path.join(folder, "restore-me.txt");
    writeFileSync(file, "v1\n");
    const fileAction = async (change: string) => {
      await vscode.commands.executeCommand("rewindspace.timeline.refresh");
      for (const n of (await api.timeline.getChildren()) ?? []) {
        if (n.type !== "action") continue;
        const files = (await api.timeline.getChildren(n)) ?? [];
        if (files.some((f) => f.type === "file" && f.file.path === "restore-me.txt" && f.file.change === change)) return n;
      }
      return undefined;
    };
    await until("the action that created the file", 30_000, () => fileAction("created"));
    // Past the capture's second read, so the next write is an action of its own.
    await new Promise((r) => setTimeout(r, 2000));
    writeFileSync(file, "v2\n");
    const edit = await until("the action that changed the file", 30_000, () => fileAction("modified"));
    assert.equal((await api.timeline.getTreeItem(edit)).contextValue, "action.undoable");

    await vscode.commands.executeCommand("rewindspace.timeline.undoAction", edit);
    assert.match(confirms[0] ?? "", /^Restore 1 file to (\w{3} )?\d\d:\d\d:\d\d\?$/);
    await until("the file restored", 30_000, holds(file, "v1\n"));
    const row = await until("the restore row", 30_000, async () => {
      for (const n of (await api.timeline.getChildren()) ?? []) {
        if (n.type !== "restore") continue;
        const item = await api.timeline.getTreeItem(n);
        if (item.contextValue === "restore.committed") return { node: n, item };
      }
      return undefined;
    });
    assert.equal(label(row.item), "Restored 1 file");
    await until("the result notification", 10_000, () => Promise.resolve(infos.includes("Restored 1 file.") ? true : undefined));

    // Undo restore on the row brings the change back.
    await vscode.commands.executeCommand("rewindspace.restore.undo", row.node);
    assert.equal(confirms.length, 2);
    await until("the change back", 30_000, holds(file, "v2\n"));
  });

  it("restores a version from File History, and a copy of it (T1.7.3 seam)", async function () {
    this.timeout(120_000);
    const ext = vscode.extensions.getExtension<ExtensionApi | undefined>("henryng15.rewindspace");
    const api = await ext?.activate();
    assert.ok(api, "activate returns the extension API");
    const folder = vscode.workspace.workspaceFolders?.[0]?.uri.fsPath;
    assert.ok(folder, "a folder is open");
    // The first test left restore-me.txt with v1 then v2 captured, and v2 on disk.
    const file = path.join(folder, "restore-me.txt");
    const confirms: string[] = [];
    api.restore.deps.confirm = (message, _detail, buttons) => {
      confirms.push(message);
      return Promise.resolve(buttons[0]);
    };
    api.restore.deps.askPath = () => Promise.resolve("restore-me-copy.txt");
    const infos: string[] = [];
    api.restore.deps.info = (message) => {
      infos.push(message);
      return Promise.resolve(undefined);
    };

    await vscode.window.showTextDocument(vscode.Uri.file(file));
    await vscode.commands.executeCommand("rewindspace.fileHistory.focus");
    const versions = async () => {
      await api.fileHistory.refresh();
      return ((await api.fileHistory.getChildren()) ?? []).filter((n) => n.type === "version");
    };
    const ws = (await until("the versions of the file", 30_000, async () => (await versions())[0])).pager.ws;
    // The plan expects the newest stored version on disk: a barrier stores
    // the undo's write first.
    await barrier(ws);
    // Newest first: the oldest content version is v1.
    const v1 = (await versions()).filter((n) => n.version.kind === "content").at(-1);
    assert.ok(v1, "a version holds v1");

    await vscode.commands.executeCommand("rewindspace.fileHistory.restore", v1);
    assert.match(confirms[0] ?? "", /^Restore 1 file to (\w{3} )?\d\d:\d\d:\d\d\?$/);
    await until("the version restored", 30_000, holds(file, "v1\n")).catch((err: unknown) => {
      throw new Error(`${String(err)}; messages: ${JSON.stringify(infos)}`);
    });

    await vscode.commands.executeCommand("rewindspace.fileHistory.restoreToCopy", v1);
    assert.match(confirms[1] ?? "", /^Restore a copy from (\w{3} )?\d\d:\d\d:\d\d to restore-me-copy\.txt\?$/);
    await until("the copy written", 30_000, holds(path.join(folder, "restore-me-copy.txt"), "v1\n"));
    // Let the copy's action close, so the next test's files make an action of their own.
    await until("the action of the copy", 30_000, async () => {
      await vscode.commands.executeCommand("rewindspace.timeline.refresh");
      for (const n of (await api.timeline.getChildren()) ?? []) {
        if (n.type !== "action") continue;
        const files = (await api.timeline.getChildren(n)) ?? [];
        if (files.some((f) => f.type === "file" && f.file.path === "restore-me-copy.txt")) return true;
      }
      return undefined;
    });
    // And past the capture's second read of the restored files (2 s), which the next test's action would take in.
    await new Promise((r) => setTimeout(r, 3000));
  });
});
