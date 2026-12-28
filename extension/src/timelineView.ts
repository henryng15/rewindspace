// The Timeline view (T1.7.2): a native tree of the actions of each protected
// folder, newest first, paged by 200 (P1-FR-41, P1-FR-43, P1-FR-47). Rows
// and words come from timeline.ts; this file puts them in the VS Code tree.

import * as vscode from "vscode";

import { badgeTooltip } from "./notify/risky";
import {
  type ActionFile,
  type ActionGetResult,
  type IngestProgress,
  type ReportGap,
  type RestorePath,
  type TimelineAction,
  type WorkspaceStatusResult,
  Method,
} from "./protocol";
import { formatTime } from "./status/text";
import { type RestoreRecord, restoreRow, skippedRow } from "./restore/text";
import {
  FILTER_KINDS,
  RANGES,
  type RangeId,
  type Request,
  TimelinePager,
  type ViewFilter,
  actionRow,
  emptyFilterMessage,
  fileRow,
  gapRow,
  reasonLines,
  toTimelineFilter,
} from "./timeline";

export const TIMELINE_VIEW = "rewindspace.timeline";
/** While the view is visible, it asks for new actions and missing summaries this often (provisional). */
export const POLL_MS = 5000;

const CMD = {
  refresh: "rewindspace.timeline.refresh",
  filter: "rewindspace.timeline.filter",
  clearFilter: "rewindspace.timeline.clearFilter",
  loadMore: "rewindspace.timeline.loadMore",
  retry: "rewindspace.timeline.retry",
} as const;

const CTX_EMPTY = "rewindspace.timelineEmpty";
const CTX_FILTERED = "rewindspace.timelineFiltered";

export interface TimelineWorkspace {
  id: string;
  name: string;
  path: string;
}

export interface TimelineDeps {
  request: Request;
  /** The protected folders of the window, with their workspace ids. */
  workspaces(): readonly TimelineWorkspace[];
  /** The folder's last status (the status tracker), for the Paused and Catching up top rows. */
  status(w: TimelineWorkspace): WorkspaceStatusResult | undefined;
  now(): number;
  /** The view was opened: the risky badge clears (P1-FR-46). */
  opened(): void;
  /** The restores this window started in a workspace, newest first (T1.7.4). */
  restores?(ws: string): readonly RestoreRecord[];
}

export type TimelineNode =
  | { type: "folder"; ws: TimelineWorkspace }
  | { type: "paused"; ws: string; at: number }
  | { type: "catchingUp"; ws: string; ingest: IngestProgress | undefined }
  | { type: "action"; ws: string; action: TimelineAction }
  | { type: "file"; ws: string; action: number; file: ActionFile }
  | { type: "restore"; ws: string; record: RestoreRecord }
  | { type: "skipped"; ws: string; record: RestoreRecord; file: RestorePath }
  | { type: "gap"; ws: string; gap: ReportGap; id: string }
  | { type: "olderGaps"; ws: string }
  | { type: "more"; ws: string }
  | { type: "error"; ws: string; message: string };

type ActionNode = Extract<TimelineNode, { type: "action" }>;
type RestoreNode = Extract<TimelineNode, { type: "restore" }>;
type FolderNode = Extract<TimelineNode, { type: "folder" }>;

export interface TimelineView extends vscode.TreeDataProvider<TimelineNode> {
  /** Asks every folder for its newest page again. */
  refresh(): Promise<void>;
  /** New actions may exist (a risky action was notified): asks again while the view is visible. */
  changed(): void;
  /** The window's protected folders changed. */
  workspacesChanged(): void;
  /** A folder's status changed: the Paused top row follows it. */
  statusChanged(): void;
  setBadge(n: number): void;
  /** Focuses the view and reveals, selects and expands the action, when it is listed. */
  reveal(workspaceId: string, actionId?: number): Promise<void>;
  /** Focuses the view and reveals, selects and expands the row of a restore (T1.7.4). */
  revealRestore(r: RestoreRecord): Promise<void>;
  readonly filter: ViewFilter;
  dispose(): void;
}

