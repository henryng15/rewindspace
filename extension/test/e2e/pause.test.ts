// Pause Protection and Resume Protection in a real VS Code with the real
// daemon (T1.7.8): a single folder, then a second folder and the QuickPick,
// `Paused at {time}` from the daemon's paused_at, and the copy for a
// checkpoint and a restore that the daemon refuses with workspace_paused.
//
// runTest.ts stages this file inside the extension, so `vscode` here is the
// extension's own API object: the window functions replaced below answer the
// extension's prompts and record its messages. They are replaced when the
// suite loads, before the extension usually asks "Protect this folder?".
// The Protection Report shows the line of the status bar tooltip; VS Code
// has no API to read another extension's status bar item.
import * as assert from "node:assert/strict";
import { mkdirSync, writeFileSync } from "node:fs";
import * as path from "node:path";

import { after, before, describe, it } from "mocha";
import * as vscode from "vscode";

import { daemonPaths } from "../../src/daemon/paths";
import type { ExtensionApi } from "../../src/extension";
import { RpcClient } from "../../src/daemon/rpc";
import { connectSocket } from "../../src/daemon/spawn";
import { pausedRefusal } from "../../src/pause";
import {
  Method,
  PROTOCOL_VERSION,
  type WorkspaceRegisterResult,
  type WorkspaceStatusResult,
} from "../../src/protocol";
import { SECRET_PROMPT } from "../../src/register";
import { formatTime } from "../../src/status/text";

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

async function until<T>(what: string, f: () => T | undefined | Promise<T | undefined>, ms = 30_000): Promise<T> {
  const deadline = Date.now() + ms;
  for (;;) {
    const v = await f();
    if (v !== undefined) return v;
    if (Date.now() > deadline) throw new Error(`timed out waiting for ${what}`);
    await sleep(100);
  }
}

// The UI the extension sees.
const shown = { infos: [] as string[], errors: [] as string[], picks: [] as string[][] };
const panels: vscode.WebviewPanel[] = [];
const win = vscode.window as unknown as Record<string, unknown>;
const saved = new Map<string, unknown>();
function replace(name: string, f: unknown): void {
  saved.set(name, win[name]);
  win[name] = f;
}
replace("showInformationMessage", (message: string) => {
  shown.infos.push(message);
  if (message.startsWith("Protect this folder?") || message.startsWith("Protect the folder ")) {
    return Promise.resolve("Protect");
  }
  return Promise.resolve(message === SECRET_PROMPT ? "No" : undefined);
});
replace("showErrorMessage", (message: string) => {
  shown.errors.push(message);
  return Promise.resolve(undefined);
});
// The QuickPick picks the folder named here. Driving the real one with
// workbench commands raced its rendering under load and picked the first item.
let pickLabel = "";
replace("showQuickPick", (items: readonly vscode.QuickPickItem[]) => {
  shown.picks.push(items.map((i) => i.label));
  return Promise.resolve(items.find((i) => i.label === pickLabel));
});
const realPanel = vscode.window.createWebviewPanel;
replace("createWebviewPanel", (...args: Parameters<typeof vscode.window.createWebviewPanel>) => {
  const panel = realPanel(...args);
  panels.push(panel);
  return panel;
});

/** The Protection Report row of a folder: state and details, once the folder is in it. */
function row(name: string): { state: string; details: string } | undefined {
  // The Status table only: it comes before the Coverage section.
  const html = (panels.at(-1)?.webview.html ?? "").split('<h2 id="coverage">')[0] ?? "";
  const m = new RegExp(`<tr><td>${name}</td><td>([^<]*)</td><td>([^<]*)</td></tr>`).exec(html);
  return m === null ? undefined : { state: m[1] ?? "", details: m[2] ?? "" };
}

/** Waits until the extension registered the folder: the report then shows its daemon status. */
async function registered(name: string): Promise<void> {
  const start = Date.now();
  await until(`${name} registered`, async () => {
    const r = row(name);
    if (r !== undefined && ["Protected", "Catching up"].includes(r.state)) return true;
    // A prompt shown before the window functions were replaced: press its
    // first button, Protect. The secret question that follows comes here
    // (it starts with "Protect" too).
    if (Date.now() - start > 5_000 && !shown.infos.some((m) => m.startsWith("Protect"))) {
      await vscode.commands.executeCommand("notification.acceptPrimaryAction");
    }
    return undefined;
  });
}

