// Integration tests of the Timeline view (T1.7.2) against the VS Code tree
// API, mocked here as the other extension tests do: the view, its commands
// and its decorations, fed by timeline.list and action.get. The P1-NFR-11
// test talks JSON-RPC over a real Unix socket to a stand-in daemon.
import { mkdtempSync, rmSync } from "node:fs";
import { type Server, type Socket, createServer, createConnection } from "node:net";
import { tmpdir } from "node:os";
import * as path from "node:path";
import type * as vscodeTypes from "vscode";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { RpcClient } from "./daemon/rpc";
import {
  type ActionFile,
  type ActionGetParams,
  type ActionGetResult,
  Method,
  type ReportGap,
  type TimelineAction,
  type TimelineGapsParams,
  type TimelineGapsResult,
  type TimelineListParams,
  type TimelineListResult,
  type WorkspaceStatusResult,
} from "./protocol";
import type { RestoreRecord } from "./restore/text";
import { type Request } from "./timeline";
import { POLL_MS, TIMELINE_VIEW, type TimelineNode, type TimelineView, registerTimeline } from "./timelineView";

interface FakeView {
  id: string;
  provider: vscodeTypes.TreeDataProvider<TimelineNode>;
  message: string | undefined;
  badge: { value: number; tooltip: string } | undefined;
  visible: boolean;
  reveal: ReturnType<typeof vi.fn>;
  fireVisible(visible: boolean): void;
  dispose: ReturnType<typeof vi.fn>;
}

const mock = vi.hoisted(() => ({
  commands: new Map<string, (...args: unknown[]) => unknown>(),
  executed: [] as unknown[][],
  views: [] as unknown[],
  decorations: [] as unknown[],
  context: new Map<string, unknown>(),
  quickPicks: [] as unknown[],
  inputs: [] as (string | undefined)[],
  progress: 0,
}));

vi.mock("vscode", () => {
  class EventEmitter<T> {
    private listeners: ((e: T) => void)[] = [];
    readonly event = (l: (e: T) => void) => {
      this.listeners.push(l);
      return { dispose: () => (this.listeners = this.listeners.filter((x) => x !== l)) };
    };
    fire(e: T) {
      for (const l of this.listeners) l(e);
    }
    dispose() {
      this.listeners = [];
    }
  }
  class TreeItem {
    description?: string;
    tooltip?: string;
    iconPath?: unknown;
    id?: string;
    command?: unknown;
    resourceUri?: unknown;
    contextValue?: string;
    accessibilityInformation?: { label: string };
    constructor(
      public label: string,
      public collapsibleState = 0,
    ) {}
  }
  class ThemeIcon {
    constructor(
      readonly id: string,
      readonly color?: { id: string },
    ) {}
  }
  class ThemeColor {
    constructor(readonly id: string) {}
  }
  class FileDecoration {
    constructor(
      readonly badge?: string,
      readonly tooltip?: string,
      readonly color?: { id: string },
    ) {}
  }
  const Uri = {
    from: (c: { scheme: string; authority?: string; path?: string; query?: string }) => ({
      scheme: c.scheme,
      authority: c.authority ?? "",
      path: c.path ?? "",
      query: c.query ?? "",
    }),
  };
  return {
    EventEmitter,
    TreeItem,
    ThemeIcon,
    ThemeColor,
    FileDecoration,
    Uri,
    TreeItemCollapsibleState: { None: 0, Collapsed: 1, Expanded: 2 },
    ProgressLocation: { SourceControl: 1, Window: 10, Notification: 15 },
    commands: {
      registerCommand: (id: string, fn: (...args: unknown[]) => unknown) => {
        mock.commands.set(id, fn);
        return { dispose: () => mock.commands.delete(id) };
      },
      executeCommand: (...args: unknown[]) => {
        mock.executed.push(args);
        if (args[0] === "setContext") mock.context.set(args[1] as string, args[2]);
        return Promise.resolve();
      },
    },
    window: {
      createTreeView: (id: string, opts: { treeDataProvider: unknown }) => {
        const vis = new EventEmitter<{ visible: boolean }>();
        const view = {
          id,
          provider: opts.treeDataProvider,
          message: undefined,
          badge: undefined,
          visible: false,
          reveal: vi.fn(() => Promise.resolve()),
          onDidChangeVisibility: vis.event,
          fireVisible(v: boolean) {
            view.visible = v;
            vis.fire({ visible: v });
          },
          dispose: vi.fn(),
        };
        mock.views.push(view);
        return view;
      },
      registerFileDecorationProvider: (p: unknown) => {
        mock.decorations.push(p);
        return { dispose: () => undefined };
      },
      withProgress: (_opts: unknown, task: () => Promise<unknown>) => {
        mock.progress++;
        return task();
      },
      showQuickPick: (items: unknown) => {
        const pick = mock.quickPicks.shift();
        return Promise.resolve(typeof pick === "function" ? (pick as (i: unknown) => unknown)(items) : pick);
      },
      showInputBox: () => Promise.resolve(mock.inputs.shift()),
    },
  };
});

const now = new Date(2026, 11, 27, 18, 0, 0).getTime();
const at = (h: number, m: number) => new Date(2026, 11, 27, h, m, 0).getTime();
const WS = "0123456789abcdef0123456789abcdef";
const WS2 = "fedcba9876543210fedcba9876543210";