const CHANGE_DECORATIONS: Partial<Record<ActionFile["change"], [string, string, string]>> = {
  created: ["A", "Created", "gitDecoration.addedResourceForeground"],
  modified: ["M", "Modified", "gitDecoration.modifiedResourceForeground"],
  deleted: ["D", "Deleted", "gitDecoration.deletedResourceForeground"],
};

const FILE_ICON_COLORS: Record<string, string> = {
  pass: "testing.iconPassed",
  "circle-slash": "problemsErrorIcon.foreground",
  "eye-closed": "problemsWarningIcon.foreground",
};

const actionKey = (ws: string, id: number) => `${ws}/${String(id)}`;
/** The plan id it was started with: unique, unlike restore ids, which start again after a purge (review S2). */
const restoreKeys = new WeakMap<RestoreRecord, string>();
function restoreKey(r: RestoreRecord): string {
  let key = restoreKeys.get(r);
  if (key === undefined) {
    key = `${r.ws}/restore/${r.planId}`;
    restoreKeys.set(r, key);
  }
  return key;
}

/** Whether Undo this action can plan anything: an action with files, not all known to be lost (T1.7.4). */
const undoable = (a: TimelineAction) => a.kind !== "manual_checkpoint" && a.files > 0 && a.restorable !== 0;

/** The expanded actions whose files are kept, the most recent first out last. */
export const DETAILS_KEPT = 50;

/**
 * Decorates the file rows of the Timeline from the change kind of the
 * action, on their own `rewindspace:` URIs, so Git decorations of the real
 * file never apply (DESIGN timeline row children).
 */
class ChangeDecorations implements vscode.FileDecorationProvider {
  provideFileDecoration(uri: vscode.Uri): vscode.FileDecoration | undefined {
    if (uri.scheme !== "rewindspace" || uri.authority !== "timeline") return undefined;
    const change = new URLSearchParams(uri.query).get("change");
    const d = change === null ? undefined : CHANGE_DECORATIONS[change as ActionFile["change"]];
    if (d === undefined) return undefined;
    return new vscode.FileDecoration(d[0], d[1], new vscode.ThemeColor(d[2]));
  }
}

class Timeline implements TimelineView, vscode.TreeDataProvider<TimelineNode> {
  private readonly emitter = new vscode.EventEmitter<TimelineNode | undefined>();
  readonly onDidChangeTreeData = this.emitter.event;
  readonly view: vscode.TreeView<TimelineNode>;
  filter: ViewFilter = {};

  private pagers = new Map<string, TimelinePager>();
  private readonly folders = new Map<string, FolderNode>();
  private readonly actions = new Map<string, ActionNode>();
  private readonly restoreNodes = new WeakMap<RestoreRecord, RestoreNode>();
  private readonly details = new Map<string, Promise<ActionGetResult>>();
  private readonly moreErrors = new Map<string, string>();
  private readonly context = new Map<string, boolean>();
  /** The top rows as last drawn, so statusChanged redraws only when one changes. */
  private drawnTops = "";
  private poll: ReturnType<typeof setInterval> | undefined;
  private polling = false;
  private readonly disposables: { dispose(): void }[] = [];

  constructor(private readonly deps: TimelineDeps) {
    this.view = vscode.window.createTreeView(TIMELINE_VIEW, { treeDataProvider: this, showCollapseAll: true });
    this.disposables.push(
      this.view,
      this.emitter,
      this.view.onDidChangeVisibility((e) => {
        this.visibility(e.visible);
      }),
      vscode.window.registerFileDecorationProvider(new ChangeDecorations()),
      vscode.commands.registerCommand(CMD.refresh, () => this.refresh(true)),
      vscode.commands.registerCommand(CMD.filter, () => this.pickFilter()),
      vscode.commands.registerCommand(CMD.clearFilter, () => {
        this.setFilter({});
      }),
      vscode.commands.registerCommand(CMD.loadMore, (ws: string) => this.loadMore(ws)),
      vscode.commands.registerCommand(CMD.retry, (ws: string) => this.retry(ws)),
    );
    this.setContext(CTX_FILTERED, false);
  }

  dispose(): void {
    this.visibility(false);
    for (const d of this.disposables.splice(0)) d.dispose();
  }

  // TreeDataProvider

