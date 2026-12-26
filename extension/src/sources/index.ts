// The event sources of the extension (T1.3.1): editor saves, terminal
// commands and Git HEAD changes, queued and sent with events.ingest
// (docs/phases/phase-1-workspace-protection.md section 5.6, "Event
// sources").
import { randomBytes } from "node:crypto";
import * as vscode from "vscode";

import { Method } from "../protocol";
import { gitAPI, watchGit } from "./git";
import { EventQueue, type Stoppable } from "./queue";
import { watchSaves } from "./saves";
import { watchTerminal } from "./terminal";

/** Starts every source; `request` is the daemon client's request. */
export function startEventSources(request: (method: string, params: unknown) => Promise<unknown>): Stoppable {
  const queue = new EventQueue({ send: (params) => request(Method.EventsIngest, params) });
  const folders = () =>
    (vscode.workspace.workspaceFolders ?? []).filter((f) => f.uri.scheme === "file").map((f) => f.uri.fsPath);
  const now = () => Date.now();
  // Command ids are unique per window: a random prefix and a counter.
  const prefix = randomBytes(4).toString("hex");
  let n = 0;
  const parts: Stoppable[] = [
    queue,
    watchSaves(queue, folders, now),
    watchTerminal(queue, folders, now, () => `${prefix}-${String(++n)}`),
  ];
  let disposed = false;
  // The Git extension may still be starting; its API comes later.
  void gitAPI().then((api) => {
    if (api !== undefined && !disposed) parts.push(watchGit(api, queue, folders, now));
  });
  return {
    dispose: () => {
      disposed = true;
      for (const p of parts.splice(0).reverse()) p.dispose();
    },
  };
}
