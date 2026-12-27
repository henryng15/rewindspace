import { beforeEach, describe, expect, it, vi } from "vitest";

import type { WorkspaceStatusResult } from "../protocol";
import { STORAGE_VIEW, StatusUi, type UiDeps } from "./ui";

interface FakeItem {
  id: string;
  alignment: number;
  name?: string;
  text: string;
  tooltip?: { parts: string[]; isTrusted?: unknown };
  command?: string;
  backgroundColor?: { id: string };
  accessibilityInformation?: { label: string };
  show: ReturnType<typeof vi.fn>;
  hide: ReturnType<typeof vi.fn>;
  dispose: ReturnType<typeof vi.fn>;
}
interface FakePanel {
  viewType: string;
  title: string;
  options: unknown;
  webview: { html: string; sets: number; value: string };
  reveal: ReturnType<typeof vi.fn>;
  dispose: () => void;
  disposeListener?: () => void;
}
interface FakeTreeView {
  id: string;
  provider: {
    getChildren(el?: unknown): { label: string; description?: string; collapsibleState: number; row?: unknown }[];
    getTreeItem(el: unknown): unknown;
    onDidChangeTreeData: (l: () => void) => unknown;
  };
  dispose: ReturnType<typeof vi.fn>;
}
const items: FakeItem[] = [];
const panels: FakePanel[] = [];
const trees: FakeTreeView[] = [];

// The real `vscode` module exists only inside the extension host.
vi.mock("vscode", () => {
  class EventEmitter {
    private listeners: (() => void)[] = [];
    event = (l: () => void) => {
      this.listeners.push(l);
      return { dispose: () => undefined };
    };
    fire() {
      for (const l of this.listeners) l();
    }
    dispose() {
      this.listeners = [];
    }
  }
  class MarkdownString {
    parts: string[] = [];
    isTrusted?: unknown;
    appendText(t: string) {
      this.parts.push(`text:${t}`);
      return this;
    }
    appendMarkdown(m: string) {
      this.parts.push(`md:${m}`);
      return this;
    }
  }
  class TreeItem {
    description?: string;
    constructor(
      public label: string,
      public collapsibleState: number,
    ) {}
  }
  return {
    StatusBarAlignment: { Left: 1, Right: 2 },
    TreeItemCollapsibleState: { None: 0, Collapsed: 1, Expanded: 2 },
    ViewColumn: { Active: -1 },
    EventEmitter,
    MarkdownString,
    TreeItem,
    ThemeColor: class {
      constructor(public id: string) {}
    },
    window: {
      createStatusBarItem: vi.fn((id: string, alignment: number) => {
        const item = { id, alignment, text: "", show: vi.fn(), hide: vi.fn(), dispose: vi.fn() };
        items.push(item);
        return item;
      }),
      createWebviewPanel: vi.fn((viewType: string, title: string, _col: unknown, options: unknown) => {
        const panel: FakePanel = {
          viewType,
          title,
          options,
          webview: {
            value: "",
            sets: 0,
            get html() {
              return this.value;
            },
            set html(v: string) {
              this.value = v;
              this.sets++;
            },
          },
          reveal: vi.fn(),
          dispose: () => panel.disposeListener?.(),
        };
        Object.assign(panel, {
          onDidDispose: (l: () => void) => {
            panel.disposeListener = l;
            return { dispose: () => undefined };
          },
        });
        panels.push(panel);
        return panel;
      }),
      createTreeView: vi.fn((id: string, opts: { treeDataProvider: FakeTreeView["provider"] }) => {
        const view = { id, provider: opts.treeDataProvider, dispose: vi.fn() };
        trees.push(view);
        return view;
      }),
    },
  };
});

const GiB = 1024 ** 3;
function st(over: Partial<WorkspaceStatusResult> = {}): WorkspaceStatusResult {
  return {
    state: "protected",
    reasons: [],
    lag_ms_p99: 300,
    queue_depth: 0,
    store_bytes: 1.2 * GiB,
    quota_bytes: 5 * GiB,
    unprotected: { excluded: 0, oversize: 0, unwatched_dirs: 0 },
    gaps_recent: 0,
    ...over,
  };
}

