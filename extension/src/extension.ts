import type { ExtensionContext } from "vscode";

export function activate(_context: ExtensionContext): void {
  throw new Error("not implemented");
}

export function deactivate(): void {
  // Nothing to release: the daemon outlives the extension.
}
