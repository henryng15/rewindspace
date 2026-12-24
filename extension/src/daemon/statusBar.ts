import * as vscode from "vscode";

import type { DaemonState } from "./client";

export function statusPresentation(_state: DaemonState): { text: string; label: string } {
  throw new Error("not implemented");
}

export class StatusBar implements vscode.Disposable {
  set(_state: DaemonState): void {
    throw new Error("not implemented");
  }

  dispose(): void {
    throw new Error("not implemented");
  }
}