const risky: TimelineAction = {
  action_id: 3,
  kind: "terminal_command",
  label: "rm -rf dist/ data/",
  started_seq: 30,
  ended_seq: 31,
  started_at_ms: at(15, 42),
  ended_at_ms: at(15, 42),
  files: 214,
  created: 0,
  modified: 0,
  deleted: 214,
  bytes_changed: 40_055_603,
  paused: false,
  risky: true, while_not_running: false,
  restorable: 198,
};
const paused: TimelineAction = {
  ...risky,
  action_id: 2,
  kind: "external_burst",
  label: "",
  started_seq: 20,
  started_at_ms: at(15, 10),
  files: 20,
  deleted: 20,
  bytes_changed: 0,
  paused: true,
  risky: false, while_not_running: false,
  restorable: 8,
};
const checkpoint: TimelineAction = {
  action_id: 1,
  kind: "manual_checkpoint",
  label: "before refactor",
  started_seq: 10,
  started_at_ms: at(14, 0),
  files: 0,
  created: 0,
  modified: 0,
  deleted: 0,
  bytes_changed: 0,
  paused: false,
  risky: false, while_not_running: false,
  restorable: 0,
};

const files: ActionFile[] = [
  { path: "dist/app.js", change: "deleted", before: 5, restorable: true },
  { path: "data/big.bin", change: "deleted", restorable: false, reason: "missed_version" },
  { path: "data/cache.db", change: "deleted", restorable: false, reason: "excluded" },
  { path: "notes.txt", change: "created", after: 9, restorable: true },
];

/** A stand-in daemon: timeline.list pages over actions (newest first), action.get from files. */
function fakeDaemon(byWs: Record<string, TimelineAction[]>, gaps: ReportGap[] = [], moreGaps = false) {
  const calls: { method: string; params: unknown }[] = [];
  let failure: Error | undefined;
  const request: Request = <R>(method: string, params: unknown): Promise<R> => {
    calls.push({ method, params });
    if (failure !== undefined) return Promise.reject(failure);
    if (method === Method.TimelineList) return Promise.resolve(listPage(byWs, params as TimelineListParams) as R);
    if (method === Method.TimelineGaps) {
      const p = params as TimelineGapsParams;
      const hit = gaps.filter((g) => g.to_ms === undefined || g.to_ms >= p.since_ms);
      return Promise.resolve({ gaps: hit, more: moreGaps } satisfies TimelineGapsResult as R);
    }
    if (method === Method.ActionGet) {
      const p = params as ActionGetParams;
      const a = (byWs[p.workspace_id] ?? []).find((x) => x.action_id === p.action_id);
      if (a === undefined) return Promise.reject(new Error(`no action ${String(p.action_id)}`));
      return Promise.resolve({ action: a, files } satisfies ActionGetResult as R);
    }
    return Promise.reject(new Error(`unexpected ${method}`));
  };
  return {
    request,
    calls,
    lists: () => calls.filter((c) => c.method === Method.TimelineList).map((c) => c.params as TimelineListParams),
    fail(err: Error | undefined) {
      failure = err;
    },
  };
}

function listPage(byWs: Record<string, TimelineAction[]>, p: TimelineListParams): TimelineListResult {
  const f = p.filter;
  const rows = (byWs[p.workspace_id] ?? []).filter(
    (a) =>
      (p.before_seq === undefined || a.started_seq < p.before_seq) &&
      (f?.kinds === undefined || f.kinds.includes(a.kind)) &&
      (f?.since_ms === undefined || a.started_at_ms >= f.since_ms) &&
      (f?.path === undefined || a.path === f.path),
  );
  const page = rows.slice(0, p.limit);
  const res: TimelineListResult = { actions: page };
  const last = page.at(-1);
  if (page.length < rows.length && last !== undefined) res.next_before_seq = last.started_seq;
  return res;
}

let views: TimelineView[] = [];
/** paused_at by workspace id, as the status tracker has it. */
const pausedAt = new Map<string, number>();
/** Statuses by workspace id, as the status tracker has them; a paused_at above makes one Paused. */
const statuses = new Map<string, Partial<WorkspaceStatusResult>>();
function statusOf(id: string): WorkspaceStatusResult | undefined {
  const at = pausedAt.get(id);
  const s = statuses.get(id) ?? (at === undefined ? undefined : { state: "paused" as const, paused_at: at });
  if (s === undefined) return undefined;
  return {
    state: "protected",
    reasons: [],
    lag_ms_p99: 0,
    queue_depth: 0,
    store_bytes: 0,
    quota_bytes: 0,
    unprotected: { excluded: 0, oversize: 0, unwatched_dirs: 0 },
    gaps_recent: 0,
    ...s,
  };
}

function open(
  request: Request,
  workspaces = [{ id: WS, name: "app", path: "/home/ana/app" }],
  opened: () => void = () => undefined,
  restores: (ws: string) => readonly RestoreRecord[] = () => [],
) {
  const tv = registerTimeline({
    request,
    workspaces: () => workspaces,
    status: (w) => statusOf(w.id),
    now: () => now,
    opened,
    restores,
  });
  views.push(tv);
  const fake = mock.views.at(-1) as FakeView;
  return { tv, view: fake, provider: fake.provider };
}

async function children(provider: vscodeTypes.TreeDataProvider<TimelineNode>, node?: TimelineNode) {
  return (await provider.getChildren(node)) ?? [];
}

async function item(provider: vscodeTypes.TreeDataProvider<TimelineNode>, node: TimelineNode) {
  return await provider.getTreeItem(node);
}

async function items(provider: vscodeTypes.TreeDataProvider<TimelineNode>, node?: TimelineNode) {
  const nodes = await children(provider, node);
  return Promise.all(nodes.map((n) => item(provider, n)));
}

beforeEach(() => {
  mock.commands.clear();
  mock.executed.length = 0;
  mock.views.length = 0;
  mock.decorations.length = 0;
  mock.context.clear();
  mock.quickPicks.length = 0;
  mock.inputs.length = 0;
  mock.progress = 0;
  pausedAt.clear();
  statuses.clear();
});

afterEach(() => {
  for (const v of views) v.dispose();
  views = [];
  vi.useRealTimers();
});

