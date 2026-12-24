import * as vscode from "vscode";

import { DaemonClient } from "./daemon/client";
import { daemonPaths, locateDaemon } from "./daemon/paths";
import { connectSocket, spawnDaemon } from "./daemon/spawn";
import { StatusBar } from "./daemon/statusBar";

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
  });
  context.subscriptions.push(client);
  client.start();
}

export function deactivate(): void {
  // Nothing to release: the daemon outlives the extension.
}
