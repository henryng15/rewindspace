import { realpathSync } from "node:fs";

import * as vscode from "vscode";

import { DaemonClient } from "./daemon/client";
import { daemonPaths, locateDaemon } from "./daemon/paths";
import { connectSocket, spawnDaemon } from "./daemon/spawn";
import { StatusBar } from "./daemon/statusBar";
import { RiskyNotifier, resolveFolders, riskyAct } from "./notify/risky";
import { type ActionRiskyParams, Method, Notification } from "./protocol";
import { purgeHistory } from "./purge";
import { startEventSources } from "./sources";

// Activation stays synchronous and cheap (P0-NFR-01, < 200 ms): it creates
// the status bar item and starts the connection loop without waiting for it.
export function activate(context: vscode.ExtensionContext): void {
  const status = new StatusBar();
  context.subscriptions.push(status);

  const binary = locateDaemon(context.extensionPath);
  if (binary === undefined) {
    status.set("not running");
    void vscode.window.showErrorMessage("This platform is not supported yet");
    return;
  }
  // One snapshot, so the socket the extension connects to and the
  // environment the daemon starts with always agree.
  const env = { ...process.env };
  let socket: string;
  try {
    socket = daemonPaths(env).socket;
  } catch (err) {
    status.set("not running");
    void vscode.window.showErrorMessage(`Rewindspace: ${(err as Error).message}`);
    return;
  }

  // Risky actions (P1-FR-46, P1-FR-93). The Timeline view that shows the
  // badge and the action, and the restore preview, come with T1.7.2 and
  // T1.7.4; until then only the resume buttons act (riskyAct).
  const risky = new RiskyNotifier({
    now: () => Date.now(),
    show: (message, labels) => Promise.resolve(vscode.window.showWarningMessage(message, ...labels)),
    badge: () => undefined,
    folders: () =>
      resolveFolders(
        (vscode.workspace.workspaceFolders ?? []).map((f) => f.uri.fsPath),
        (p) => realpathSync.native(p),
      ),
    act: (button, note) => {
      riskyAct(button, note, {
        resume: (workspaceId) => {
          client.request(Method.WorkspaceResume, { workspace_id: workspaceId }).catch((err: unknown) => {
            void vscode.window.showErrorMessage(`Rewindspace could not resume protection: ${String(err)}`);
          });
        },
        info: (message) => void vscode.window.showInformationMessage(message),
      });
    },
  });

  const pkg = context.extension.packageJSON as { version?: unknown };
  const client = new DaemonClient(typeof pkg.version === "string" ? pkg.version : "0.0.0", {
    connect: () => connectSocket(socket),
    spawn: () => spawnDaemon(binary, env),
    onState: (state) => {
      status.set(state);
    },
    onError: (message) => {
      void vscode.window.showErrorMessage(message);
    },
    onNotification: (method, params) => {
      if (method === Notification.ActionRisky) risky.notify(params as ActionRiskyParams);
    },
  });
  context.subscriptions.push(client);
  context.subscriptions.push(
    vscode.commands.registerCommand("rewindspace.purgeHistory", () =>
      purgeHistory({
        folders: () => (vscode.workspace.workspaceFolders ?? []).map((f) => ({ name: f.name, path: f.uri.fsPath })),
        pick: async (folders) =>
          (
            await vscode.window.showQuickPick(
              folders.map((f) => ({ label: f.name, description: f.path, folder: f })),
              { placeHolder: "Delete the history of which folder?" },
            )
          )?.folder,
        request: (method, params, timeoutMs) => client.request(method, params, timeoutMs),
        confirm: async (message, detail, button) =>
          (await vscode.window.showWarningMessage(message, { modal: true, detail }, button)) === button,
        info: (message) => void vscode.window.showInformationMessage(message),
        error: (message) => void vscode.window.showErrorMessage(message),
      }),
    ),
  );
  // Saves, terminal commands and Git HEAD changes, sent with events.ingest (T1.3.1).
  context.subscriptions.push(startEventSources((method, params) => client.request(method, params)));
  client.start();
}

export function deactivate(): void {
  // Nothing to release: the daemon outlives the extension.
}