  async getChildren(node?: TimelineNode): Promise<TimelineNode[]> {
    if (node === undefined) {
      const wss = this.deps.workspaces();
      let out: TimelineNode[];
      if (wss.length === 1 && wss[0] !== undefined) {
        out = await this.rows(wss[0].id);
      } else {
        out = wss.map((w) => this.folderNode(w));
        await Promise.all(wss.map((w) => this.ensureLoaded(w.id)));
      }
      this.updateState(wss);
      return out;
    }
    switch (node.type) {
      case "folder":
        return this.rows(node.ws.id);
      case "action": {
        const res = await this.actionDetails(node.ws, node.action.action_id);
        return res.files.map((file) => ({ type: "file" as const, ws: node.ws, action: node.action.action_id, file }));
      }
      case "restore":
        return node.record.skipped.map((file) => ({ type: "skipped" as const, ws: node.ws, record: node.record, file }));
      default:
        return [];
    }
  }

  getTreeItem(node: TimelineNode): vscode.TreeItem {
    switch (node.type) {
      case "paused": {
        // EXPERIENCE Timeline states, Paused: the inline Resume is the
        // view/item/context menu of package.json (viewItem == paused).
        const label = `Paused at ${formatTime(node.at, new Date(this.deps.now()))}. New changes are not captured.`;
        const item = new vscode.TreeItem(label, vscode.TreeItemCollapsibleState.None);
        item.iconPath = new vscode.ThemeIcon("debug-pause");
        item.id = `${node.ws}/paused`;
        item.contextValue = "paused";
        item.accessibilityInformation = { label };
        return item;
      }
      case "catchingUp": {
        // EXPERIENCE Timeline states, Catching up; no total when the daemon gives none.
        const i = node.ingest;
        const n = (x: number) => x.toLocaleString("en-US");
        const counts =
          i === undefined
            ? "."
            : i.files_total > 0
              ? `: ${n(i.files_protected)} of ${n(i.files_total)} files captured.`
              : `: ${n(i.files_protected)} ${i.files_protected === 1 ? "file" : "files"} captured.`;
        const label = `Catching up${counts} Files not yet captured cannot be restored.`;
        const item = new vscode.TreeItem(label, vscode.TreeItemCollapsibleState.None);
        item.iconPath = new vscode.ThemeIcon("sync~spin");
        item.id = `${node.ws}/catchingUp`;
        item.contextValue = "catchingUp";
        item.accessibilityInformation = { label };
        return item;
      }
      case "folder": {
        const item = new vscode.TreeItem(node.ws.name, vscode.TreeItemCollapsibleState.Expanded);
        item.description = node.ws.path;
        item.id = `folder/${node.ws.id}`;
        item.contextValue = "folder";
        return item;
      }
      case "action": {
        const row = actionRow(node.action, this.deps.now());
        const item = new vscode.TreeItem(
          row.label,
          row.expandable ? vscode.TreeItemCollapsibleState.Collapsed : vscode.TreeItemCollapsibleState.None,
        );
        item.description = row.description;
        item.tooltip = row.tooltip.join("\n");
        item.iconPath = new vscode.ThemeIcon(
          row.icon,
          row.risky ? new vscode.ThemeColor("problemsWarningIcon.foreground") : undefined,
        );
        item.id = actionKey(node.ws, node.action.action_id);
        item.accessibilityInformation = { label: row.accessibility };
        item.contextValue = undoable(node.action) ? "action.undoable" : "action";
        return item;
      }
      case "gap": {
        const row = gapRow(node.gap, this.deps.now());
        const item = new vscode.TreeItem(row.label, vscode.TreeItemCollapsibleState.None);
        item.description = row.description;
        item.tooltip = row.tooltip.join("\n");
        item.iconPath = new vscode.ThemeIcon("debug-disconnect");
        item.id = node.id;
        item.accessibilityInformation = { label: row.accessibility };
        item.contextValue = "gap";
        return item;
      }
      case "olderGaps": {
        const item = new vscode.TreeItem("Older gaps are not shown", vscode.TreeItemCollapsibleState.None);
        item.iconPath = new vscode.ThemeIcon("debug-disconnect");
        item.id = `${node.ws}/olderGaps`;
        return item;
      }
      case "file": {
        const row = fileRow(node.file);
        const item = new vscode.TreeItem(row.label, vscode.TreeItemCollapsibleState.None);
        item.description = row.description;
        item.iconPath = new vscode.ThemeIcon(row.icon, new vscode.ThemeColor(FILE_ICON_COLORS[row.icon] ?? "foreground"));
        item.id = `${actionKey(node.ws, node.action)}/${node.file.path}`;
        item.resourceUri = vscode.Uri.from({
          scheme: "rewindspace",
          authority: "timeline",
          path: `/${node.ws}/${node.file.path}`,
          query: `action=${String(node.action)}&change=${node.file.change}`,
        });
        item.tooltip = node.file.path;
        const state = node.file.restorable ? "can be restored" : `cannot be restored, ${row.description}`;
        item.accessibilityInformation = { label: `${node.file.path}, ${node.file.change}, ${state}` };
        item.contextValue = "file";
        return item;
      }
      case "restore": {
        const row = restoreRow(node.record, this.deps.now());
        const item = new vscode.TreeItem(
          row.label,
          node.record.skipped.length > 0 ? vscode.TreeItemCollapsibleState.Collapsed : vscode.TreeItemCollapsibleState.None,
        );
        item.description = row.description;
        item.tooltip = row.tooltip;
        item.iconPath = new vscode.ThemeIcon(row.icon, row.color === undefined ? undefined : new vscode.ThemeColor(row.color));
        item.id = restoreKey(node.record);
        item.accessibilityInformation = { label: row.accessibility };
        item.contextValue = row.contextValue;
        return item;
      }
      case "skipped": {
        const row = skippedRow(node.file, node.record.words);
        const item = new vscode.TreeItem(row.label, vscode.TreeItemCollapsibleState.None);
        item.description = row.description;
        item.iconPath = new vscode.ThemeIcon("warning", new vscode.ThemeColor("problemsWarningIcon.foreground"));
        item.id = `${restoreKey(node.record)}/${node.file.path}`;
        item.tooltip = node.file.path;
        item.accessibilityInformation = { label: `${row.label}, ${row.description}` };
        item.contextValue = "skipped";
        return item;
      }
      case "more": {
        const failed = this.moreErrors.get(node.ws);
        const label = failed === undefined ? "Load older actions" : `Could not load older actions: ${failed}`;
        const item = new vscode.TreeItem(label, vscode.TreeItemCollapsibleState.None);
        item.id = `${node.ws}/more`;
        item.command = { command: CMD.loadMore, title: "Load older actions", arguments: [node.ws] };
        if (failed !== undefined) item.iconPath = new vscode.ThemeIcon("error");
        return item;
      }
      case "error": {
        const item = new vscode.TreeItem(
          `Could not load the Timeline: ${node.message}`,
          vscode.TreeItemCollapsibleState.None,
        );
        item.id = `${node.ws}/error`;
        item.iconPath = new vscode.ThemeIcon("error");
        item.command = { command: CMD.retry, title: "Retry", arguments: [node.ws] };
        return item;
      }
    }
  }

