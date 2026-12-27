// The File History view in a real VS Code (T1.7.3): on a registered folder,
// the view follows the editor of a file written three times, lists its
// versions, and Diff with Previous Version opens the native diff editor with
// both sides read from the `rewindspace:` scheme. runTest.ts points the XDG
// directories and the session bus into a temporary folder.
import * as assert from "node:assert/strict";
import { writeFileSync } from "node:fs";
import * as path from "node:path";

import { describe, it } from "mocha";
import * as vscode from "vscode";

import { daemonPaths } from "../../src/daemon/paths";
import { RpcClient, RpcError } from "../../src/daemon/rpc";
import { connectSocket } from "../../src/daemon/spawn";
import type { ExtensionApi } from "../../src/extension";
import type { HistoryNode } from "../../src/fileHistoryView";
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

describe("File History view", () => {
  it("lists the versions of the active editor's file and opens a diff with the previous version", async function () {
    this.timeout(120_000);
    const ext = vscode.extensions.getExtension<ExtensionApi | undefined>("henryng15.rewindspace");
    assert.ok(ext, "the extension is installed");
    const api = await ext.activate();
    assert.ok(api, "activate returns the extension API");
    const folder = vscode.workspace.workspaceFolders?.[0]?.uri.fsPath;
    assert.ok(folder, "a folder is open");

    await vscode.workspace
      .getConfiguration("rewindspace")
      .update("protectSecrets", false, vscode.ConfigurationTarget.Global);
    await until("the folder registered", 30_000, async () => {
      if (await registered(folder)) return true;
      await vscode.commands.executeCommand("notification.acceptPrimaryAction");
      return undefined;
    });

    const file = path.join(folder, "history.txt");
    const texts = ["first\n", "second\n", "third\n"];
    writeFileSync(file, texts[0] ?? "");
    await vscode.window.showTextDocument(vscode.Uri.file(file));
    await vscode.commands.executeCommand("rewindspace.fileHistory.focus");
    const versions = async (): Promise<HistoryNode[]> => {
      await api.fileHistory.refresh();
      return ((await api.fileHistory.getChildren()) ?? []).filter((n) => n.type === "version");
    };
    for (const [i, text] of texts.entries()) {
      if (i > 0) writeFileSync(file, text);
      await until(`version ${String(i + 1)}`, 30_000, async () => ((await versions()).length === i + 1 ? true : undefined));
    }
    // Wait until the action of the last write is closed, so the next test's writes start an action of their own.
    const nodes = await until("the action of the last version", 30_000, async () => {
      const v = await versions();
      const newest = v[0];
      return newest?.type === "version" && newest.version.action_id !== undefined ? v : undefined;
    });
    const labels = await Promise.all(
      nodes.map(async (n) => {
        const l = (await api.fileHistory.getTreeItem(n)).label;
        return typeof l === "string" ? l : (l?.label ?? "");
      }),
    );
    assert.deepEqual(
      labels.map((l) => l.replace(/^\d\d:\d\d:\d\d {2}/, "")),
      ["Modified", "Modified", "Created"],
    );

    await vscode.commands.executeCommand("rewindspace.fileHistory.diffWithPrevious", nodes[0]);
    const tab = await until("the diff editor", 10_000, () => {
      const t = vscode.window.tabGroups.activeTabGroup.activeTab;
      return Promise.resolve(t?.input instanceof vscode.TabInputTextDiff ? t : undefined);
    });
    const input = tab.input as vscode.TabInputTextDiff;
    assert.equal(input.original.scheme, "rewindspace");
    assert.equal(input.modified.scheme, "rewindspace");
    assert.match(tab.label, /^history\.txt \(\d\d:\d\d:\d\d\) ↔ \(\d\d:\d\d:\d\d\)$/);
    assert.equal((await vscode.workspace.openTextDocument(input.original)).getText(), "second\n");
    assert.equal((await vscode.workspace.openTextDocument(input.modified)).getText(), "third\n");
    await vscode.commands.executeCommand("workbench.action.closeAllEditors");
  });
});
