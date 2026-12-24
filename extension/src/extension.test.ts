import type { ExtensionContext } from "vscode";
import { describe, expect, it, vi } from "vitest";

import { activate, deactivate } from "./extension";

// The real `vscode` module exists only inside the extension host.
vi.mock("vscode", () => ({
  window: {
    createStatusBarItem: vi.fn(),
    showInformationMessage: vi.fn(),
    showWarningMessage: vi.fn(),
    showErrorMessage: vi.fn(),
  },
}));

describe("activate", () => {
  it("starts without registering anything or showing UI", async () => {
    const vscode = await import("vscode");
    const context = { subscriptions: [] } as unknown as ExtensionContext;

    expect(() => {
      activate(context);
    }).not.toThrow();

    expect(context.subscriptions).toHaveLength(0);
    expect(vscode.window.createStatusBarItem).not.toHaveBeenCalled();
    expect(vscode.window.showInformationMessage).not.toHaveBeenCalled();
    expect(vscode.window.showWarningMessage).not.toHaveBeenCalled();
    expect(vscode.window.showErrorMessage).not.toHaveBeenCalled();
  });
});

describe("deactivate", () => {
  it("returns without error", () => {
    expect(() => {
      deactivate();
    }).not.toThrow();
  });
});
