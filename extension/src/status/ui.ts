// The status bar item, the Protection Report panel and the Storage view
// (T1.7.5), drawn from the StatusTracker. Replaces the Phase 0 status bar
// texts (P0-FR-07).
import { randomBytes } from "node:crypto";

import * as vscode from "vscode";

import { reportHtml } from "./report";
import { storageRows, type StorageRow } from "./storage";
import { presentBar, SHOW_REPORT, summarize, type RootSummary } from "./text";
import type { StatusTracker } from "./tracker";

export const STORAGE_VIEW = "rewindspace.storage";

export interface UiDeps {
  /** The folders of the window. */
  folders(): readonly { name: string; path: string }[];
  tracker: Pick<StatusTracker, "status" | "reachable" | "ready" | "stale">;
  retentionDays(path: string): number;
  maxFileMiB(path: string): number;
  now(): Date;
  /** The command that protects a folder, once there is one (T1.7.1). */
  protectCommand?: string;
}

class StorageProvider implements vscode.TreeDataProvider<StorageRow> {
  private readonly emitter = new vscode.EventEmitter<undefined>();
  readonly onDidChangeTreeData = this.emitter.event;
  rows: StorageRow[] = [];

  set(rows: StorageRow[]): void {
    this.rows = rows;
    this.emitter.fire(undefined);
  }

  getTreeItem(row: StorageRow): vscode.TreeItem {
    const item = new vscode.TreeItem(
      row.label,
      row.children === undefined ? vscode.TreeItemCollapsibleState.None : vscode.TreeItemCollapsibleState.Expanded,
    );
    if (row.description !== undefined) item.description = row.description;
    return item;
  }

  getChildren(row?: StorageRow): StorageRow[] {
    return row === undefined ? this.rows : (row.children ?? []);
  }

  dispose(): void {
    this.emitter.dispose();
  }
}

export class StatusUi implements vscode.Disposable {
  private readonly item = vscode.window.createStatusBarItem("rewindspace.status", vscode.StatusBarAlignment.Left);
  private readonly storage = new StorageProvider();
  private readonly tree: vscode.TreeView<StorageRow>;
  private panel: vscode.WebviewPanel | undefined;
  /** One nonce per panel, so the same report gives the same page. */
  private nonce = "";
  /** The page last set: setting webview.html reloads it, scroll and focus included. */
  private page = "";

  constructor(private readonly deps: UiDeps) {
    this.item.name = "Rewindspace";
    this.tree = vscode.window.createTreeView(STORAGE_VIEW, { treeDataProvider: this.storage });
  }

  /** Draws everything again from the tracker. */
  render(): void {
    const folders = this.deps.folders();
    const { tracker } = this.deps;
    const roots = folders.map((f) => ({ ...f, status: tracker.status(f.path), unreachable: tracker.stale(f.path) }));
    const now = this.deps.now();
    const bar = presentBar(roots, tracker.reachable, now, {
      maxFileMiB: (p) => this.deps.maxFileMiB(p),
      ...(this.deps.protectCommand === undefined ? {} : { protectCommand: this.deps.protectCommand }),
    });
    if (bar === undefined || !tracker.ready(folders.map((f) => f.path))) {
      this.item.hide();
    } else {
      this.item.text = bar.text;
      const tip = new vscode.MarkdownString();
      for (const line of bar.lines) tip.appendText(line).appendMarkdown("\n\n");
      tip.appendMarkdown(`[Show Protection Report](command:${SHOW_REPORT})`);
      tip.isTrusted = { enabledCommands: [SHOW_REPORT] };
      this.item.tooltip = tip;
      this.item.command = bar.command;
      this.item.backgroundColor =
        bar.background === undefined ? undefined : new vscode.ThemeColor(`statusBarItem.${bar.background}Background`);
      // Screen readers read the full sentence (EXPERIENCE.md Accessibility Floor).
      this.item.accessibilityInformation = { label: bar.label };
      this.item.show();
    }
    const sums = roots.map((r) => summarize(r, tracker.reachable, now));
    this.storage.set(storageRows(sums, (p) => this.deps.retentionDays(p)));
    if (this.panel !== undefined) {
      const page = this.html(sums);
      if (page !== this.page) {
        this.page = page;
        this.panel.webview.html = page;
      }
    }
  }

  /** Opens the Protection Report, or brings it to the front. */
  showReport(): void {
    if (this.panel !== undefined) {
      this.panel.reveal();
      return;
    }
    const panel = vscode.window.createWebviewPanel("rewindspace.report", "Protection Report", vscode.ViewColumn.Active, {
      enableScripts: false,
    });
    panel.onDidDispose(() => {
      if (this.panel === panel) this.panel = undefined;
    });
    this.panel = panel;
    this.nonce = randomBytes(16).toString("base64");
    this.page = "";
    this.render();
  }

  dispose(): void {
    this.panel?.dispose();
    this.tree.dispose();
    this.storage.dispose();
    this.item.dispose();
  }

  private html(sums: RootSummary[]): string {
    return reportHtml(sums, {
      nonce: this.nonce,
      retentionDays: (p) => this.deps.retentionDays(p),
      maxFileMiB: (p) => this.deps.maxFileMiB(p),
    });
  }
}