  getParent(node: TimelineNode): TimelineNode | undefined {
    switch (node.type) {
      case "folder":
        return undefined;
      case "file":
        return this.actions.get(actionKey(node.ws, node.action));
      case "skipped":
        return this.restoreNode(node.record);
      default:
        return this.parentOf(node.ws);
    }
  }

  async resolveTreeItem(item: vscode.TreeItem, node: TimelineNode): Promise<vscode.TreeItem> {
    if (node.type !== "action") return item;
    // Only an action already expanded: a hover never asks the daemon for a
    // wide action's files.
    const details = this.details.get(actionKey(node.ws, node.action.action_id));
    if (details === undefined) return item;
    try {
      const res = await details;
      item.tooltip = [...actionRow(node.action, this.deps.now()).tooltip, ...reasonLines(res.files)].join("\n");
    } catch {
      // The tooltip without the reasons is still right.
    }
    return item;
  }

  // TimelineView

  async refresh(dropDetails = false): Promise<void> {
    if (dropDetails) this.details.clear();
    await Promise.all(
      this.deps.workspaces().map(async (w) => {
        await this.progress(this.pager(w.id).refresh()).catch(() => undefined);
        this.updateNodes(w.id);
      }),
    );
    this.emitter.fire(undefined);
  }

  changed(): void {
    if (this.view.visible) void this.tick();
  }

