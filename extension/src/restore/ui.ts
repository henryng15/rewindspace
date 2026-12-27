// The restore UI in VS Code (T1.7.4): the modal preview, Choose files...,
// the progress notification, the result notifications, and the commands of
// the Timeline rows (Undo this action, Resume, Undo restore).

import * as vscode from "vscode";

import type { Request } from "../timeline";
import type { TimelineNode, TimelineView } from "../timelineView";
import { RestoreFlow } from "./flow";
import { copyPathProblem } from "./text";

export const RESTORE_COMMANDS = {
  undoAction: "rewindspace.timeline.undoAction",
  resume: "rewindspace.restore.resume",
  undo: "rewindspace.restore.undo",
} as const;

export interface RestoreUiDeps {
  request: Request;
  /** The name of the window's folder of a workspace id. */
  folderName(ws: string): string;
  maxFileMiB(ws: string): number;
  timeline(): TimelineView;
}

/** The restore flow wired to VS Code, with its commands. */
export interface RestoreUi {
  /** The flow; its deps are the test seam of the e2e test (ExtensionApi.restore). */
  readonly flow: RestoreFlow;
  dispose(): void;
}

export function registerRestore(d: RestoreUiDeps): RestoreUi {
  const flow = new RestoreFlow({
    request: d.request,
    now: () => Date.now(),
    folderName: (ws) => d.folderName(ws),
    maxFileMiB: (ws) => d.maxFileMiB(ws),
    confirm: async (message, detail, buttons) => await vscode.window.showWarningMessage(message, { modal: true, detail }, ...buttons),
    choose: async (items) => {
      const pickable = items.filter((i) => i.pickable);
      const others = items.filter((i) => !i.pickable);
      // A QuickPick item cannot be disabled: the files that cannot be restored
      // are listed under a separator, with their reason, and ignored when picked.
      const picked = await vscode.window.showQuickPick(
        [
          ...pickable.map((i) => ({ label: i.path, description: i.description, picked: true, path: i.path })),
          ...(others.length > 0 ? [{ label: "Cannot be restored", kind: vscode.QuickPickItemKind.Separator, path: "" }] : []),
          ...others.map((i) => ({ label: `$(circle-slash) ${i.path}`, description: i.description, path: "" })),
        ],
        { canPickMany: true, placeHolder: "Restore these files" },
      );
      return picked?.map((p) => p.path).filter((p) => p !== "");
    },
    progress: async (title, task) => {
      await vscode.window.withProgress(
        { location: vscode.ProgressLocation.Notification, title, cancellable: false },
        (progress) => task((message, increment) => {
          progress.report({ message, increment });
        }),
      );
    },
    info: async (message, buttons) => await vscode.window.showInformationMessage(message, ...buttons),
    error: async (message, buttons) => await vscode.window.showErrorMessage(message, ...buttons),
    changed: (relist) => {
      d.timeline().workspacesChanged();
      if (relist) d.timeline().changed();
    },
    reveal: (r) => void d.timeline().revealRestore(r),
    askPath: async (prompt, value) =>
      await vscode.window.showInputBox({
        prompt,
        value,
        // Select the name, not its folder.
        valueSelection: [value.lastIndexOf("/") + 1, value.length],
        validateInput: (v) => copyPathProblem(v),
      }),
    showAction: (ws, actionId) => void d.timeline().reveal(ws, actionId),
  });
  const disposables = [
    vscode.commands.registerCommand(RESTORE_COMMANDS.undoAction, (node?: TimelineNode) =>
      node?.type === "action" ? flow.undoAction(node.ws, node.action) : undefined,
    ),
    vscode.commands.registerCommand(RESTORE_COMMANDS.resume, (node?: TimelineNode) =>
      node?.type === "restore" ? flow.resume(node.record) : undefined,
    ),
    vscode.commands.registerCommand(RESTORE_COMMANDS.undo, (node?: TimelineNode) =>
      node?.type === "restore" ? flow.undoRestore(node.record) : undefined,
    ),
  ];
  return {
    flow,
    dispose: () => {
      for (const x of disposables.splice(0)) x.dispose();
    },
  };
}
