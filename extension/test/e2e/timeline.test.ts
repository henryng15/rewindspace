// The Timeline view in a real VS Code (T1.7.2): the view the package
// contributes opens, the folder is registered by answering the "Protect"
// prompt, and a change to it shows up as an action row. runTest.ts points
// the XDG directories and the session bus into a temporary folder, so the
// daemon and its key are the test's own.
import * as assert from "node:assert/strict";
import { writeFileSync } from "node:fs";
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

/** Whether the daemon has root registered (history.purge.prepare only reads). */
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

describe("Timeline view", () => {
  it("opens and lists an action of the protected folder", async function () {
    this.timeout(120_000);
    const ext = vscode.extensions.getExtension<ExtensionApi | undefined>("henryng15.rewindspace");
    assert.ok(ext, "the extension is installed");
    const api = await ext.activate();
    assert.ok(api, "activate returns the extension API");
    const folder = vscode.workspace.workspaceFolders?.[0]?.uri.fsPath;
    assert.ok(folder, "a folder is open");

    // The contributed view exists and opens.
    await vscode.commands.executeCommand("rewindspace.timeline.focus");

    // Answer "Protect this folder?" with its first button, Protect; the
    // setting answers the secret-file question.
    await vscode.workspace
      .getConfiguration("rewindspace")
      .update("protectSecrets", false, vscode.ConfigurationTarget.Global);
    await until("the folder registered", 30_000, async () => {
      if (await registered(folder)) return true;
      await vscode.commands.executeCommand("notification.acceptPrimaryAction");
      return undefined;
    });

    writeFileSync(path.join(folder, "a.txt"), "one\n");
    writeFileSync(path.join(folder, "b.txt"), "two\n");
    const row = await until("an action row", 30_000, async () => {
      await vscode.commands.executeCommand("rewindspace.timeline.refresh");
      const nodes = (await api.timeline.getChildren()) ?? [];
      for (const n of nodes) {
        const item = await api.timeline.getTreeItem(n);
        // fileHistory.test.ts and restore.test.ts run first in the same folder: find the row of a.txt and b.txt.
        if (typeof item.description === "string" && /^\+2 · 8 bytes · .*· best-effort$/.test(item.description)) return item;
      }
      return undefined;
    });
    assert.match(typeof row.label === "string" ? row.label : (row.label?.label ?? ""), /^\d\d:\d\d {2}External {2}2 files$/);
    assert.match(String(row.description), /^\+2 · 8 bytes · /);
  });
});