function setup(over: Partial<UiDeps> = {}) {
  const statuses = new Map<string, WorkspaceStatusResult>();
  const state = { reachable: true, ready: true };
  const stale = new Set<string>();
  let folders = [{ name: "app", path: "/w/app" }];
  const deps: UiDeps = {
    folders: () => folders,
    tracker: {
      status: (p: string) => statuses.get(p),
      get reachable() {
        return state.reachable;
      },
      ready: () => state.ready,
      stale: (p: string) => stale.has(p),
    },
    retentionDays: () => 7,
    maxFileMiB: () => 32,
    now: () => new Date(2026, 11, 27, 15, 30),
    ...over,
  };
  const ui = new StatusUi(deps);
  const item = items.at(-1) as FakeItem;
  return {
    ui,
    item,
    statuses,
    state,
    stale,
    setFolders: (f: typeof folders) => {
      folders = f;
    },
  };
}

beforeEach(() => {
  items.length = 0;
  panels.length = 0;
  trees.length = 0;
});

describe("StatusUi status bar item", () => {
  it("is one left item, hidden until the tracker is ready", () => {
    const { ui, item, state } = setup();
    expect(items).toHaveLength(1);
    expect(item).toMatchObject({ id: "rewindspace.status", alignment: 1, name: "Rewindspace" });
    state.ready = false;
    ui.render();
    expect(item.show).not.toHaveBeenCalled();
    ui.dispose();
    expect(item.dispose).toHaveBeenCalledOnce();
  });

  it("shows the state with a trusted tooltip that links only the report, and a full-sentence label", () => {
    const { ui, item, statuses } = setup();
    statuses.set("/w/app", st());
    ui.render();
    expect(item.show).toHaveBeenCalled();
    expect(item.text).toBe("$(shield) Protected · 0.3 s");
    expect(item.command).toBe("rewindspace.showReport");
    expect(item.backgroundColor).toBeUndefined();
    expect(item.accessibilityInformation).toEqual({
      label: "Rewindspace: Protected. Changes become durable in about 0.3 s (p99).",
    });
    expect(item.tooltip?.parts).toEqual([
      "text:Rewindspace: Protected. Changes become durable in about 0.3 s (p99).",
      "md:\n\n",
      "text:History uses 1.2 GiB of 5.0 GiB.",
      "md:\n\n",
      "md:[Show Protection Report](command:rewindspace.showReport)",
    ]);
    expect(item.tooltip?.isTrusted).toEqual({ enabledCommands: ["rewindspace.showReport"] });
    ui.dispose();
  });

  it("uses the warning background for Degraded and the error background for Unprotected", () => {
    const { ui, item, statuses, state } = setup();
    statuses.set("/w/app", st({ state: "degraded", reasons: [{ cause: "capture_slow" }] }));
    ui.render();
    expect(item.text).toBe("$(warning) Degraded");
    expect(item.backgroundColor?.id).toBe("statusBarItem.warningBackground");

    state.reachable = false;
    ui.render();
    expect(item.text).toBe("$(circle-slash) Unprotected");
    expect(item.backgroundColor?.id).toBe("statusBarItem.errorBackground");
    ui.dispose();
  });

  it("hides with no folder open", () => {
    const { ui, item, setFolders } = setup();
    setFolders([]);
    ui.render();
    expect(item.hide).toHaveBeenCalled();
    expect(item.show).not.toHaveBeenCalled();
    ui.dispose();
  });
});

describe("StatusUi stale status (T1.7.5 review S2)", () => {
  it("shows a folder whose status stopped refreshing as Unprotected, not reachable", () => {
    const { ui, item, statuses, stale } = setup();
    statuses.set("/w/app", st());
    stale.add("/w/app");
    ui.render();
    expect(item.text).toBe("$(circle-slash) Unprotected");
    expect(item.accessibilityInformation).toEqual({
      label: "Rewindspace: Unprotected. Background service not reachable.",
    });
    ui.dispose();
  });
});

