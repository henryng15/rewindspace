// Scripted capture of the Marketplace and Open VSX screenshots (T1.8.5).
// runTest.ts loads it in place of the mocha suite:
//
//   RWS_LISTING_OUT=$PWD/media/listing xvfb-run -a -s "-screen 0 1280x800x24" npm run capture:listing
//
// It protects the e2e folder, makes a small demo project, saves a file twice
// in the editor, deletes data/ with a command in a VS Code terminal, and
// takes a picture of the screen (ImageMagick `import`) at each step: the
// Timeline, the File History with a diff, the status bar with the
// Protection Report, and Choose files... of the restore preview. VS Code
// refuses modal dialogs in an extension test, so the modal preview itself
// cannot be captured here: the script answers it with Choose files... The
// pictures are reduced to 256 colours to stay small. It is not a test and
// checks nothing beyond what it needs to reach each screen.
import { execFileSync } from "node:child_process";
import { mkdirSync, rmSync, writeFileSync } from "node:fs";
import * as path from "node:path";

import * as vscode from "vscode";

import { daemonPaths } from "../../src/daemon/paths";
import { RpcClient, RpcError } from "../../src/daemon/rpc";
import { connectSocket } from "../../src/daemon/spawn";
import type { ExtensionApi } from "../../src/extension";
import type { HistoryNode } from "../../src/fileHistoryView";
import { Method, PROTOCOL_VERSION } from "../../src/protocol";
import { CHOOSE_FILES } from "../../src/restore/flow";

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

async function until<T>(what: string, ms: number, f: () => Promise<T | undefined>): Promise<T> {
  const deadline = Date.now() + ms;
  for (;;) {
    const v = await f();
    if (v !== undefined) return v;
    if (Date.now() > deadline) throw new Error(`timed out after ${String(ms)} ms waiting for ${what}`);
    await sleep(200);
  }
}

async function call(method: string, params: unknown, timeoutMs?: number): Promise<unknown> {
  const sock = await connectSocket(daemonPaths(process.env).socket);
  if (sock === undefined) throw new Error("no daemon socket");
  const rpc = new RpcClient(sock);
  try {
    await rpc.request(Method.Hello, { client: "vscode", client_version: "0.0.0-e2e", protocol: PROTOCOL_VERSION });
    return await rpc.request(method, params, timeoutMs);
  } finally {
    rpc.close();
  }
}

async function workspaceId(root: string): Promise<string | undefined> {
  try {
    const res = (await call(Method.HistoryPurgePrepare, { root })) as { workspaces: { workspace_id: string }[] };
    return res.workspaces[0]?.workspace_id;
  } catch (err) {
    if (err instanceof RpcError) return undefined;
    throw err;
  }
}

/** Takes a picture of the whole screen into <out>/<name>.png, in 256 colours. */
function shot(out: string, name: string): void {
  const raw = path.join(out, `${name}.raw.png`);
  execFileSync("import", ["-window", "root", raw]);
  execFileSync("convert", [raw, "-strip", "-colors", "256", `PNG8:${path.join(out, `${name}.png`)}`]);
  rmSync(raw);
}

const label = (item: vscode.TreeItem) => (typeof item.label === "string" ? item.label : (item.label?.label ?? ""));

const APP_V1 = `import { createServer } from "node:http";

import { routes } from "./routes";

const port = Number(process.env.PORT ?? 3000);

createServer((req, res) => {
  const handler = routes[req.url ?? "/"];
  if (handler === undefined) {
    res.writeHead(404).end("not found");
    return;
  }
  handler(req, res);
}).listen(port);
`;