describe("Timeline gap rows (P1-FR-42, S-19)", () => {
  const LIMITS =
    "Rewindspace did not see changes made then as they happened. When it starts again with protection on, " +
    "it saves the state of each protected file at that time, not the edits in between; a file created and deleted " +
    "meanwhile is not in the history.";
  const gaps: ReportGap[] = [
    { from_ms: at(17, 0), reason: "paused" },
    { from_ms: at(15, 20), to_ms: at(15, 30), reason: "daemon_stopped" },
    { from_ms: at(15, 0), to_ms: at(15, 5), scope: "dist", reason: "backpressure" },
    { from_ms: at(14, 30), to_ms: at(14, 40), reason: "store_disk_full" },
    { from_ms: at(13, 0), to_ms: at(13, 30), reason: "daemon_down" },
  ];

  it("sits each gap inline by time, newest first, with its words and no children", async () => {
    const d = fakeDaemon({ [WS]: [risky, paused, checkpoint] }, gaps);
    const { provider } = open(d.request);

    const rows = await items(provider);
    expect(rows.map((r) => r.label)).toEqual([
      "Gap 17:00 - now",
      "15:42  Terminal  rm -rf dist/ data/",
      "Gap 15:20 - 15:30",
      "15:10  External  20 files",
      "Gap 15:00 - 15:05",
      "Gap 14:30 - 14:40",
      "14:00  Checkpoint  before refactor",
      "Gap 13:00 - 13:30",
    ]);
    const gapRows = rows.filter((r) => (r.label as string).startsWith("Gap"));
    expect(gapRows.map((r) => r.description)).toEqual([
      "Paused",
      "Rewindspace was not running",
      "backpressure · dist",
      "The disk holding the history is full",
      "Rewindspace was not running",
    ]);
    const stopped = gapRows[1];
    expect(stopped?.tooltip).toBe(LIMITS);
    expect(gapRows[4]?.tooltip).toBe(LIMITS);
    expect(gapRows[0]?.tooltip).not.toContain(LIMITS);
    expect(stopped?.iconPath).toMatchObject({ id: "debug-disconnect" });
    expect(stopped?.collapsibleState).toBe(0);
    expect(stopped?.accessibilityInformation?.label).toBe("Gap 15:20 - 15:30, Rewindspace was not running");
    expect(new Set(rows.map((r) => r.id)).size).toBe(rows.length);
  });

  it("does not claim that changes of a stop gap were found or saved (paused, disabled or still scanning)", async () => {
    const stop: ReportGap = { from_ms: at(15, 20), to_ms: at(15, 30), reason: "daemon_stopped" };
    const stillPaused: ReportGap = { from_ms: at(15, 25), reason: "paused" };
    const d = fakeDaemon({ [WS]: [checkpoint] }, [stillPaused, stop]);
    const rows = await items(open(d.request).provider);
    const row = rows.find((r) => r.label === "Gap 15:20 - 15:30");
    expect(row?.tooltip).not.toMatch(/were found|was saved/);
  });

  it("keeps the welcome when there is no action, also when older gaps are cut", async () => {
    const scan: ReportGap = { from_ms: at(15, 0), to_ms: at(15, 0), reason: "reconcile" };
    expect(await items(open(fakeDaemon({ [WS]: [] }, [scan], true).request).provider)).toEqual([]);
  });

  it("shows the actions without gap rows when timeline.gaps fails, and asks again on the next refresh", async () => {
    const stop: ReportGap = { from_ms: at(15, 20), to_ms: at(15, 30), reason: "daemon_stopped" };
    const d = fakeDaemon({ [WS]: [checkpoint] }, [stop]);
    let failGaps = true;
    const request: Request = <R>(method: string, params: unknown): Promise<R> =>
      failGaps && method === Method.TimelineGaps ? Promise.reject(new Error("gaps down")) : d.request<R>(method, params);
    const { provider } = open(request);

    expect((await items(provider)).map((r) => r.label)).toEqual(["14:00  Checkpoint  before refactor"]);
    failGaps = false;
    await mock.commands.get("rewindspace.timeline.refresh")?.();
    expect((await items(provider)).map((r) => r.label)).toContain("Gap 15:20 - 15:30");
  });

  it("asks for the gaps of the loaded time range, and says when older ones are cut", async () => {
    const many = Array.from({ length: 201 }, (_, i) => ({
      ...checkpoint,
      action_id: 1000 - i,
      started_seq: 1000 - i,
      started_at_ms: at(14, 0) - i * 1000,
    }));
    const d = fakeDaemon({ [WS]: many }, gaps, true);
    const { provider } = open(d.request);
    const since = () => d.calls.filter((c) => c.method === Method.TimelineGaps).map((c) => c.params);

    let rows = await items(provider);
    // More pages: the gaps since the oldest action loaded.
    expect(since()).toEqual([{ workspace_id: WS, since_ms: at(14, 0) - 199_000, limit: 200 }]);
    expect(rows.slice(-2).map((r) => r.label)).toEqual(["Older gaps are not shown", "Load older actions"]);

    await mock.commands.get("rewindspace.timeline.loadMore")?.(WS);
    rows = await items(provider);
    expect(since().at(-1)).toEqual({ workspace_id: WS, since_ms: 0, limit: 200 });
    expect(rows.map((r) => r.label)).toContain("Gap 13:00 - 13:30");
  });

  it("keeps the empty view for its welcome when there is no action, and shows a scan gap as Catching up", async () => {
    const scan: ReportGap = { from_ms: at(15, 0), to_ms: at(15, 0), reason: "reconcile" };
    expect(await items(open(fakeDaemon({ [WS]: [] }, [scan]).request).provider)).toEqual([]);
    expect(mock.context.get("rewindspace.timelineEmpty")).toBe(true);

    const rows = await items(open(fakeDaemon({ [WS]: [checkpoint] }, [scan]).request).provider);
    expect(rows.map((r) => r.description)).toContain("Catching up");
  });

  it("labels an action found when the daemon started as changed while it was not running", async () => {
    const found: TimelineAction = { ...risky, kind: "external_burst", label: "", risky: false, while_not_running: true };
    const d = fakeDaemon({ [WS]: [found] });
    const { provider } = open(d.request);

    const [row] = await items(provider);
    expect(row?.label).toBe("15:42  Changed while Rewindspace was not running  214 files");
    expect(row?.description).toBe("-214 · 38.2 MiB · 198 of 214 restorable · best-effort");
    expect(row?.tooltip).toContain("Changed while Rewindspace was not running, found at ");
    expect(row?.accessibilityInformation?.label).toContain("15:42, changed while Rewindspace was not running, 214 files");
  });
});

