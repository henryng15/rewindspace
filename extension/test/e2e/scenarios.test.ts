// Scenario S-01 of phase 1 section 8.2 in a real VS Code (T1.8.1): an
// untracked data/ of 300 files and dist/ deleted by "rm -rf dist/ data/"
// in a VS Code terminal. VS Code shell integration reports the command,
// the risky warning is shown within 3 s of its end, and Undo this action
// on its Timeline row restores the 300 files byte for byte. The Go suite
// (tests/e2e, TestS01RiskyDeleteUndo) checks the daemon side of the same
// scenario. The modal restore preview cannot be answered from a test, so
// the test answers it through the flow's deps (ExtensionApi.restore), and
// it records the warnings by replacing window.showWarningMessage.
import * as assert from "node:assert/strict";
import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import * as path from "node:path";

import { describe, it } from "mocha";
import * as vscode from "vscode";

import { daemonPaths } from "../../src/daemon/paths";
import { RpcClient, RpcError } from "../../src/daemon/rpc";
import { connectSocket } from "../../src/daemon/spawn";
import type { ExtensionApi } from "../../src/extension";
import { Method, PROTOCOL_VERSION } from "../../src/protocol";

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

async function until<T>(what: string, ms: number, f: () => Promise<T | undefined>): Promise<T> {
  const deadline = Date.now() + ms;
  for (;;) {
    const v = await f();
    if (v !== undefined) return v;
    if (Date.now() > deadline) throw new Error(`timed out after ${String(ms)} ms waiting for ${what}`);
    await sleep(100);
  }
}

/** Calls the daemon on a connection of its own. */
async function call(method: string, params: unknown, timeoutMs?: number): Promise<unknown> {
  const sock = await connectSocket(daemonPaths(process.env).socket);
  assert.ok(sock, "the daemon socket");
  const rpc = new RpcClient(sock);
  try {
    await rpc.request(Method.Hello, { client: "vscode", client_version: "0.0.0-e2e", protocol: PROTOCOL_VERSION });
    return await rpc.request(method, params, timeoutMs);
  } finally {
    rpc.close();
  }
}

/** The workspace id of root once it is registered. */
async function workspaceId(root: string): Promise<string | undefined> {
  try {
    const res = (await call(Method.HistoryPurgePrepare, { root })) as { workspaces: { workspace_id: string }[] };
    return res.workspaces[0]?.workspace_id;
  } catch (err) {
    if (err instanceof RpcError) return undefined;
    throw err;
  }
}

const label = (item: vscode.TreeItem) => (typeof item.label === "string" ? item.label : (item.label?.label ?? ""));
const data = (i: number) => `data file ${String(i)}\n${"row,".repeat(1 + (i % 97))}\n`;
const win = vscode.window as unknown as Record<string, unknown>;

