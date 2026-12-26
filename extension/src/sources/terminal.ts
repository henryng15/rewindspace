// Terminal commands from VS Code shell integration:
// window.onDidStartTerminalShellExecution and onDidEndTerminalShellExecution.
// Every workspace folder gets the start and the end of each command, since
// a command can change files anywhere. The command line is never logged.
import * as vscode from "vscode";

import { EVENTS_MAX_LINE_BYTES, EVENTS_MAX_PATH_BYTES, type TerminalCommandEvent } from "../protocol";
import { relativeTo, truncateUtf8 } from "./paths";
import type { EventSink, Stoppable } from "./queue";

interface Started {
  id: string;
  startMs: number;
}

export function watchTerminal(
  sink: EventSink,
  folders: () => readonly string[],
  now: () => number,
  newId: () => string,
): Stoppable {
  // The start and the end event carry the same execution object.
  const started = new WeakMap<vscode.TerminalShellExecution, Started>();

  const send = (exec: vscode.TerminalShellExecution, s: Started, end?: { endMs: number; exitCode: number | undefined }) => {
    const line = truncateUtf8(exec.commandLine.value, EVENTS_MAX_LINE_BYTES);
    // A cwd on another machine (an ssh session in the terminal) is unknown here.
    const cwd = exec.cwd?.scheme === "file" ? exec.cwd.fsPath : undefined;
    for (const root of folders()) {
      let rel = cwd === undefined ? "" : (relativeTo(root, cwd) ?? "");
      if (Buffer.byteLength(rel) > EVENTS_MAX_PATH_BYTES) rel = "";
      const event: TerminalCommandEvent = { id: s.id, line, cwd: rel, start_ms: s.startMs };
      if (end !== undefined) {
        event.end_ms = end.endMs;
        if (end.exitCode !== undefined && Number.isSafeInteger(end.exitCode)) event.exit_code = end.exitCode;
      }
      sink.push(root, { kind: "command", event });
    }
  };

  const onStart = vscode.window.onDidStartTerminalShellExecution((e) => {
    const s = { id: newId(), startMs: now() };
    started.set(e.execution, s);
    send(e.execution, s);
  });
  const onEnd = vscode.window.onDidEndTerminalShellExecution((e) => {
    // A command that started before the extension did has no start: it
    // gets a new id and starts at its end.
    const s = started.get(e.execution) ?? { id: newId(), startMs: now() };
    // The wall clock may have stepped back since the start; an end before
    // the start would make the daemon refuse the whole call.
    const endMs = Math.max(now(), s.startMs);
    started.delete(e.execution);
    send(e.execution, s, { endMs, exitCode: e.exitCode });
  });
  return {
    dispose: () => {
      onStart.dispose();
      onEnd.dispose();
    },
  };
}