describe("Timeline view rows (P1-FR-41)", () => {
  it("shows the actions newest first with counts, summary and level, including a `· not copied` row and a checkpoint without barrier_ok as L1", async () => {
    const d = fakeDaemon({ [WS]: [risky, paused, checkpoint] });
    const { view, provider } = open(d.request);
    expect(view.id).toBe(TIMELINE_VIEW);

    const rows = await items(provider);
    expect(rows.map((r) => [r.label, r.description])).toEqual([
      ["15:42  Terminal  rm -rf dist/ data/", "-214 · 38.2 MiB · 198 of 214 restorable · best-effort"],
      ["15:10  External  20 files", "-20 · 8 of 20 have a pre-pause copy · not copied"],
      ["14:00  Checkpoint  before refactor", "best-effort"],
    ]);
    expect(d.lists()).toEqual([{ workspace_id: WS, limit: 200 }]);
    expect(mock.progress).toBe(1);

    const [r0, r1, r2] = rows;
    expect(r0?.iconPath).toEqual({ id: "terminal", color: { id: "problemsWarningIcon.foreground" } });
    expect(r1?.iconPath).toEqual({ id: "files" });
    expect(r2?.iconPath).toEqual({ id: "milestone" });
    expect(r0?.collapsibleState).toBe(1);
    expect(r2?.collapsibleState).toBe(0);
    expect(r0?.id).toBe(`${WS}/3`);
    expect(r0?.accessibilityInformation?.label).toMatch(/^15:42, terminal command .*, risky$/);
    expect(r1?.tooltip).toContain("Protection was paused: changes made while paused were not saved.");
    expect(r1?.tooltip).toContain("L0");
    expect(r2?.tooltip).toContain("Level L1: best-effort.");
    expect(mock.context.get("rewindspace.timelineEmpty")).toBe(false);
  });

  it("expands an action into its files from action.get, with decorations from the change kind", async () => {
    const d = fakeDaemon({ [WS]: [risky] });
    const { provider } = open(d.request);
    const [action] = await children(provider);
    if (action === undefined) throw new Error("no action row");

    const rows = await items(provider, action);
    expect(d.calls.at(-1)).toEqual({ method: Method.ActionGet, params: { workspace_id: WS, action_id: 3 } });
    expect(rows.map((r) => [r.label, r.description, (r.iconPath as { id: string }).id])).toEqual([
      ["app.js", "dist", "pass"],
      ["big.bin", "data · never captured", "eye-closed"],
      ["cache.db", "data · excluded", "circle-slash"],
      ["notes.txt", "", "pass"],
    ]);
    expect((rows[0]?.iconPath as { color?: { id: string } }).color).toEqual({ id: "testing.iconPassed" });
    expect((rows[2]?.iconPath as { color?: { id: string } }).color).toEqual({ id: "problemsErrorIcon.foreground" });
    for (const r of rows) expect(r.collapsibleState).toBe(0);

    const uri = rows[0]?.resourceUri as vscodeTypes.Uri;
    expect(uri.scheme).toBe("rewindspace");
    const deco = mock.decorations[0] as vscodeTypes.FileDecorationProvider;
    expect(await deco.provideFileDecoration(uri, {} as vscodeTypes.CancellationToken)).toEqual({
      badge: "D",
      tooltip: "Deleted",
      color: { id: "gitDecoration.deletedResourceForeground" },
    });
    expect(await deco.provideFileDecoration(rows[3]?.resourceUri as vscodeTypes.Uri, {} as never)).toEqual({
      badge: "A",
      tooltip: "Created",
      color: { id: "gitDecoration.addedResourceForeground" },
    });
    // The real file's own URI is never decorated by Rewindspace.
    expect(
      await deco.provideFileDecoration({ scheme: "file", authority: "", path: "/x", query: "" } as never, {} as never),
    ).toBeUndefined();

    // The tooltip lists every reason a file cannot be restored, with its count.
    const actionItem = await item(provider, action);
    const resolved = (await provider.resolveTreeItem?.(actionItem, action, {} as never)) as vscodeTypes.TreeItem;
    expect(resolved.tooltip).toContain("Not restorable: 1 never captured, 1 excluded.");
  });

  it("asks action.get again once a poll changes the action's summary (review S2)", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    const byWs = { [WS]: [risky] };
    const d = fakeDaemon(byWs);
    const { view, provider } = open(d.request);
    const gets = () => d.calls.filter((c) => c.method === Method.ActionGet).length;
    const [action] = await children(provider);
    if (action === undefined) throw new Error("no action row");
    await children(provider, action);
    await children(provider, action);
    expect(gets()).toBe(1);

    // A poll with the same summary keeps the file rows.
    view.fireVisible(true);
    await vi.advanceTimersByTimeAsync(POLL_MS);
    await children(provider, action);
    expect(gets()).toBe(1);

    // Restorability changed (a later action, retention, GC): the file rows are asked again.
    byWs[WS] = [{ ...risky, restorable: 150 }];
    await vi.advanceTimersByTimeAsync(POLL_MS);
    await children(provider, action);
    expect(gets()).toBe(2);
  });

  it("keeps the files of at most 50 actions (review S2)", async () => {
    const all = Array.from({ length: 60 }, (_, i) => ({ ...risky, action_id: 60 - i, started_seq: 60 - i }));
    const d = fakeDaemon({ [WS]: all });
    const { provider } = open(d.request);
    const gets = () => d.calls.filter((c) => c.method === Method.ActionGet).length;
    const nodes = await children(provider);
    for (const n of nodes) await children(provider, n);
    expect(gets()).toBe(60);
    // The most recent 50 are kept; the oldest was dropped and is asked again.
    await children(provider, nodes[59]);
    expect(gets()).toBe(60);
    await children(provider, nodes[0]);
    expect(gets()).toBe(61);
  });

  it("keeps an action's place and identity when the view refreshes", async () => {
    const d = fakeDaemon({ [WS]: [risky] });
    const { tv, provider } = open(d.request);
    const [a] = await children(provider);
    await tv.refresh();
    const [b] = await children(provider);
    expect(b).toBe(a);
    expect(provider.getParent?.(b as TimelineNode)).toBeUndefined();
  });
});

