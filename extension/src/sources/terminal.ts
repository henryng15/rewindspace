// Terminal commands from VS Code shell integration:
// window.onDidStartTerminalShellExecution and onDidEndTerminalShellExecution.
// Every workspace folder gets the start and the end of each command, since
// a command can change files anywhere. The command line is never logged.
//
// Two shell quirks (T1.3.10, spike S5): fish reports every end with an
// empty line, so an empty end repeats the line seen at the start; and an
// empty Enter is reported as a command with an empty line and no exit
// code. The start of an empty line is held back: its end sends nothing
// when the line is still empty and there is no exit code, and otherwise
// sends the end with the start time (a nested `sh` in zsh has an empty
// line and an exit code, so it is kept, without its open window).
import * as vscode from "vscode";

import { EVENTS_MAX_LINE_BYTES, EVENTS_MAX_PATH_BYTES, type TerminalCommandEvent } from "../protocol";
import { relativeTo, truncateUtf8 } from "./paths";
import type { EventSink, Stoppable } from "./queue";

interface Started {
  id: string;
  startMs: number;
  /** The command line seen at the start. */
  line: string;
}

export function watchTerminal(
  sink: EventSink,
  folders: () => readonly string[],
  now: () => number,
  newId: () => string,
): Stoppable {
  // The start and the end event carry the same execution object.
  const started = new WeakMap<vscode.TerminalShellExecution, Started>();

  const send = (exec: vscode.TerminalShellExecution, s: Started, rawLine: string, end?: { endMs: number; exitCode: number | undefined }) => {
    const line = truncateUtf8(rawLine, EVENTS_MAX_LINE_BYTES);
    // A cwd on another machine (an ssh session in the terminal) is unknown here.
    const cwd = exec.cwd?.scheme === "file" ? exec.cwd.fsPath : undefined;
    for (const root of folders()) {
      let rel = cwd === undefined ? "" : (relativeTo(root, cwd) ?? "");
      if (Buffer.byteLength(rel) > EVENTS_MAX_PATH_BYTES) rel = "";
      const event: TerminalCommandEvent = { id: s.id, line, cwd: rel, start_ms: s.startMs };
      if (end !== undefined) {
        event.end_ms = end.endMs;
        if (end.exitCode !== undefined) event.exit_code = end.exitCode;
      }
      sink.push(root, { kind: "command", event });
    }
  };

  const onStart = vscode.window.onDidStartTerminalShellExecution((e) => {
    const s = { id: newId(), startMs: now(), line: e.execution.commandLine.value };
    started.set(e.execution, s);
    if (s.line !== "") send(e.execution, s, s.line);
  });
  const onEnd = vscode.window.onDidEndTerminalShellExecution((e) => {
    // A command that started before the extension did has no start: it
    // gets a new id and starts at its end.
    const s = started.get(e.execution) ?? { id: newId(), startMs: now(), line: "" };
    // The wall clock may have stepped back since the start; an end before
    // the start would make the daemon refuse the whole call.
    const endMs = Math.max(now(), s.startMs);
    started.delete(e.execution);
    const line = e.execution.commandLine.value === "" ? s.line : e.execution.commandLine.value;
    const exitCode = e.exitCode !== undefined && Number.isSafeInteger(e.exitCode) ? e.exitCode : undefined;
    // An empty Enter, or an empty end whose start was held back.
    if (line === "" && exitCode === undefined) return;
    send(e.execution, s, line, { endMs, exitCode });
  });
  return {
    dispose: () => {
      onStart.dispose();
      onEnd.dispose();
    },
  };
}
