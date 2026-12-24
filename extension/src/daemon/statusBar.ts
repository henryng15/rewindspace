// Phase 0 status bar item (P0-FR-07). These texts are the internal-alpha
// interim; T1.7.5 replaces them with docs/design/DESIGN.md section Status bar item.
import * as vscode from "vscode";

import type { DaemonState } from "./client";

const PRESENTATION: Record<DaemonState, { text: string; label: string }> = {
  connected: { text: "Rewindspace: connected", label: "Rewindspace is connected to its background service." },
  starting: { text: "Rewindspace: starting", label: "Rewindspace is starting its background service." },
  "not running": { text: "Rewindspace: not running", label: "Rewindspace background service is not running." },
};

export function statusPresentation(state: DaemonState): { text: string; label: string } {
  return PRESENTATION[state];
}

/** One item on the left; hidden until the first state is known. */
export class StatusBar implements vscode.Disposable {
  private readonly item = vscode.window.createStatusBarItem("rewindspace.status", vscode.StatusBarAlignment.Left);

  constructor() {
    this.item.name = "Rewindspace";
  }

  set(state: DaemonState): void {
    const { text, label } = statusPresentation(state);
    this.item.text = text;
    this.item.tooltip = label;
    // Screen readers read the full sentence (EXPERIENCE.md Accessibility Floor).
    this.item.accessibilityInformation = { label };
    this.item.show();
  }

  dispose(): void {
    this.item.dispose();
  }
}
