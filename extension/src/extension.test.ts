import { chmodSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import * as path from "node:path";
import type { ExtensionContext } from "vscode";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { activate, deactivate } from "./extension";
import { SETTING_DEFAULTS, SETTING_KEYS } from "./settings";

interface FakeItem {
  text: string;
  show: ReturnType<typeof vi.fn>;
  dispose: ReturnType<typeof vi.fn>;
}
const items: FakeItem[] = [];

// The real `vscode` module exists only inside the extension host.
vi.mock("vscode", () => ({
  StatusBarAlignment: { Left: 1, Right: 2 },
  commands: {
    registerCommand: vi.fn(() => ({ dispose: vi.fn() })),
  },
  workspace: {
    workspaceFolders: undefined,
    onDidSaveTextDocument: vi.fn(() => ({ dispose: vi.fn() })),
    onDidChangeConfiguration: vi.fn(() => ({ dispose: vi.fn() })),
    onDidChangeWorkspaceFolders: vi.fn(() => ({ dispose: vi.fn() })),
    getConfiguration: vi.fn(() => ({ get: () => undefined })),
  },
  extensions: { getExtension: vi.fn(() => undefined) },
  window: {
    onDidStartTerminalShellExecution: vi.fn(() => ({ dispose: vi.fn() })),
    onDidEndTerminalShellExecution: vi.fn(() => ({ dispose: vi.fn() })),
    createStatusBarItem: vi.fn(() => {
      const item: FakeItem = { text: "", show: vi.fn(), dispose: vi.fn() };
      items.push(item);
      return item;
    }),
    showInformationMessage: vi.fn(),
    showWarningMessage: vi.fn(),
    showErrorMessage: vi.fn(),
  },
}));

let root = "";
let savedEnv: NodeJS.ProcessEnv;
let context: ExtensionContext;

beforeEach(() => {
  vi.clearAllMocks();
  items.length = 0;
  root = mkdtempSync(path.join(tmpdir(), "rws-act-"));
  // Never reach the developer's real daemon.
  savedEnv = { ...process.env };
  process.env.XDG_RUNTIME_DIR = path.join(root, "run");
  process.env.XDG_STATE_HOME = path.join(root, "state");
  context = {
    subscriptions: [],
    extensionPath: path.join(root, "ext"),
    extension: { packageJSON: { version: "0.0.0" } },
    globalState: { get: () => undefined, update: () => Promise.resolve() },
  } as unknown as ExtensionContext;
});

afterEach(() => {
  for (const d of context.subscriptions) d.dispose();
  process.env = savedEnv;
  rmSync(root, { recursive: true, force: true });
});

describe("activate", () => {
  it("shows that the platform is not supported when no binary is bundled", async () => {
    const vscode = await import("vscode");
    activate(context);

    expect(vscode.window.showErrorMessage).toHaveBeenCalledWith("This platform is not supported yet");
    expect(items).toHaveLength(1);
    expect(items[0]?.text).toBe("Rewindspace: not running");
  });

  it("returns in under 200 ms and starts the daemon in the background (P0-NFR-01)", async () => {
    const vscode = await import("vscode");
    // A stand-in daemon that fails at once, so nothing outlives the test.
    const bin = path.join(root, "ext", "bin", `${process.platform}-${process.arch}`, "rewindspaced");
    mkdirSync(path.dirname(bin), { recursive: true });
    writeFileSync(bin, "#!/bin/sh\nexit 1\n");
    chmodSync(bin, 0o755);

    const t0 = performance.now();
    activate(context);
    const ms = performance.now() - t0;
    console.log(`activate() returned in ${ms.toFixed(1)} ms`);
    expect(ms).toBeLessThan(200);

    expect(context.subscriptions.length).toBeGreaterThan(0);
    await vi.waitFor(() => {
      expect(vscode.window.showErrorMessage).toHaveBeenCalledWith(
        "Rewindspace could not start its background service (exit code 1).",
      );
    });
    expect(items[0]?.text).toBe("Rewindspace: not running");
    expect(vscode.window.showErrorMessage).not.toHaveBeenCalledWith("This platform is not supported yet");
  });

  it("registers the Purge History command (P1-FR-83)", async () => {
    const vscode = await import("vscode");
    const bin = path.join(root, "ext", "bin", `${process.platform}-${process.arch}`, "rewindspaced");
    mkdirSync(path.dirname(bin), { recursive: true });
    writeFileSync(bin, "#!/bin/sh\nexit 1\n");
    chmodSync(bin, 0o755);

    activate(context);
    expect(vscode.commands.registerCommand).toHaveBeenCalledWith("rewindspace.purgeHistory", expect.any(Function));
    await vi.waitFor(() => {
      expect(vscode.window.showErrorMessage).toHaveBeenCalled();
    });
  });

  it("starts the event sources (T1.3.1)", async () => {
    const vscode = await import("vscode");
    const bin = path.join(root, "ext", "bin", `${process.platform}-${process.arch}`, "rewindspaced");
    mkdirSync(path.dirname(bin), { recursive: true });
    writeFileSync(bin, "#!/bin/sh\nexit 1\n");
    chmodSync(bin, 0o755);

    activate(context);
    expect(vscode.workspace.onDidSaveTextDocument).toHaveBeenCalledTimes(1);
    expect(vscode.window.onDidStartTerminalShellExecution).toHaveBeenCalledTimes(1);
    expect(vscode.window.onDidEndTerminalShellExecution).toHaveBeenCalledTimes(1);
    await vi.waitFor(() => {
      expect(vscode.window.showErrorMessage).toHaveBeenCalled();
    });
  });

  it("follows setting and folder changes (T1.7.1)", async () => {
    const vscode = await import("vscode");
    const bin = path.join(root, "ext", "bin", `${process.platform}-${process.arch}`, "rewindspaced");
    mkdirSync(path.dirname(bin), { recursive: true });
    writeFileSync(bin, "#!/bin/sh\nexit 1\n");
    chmodSync(bin, 0o755);

    activate(context);
    expect(vscode.workspace.onDidChangeConfiguration).toHaveBeenCalledTimes(1);
    expect(vscode.workspace.onDidChangeWorkspaceFolders).toHaveBeenCalledTimes(1);
    await vi.waitFor(() => {
      expect(vscode.window.showErrorMessage).toHaveBeenCalled();
    });
  });
});

interface ConfigProperty {
  type?: unknown;
  default?: unknown;
  scope?: unknown;
  description?: unknown;
  markdownDescription?: unknown;
}

describe("package.json", () => {
  it("contributes every Phase 1 setting with its default, per folder (T1.7.1)", () => {
    const pkg = JSON.parse(readFileSync(path.join(import.meta.dirname, "..", "package.json"), "utf8")) as {
      contributes?: { configuration?: { title?: unknown; properties?: Record<string, ConfigProperty> } };
    };
    const props = pkg.contributes?.configuration?.properties ?? {};
    expect(Object.keys(props).sort()).toEqual(SETTING_KEYS.map((k) => `rewindspace.${k}`).sort());
    for (const key of SETTING_KEYS) {
      const prop = props[`rewindspace.${key}`];
      expect(prop?.default, key).toEqual(SETTING_DEFAULTS[key]);
      expect(prop?.scope, key).toBe("resource");
      expect(typeof (prop?.markdownDescription ?? prop?.description), key).toBe("string");
    }
  });

  it("contributes Rewindspace: Purge History", () => {
    const pkg = JSON.parse(readFileSync(path.join(import.meta.dirname, "..", "package.json"), "utf8")) as {
      contributes?: { commands?: unknown[] };
    };
    expect(pkg.contributes?.commands ?? []).toContainEqual({
      command: "rewindspace.purgeHistory",
      title: "Purge History",
      category: "Rewindspace",
    });
  });
});

describe("deactivate", () => {
  it("returns without error", () => {
    expect(() => {
      deactivate();
    }).not.toThrow();
  });
});
