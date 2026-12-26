// Editor saves: workspace.onDidSaveTextDocument, one event per workspace
// folder that holds the file.
import * as vscode from "vscode";

import { EVENTS_MAX_PATH_BYTES } from "../protocol";
import { relativeTo } from "./paths";
import type { EventSink, Stoppable } from "./queue";

export function watchSaves(sink: EventSink, folders: () => readonly string[], now: () => number): Stoppable {
  return vscode.workspace.onDidSaveTextDocument((doc) => {
    if (doc.uri.scheme !== "file") return;
    const at = now();
    for (const root of folders()) {
      const rel = relativeTo(root, doc.uri.fsPath);
      if (rel === undefined || rel === "." || Buffer.byteLength(rel) > EVENTS_MAX_PATH_BYTES) continue;
      sink.push(root, { kind: "save", event: { at_ms: at, path: rel } });
    }
  });
}