describe("Timeline paging (P1-FR-47)", () => {
  it("loads 200 actions, then the next 200 from the older-actions row", async () => {
    const all = Array.from({ length: 450 }, (_, i) => ({ ...risky, action_id: 450 - i, started_seq: 450 - i }));
    const d = fakeDaemon({ [WS]: all });
    const { provider } = open(d.request);
    let rows = await items(provider);
    expect(rows).toHaveLength(201);
    const more = rows[200];
    expect(more?.label).toBe("Load older actions");
    expect(more?.command).toEqual({
      command: "rewindspace.timeline.loadMore",
      title: "Load older actions",
      arguments: [WS],
    });
    await mock.commands.get("rewindspace.timeline.loadMore")?.(WS);
    rows = await items(provider);
    expect(rows).toHaveLength(401);
    expect(d.lists().at(-1)).toEqual({ workspace_id: WS, limit: 200, before_seq: 251 });
    await mock.commands.get("rewindspace.timeline.loadMore")?.(WS);
    rows = await items(provider);
    expect(rows).toHaveLength(450);
  });

  it("shows a load error row that retries on click (EXPERIENCE load error)", async () => {
    const d = fakeDaemon({ [WS]: [risky] });
    d.fail(new Error("connection to the background service closed"));
    const { provider } = open(d.request);
    const [row] = await items(provider);
    expect(row?.label).toBe("Could not load the Timeline: connection to the background service closed");
    expect(row?.iconPath).toEqual({ id: "error" });
    expect(row?.command).toMatchObject({ command: "rewindspace.timeline.retry", arguments: [WS] });

    d.fail(undefined);
    await mock.commands.get("rewindspace.timeline.retry")?.(WS);
    const rows = await items(provider);
    expect(rows.map((r) => r.label)).toEqual(["15:42  Terminal  rm -rf dist/ data/"]);
  });

  it("asks again for summaries the daemon had not counted yet, while the view is visible", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    const unknown: TimelineAction = { ...risky };
    delete unknown.restorable;
    const byWs = { [WS]: [unknown] };
    const d = fakeDaemon(byWs);
    const { view, provider } = open(d.request);
    let [row] = await items(provider);
    expect(row?.description).toBe("-214 · 38.2 MiB · restorable not known yet · best-effort");

    const changed = vi.fn();
    provider.onDidChangeTreeData?.(changed);
    byWs[WS] = [risky, { ...risky, action_id: 4, started_seq: 40 }].reverse();
    view.fireVisible(true);
    await vi.advanceTimersByTimeAsync(POLL_MS);
    expect(changed).toHaveBeenCalled();
    const rows = await items(provider);
    expect(rows).toHaveLength(2);
    row = rows[1];
    expect(row?.description).toBe("-214 · 38.2 MiB · 198 of 214 restorable · best-effort");

    // Hidden: no more polling.
    view.fireVisible(false);
    const before = d.lists().length;
    await vi.advanceTimersByTimeAsync(POLL_MS * 3);
    expect(d.lists().length).toBe(before);
  });
});

