import { chmodSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import * as path from "node:path";
import type { ExtensionContext } from "vscode";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { activate, deactivate } from "./extension";
import { SETTING_DEFAULTS, SETTING_KEYS } from "./settings";

interface FakeItem {
  text: string;
  accessibilityInformation?: { label: string };
  show: ReturnType<typeof vi.fn>;
  hide: ReturnType<typeof vi.fn>;
  dispose: ReturnType<typeof vi.fn>;
}
const items: FakeItem[] = [];
const folders = vi.hoisted(() => ({ list: undefined as { name: string; uri: { fsPath: string; scheme: string } }[] | undefined }));

// The real `vscode` module exists only inside the extension host.
vi.mock("vscode", () => ({
  StatusBarAlignment: { Left: 1, Right: 2 },
  TreeItemCollapsibleState: { None: 0, Collapsed: 1, Expanded: 2 },
  ThemeColor: class {
    constructor(public id: string) {}
  },
  MarkdownString: class {
    appendText() {
      return this;
    }
    appendMarkdown() {
      return this;
    }
  },
  EventEmitter: class {
    event = () => ({ dispose: vi.fn() });
    fire() {
      return undefined;
    }
    dispose() {
      return undefined;
    }
  },
  commands: {
    registerCommand: vi.fn(() => ({ dispose: vi.fn() })),
    executeCommand: vi.fn(() => Promise.resolve()),
  },
  workspace: {
    get workspaceFolders() {
      return folders.list;
    },
    onDidSaveTextDocument: vi.fn(() => ({ dispose: vi.fn() })),
    onDidChangeConfiguration: vi.fn(() => ({ dispose: vi.fn() })),
    onDidChangeWorkspaceFolders: vi.fn(() => ({ dispose: vi.fn() })),
    getConfiguration: vi.fn(() => ({ get: () => undefined })),
    registerTextDocumentContentProvider: vi.fn(() => ({ dispose: vi.fn() })),
  },
  extensions: { getExtension: vi.fn(() => undefined) },
  window: {
    onDidStartTerminalShellExecution: vi.fn(() => ({ dispose: vi.fn() })),
    onDidEndTerminalShellExecution: vi.fn(() => ({ dispose: vi.fn() })),
    createStatusBarItem: vi.fn(() => {
      const item: FakeItem = { text: "", show: vi.fn(), hide: vi.fn(), dispose: vi.fn() };
      items.push(item);
      return item;
    }),
    showInformationMessage: vi.fn(),
    showWarningMessage: vi.fn(),
    showErrorMessage: vi.fn(),
    createTreeView: vi.fn(() => ({ onDidChangeVisibility: vi.fn(() => ({ dispose: vi.fn() })), dispose: vi.fn() })),
    registerFileDecorationProvider: vi.fn(() => ({ dispose: vi.fn() })),
    onDidChangeActiveTextEditor: vi.fn(() => ({ dispose: vi.fn() })),
    activeTextEditor: undefined,
  },
}));

let root = "";
let savedEnv: NodeJS.ProcessEnv;
let context: ExtensionContext;

beforeEach(() => {
  vi.clearAllMocks();
  items.length = 0;
  folders.list = [{ name: "app", uri: { fsPath: "/home/dev/app", scheme: "file" } }];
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
    // No service: Unprotected at once (DESIGN, status bar item).
    expect(items[0]?.text).toBe("$(circle-slash) Unprotected");
    expect(items[0]?.accessibilityInformation).toEqual({
      label: "Rewindspace: Unprotected. Background service not reachable.",
    });
    expect(items[0]?.show).toHaveBeenCalled();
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
    expect(items[0]?.text).toBe("$(circle-slash) Unprotected");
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

  it("registers Show Protection Report and Open Storage and the Storage view (T1.7.5)", async () => {
    const vscode = await import("vscode");
    activate(context);
    expect(vscode.commands.registerCommand).toHaveBeenCalledWith("rewindspace.showReport", expect.any(Function));
    expect(vscode.commands.registerCommand).toHaveBeenCalledWith("rewindspace.openStorage", expect.any(Function));
    expect(vscode.window.createTreeView).toHaveBeenCalledWith("rewindspace.storage", expect.anything());

    const calls = vi.mocked(vscode.commands.registerCommand).mock.calls as unknown as [string, () => unknown][];
    const openStorage = calls.find(([id]) => id === "rewindspace.openStorage")?.[1];
    openStorage?.();
    expect(vscode.commands.executeCommand).toHaveBeenCalledWith("rewindspace.storage.focus");
  });

  it("hides the status bar item with no folder open", () => {
    folders.list = undefined;
    activate(context);
    expect(items[0]?.show).not.toHaveBeenCalled();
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

describe("activate, Timeline (T1.7.2)", () => {
  it("creates the Timeline view with its commands and file decorations", async () => {
    const vscode = await import("vscode");
    const bin = path.join(root, "ext", "bin", `${process.platform}-${process.arch}`, "rewindspaced");
    mkdirSync(path.dirname(bin), { recursive: true });
    writeFileSync(bin, "#!/bin/sh\nexit 1\n");
    chmodSync(bin, 0o755);

    activate(context);
    expect(vscode.window.createTreeView).toHaveBeenCalledWith("rewindspace.timeline", expect.anything());
    expect(vscode.window.registerFileDecorationProvider).toHaveBeenCalledTimes(1);
    for (const id of ["refresh", "filter", "clearFilter", "loadMore", "retry"]) {
      expect(vscode.commands.registerCommand).toHaveBeenCalledWith(`rewindspace.timeline.${id}`, expect.any(Function));
    }
    await vi.waitFor(() => {
      expect(vscode.window.showErrorMessage).toHaveBeenCalled();
    });
  });
});

describe("activate, File History (T1.7.3)", () => {
  it("creates the File History view, the rewindspace: content provider and its commands", async () => {
    const vscode = await import("vscode");
    const bin = path.join(root, "ext", "bin", `${process.platform}-${process.arch}`, "rewindspaced");
    mkdirSync(path.dirname(bin), { recursive: true });
    writeFileSync(bin, "#!/bin/sh\nexit 1\n");
    chmodSync(bin, 0o755);

    const api = activate(context);
    expect(api?.fileHistory).toBeDefined();
    expect(vscode.window.createTreeView).toHaveBeenCalledWith("rewindspace.fileHistory", expect.anything());
    expect(vscode.workspace.registerTextDocumentContentProvider).toHaveBeenCalledWith("rewindspace", expect.anything());
    expect(vscode.window.onDidChangeActiveTextEditor).toHaveBeenCalledTimes(1);
    expect(vscode.commands.registerCommand).toHaveBeenCalledWith("rewindspace.showFileHistory", expect.any(Function));
    for (const id of FILE_HISTORY_ITEM_COMMANDS) {
      expect(vscode.commands.registerCommand).toHaveBeenCalledWith(`rewindspace.fileHistory.${id}`, expect.any(Function));
    }
    await vi.waitFor(() => {
      expect(vscode.window.showErrorMessage).toHaveBeenCalled();
    });
  });
});

const FILE_HISTORY_ITEM_COMMANDS = [
  "refresh",
  "loadMore",
  "retry",
  "diffWithCurrent",
  "diffWithPrevious",
  "diffWithVersion",
  "reveal",
  "restore",
  "restoreToCopy",
];

interface Contributes {
  commands?: { command: string; title: string; category?: string; icon?: string }[];
  viewsContainers?: { activitybar?: { id: string; title: string; icon: string }[] };
  views?: Record<string, { id: string; name: string }[]>;
  viewsWelcome?: { view: string; contents: string; when?: string }[];
  menus?: Record<string, { command: string; when?: string; group?: string }[]>;
}

describe("package.json, Timeline (T1.7.2)", () => {
  const pkg = JSON.parse(readFileSync(path.join(import.meta.dirname, "..", "package.json"), "utf8")) as {
    contributes: Contributes;
  };
  const c = pkg.contributes;

  it("puts the Timeline view in the Rewindspace view container of the activity bar", () => {
    expect(c.viewsContainers?.activitybar).toContainEqual({
      id: "rewindspace",
      title: "Rewindspace",
      icon: "media/rewindspace.svg",
    });
    expect(c.views?.rewindspace?.[0]).toEqual({ id: "rewindspace.timeline", name: "Timeline" });
    const svg = readFileSync(path.join(import.meta.dirname, "..", "media", "rewindspace.svg"), "utf8");
    expect(svg).toContain("currentColor");
    // The icon ships in the VSIX.
    expect(readFileSync(path.join(import.meta.dirname, "..", ".vscodeignore"), "utf8")).toContain(
      "!media/rewindspace.svg",
    );
  });

  it("puts filter, clear filter and refresh in the view title, never in the Command Palette", () => {
    const titles = c.menus?.["view/title"] ?? [];
    expect(titles).toContainEqual({
      command: "rewindspace.timeline.filter",
      when: "view == rewindspace.timeline",
      group: "navigation@1",
    });
    expect(titles).toContainEqual({
      command: "rewindspace.timeline.clearFilter",
      when: "view == rewindspace.timeline && rewindspace.timelineFiltered",
      group: "navigation@2",
    });
    expect(titles).toContainEqual({
      command: "rewindspace.timeline.refresh",
      when: "view == rewindspace.timeline",
      group: "navigation@3",
    });
    const palette = c.menus?.commandPalette ?? [];
    for (const id of ["refresh", "filter", "clearFilter", "loadMore", "retry"]) {
      expect(c.commands?.some((x) => x.command === `rewindspace.timeline.${id}`)).toBe(true);
      expect(palette).toContainEqual({ command: `rewindspace.timeline.${id}`, when: "false" });
    }
    expect(c.commands?.find((x) => x.command === "rewindspace.timeline.filter")?.icon).toBe("$(filter)");
  });

  it("has the EXPERIENCE welcome texts of the Timeline", () => {
    expect(c.viewsWelcome).toContainEqual({
      view: "rewindspace.timeline",
      contents: "Open a folder to protect it.\n[Open Folder](command:vscode.openFolder)",
      when: "workbenchState == empty",
    });
    expect(c.viewsWelcome).toContainEqual({
      view: "rewindspace.timeline",
      contents: "No changes yet. Actions appear here as files change.",
      when: "rewindspace.timelineEmpty",
    });
  });
});

describe("package.json, File History (T1.7.3)", () => {
  const pkg = JSON.parse(readFileSync(path.join(import.meta.dirname, "..", "package.json"), "utf8")) as {
    contributes: Contributes;
  };
  const c = pkg.contributes;
  const menu = (where: string) => c.menus?.[where] ?? [];

  it("puts the File History view after the Timeline in the Rewindspace container", () => {
    expect(c.views?.rewindspace?.[1]).toEqual({ id: "rewindspace.fileHistory", name: "File History" });
  });

  it("contributes Rewindspace: Show File History in the Command Palette and the explorer and editor tab menus", () => {
    expect(c.commands).toContainEqual({
      command: "rewindspace.showFileHistory",
      title: "Show File History",
      category: "Rewindspace",
    });
    expect(menu("commandPalette").some((m) => m.command === "rewindspace.showFileHistory")).toBe(false);
    expect(menu("explorer/context")).toContainEqual({
      command: "rewindspace.showFileHistory",
      when: "resourceScheme == file && !explorerResourceIsFolder",
      group: "rewindspace@1",
    });
    expect(menu("editor/title/context")).toContainEqual({
      command: "rewindspace.showFileHistory",
      when: "resourceScheme == file",
      group: "rewindspace@1",
    });
  });

  it("keeps the version commands in the view, out of the Command Palette", () => {
    for (const id of FILE_HISTORY_ITEM_COMMANDS) {
      expect(c.commands?.some((x) => x.command === `rewindspace.fileHistory.${id}`)).toBe(true);
      expect(menu("commandPalette")).toContainEqual({ command: `rewindspace.fileHistory.${id}`, when: "false" });
    }
    expect(menu("view/title")).toContainEqual({
      command: "rewindspace.fileHistory.refresh",
      when: "view == rewindspace.fileHistory",
      group: "navigation@1",
    });
  });

  it("has the inline Diff on a content row, Reveal diff on a secret row, and restore in the context menu", () => {
    const items = menu("view/item/context");
    expect(items).toContainEqual({
      command: "rewindspace.fileHistory.diffWithCurrent",
      when: "view == rewindspace.fileHistory && viewItem == version-content",
      group: "inline@1",
    });
    expect(items).toContainEqual({
      command: "rewindspace.fileHistory.reveal",
      when: "view == rewindspace.fileHistory && viewItem == version-secret",
      group: "inline@1",
    });
    for (const id of ["diffWithCurrent", "diffWithPrevious", "diffWithVersion"]) {
      expect(items.some((m) => m.command === `rewindspace.fileHistory.${id}` && m.group?.startsWith("1_diff"))).toBe(true);
    }
    for (const id of ["restore", "restoreToCopy"]) {
      expect(items.some((m) => m.command === `rewindspace.fileHistory.${id}` && m.group?.startsWith("2_restore"))).toBe(true);
    }
    // A row that cannot be restored, a missed marker and a hidden secret row match no diff; the first two no restore.
    const matches = (when: string | undefined, value: string) => {
      const eq = /viewItem == ([\w-]+)/.exec(when ?? "");
      const re = /viewItem =~ \/(.+)\/$/.exec(when ?? "");
      return (eq !== null && eq[1] === value) || (re?.[1] !== undefined && new RegExp(re[1]).test(value));
    };
    for (const value of ["version-unrestorable", "version-missed"]) {
      expect(items.filter((m) => matches(m.when, value))).toEqual([]);
    }
    expect(items.filter((m) => matches(m.when, "version-secret")).map((m) => m.command)).not.toContain(
      "rewindspace.fileHistory.diffWithCurrent",
    );
    const icon = (id: string) => c.commands?.find((x) => x.command === `rewindspace.fileHistory.${id}`)?.icon;
    expect([icon("diffWithCurrent"), icon("reveal"), icon("restoreToCopy")]).toEqual(["$(diff)", "$(eye)", "$(save-as)"]);
  });
});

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

describe("package.json (T1.7.5)", () => {
  const pkg = JSON.parse(readFileSync(path.join(import.meta.dirname, "..", "package.json"), "utf8")) as {
    contributes?: {
      commands?: unknown[];
      viewsContainers?: { activitybar?: { id: string; title: string; icon: string }[] };
      views?: Record<string, unknown[]>;
    };
  };

  it("contributes Show Protection Report and Open Storage", () => {
    expect(pkg.contributes?.commands ?? []).toContainEqual({
      command: "rewindspace.showReport",
      title: "Show Protection Report",
      category: "Rewindspace",
    });
    expect(pkg.contributes?.commands ?? []).toContainEqual({
      command: "rewindspace.openStorage",
      title: "Open Storage",
      category: "Rewindspace",
    });
  });

  it("contributes the Rewindspace view container with the Storage view, and ships its icon", () => {
    const container = pkg.contributes?.viewsContainers?.activitybar?.find((c) => c.id === "rewindspace");
    expect(container).toMatchObject({ title: "Rewindspace" });
    expect(pkg.contributes?.views?.rewindspace ?? []).toContainEqual({ id: "rewindspace.storage", name: "Storage" });
    const icon = path.join(import.meta.dirname, "..", container?.icon ?? "missing");
    const svg = readFileSync(icon, "utf8");
    expect(svg).toMatch(/^<svg /);
    // DESIGN Brand & Style: a rewind glyph over a folder outline, filled with currentColor (review nit 2).
    expect(svg).toContain('fill="currentColor"');
    expect(svg).not.toContain("stroke");
    expect(svg).toContain('viewBox="0 0 24 24"');
    const ignore = readFileSync(path.join(import.meta.dirname, "..", ".vscodeignore"), "utf8").split("\n");
    expect(ignore).toContain(`!${container?.icon ?? ""}`);
  });
});

describe("deactivate", () => {
  it("returns without error", () => {
    expect(() => {
      deactivate();
    }).not.toThrow();
  });
});