describe("pause and resume (T1.7.8)", function () {
  this.timeout(120_000);
  let rpc: RpcClient;
  let first: vscode.WorkspaceFolder;
  let api: ExtensionApi;
  const ids = new Map<string, string>();

  const status = (id: string) => rpc.request<WorkspaceStatusResult>(Method.WorkspaceStatus, { workspace_id: id });
  const idOf = async (folder: string) => {
    const known = ids.get(folder);
    if (known !== undefined) return known;
    // Same root, same answer: the daemon gives the id the extension got.
    const r = await rpc.request<WorkspaceRegisterResult>(Method.WorkspaceRegister, { root: folder, protect_secrets: false });
    ids.set(folder, r.workspace_id);
    return r.workspace_id;
  };

  before(async () => {
    const ext = vscode.extensions.getExtension<ExtensionApi | undefined>("henryng15.rewindspace");
    assert.ok(ext);
    const exported = await ext.activate();
    assert.ok(exported, "activate returns the extension API");
    api = exported;
    const folder = vscode.workspace.workspaceFolders?.[0];
    assert.ok(folder, "the window has a folder");
    first = folder;
    const socket = daemonPaths(process.env).socket;
    rpc = await until("the daemon", async () => {
      const sock = await connectSocket(socket);
      return sock === undefined ? undefined : new RpcClient(sock);
    });
    await rpc.request(Method.Hello, { client: "vscode", client_version: "0.0.0-e2e", protocol: PROTOCOL_VERSION });
    await vscode.commands.executeCommand("rewindspace.showReport");
    await until("the report", () => (panels.length > 0 ? true : undefined));
    await registered(first.name);
  });

  // The suites that follow get the window as it was: one folder, no editor,
  // the real window functions.
  after(async () => {
    for (const [name, f] of saved) win[name] = f;
    for (const p of panels) p.dispose();
    await vscode.commands.executeCommand("workbench.action.closeAllEditors");
    const n = vscode.workspace.workspaceFolders?.length ?? 0;
    if (n > 1) {
      const removed = new Promise<void>((resolve) => {
        const sub = vscode.workspace.onDidChangeWorkspaceFolders(() => {
          sub.dispose();
          resolve();
        });
      });
      vscode.workspace.updateWorkspaceFolders(1, n - 1);
      await removed;
    }
    rpc.close();
  });

  it("pauses the only folder without asking, shows Paused at {time}, and resumes it", async () => {
    const id = await idOf(first.uri.fsPath);
    await vscode.commands.executeCommand("rewindspace.pauseProtection");
    assert.deepEqual(shown.picks, []);
    assert.ok(
      shown.infos.includes(`Protection paused for ${first.name}. New changes are not captured until you resume.`),
      shown.infos.join("\n"),
    );
    const s = await status(id);
    assert.equal(s.state, "paused");
    assert.ok(s.paused_at !== undefined);
    const at = `Paused at ${formatTime(s.paused_at, new Date())}. New changes are not captured until you run Resume Protection.`;
    await until("Paused at in the report", () => (row(first.name)?.details === at ? true : undefined), 10_000);

    await vscode.commands.executeCommand("rewindspace.resumeProtection");
    assert.deepEqual(shown.picks, []);
    assert.ok(shown.infos.includes(`Protection resumed for ${first.name}. Checking for changes made while paused.`));
    assert.notEqual((await status(id)).state, "paused");
    await until("not paused in the report", () => (row(first.name)?.state !== "Paused" ? true : undefined), 10_000);
    assert.deepEqual(shown.errors, []);
  });

  it("gives the EXPERIENCE copy for a checkpoint and a restore that the daemon refuses while paused", async () => {
    const id = await idOf(first.uri.fsPath);
    await vscode.commands.executeCommand("rewindspace.pauseProtection");
    assert.equal((await status(id)).state, "paused");
    const refused = async (method: string, params: unknown) => {
      try {
        await rpc.request(method, params);
      } catch (err) {
        return err;
      }
      throw new Error(`${method} was not refused`);
    };
    const barrier = await refused(Method.CheckpointBarrier, { workspace_id: id, timeout_ms: 0 });
    assert.equal(
      pausedRefusal(barrier, "checkpoint", first.name),
      `Protection is paused for ${first.name}, so no checkpoint was created.`,
    );
    const plan = await refused(Method.RestorePlan, { workspace_id: id, kind: "file", version_id: 1 });
    assert.equal(pausedRefusal(plan, "restore", first.name), `Protection is paused for ${first.name}. Resume it to restore files.`);
    await vscode.commands.executeCommand("rewindspace.resumeProtection");
    assert.notEqual((await status(id)).state, "paused");
  });

  it("shows the Timeline's Paused row, whose inline Resume resumes the folder (review S2b)", async () => {
    const id = await idOf(first.uri.fsPath);
    await vscode.commands.executeCommand("rewindspace.pauseProtection");
    const s = await status(id);
    assert.ok(s.paused_at !== undefined);
    const label = `Paused at ${formatTime(s.paused_at, new Date())}. New changes are not captured.`;
    const node = await until(
      "the Paused row",
      async () => {
        const top = (await api.timeline.getChildren())?.[0];
        if (top === undefined) return undefined;
        return (await api.timeline.getTreeItem(top)).label === label ? top : undefined;
      },
      10_000,
    );
    // The inline action runs the command with the row (package.json view/item/context).
    await vscode.commands.executeCommand("rewindspace.resumeProtection", node);
    assert.notEqual((await status(id)).state, "paused");
    assert.ok(shown.infos.includes(`Protection resumed for ${first.name}. Checking for changes made while paused.`));
    await until(
      "no Paused row",
      async () => {
        const top = (await api.timeline.getChildren())?.[0];
        const item = top === undefined ? undefined : await api.timeline.getTreeItem(top);
        return item?.contextValue !== "paused" ? true : undefined;
      },
      10_000,
    );

    // Resume on a folder that is not paused says so (review nit 3).
    await vscode.commands.executeCommand("rewindspace.resumeProtection");
    assert.equal(shown.infos.at(-1), `Protection is not paused for ${first.name}.`);
    assert.deepEqual(shown.picks, []);
    assert.deepEqual(shown.errors, []);
  });

  it("asks with a QuickPick in a multi-root window, and acts on the active editor's folder without asking", async () => {
    const second = path.join(path.dirname(first.uri.fsPath), "second");
    mkdirSync(second);
    writeFileSync(path.join(second, "a.txt"), "a\n");
    const added = new Promise<void>((resolve) => {
      const sub = vscode.workspace.onDidChangeWorkspaceFolders(() => {
        sub.dispose();
        resolve();
      });
    });
    assert.ok(vscode.workspace.updateWorkspaceFolders(1, 0, { uri: vscode.Uri.file(second) }));
    await added;
    await registered("second");
    assert.ok(shown.infos.some((m) => m.startsWith("Protect the folder second?")), shown.infos.join("\n"));
    const one = await idOf(first.uri.fsPath);
    const two = await idOf(second);

    // No text editor is active: the report is.
    assert.equal(vscode.window.activeTextEditor, undefined);
    pickLabel = "second";
    await vscode.commands.executeCommand("rewindspace.pauseProtection");
    assert.deepEqual(shown.picks, [[first.name, "second"]]);
    assert.equal((await status(two)).state, "paused");
    assert.notEqual((await status(one)).state, "paused");
    assert.ok(shown.infos.includes("Protection paused for second. New changes are not captured until you resume."));

    await vscode.window.showTextDocument(vscode.Uri.file(path.join(second, "a.txt")));
    await vscode.commands.executeCommand("rewindspace.resumeProtection");
    assert.equal(shown.picks.length, 1, "no QuickPick with an active editor in a registered folder");
    assert.notEqual((await status(two)).state, "paused");
    assert.ok(shown.infos.includes("Protection resumed for second. Checking for changes made while paused."));
    assert.deepEqual(shown.errors, []);
  });
});