describe("Timeline filters (P1-FR-43)", () => {
  it("filters by path, kind and time range, says when nothing matches, and clears", async () => {
    const d = fakeDaemon({ [WS]: [risky, paused, checkpoint] });
    const { view, provider } = open(d.request);
    await items(provider);

    // Path glob.
    mock.quickPicks.push((list: { id: string }[]) => list.find((i) => i.id === "path"));
    mock.inputs.push("src/**");
    await mock.commands.get("rewindspace.timeline.filter")?.();
    let rows = await items(provider);
    expect(d.lists().at(-1)).toEqual({ workspace_id: WS, limit: 200, filter: { path: "src/**" } });
    expect(rows).toEqual([]);
    expect(view.message).toBe('No actions match "src/**".');
    expect(mock.context.get("rewindspace.timelineFiltered")).toBe(true);

    // Kinds, added to the path.
    mock.quickPicks.push((list: { id: string }[]) => list.find((i) => i.id === "kinds"));
    mock.quickPicks.push((list: { actionKind: string }[]) => list.filter((i) => i.actionKind === "terminal_command"));
    await mock.commands.get("rewindspace.timeline.filter")?.();
    expect(await items(provider)).toEqual([]);
    expect(d.lists().at(-1)?.filter).toEqual({ path: "src/**", kinds: ["terminal_command"] });
    expect(view.message).toBe('No actions match "src/**", Terminal.');

    // Clearing the path keeps the kinds; a time range narrows them.
    mock.quickPicks.push((list: { id: string }[]) => list.find((i) => i.id === "path"));
    mock.inputs.push("");
    await mock.commands.get("rewindspace.timeline.filter")?.();
    mock.quickPicks.push((list: { id: string }[]) => list.find((i) => i.id === "range"));
    mock.quickPicks.push((list: { range?: string }[]) => list.find((i) => i.range === "24h"));
    await mock.commands.get("rewindspace.timeline.filter")?.();
    rows = await items(provider);
    expect(d.lists().at(-1)?.filter).toEqual({ kinds: ["terminal_command"], since_ms: now - 24 * 3600_000 });
    expect(rows.map((r) => r.label)).toEqual(["15:42  Terminal  rm -rf dist/ data/"]);
    expect(view.message).toBeUndefined();

    // A cancelled picker changes nothing.
    const calls = d.lists().length;
    mock.quickPicks.push(undefined);
    await mock.commands.get("rewindspace.timeline.filter")?.();
    expect(d.lists().length).toBe(calls);

    await mock.commands.get("rewindspace.timeline.clearFilter")?.();
    rows = await items(provider);
    expect(rows).toHaveLength(3);
    expect(d.lists().at(-1)).toEqual({ workspace_id: WS, limit: 200 });
    expect(mock.context.get("rewindspace.timelineFiltered")).toBe(false);
  });
});

describe("Timeline workspaces", () => {
  it("lists each protected folder of a multi-root window as a folder row", async () => {
    const d = fakeDaemon({ [WS]: [risky], [WS2]: [checkpoint] });
    const { provider } = open(d.request, [
      { id: WS, name: "app", path: "/home/ana/app" },
      { id: WS2, name: "lib", path: "/home/ana/lib" },
    ]);
    const folders = await children(provider);
    const rows = await Promise.all(folders.map((f) => item(provider, f)));
    expect(rows.map((r) => [r.label, r.description, r.collapsibleState])).toEqual([
      ["app", "/home/ana/app", 2],
      ["lib", "/home/ana/lib", 2],
    ]);
    const [app, lib] = folders as [TimelineNode, TimelineNode];
    expect((await items(provider, lib)).map((r) => r.label)).toEqual(["14:00  Checkpoint  before refactor"]);
    const [action] = await children(provider, app);
    expect(provider.getParent?.(action as TimelineNode)).toBe(app);
  });

  it("shows the welcome when a protected folder has no actions yet", async () => {
    const d = fakeDaemon({ [WS]: [] });
    const { provider } = open(d.request);
    expect(await children(provider)).toEqual([]);
    expect(mock.context.get("rewindspace.timelineEmpty")).toBe(true);
  });
});

describe("Timeline Paused row (EXPERIENCE, T1.7.8 review S2b)", () => {
  it("shows the Paused row first while the folder is paused, with the Resume inline context", async () => {
    pausedAt.set(WS, at(15, 2));
    const d = fakeDaemon({ [WS]: [risky] });
    const { provider } = open(d.request);
    const nodes = await children(provider);
    expect(nodes.map((n) => n.type)).toEqual(["paused", "action"]);
    const row = await item(provider, nodes[0] as TimelineNode);
    expect(row.label).toBe("Paused at 15:02. New changes are not captured.");
    expect(row.iconPath).toEqual({ id: "debug-pause", color: undefined });
    expect(row.contextValue).toBe("paused");
    expect(row.collapsibleState).toBe(0);
    expect(row.accessibilityInformation?.label).toBe("Paused at 15:02. New changes are not captured.");
    // The inline Resume runs Resume Protection with the row, which names the workspace.
    expect(nodes[0]).toMatchObject({ type: "paused", ws: WS });
  });

  it("shows the Paused row above a load error", async () => {
    pausedAt.set(WS, at(15, 2));
    const d = fakeDaemon({ [WS]: [] });
    d.fail(new Error("not connected to the background service"));
    const { provider } = open(d.request);
    expect((await children(provider)).map((n) => n.type)).toEqual(["paused", "error"]);
  });

  it("puts the Paused row in its own folder of a multi-root window", async () => {
    pausedAt.set(WS2, at(15, 2));
    const d = fakeDaemon({ [WS]: [risky], [WS2]: [checkpoint] });
    const { provider } = open(d.request, [
      { id: WS, name: "app", path: "/home/ana/app" },
      { id: WS2, name: "lib", path: "/home/ana/lib" },
    ]);
    const [app, lib] = (await children(provider)) as [TimelineNode, TimelineNode];
    expect((await children(provider, app)).map((n) => n.type)).toEqual(["action"]);
    expect((await children(provider, lib)).map((n) => n.type)).toEqual(["paused", "action"]);
  });

  it("redraws when a folder is paused or resumed, and only then", async () => {
    const d = fakeDaemon({ [WS]: [risky] });
    const { tv, provider } = open(d.request);
    expect((await children(provider)).map((n) => n.type)).toEqual(["action"]);
    const fired = vi.fn();
    provider.onDidChangeTreeData?.(fired);
    tv.statusChanged();
    expect(fired).not.toHaveBeenCalled();
    pausedAt.set(WS, at(15, 2));
    tv.statusChanged();
    expect(fired).toHaveBeenCalledTimes(1);
    tv.statusChanged();
    expect(fired).toHaveBeenCalledTimes(1);
    expect((await children(provider)).map((n) => n.type)).toEqual(["paused", "action"]);
    pausedAt.delete(WS);
    tv.statusChanged();
    expect(fired).toHaveBeenCalledTimes(2);
    expect((await children(provider)).map((n) => n.type)).toEqual(["action"]);
  });
});