  workspacesChanged(): void {
    this.emitter.fire(undefined);
  }

  statusChanged(): void {
    const now = JSON.stringify(this.deps.workspaces().map((w) => this.topRow(w.id)));
    if (now === this.drawnTops) return;
    this.drawnTops = now; // the redraw this asks for shows it
    this.emitter.fire(undefined);
  }

  setBadge(n: number): void {
    this.view.badge = n > 0 ? { value: n, tooltip: badgeTooltip(n) } : undefined;
  }

  async reveal(workspaceId: string, actionId?: number): Promise<void> {
    await vscode.commands.executeCommand(`${TIMELINE_VIEW}.focus`);
    if (actionId === undefined) return;
    const find = () => this.pager(workspaceId).actions.find((x) => x.action_id === actionId);
    if (find() === undefined) {
      // The action is newer than the loaded page (the usual case for a risky action just notified).
      await this.progress(this.pager(workspaceId).refresh()).catch(() => undefined);
      this.emitter.fire(undefined);
    }
    const a = find();
    if (a === undefined) return;
    await this.view.reveal(this.actionNode(workspaceId, a), { select: true, focus: true, expand: true });
  }

  async revealRestore(r: RestoreRecord): Promise<void> {
    await vscode.commands.executeCommand(`${TIMELINE_VIEW}.focus`);
    this.emitter.fire(undefined);
    await this.view.reveal(this.restoreNode(r), { select: true, focus: true, expand: true });
  }

  // Internals

  private pager(ws: string): TimelinePager {
    let p = this.pagers.get(ws);
    if (p === undefined) {
      p = new TimelinePager(this.deps.request, ws, () => toTimelineFilter(this.filter, this.deps.now()));
      this.pagers.set(ws, p);
    }
    return p;
  }

  private async ensureLoaded(ws: string): Promise<void> {
    const p = this.pager(ws);
    if (!p.loaded) await this.progress(p.refresh()).catch(() => undefined);
  }

  /**
   * The top row of ws (EXPERIENCE Timeline states): Paused while its status
   * has a paused_at, else Catching up while its state is catching_up.
   */
  private topRow(ws: string): TimelineNode | undefined {
    const w = this.deps.workspaces().find((x) => x.id === ws);
    const s = w === undefined ? undefined : this.deps.status(w);
    if (s?.paused_at !== undefined) return { type: "paused", ws, at: s.paused_at };
    if (s?.state === "catching_up") return { type: "catchingUp", ws, ingest: s.ingest };
    return undefined;
  }

  private topRows(ws: string): TimelineNode[] {
    const top = this.topRow(ws);
    return top === undefined ? [] : [top];
  }

  private async rows(ws: string): Promise<TimelineNode[]> {
    await this.ensureLoaded(ws);
    this.drawnTops = JSON.stringify(this.deps.workspaces().map((w) => this.topRow(w.id)));
    const p = this.pager(ws);
    if (!p.loaded) return [...this.topRows(ws), { type: "error", ws, message: p.error ?? "unknown error" }];
    const out: TimelineNode[] = [
      ...this.topRows(ws),
      ...(this.deps.restores?.(ws) ?? []).map((r) => this.restoreNode(r)),
      ...this.withGaps(ws, p),
    ];
    // Forget the nodes of actions no longer listed (another filter, a purge).
    const shown = new Set(p.actions.map((a) => actionKey(ws, a.action_id)));
    for (const key of this.actions.keys()) {
      if (key.startsWith(`${ws}/`) && !shown.has(key)) this.actions.delete(key);
    }
    if (p.hasMore) out.push({ type: "more", ws });
    return out;
  }

