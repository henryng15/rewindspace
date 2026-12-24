import type { ExtensionContext } from "vscode";

// Phase 0 bootstrap: the extension activates and does nothing yet.
// Finding, spawning and connecting to the daemon is task T0.5.
export function activate(_context: ExtensionContext): void {
  // Intentionally empty.
}

export function deactivate(): void {
  // Nothing to release yet.
}