describe("Timeline Catching up row (EXPERIENCE, T1.7.8)", () => {
  const CAUGHT = "Files not yet captured cannot be restored.";

  it("shows the Catching up row first with the counts of workspace.status ingest", async () => {
    statuses.set(WS, { state: "catching_up", ingest: { files_total: 20_000, files_protected: 12_400, untracked_done: false } });
    const d = fakeDaemon({ [WS]: [risky] });
    const { provider } = open(d.request);
    const nodes = await children(provider);
    expect(nodes.map((n) => n.type)).toEqual(["catchingUp", "action"]);
    const row = await item(provider, nodes[0] as TimelineNode);
    expect(row.label).toBe(`Catching up: 12,400 of 20,000 files captured. ${CAUGHT}`);
    expect(row.iconPath).toEqual({ id: "sync~spin", color: undefined });
    expect(row.contextValue).toBe("catchingUp");
    expect(row.collapsibleState).toBe(0);
    expect(row.accessibilityInformation?.label).toBe(`Catching up: 12,400 of 20,000 files captured. ${CAUGHT}`);
  });

  it("drops the total the daemon does not give, and the counts it does not send", async () => {
    statuses.set(WS, { state: "catching_up", ingest: { files_total: 0, files_protected: 5, untracked_done: false } });
    statuses.set(WS2, { state: "catching_up" });
    const d = fakeDaemon({ [WS]: [], [WS2]: [] });
    const { provider } = open(d.request, [
      { id: WS, name: "app", path: "/home/ana/app" },
      { id: WS2, name: "lib", path: "/home/ana/lib" },
    ]);
    const [app, lib] = (await children(provider)) as [TimelineNode, TimelineNode];
    expect((await items(provider, app)).map((r) => r.label)).toEqual([`Catching up: 5 files captured. ${CAUGHT}`]);
    expect((await items(provider, lib)).map((r) => r.label)).toEqual([`Catching up. ${CAUGHT}`]);
  });

  it("shows only the Paused row when the folder is paused too", async () => {
    statuses.set(WS, {
      state: "catching_up",
      paused_at: at(15, 2),
      ingest: { files_total: 10, files_protected: 1, untracked_done: false },
    });
    const d = fakeDaemon({ [WS]: [risky] });
    const { provider } = open(d.request);
    expect((await children(provider)).map((n) => n.type)).toEqual(["paused", "action"]);
  });

  it("redraws when the counts change, and drops the row once the folder is caught up", async () => {
    statuses.set(WS, { state: "catching_up", ingest: { files_total: 10, files_protected: 1, untracked_done: false } });
    const d = fakeDaemon({ [WS]: [risky] });
    const { tv, provider } = open(d.request);
    expect((await items(provider)).map((r) => r.label)[0]).toBe(`Catching up: 1 of 10 files captured. ${CAUGHT}`);
    const fired = vi.fn();
    provider.onDidChangeTreeData?.(fired);
    tv.statusChanged();
    expect(fired).not.toHaveBeenCalled();
    statuses.set(WS, { state: "catching_up", ingest: { files_total: 10, files_protected: 7, untracked_done: true } });
    tv.statusChanged();
    expect(fired).toHaveBeenCalledTimes(1);
    expect((await items(provider)).map((r) => r.label)[0]).toBe(`Catching up: 7 of 10 files captured. ${CAUGHT}`);
    statuses.set(WS, { state: "protected" });
    tv.statusChanged();
    expect(fired).toHaveBeenCalledTimes(2);
    expect((await children(provider)).map((n) => n.type)).toEqual(["action"]);
  });
});

describe("Timeline badge and Show (P1-FR-46)", () => {
  it("shows the risky badge and tells the notifier when the view opens", () => {
    const opened = vi.fn();
    const { tv, view } = open(fakeDaemon({}).request, undefined, opened);
    tv.setBadge(2);
    expect(view.badge).toEqual({ value: 2, tooltip: "2 risky actions not reviewed" });
    view.fireVisible(true);
    expect(opened).toHaveBeenCalledTimes(1);
    tv.setBadge(0);
    expect(view.badge).toBeUndefined();
  });

  it("reveals, selects and expands the action of a risky notification", async () => {
    const byWs = { [WS]: [checkpoint] };
    const { tv, view, provider } = open(fakeDaemon(byWs).request);
    await children(provider);
    // The risky action is newer than the loaded page: Show loads it.
    byWs[WS] = [risky, checkpoint];
    await tv.reveal(WS, 3);
    expect(mock.executed).toContainEqual([`${TIMELINE_VIEW}.focus`]);
    expect(view.reveal).toHaveBeenCalledTimes(1);
    const [node, opts] = view.reveal.mock.calls[0] as [TimelineNode, unknown];
    expect((await item(provider, node)).id).toBe(`${WS}/3`);
    expect(opts).toEqual({ select: true, focus: true, expand: true });

    // An action that is not listed only focuses the view.
    await tv.reveal(WS, 99);
    expect(view.reveal).toHaveBeenCalledTimes(1);
  });
});