  /** The action rows with each gap inline: above the first action that started before the gap did. */
  private withGaps(ws: string, p: TimelinePager): TimelineNode[] {
    // An unfiltered Timeline without any action keeps its welcome: a folder
    // just protected has a gap of its first scan.
    if (p.actions.length === 0 && toTimelineFilter(this.filter, 0) === undefined) return [];
    const out: TimelineNode[] = [];
    const seen = new Map<string, number>();
    const gap = (g: ReportGap): TimelineNode => {
      // The daemon gives a gap no id, and two can be alike.
      const key = `${ws}/gap/${String(g.from_ms)}/${g.reason}/${g.scope ?? ""}`;
      const n = seen.get(key) ?? 0;
      seen.set(key, n + 1);
      return { type: "gap", ws, gap: g, id: `${key}/${String(n)}` };
    };
    let i = 0;
    for (const a of p.actions) {
      for (let g = p.gaps[i]; g !== undefined && g.from_ms > a.started_at_ms; g = p.gaps[++i]) out.push(gap(g));
      out.push(this.actionNode(ws, a));
    }
    out.push(...p.gaps.slice(i).map(gap));
    if (p.moreGaps) out.push({ type: "olderGaps", ws });
    return out;
  }

  private restoreNode(r: RestoreRecord): RestoreNode {
    let node = this.restoreNodes.get(r);
    if (node === undefined) {
      node = { type: "restore", ws: r.ws, record: r };
      this.restoreNodes.set(r, node);
    }
    return node;
  }

  private actionNode(ws: string, a: TimelineAction): ActionNode {
    const key = actionKey(ws, a.action_id);
    let node = this.actions.get(key);
    if (node === undefined) {
      node = { type: "action", ws, action: a };
      this.actions.set(key, node);
    } else {
      // Restorability changed (a later action, retention, GC): the files
      // kept for the action are out of date.
      if (node.action.restorable !== a.restorable || node.action.files !== a.files) this.details.delete(key);
      node.action = a;
    }
    return node;
  }

  /** Gives the listed nodes of ws their action as last loaded, so out-of-date files are dropped at once. */
  private updateNodes(ws: string): void {
    for (const a of this.pager(ws).actions) {
      if (this.actions.has(actionKey(ws, a.action_id))) this.actionNode(ws, a);
    }
  }

  private folderNode(w: TimelineWorkspace): FolderNode {
    let node = this.folders.get(w.id);
    if (node === undefined) {
      node = { type: "folder", ws: w };
      this.folders.set(w.id, node);
    } else {
      node.ws = w;
    }
    return node;
  }

  private parentOf(ws: string): TimelineNode | undefined {
    const wss = this.deps.workspaces();
    if (wss.length <= 1) return undefined;
    const w = wss.find((x) => x.id === ws);
    return w === undefined ? undefined : this.folderNode(w);
  }

  private actionDetails(ws: string, actionId: number): Promise<ActionGetResult> {
    const key = actionKey(ws, actionId);
    let res = this.details.get(key);
    if (res === undefined) {
      const asked = this.deps.request<ActionGetResult>(Method.ActionGet, { workspace_id: ws, action_id: actionId });
      // A failed call is asked again on the next expand.
      asked.catch(() => {
        if (this.details.get(key) === asked) this.details.delete(key);
      });
      res = asked;
    }
    // The map's order is the order of use: the least recently used goes first.
    this.details.delete(key);
    this.details.set(key, res);
    for (const oldest of this.details.keys()) {
      if (this.details.size <= DETAILS_KEPT) break;
      this.details.delete(oldest);
    }
    return res;
  }

  /** The welcome and the filter message follow what the loaded pages hold. */
  private updateState(wss: readonly TimelineWorkspace[]): void {
    const pagers = wss.map((w) => this.pager(w.id));
    const none = pagers.length > 0 && pagers.every((p) => p.loaded && p.actions.length === 0);
    const filtered = toTimelineFilter(this.filter, 0) !== undefined;
    this.setContext(CTX_EMPTY, none && !filtered);
    // VS Code clears the message when it is set to undefined; the typings omit that.
    (this.view as { message: string | undefined }).message = none && filtered ? emptyFilterMessage(this.filter) : undefined;
  }

  private setContext(key: string, value: boolean): void {
    if (this.context.get(key) === value) return;
    this.context.set(key, value);
    void vscode.commands.executeCommand("setContext", key, value);
  }