describe("Scenarios of phase 1 section 8.2", () => {
  it("S-01: rm -rf dist/ data/ in a VS Code terminal is notified within 3 s, and its undo restores the 300 files", async function () {
    this.timeout(180_000);
    const ext = vscode.extensions.getExtension<ExtensionApi | undefined>("henryng15.rewindspace");
    const api = await ext?.activate();
    assert.ok(api, "activate returns the extension API");
    const folder = vscode.workspace.workspaceFolders?.[0]?.uri.fsPath;
    assert.ok(folder, "a folder is open");
    await vscode.commands.executeCommand("rewindspace.timeline.focus");
    const ws = await until("the folder registered", 30_000, async () => {
      const id = await workspaceId(folder);
      if (id === undefined) await vscode.commands.executeCommand("notification.acceptPrimaryAction");
      return id;
    });

    const warnings: { message: string; at: number }[] = [];
    const realWarn = win.showWarningMessage;
    win.showWarningMessage = (message: string) => {
      warnings.push({ message, at: Date.now() });
      return Promise.resolve(undefined);
    };
    api.restore.deps.confirm = (_message, _detail, buttons) => Promise.resolve(buttons[0]);
    api.restore.deps.info = () => Promise.resolve(undefined);
    const terminal = vscode.window.createTerminal({
      name: "s01",
      shellPath: "/bin/bash",
      cwd: folder,
      env: { HISTFILE: process.env.HISTFILE ?? "/dev/null" },
    });
    try {
      const files: string[] = [];
      for (let i = 0; i < 300; i++) {
        const f = path.join(folder, "data", `f${String(i).padStart(3, "0")}.csv`);
        mkdirSync(path.dirname(f), { recursive: true });
        writeFileSync(f, data(i));
        files.push(f);
      }
      for (let i = 0; i < 5; i++) {
        mkdirSync(path.join(folder, "dist"), { recursive: true });
        writeFileSync(path.join(folder, "dist", `b${String(i)}.js`), `bundle ${String(i)}\n`);
      }
      await call(Method.CheckpointBarrier, { workspace_id: ws, timeout_ms: 30_000 }, 40_000);
      // The action that made the files is written, so the command's
      // deletes make an action of their own.
      await until("the action that made the files", 30_000, async () => {
        const res = (await call(Method.TimelineList, { workspace_id: ws, limit: 50 })) as {
          actions: { created: number }[];
        };
        return res.actions.some((a) => a.created >= 300) ? true : undefined;
      });

      await until("shell integration in the terminal", 30_000, () =>
        Promise.resolve(terminal.shellIntegration !== undefined ? true : undefined),
      );
      let ended = 0;
      const sub = vscode.window.onDidEndTerminalShellExecution((e) => {
        if (e.terminal === terminal && e.execution.commandLine.value.includes("rm -rf")) ended = Date.now();
      });
      terminal.shellIntegration?.executeCommand("rm -rf dist/ data/");
      await until("the end of the command", 30_000, () => Promise.resolve(ended > 0 ? true : undefined));
      sub.dispose();
      assert.ok(!existsSync(path.join(folder, "data")), "the command deleted data/");

      const warning = await until("the risky warning", 30_000, () =>
        Promise.resolve(warnings.find((w) => w.message.startsWith("Terminal command deleted 305 files"))),
      ).catch(async (err: unknown) => {
        const res = await call(Method.TimelineList, { workspace_id: ws, limit: 5 });
        throw new Error(`${String(err)}; warnings ${JSON.stringify(warnings)}; timeline ${JSON.stringify(res)}`);
      });
      assert.match(warning.message, /\. All 305 can be restored\.$/);
      assert.ok(warning.at - ended <= 3000, `the risky warning came ${String(warning.at - ended)} ms after the command ended`);

      const row = await until("the command's Timeline row", 30_000, async () => {
        await vscode.commands.executeCommand("rewindspace.timeline.refresh");
        for (const n of (await api.timeline.getChildren()) ?? []) {
          if (n.type === "action" && label(await api.timeline.getTreeItem(n)).includes("rm -rf dist/ data/")) return n;
        }
        return undefined;
      });
      await vscode.commands.executeCommand("rewindspace.timeline.undoAction", row);
      await until("the 300 files restored", 60_000, () =>
        Promise.resolve(
          files.every((f, i) => existsSync(f) && readFileSync(f, "utf8") === data(i)) ? true : undefined,
        ),
      );
      // Let the restore's action close, so the next test's changes make an action of their own.
      await until("the restore row", 30_000, async () => {
        await vscode.commands.executeCommand("rewindspace.timeline.refresh");
        for (const n of (await api.timeline.getChildren()) ?? []) {
          if (n.type === "restore" && (await api.timeline.getTreeItem(n)).contextValue === "restore.committed") return true;
        }
        return undefined;
      });
      // And past the capture's second read of the restored files (2 s), which the next test's action would take in.
      await sleep(3000);
    } finally {
      terminal.dispose();
      win.showWarningMessage = realWarn;
    }
  });
});