export async function run(): Promise<void> {
  const out = process.env.RWS_LISTING_OUT;
  if (out === undefined || !path.isAbsolute(out)) throw new Error("set RWS_LISTING_OUT to an absolute folder");
  mkdirSync(out, { recursive: true });
  const api = await vscode.extensions.getExtension<ExtensionApi | undefined>("henryng15.rewindspace")?.activate();
  if (api === undefined) throw new Error("the extension did not activate");
  const folder = vscode.workspace.workspaceFolders?.[0]?.uri.fsPath;
  if (folder === undefined) throw new Error("no folder is open");

  await vscode.workspace.getConfiguration("rewindspace").update("protectSecrets", false, vscode.ConfigurationTarget.Global);
  await vscode.commands.executeCommand("workbench.action.closeAuxiliaryBar");
  await vscode.commands.executeCommand("rewindspace.timeline.focus");
  for (let i = 0; i < 4; i++) await vscode.commands.executeCommand("workbench.action.increaseViewWidth");
  const ws = await until("the folder registered", 30_000, async () => {
    const id = await workspaceId(folder);
    if (id === undefined) await vscode.commands.executeCommand("notification.acceptPrimaryAction");
    return id;
  });
  const settle = async () => {
    await call(Method.CheckpointBarrier, { workspace_id: ws, timeout_ms: 30_000 }, 40_000);
    // Past the action window, so the next change makes an action of its own.
    await sleep(3000);
  };

  // A small project: sources, a README and 40 data files.
  const files: Record<string, string> = {
    "package.json": `{\n  "name": "demo-app",\n  "version": "1.0.0",\n  "main": "dist/app.js"\n}\n`,
    "README.md": "# demo-app\n\nA small HTTP service.\n",
    "src/app.ts": APP_V1,
    "src/routes.ts": `import type { IncomingMessage, ServerResponse } from "node:http";\n\nexport const routes: Record<string, (req: IncomingMessage, res: ServerResponse) => void> = {\n  "/": (_req, res) => res.end("ok"),\n};\n`,
  };
  for (let i = 0; i < 40; i++) files[`data/orders-${String(i).padStart(2, "0")}.csv`] = `id,total\n${String(i)},${String(10 + i)}.00\n`;
  for (const [rel, text] of Object.entries(files)) {
    mkdirSync(path.dirname(path.join(folder, rel)), { recursive: true });
    writeFileSync(path.join(folder, rel), text);
  }
  await settle();

  // Two saves of src/app.ts in the editor.
  const app = vscode.Uri.file(path.join(folder, "src", "app.ts"));
  const editor = await vscode.window.showTextDocument(app);
  await editor.edit((b) => {
    b.replace(new vscode.Range(4, 0, 4, 47), "const port = Number(process.env.PORT ?? 8080);");
  });
  await editor.document.save();
  await settle();
  await editor.edit((b) => {
    b.insert(new vscode.Position(14, 0), "\nconsole.log(`listening on ${String(port)}`);\n");
  });
  await editor.document.save();
  await settle();

  // A terminal command that deletes data/. HOME is the harness's temporary
  // folder: a short prompt keeps the user and host names off the picture.
  const home = process.env.HOME ?? "";
  if (!home.startsWith(path.dirname(folder))) throw new Error(`HOME ${home} is not the harness's temporary HOME`);
  writeFileSync(path.join(home, ".bashrc"), "PS1='\\W$ '\n");
  writeFileSync(path.join(home, ".hushlogin"), "");
  const terminal = vscode.window.createTerminal({
    name: "bash",
    shellPath: "/bin/bash",
    cwd: folder,
    env: { HISTFILE: process.env.HISTFILE ?? "/dev/null" },
  });
  terminal.show(true);
  await until("shell integration in the terminal", 30_000, () =>
    Promise.resolve(terminal.shellIntegration !== undefined ? true : undefined),
  );
  terminal.shellIntegration?.executeCommand("rm -rf data/");
  const row = await until("the command's Timeline row", 60_000, async () => {
    await vscode.commands.executeCommand("rewindspace.timeline.refresh");
    for (const n of (await api.timeline.getChildren()) ?? []) {
      if (n.type === "action" && label(await api.timeline.getTreeItem(n)).includes("rm -rf data/")) return n;
    }
    return undefined;
  });
  await api.timeline.reveal(ws, row.action.action_id);
  await sleep(2000);
  shot(out, "timeline");

  // The File History of src/app.ts, with the last save against the one before.
  await vscode.commands.executeCommand("notifications.clearAll");
  await vscode.commands.executeCommand("workbench.action.closePanel");
  await vscode.window.showTextDocument(app);
  await vscode.commands.executeCommand("rewindspace.fileHistory.focus");
  const versions = await until("three versions of src/app.ts", 30_000, async () => {
    await api.fileHistory.refresh();
    const v = ((await api.fileHistory.getChildren()) ?? []).filter((n: HistoryNode) => n.type === "version");
    return v.length >= 3 ? v : undefined;
  });
  await vscode.commands.executeCommand("rewindspace.fileHistory.diffWithPrevious", versions[0]);
  await sleep(2000);
  shot(out, "file-history");

  // The status bar and the Protection Report.
  await vscode.commands.executeCommand("workbench.action.closeAllEditors");
  await vscode.commands.executeCommand("rewindspace.showReport");
  await sleep(2000);
  shot(out, "status-report");

  // Choose files... of the restore preview of the terminal command. The
  // picker is left open: the window closes when this function returns.
  await vscode.commands.executeCommand("workbench.action.closeAllEditors");
  await vscode.commands.executeCommand("rewindspace.timeline.focus");
  api.restore.deps.confirm = (_message, _detail, buttons) => Promise.resolve(buttons.find((b) => b === CHOOSE_FILES));
  void vscode.commands.executeCommand("rewindspace.timeline.undoAction", row);
  await sleep(3000);
  shot(out, "restore-choose-files");
  terminal.dispose();
}