  private progress<T>(task: Promise<T>): Promise<T> {
    return Promise.resolve(vscode.window.withProgress({ location: { viewId: TIMELINE_VIEW } }, () => task));
  }

  private async loadMore(ws: string): Promise<void> {
    try {
      await this.progress(this.pager(ws).loadMore());
      this.moreErrors.delete(ws);
    } catch (err) {
      this.moreErrors.set(ws, err instanceof Error ? err.message : String(err));
    }
    this.emitter.fire(undefined);
  }

  private async retry(ws: string): Promise<void> {
    await this.progress(this.pager(ws).refresh()).catch(() => undefined);
    this.emitter.fire(undefined);
  }

  private setFilter(f: ViewFilter): void {
    this.filter = f;
    this.setContext(CTX_FILTERED, toTimelineFilter(f, 0) !== undefined);
    // Pages of another filter cover other actions: start again.
    this.pagers = new Map();
    this.moreErrors.clear();
    this.emitter.fire(undefined);
  }

  private async pickFilter(): Promise<void> {
    const f = this.filter;
    const kinds =
      f.kinds === undefined || f.kinds.length === 0
        ? "any kind"
        : FILTER_KINDS.filter((k) => f.kinds?.includes(k.kind))
            .map((k) => k.label)
            .join(", ");
    const choice = await vscode.window.showQuickPick(
      [
        { id: "path", label: "Path...", description: f.path ?? "any path" },
        { id: "kinds", label: "Kind...", description: kinds },
        { id: "range", label: "Time range...", description: f.range === undefined ? "any time" : RANGES[f.range].label },
      ],
      { placeHolder: "Filter the Timeline by" },
    );
    if (choice === undefined) return;
    const next: ViewFilter = { ...f };
    if (choice.id === "path") {
      const glob = await vscode.window.showInputBox({
        prompt: "Show the actions that changed a path matching this glob. * matches any characters, / included.",
        placeHolder: "src/**",
        value: f.path ?? "",
      });
      if (glob === undefined) return;
      if (glob.trim() === "") delete next.path;
      else next.path = glob.trim();
    } else if (choice.id === "kinds") {
      const picked = await vscode.window.showQuickPick(
        FILTER_KINDS.map((k) => ({ label: k.label, actionKind: k.kind, picked: f.kinds?.includes(k.kind) ?? false })),
        { canPickMany: true, placeHolder: "Show the actions of these kinds" },
      );
      if (picked === undefined) return;
      if (picked.length === 0) delete next.kinds;
      else next.kinds = picked.map((k) => k.actionKind);
    } else {
      const ranges: { label: string; range?: RangeId }[] = [
        { label: "Any time" },
        ...(Object.keys(RANGES) as RangeId[]).map((r) => ({ label: RANGES[r].label, range: r })),
      ];
      const picked = await vscode.window.showQuickPick(ranges, { placeHolder: "Show the actions that started in" });
      if (picked === undefined) return;
      if (picked.range === undefined) delete next.range;
      else next.range = picked.range;
    }
    this.setFilter(next);
  }

  private visibility(visible: boolean): void {
    if (visible) {
      this.deps.opened();
      if (this.poll === undefined) {
        this.poll = setInterval(() => void this.tick(), POLL_MS);
        void this.tick();
      }
    } else if (this.poll !== undefined) {
      clearInterval(this.poll);
      this.poll = undefined;
    }
  }

  /** Asks the loaded folders for new actions and for the summaries the daemon had not counted yet. */
  private async tick(): Promise<void> {
    if (this.polling) return;
    this.polling = true;
    try {
      for (const w of this.deps.workspaces()) {
        const p = this.pager(w.id);
        if (!p.loaded) continue;
        try {
          await p.refresh();
          if (p.missingSummaries) await p.fillSummaries();
        } catch {
          // The next tick asks again; the rows already shown stay.
        }
        this.updateNodes(w.id);
      }
      this.emitter.fire(undefined);
    } finally {
      this.polling = false;
    }
  }
}

/** Creates the Timeline view, its commands and its file decorations. */
export function registerTimeline(deps: TimelineDeps): TimelineView {
  return new Timeline(deps);
}