describe("StatusUi Protection Report", () => {
  it("sets the page only when it changed, so a poll with the same status does not reload it (review S1)", () => {
    const { ui, statuses } = setup();
    statuses.set("/w/app", st());
    ui.showReport();
    const panel = panels[0] as FakePanel;
    expect(panel.webview.sets).toBe(1);
    ui.render();
    ui.render();
    expect(panel.webview.sets).toBe(1);
    statuses.set("/w/app", st({ lag_ms_p99: 900 }));
    ui.render();
    expect(panel.webview.sets).toBe(2);
    ui.dispose();
  });

  it("opens one panel without scripts, reveals it again, redraws it and opens a new one once closed", () => {
    const { ui, statuses } = setup();
    statuses.set("/w/app", st());
    ui.showReport();
    expect(panels).toHaveLength(1);
    const panel = panels[0] as FakePanel;
    expect(panel).toMatchObject({ viewType: "rewindspace.report", title: "Protection Report" });
    expect(panel.options).toMatchObject({ enableScripts: false });
    expect(panel.webview.html).toContain("Rewindspace: Protected.");

    ui.showReport();
    expect(panels).toHaveLength(1);
    expect(panel.reveal).toHaveBeenCalled();

    statuses.set("/w/app", st({ state: "paused", paused_at: new Date(2026, 11, 27, 15, 2).getTime() }));
    ui.render();
    expect(panel.webview.html).toContain("Rewindspace: Paused at 15:02.");

    panel.dispose();
    ui.showReport();
    expect(panels).toHaveLength(2);
    ui.dispose();
  });
});

describe("StatusUi report at a section (T1.7.6)", () => {
  it("opens a new panel at the section with scripts on, for the page's one nonce script", () => {
    const { ui, statuses } = setup();
    statuses.set("/w/app", st());
    ui.showReport("coverage");
    const panel = panels[0] as FakePanel;
    expect(panel.options).toMatchObject({ enableScripts: true });
    expect(panel.webview.html).toContain(`document.getElementById("coverage").scrollIntoView();`);
    ui.dispose();
  });

  it("moves an open panel to the section, and scrolls again when the same section is asked again", () => {
    const { ui, statuses } = setup();
    statuses.set("/w/app", st());
    ui.showReport();
    const panel = panels[0] as FakePanel;
    expect(panel.webview.html).not.toContain("<script");
    ui.showReport("storage");
    expect(panels).toHaveLength(1);
    expect(panel.reveal).toHaveBeenCalled();
    expect((panel.webview as unknown as { options?: unknown }).options).toMatchObject({ enableScripts: true });
    expect(panel.webview.html).toContain(`document.getElementById("storage").scrollIntoView();`);
    const sets = panel.webview.sets;
    ui.showReport("storage");
    expect(panel.webview.sets).toBe(sets + 1);
    ui.dispose();
  });
});

describe("StatusUi Storage view", () => {
  it("shows the rows in the Storage view and refreshes them on render", () => {
    const { ui, statuses } = setup();
    expect(trees).toHaveLength(1);
    const view = trees[0] as FakeTreeView;
    expect(view.id).toBe(STORAGE_VIEW);
    let fired = 0;
    view.provider.onDidChangeTreeData(() => fired++);

    statuses.set("/w/app", st());
    ui.render();
    expect(fired).toBe(1);
    const rows = view.provider.getChildren();
    expect(rows.map((r) => view.provider.getTreeItem(r))).toMatchObject([
      { label: "Used 1.2 GiB of 5.0 GiB", collapsibleState: 0 },
      { label: "Retention 7 days", collapsibleState: 0 },
    ]);
    ui.dispose();
    expect(view.dispose).toHaveBeenCalled();
  });

  it("gives a multi-root window expandable folder rows", () => {
    const { ui, statuses, setFolders } = setup();
    setFolders([
      { name: "app", path: "/w/app" },
      { name: "lib", path: "/w/lib" },
    ]);
    statuses.set("/w/app", st());
    ui.render();
    const view = trees[0] as FakeTreeView;
    const top = view.provider.getChildren();
    expect(top.map((r) => view.provider.getTreeItem(r))).toMatchObject([
      { label: "app", collapsibleState: 2 },
      { label: "lib", collapsibleState: 2 },
    ]);
    const lib = view.provider.getChildren(top[1]);
    expect(lib.map((r) => view.provider.getTreeItem(r))).toMatchObject([{ label: "This folder is not protected" }]);
    ui.dispose();
  });
});