describe("Restore rows and Undo this action (T1.7.4)", () => {
  const restore = (over: Partial<RestoreRecord>): RestoreRecord => ({
    ws: WS,
    planId: "p1",
    restoreId: 7,
    words: "action",
    total: 198,
    done: 198,
    state: "committed",
    skipped: [],
    startedAt: at(15, 44),
    undone: false,
    ...over,
  });

  it("lists the restores of this window above the actions, a failed one with Resume and Undo restore", async () => {
    const failed = restore({ restoreId: 8, state: "failed", done: 120, error: "write: no space left on device" });
    const done = restore({ skipped: [{ path: "src/auth.py", reason: "conflict" }, { path: "data/big.bin", reason: "quota_reached" }] });
    const { provider } = open(fakeDaemon({ [WS]: [risky] }).request, undefined, undefined, (ws) => (ws === WS ? [failed, done] : []));
    const nodes = await children(provider);
    const rows = await Promise.all(nodes.map((n) => item(provider, n)));
    expect(rows.map((r) => [r.label, r.contextValue])).toEqual([
      ["Restore stopped at 120 of 198 files: the disk is full", "restore.failed"],
      ["Restored 196 files", "restore.committed"],
      ["15:42  Terminal  rm -rf dist/ data/", "action.undoable"],
    ]);
    expect(rows[0]?.iconPath).toEqual({ id: "reply", color: { id: "problemsErrorIcon.foreground" } });
    expect(rows[0]?.collapsibleState).toBe(0);
    expect(rows[1]?.collapsibleState).toBe(1);
    expect(rows[1]?.id).toBe(`${WS}/restore/p1`);

    // The skipped files are the children of their restore row (DESIGN Restore rows).
    const skipped = await items(provider, nodes[1]);
    expect(skipped.map((r) => [r.label, r.description])).toEqual([
      ["src/auth.py", "changed after this action, skipped"],
      ["data/big.bin", "current state could not be saved (history quota reached), skipped"],
    ]);
    expect(skipped[0]?.iconPath).toEqual({ id: "warning", color: { id: "problemsWarningIcon.foreground" } });
  });

  it("keeps tree ids unique when a purge gives a restore id again (review S2)", async () => {
    const old = restore({ restoreId: 1, planId: "p1" });
    const again = restore({ restoreId: 1, planId: "p2" });
    const { provider } = open(fakeDaemon({ [WS]: [] }).request, undefined, undefined, () => [again, old]);
    const rows = await items(provider);
    expect(rows.map((r) => r.id)).toEqual([`${WS}/restore/p2`, `${WS}/restore/p1`]);
  });

  it("offers Refresh Timeline on a restore whose state is not known (review S3)", async () => {
    const { provider } = open(fakeDaemon({ [WS]: [] }).request, undefined, undefined, () => [restore({ state: "unknown" })]);
    expect((await items(provider))[0]?.contextValue).toBe("restore.unknown");
  });

  it("offers Undo this action only on an action with files that can be restored", async () => {
    const none = { ...risky, action_id: 4, started_seq: 40, restorable: 0 };
    const unknown = { ...risky, action_id: 5, started_seq: 50 };
    delete (unknown as Partial<TimelineAction>).restorable;
    const { provider } = open(fakeDaemon({ [WS]: [unknown, none, risky, checkpoint] }).request);
    const rows = await items(provider);
    expect(rows.map((r) => r.contextValue)).toEqual(["action.undoable", "action", "action.undoable", "action"]);
  });

  it("reveals, selects and expands a restore row", async () => {
    const r = restore({ skipped: [{ path: "a", reason: "conflict" }] });
    const { tv, view, provider } = open(fakeDaemon({ [WS]: [] }).request, undefined, undefined, () => [r]);
    await children(provider);
    await tv.revealRestore(r);
    expect(mock.executed).toContainEqual([`${TIMELINE_VIEW}.focus`]);
    const [node, opts] = view.reveal.mock.calls[0] as [TimelineNode, unknown];
    expect((await item(provider, node)).id).toBe(`${WS}/restore/p1`);
    expect(opts).toEqual({ select: true, focus: true, expand: true });
  });
});

describe("P1-NFR-11: first Timeline page of 100k actions", () => {
  let dir = "";
  let server: Server | undefined;
  let rpc: RpcClient | undefined;

  afterEach(() => {
    rpc?.close();
    server?.close();
    if (dir !== "") rmSync(dir, { recursive: true, force: true });
  });

  it("shows the first 200 rows within 300 ms and asks for one page only", async () => {
    // 100k actions, as the daemon would page them (newest first).
    const all: TimelineAction[] = Array.from({ length: 100_000 }, (_, i) => ({
      ...risky,
      action_id: 100_000 - i,
      started_seq: 100_000 - i,
      label: `npm run build --step ${String(i)}`,
      risky: i % 50 === 0,
    }));
    const lists: TimelineListParams[] = [];
    dir = mkdtempSync(path.join(tmpdir(), "rws-tl-"));
    const sock = path.join(dir, "d.sock");
    server = createServer((c: Socket) => {
      let buf = "";
      c.on("data", (chunk) => {
        buf += chunk.toString("utf8");
        for (let nl = buf.indexOf("\n"); nl !== -1; nl = buf.indexOf("\n")) {
          const req = JSON.parse(buf.slice(0, nl)) as { id: number; method: string; params: TimelineListParams };
          buf = buf.slice(nl + 1);
          let result: unknown = { gaps: [], more: false };
          if (req.method === Method.TimelineList) {
            lists.push(req.params);
            result = listPage({ [WS]: all }, req.params);
          }
          c.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result }) + "\n");
        }
      });
    });
    await new Promise<void>((resolve) => server?.listen(sock, resolve));
    const conn = createConnection(sock);
    await new Promise<void>((resolve) => conn.once("connect", resolve));
    const client = new RpcClient(conn);
    rpc = client;

    const { provider } = open((m, p, t) => client.request(m, p, t));
    const t0 = performance.now();
    const rows = await items(provider);
    const ms = performance.now() - t0;
    console.log(`first Timeline page of 100k actions shown in ${ms.toFixed(1)} ms`);
    expect(rows).toHaveLength(201);
    expect(rows[0]?.label).toBe("15:42  Terminal  npm run build --step 0");
    expect(lists).toEqual([{ workspace_id: WS, limit: 200 }]);
    expect(ms).toBeLessThan(300);
  });
});
