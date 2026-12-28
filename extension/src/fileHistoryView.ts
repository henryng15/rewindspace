// The File History view (T1.7.3): the versions of the active editor's file,
// newest first, tombstones and missed markers included (P1-FR-44); the
// `rewindspace:` content provider and the diff commands (P1-FR-50); no diff
// for a binary file (P1-FR-52) and none for a secret file before Reveal
// (P1-FR-53). Rows and reads come from fileHistory.ts.

import { closeSync, existsSync, lstatSync, openSync, readSync, readlinkSync } from "node:fs";
import { readFile, unlink } from "node:fs/promises";
import * as nodePath from "node:path";

import * as vscode from "vscode";

import {
  FileHistoryPager,
  HIDDEN_TEXT,
  NOT_AVAILABLE,
  NO_FILE,
  RESTORE_COPY_BUTTON,
  RevealGate,
  SCHEME,
  SNIFF_BYTES,
  MAX_EDITOR_BYTES,
  type TempFiles,
  type UriParts,
  type VersionRef,
  binaryMessage,
  diffTitle,
  isBinary,
  noVersions,
  notProtected,
  parseVersionUri,
  readHead,
  readVersion,
  revealHint,
  secretNotProtected,
  cannotRestore,
  tooLargeMessage,
  versionRow,
  versionTime,
  versionUri,
} from "./fileHistory";
import { type FileHistoryResult, type FileVersion, Method } from "./protocol";
import { type Request } from "./timeline";
import { POLL_MS, type TimelineWorkspace } from "./timelineView";

export const FILE_HISTORY_VIEW = "rewindspace.fileHistory";

export const CMD = {
  show: "rewindspace.showFileHistory",
  refresh: "rewindspace.fileHistory.refresh",
  loadMore: "rewindspace.fileHistory.loadMore",
  retry: "rewindspace.fileHistory.retry",
  diffCurrent: "rewindspace.fileHistory.diffWithCurrent",
  diffPrevious: "rewindspace.fileHistory.diffWithPrevious",
  diffVersion: "rewindspace.fileHistory.diffWithVersion",
  reveal: "rewindspace.fileHistory.reveal",
  restore: "rewindspace.fileHistory.restore",
  restoreCopy: "rewindspace.fileHistory.restoreToCopy",
} as const;

/** A version to restore, for the restore flow of T1.7.4 (its VersionTarget). */
export interface RestoreTarget {
  ws: string;
  path: string;
  version: FileVersion;
}

export interface FileHistoryDeps {
  request: Request;
  /** The protected folders of the window, with their workspace ids. */
  workspaces(): readonly TimelineWorkspace[];
  now(): number;
  /**
   * Restore This Version and Restore to a copy: the restore flow of T1.7.4
   * (extension.ts). When absent, the actions say they are not available.
   */
  restore?: ((target: RestoreTarget, toCopy: boolean) => Promise<void>) | undefined;
  /** How the temp files of object.read are read and deleted; node:fs by default. */
  files?: TempFiles;
}

/** The file the view shows. */
interface Target {
  fsPath: string;
  ws?: TimelineWorkspace;
  /** Relative to the folder, with "/" separators. */
  rel?: string;
}

export type HistoryNode =
  | { type: "version"; pager: FileHistoryPager; fsPath: string; version: FileVersion }
  | { type: "more" }
  | { type: "error"; message: string };

type VersionNode = Extract<HistoryNode, { type: "version" }>;

export interface FileHistoryView extends vscode.TreeDataProvider<HistoryNode> {
  /** Shows the versions of a file (Show File History, or the active editor). */
  showFile(fsPath: string): Promise<void>;
  refresh(): Promise<void>;
  /** The window's protected folders changed. */
  workspacesChanged(): void;
  /** The content provider of the `rewindspace:` scheme. */
  readonly content: vscode.TextDocumentContentProvider;
  dispose(): void;
}

const nodeFiles: TempFiles = {
  read: (p) => readFile(p),
  remove: (p) => unlink(p),
};

const toUri = (u: UriParts) => vscode.Uri.from(u);

/** The index of a version in the pager's list; a refresh replaces the objects, so by id. */
const indexOf = (p: FileHistoryPager, v: FileVersion) => p.versions.findIndex((x) => x.version_id === v.version_id);

const hasContent = (v: FileVersion) => (v.kind === "content" || v.kind === "symlink") && v.restorable;

/** The first bytes of a file on disk, for the binary check of the current side; empty when it cannot be read. */
function headOf(fsPath: string): Uint8Array {
  let fd: number | undefined;
  try {
    fd = openSync(fsPath, "r");
    const buf = Buffer.alloc(SNIFF_BYTES);
    return buf.subarray(0, readSync(fd, buf, 0, SNIFF_BYTES, 0));
  } catch {
    return new Uint8Array();
  } finally {
    if (fd !== undefined) closeSync(fd);
  }
}

class FileHistory implements FileHistoryView, vscode.TextDocumentContentProvider {
  private readonly emitter = new vscode.EventEmitter<HistoryNode | undefined>();
  readonly onDidChangeTreeData = this.emitter.event;
  private readonly docs = new vscode.EventEmitter<vscode.Uri>();
  readonly onDidChange = this.docs.event;
  readonly view: vscode.TreeView<HistoryNode>;
  readonly content: vscode.TextDocumentContentProvider = this;

  private target: Target | undefined;
  private pager: FileHistoryPager | undefined;
  private moreError: string | undefined;
  private readonly gate = new RevealGate();
  /** The path and secret flag of each version seen, by `ws/version id`. */
  private readonly known = new Map<string, { path: string; secret: boolean }>();
  /** The version documents served hidden, asked again once revealed. */
  private readonly hidden = new Map<string, vscode.Uri>();
  private readonly files: TempFiles;
  private poll: ReturnType<typeof setInterval> | undefined;
  private readonly disposables: { dispose(): void }[] = [];

  constructor(private readonly deps: FileHistoryDeps) {
    this.files = deps.files ?? nodeFiles;
    this.view = vscode.window.createTreeView(FILE_HISTORY_VIEW, { treeDataProvider: this });
    this.disposables.push(
      this.view,
      this.emitter,
      this.docs,
      vscode.workspace.registerTextDocumentContentProvider(SCHEME, this),
      this.view.onDidChangeVisibility((e) => {
        this.visibility(e.visible);
      }),
      vscode.window.onDidChangeActiveTextEditor((e) => {
        if (e?.document.uri.scheme === "file") void this.showFile(e.document.uri.fsPath);
      }),
      vscode.commands.registerCommand(CMD.show, (uri?: vscode.Uri) => this.showCommand(uri)),
      vscode.commands.registerCommand(CMD.refresh, () => this.refresh()),
      vscode.commands.registerCommand(CMD.loadMore, () => this.loadMore()),
      vscode.commands.registerCommand(CMD.retry, () => this.refresh()),
      vscode.commands.registerCommand(CMD.diffCurrent, (n?: VersionNode) => this.withNode(n, (v) => this.diffCurrent(v))),
      vscode.commands.registerCommand(CMD.diffPrevious, (n?: VersionNode) =>
        this.withNode(n, (v) => this.diffPrevious(v)),
      ),
      vscode.commands.registerCommand(CMD.diffVersion, (n?: VersionNode) => this.withNode(n, (v) => this.diffVersion(v))),
      vscode.commands.registerCommand(CMD.reveal, (n?: VersionNode) => this.withNode(n, (v) => this.revealNode(v))),
      vscode.commands.registerCommand(CMD.restore, (n?: VersionNode) =>
        this.withNode(n, (v) => this.restore(v, false), "restore"),
      ),
      vscode.commands.registerCommand(CMD.restoreCopy, (n?: VersionNode) =>
        this.withNode(n, (v) => this.restore(v, true), "restore"),
      ),
    );
    const doc = vscode.window.activeTextEditor?.document.uri;
    if (doc?.scheme === "file") this.target = this.resolve(doc.fsPath);
    this.updateMessage();
  }

  dispose(): void {
    this.visibility(false);
    for (const d of this.disposables.splice(0)) d.dispose();
  }

  // TreeDataProvider

  async getChildren(node?: HistoryNode): Promise<HistoryNode[]> {
    if (node !== undefined) return [];
    const p = this.currentPager();
    if (p === undefined || this.target === undefined) {
      this.updateMessage();
      return [];
    }
    if (!p.loaded) await this.progress(p.refresh()).catch(() => undefined);
    if (p !== this.pager) return [];
    this.updateMessage();
    if (!p.loaded) return [{ type: "error", message: p.error ?? "unknown error" }];
    const fsPath = this.target.fsPath;
    const out: HistoryNode[] = p.versions.map((version) => ({ type: "version", pager: p, fsPath, version }));
    if (p.hasMore) out.push({ type: "more" });
    return out;
  }

  getTreeItem(node: HistoryNode): vscode.TreeItem {
    switch (node.type) {
      case "version": {
        const p = node.pager;
        const row = versionRow(node.version, p.older(indexOf(p, node.version)), {
          now: this.deps.now(),
          secret: p.secret,
          revealed: this.gate.isRevealed(p.ws, p.path),
          action: p.action(node.version.action_id),
        });
        const item = new vscode.TreeItem(row.label, vscode.TreeItemCollapsibleState.None);
        item.description = row.description;
        item.tooltip = row.tooltip.join("\n");
        item.iconPath = new vscode.ThemeIcon(row.icon);
        item.id = `${p.ws}/${p.path}/${String(node.version.version_id)}`;
        item.accessibilityInformation = { label: row.accessibility };
        item.contextValue = row.context;
        // A click opens the diff against the current file (EXPERIENCE "Click").
        if (row.context === "version-content" && node.version.restorable) {
          item.command = { command: CMD.diffCurrent, title: "Diff with Current", arguments: [node] };
        }
        return item;
      }
      case "more": {
        const label =
          this.moreError === undefined ? "Load older versions" : `Could not load older versions: ${this.moreError}`;
        const item = new vscode.TreeItem(label, vscode.TreeItemCollapsibleState.None);
        item.id = "more";
        item.command = { command: CMD.loadMore, title: "Load older versions" };
        if (this.moreError !== undefined) item.iconPath = new vscode.ThemeIcon("error");
        return item;
      }
      case "error": {
        const item = new vscode.TreeItem(
          `Could not load the File History: ${node.message}`,
          vscode.TreeItemCollapsibleState.None,
        );
        item.id = "error";
        item.iconPath = new vscode.ThemeIcon("error");
        item.command = { command: CMD.retry, title: "Retry" };
        return item;
      }
    }
  }

  // TextDocumentContentProvider

  async provideTextDocumentContent(uri: vscode.Uri): Promise<string> {
    const ref = parseVersionUri(uri);
    if (ref === undefined) throw new Error(`Not a Rewindspace version: ${uri.toString()}`);
    if ((await this.secretVersion(ref)) && !this.gate.isRevealed(ref.ws, ref.path)) {
      this.hidden.set(uri.toString(), uri);
      return HIDDEN_TEXT;
    }
    const data = await readVersion(this.deps.request, ref, this.files);
    return data.toString("utf8");
  }

  // FileHistoryView

  showFile(fsPath: string): Promise<void> {
    if (this.target?.fsPath !== fsPath) {
      this.target = this.resolve(fsPath);
      this.pager = undefined;
      this.moreError = undefined;
      this.updateMessage();
      this.emitter.fire(undefined);
    }
    return Promise.resolve();
  }

  async refresh(): Promise<void> {
    const p = this.currentPager();
    if (p !== undefined) await this.progress(p.refresh()).catch(() => undefined);
    this.emitter.fire(undefined);
  }

  workspacesChanged(): void {
    if (this.target !== undefined) {
      const t = this.resolve(this.target.fsPath);
      if (t.ws?.id !== this.target.ws?.id || t.rel !== this.target.rel) this.pager = undefined;
      this.target = t;
    }
    this.updateMessage();
    this.emitter.fire(undefined);
  }

  // Internals

  /** The protected folder that holds the file, the deepest when folders nest. */
  private resolve(fsPath: string): Target {
    let best: { ws: TimelineWorkspace; rel: string } | undefined;
    for (const ws of this.deps.workspaces()) {
      const rel = nodePath.relative(ws.path, fsPath);
      if (rel === "" || rel === ".." || rel.startsWith(`..${nodePath.sep}`) || nodePath.isAbsolute(rel)) continue;
      if (best === undefined || ws.path.length > best.ws.path.length) best = { ws, rel: rel.split(nodePath.sep).join("/") };
    }
    return best === undefined ? { fsPath } : { fsPath, ws: best.ws, rel: best.rel };
  }

  private currentPager(): FileHistoryPager | undefined {
    const t = this.target;
    if (t?.ws === undefined || t.rel === undefined) return undefined;
    if (this.pager === undefined) {
      this.pager = new FileHistoryPager(this.deps.request, t.ws.id, t.rel);
    }
    return this.pager;
  }

  private updateMessage(): void {
    const t = this.target;
    let message: string | undefined;
    if (t === undefined) message = NO_FILE;
    else if (t.ws === undefined) message = notProtected(t.fsPath);
    // Said above any older versions too: they are not current protection.
    else if (this.pager?.loaded === true && this.pager.notProtected === "secret_file") message = secretNotProtected(t.fsPath);
    else if (this.pager?.loaded === true && this.pager.versions.length === 0) message = noVersions(t.fsPath);
    // VS Code clears the message when it is set to undefined; the typings omit that.
    (this.view as { message: string | undefined }).message = message;
    (this.view as { description: string | undefined }).description =
      t?.rel ?? (t === undefined ? undefined : nodePath.basename(t.fsPath));
  }

  private progress<T>(task: Promise<T>): Promise<T> {
    return Promise.resolve(vscode.window.withProgress({ location: { viewId: FILE_HISTORY_VIEW } }, () => task));
  }

  private async loadMore(): Promise<void> {
    const p = this.pager;
    if (p === undefined) return;
    try {
      await this.progress(p.loadMore());
      this.moreError = undefined;
    } catch (err) {
      this.moreError = err instanceof Error ? err.message : String(err);
    }
    this.emitter.fire(undefined);
  }

  private async showCommand(uri?: vscode.Uri): Promise<void> {
    const file = uri?.scheme === "file" ? uri : vscode.window.activeTextEditor?.document.uri;
    if (file?.scheme === "file") await this.showFile(file.fsPath);
    await vscode.commands.executeCommand(`${FILE_HISTORY_VIEW}.focus`);
  }

  private async withNode(
    n: VersionNode | undefined,
    f: (n: VersionNode) => Promise<void>,
    verb: "open" | "restore" = "open",
  ): Promise<void> {
    const node = n ?? this.view.selection.find((x): x is VersionNode => x.type === "version");
    if (node === undefined) return;
    // No menu offers these on such a row; run directly, they say why instead.
    if (!node.version.restorable) {
      void vscode.window.showInformationMessage(cannotRestore(node.version.reason));
      return;
    }
    try {
      await f(node);
    } catch (err) {
      void vscode.window.showErrorMessage(
        `Rewindspace could not ${verb} the version: ${err instanceof Error ? err.message : String(err)}`,
      );
    }
  }

  /**
   * Whether the version a URI names is a secret file's, by the path the
   * version really has: a version id that is not one of the URI's path is
   * refused, so a crafted URI cannot show a secret version under a plain
   * path. The versions the view holds answer at once; any other is looked up
   * in the path's history.
   */
  private async secretVersion(ref: VersionRef): Promise<boolean> {
    const p = this.pager;
    if (p?.loaded === true && p.ws === ref.ws) this.remember(p.ws, p.path, p.secret, p.versions);
    const key = `${ref.ws}/${String(ref.versionId)}`;
    if (!this.known.has(key)) {
      let before: number | undefined;
      for (;;) {
        const params: { workspace_id: string; path: string; limit: number; before_seq?: number } = {
          workspace_id: ref.ws,
          path: ref.path,
          limit: 500,
        };
        if (before !== undefined) params.before_seq = before;
        const page = await this.deps.request<FileHistoryResult>(Method.FileHistory, params);
        this.remember(ref.ws, ref.path, page.secret, page.versions);
        before = page.next_before_seq;
        if (this.known.has(key) || before === undefined) break;
      }
    }
    const k = this.known.get(key);
    if (k?.path !== ref.path) throw new Error(`Version ${String(ref.versionId)} is not a version of ${ref.path}.`);
    return k.secret;
  }

  private remember(ws: string, path: string, secret: boolean, versions: readonly FileVersion[]): void {
    for (const v of versions) this.known.set(`${ws}/${String(v.version_id)}`, { path, secret });
  }

  /** A hidden secret row shows nothing: only the Reveal diff click reveals it. */
  private hiddenSecret(n: VersionNode): boolean {
    const p = n.pager;
    if (!p.secret || this.gate.isRevealed(p.ws, p.path)) return false;
    void vscode.window.showInformationMessage(revealHint(p.path));
    return true;
  }

  /** The Reveal diff click (P1-FR-53): reveals the file for the window session and opens the diff. */
  private async revealNode(n: VersionNode): Promise<void> {
    const p = n.pager;
    this.gate.reveal(p.ws, p.path);
    // Documents served hidden before now show their content.
    for (const [key, uri] of this.hidden) {
      const ref = parseVersionUri(uri);
      if (ref?.ws === p.ws && ref.path === p.path) {
        this.hidden.delete(key);
        this.docs.fire(uri);
      }
    }
    this.emitter.fire(undefined);
    await this.diffCurrent(n);
  }

  private ref(n: VersionNode, v: FileVersion = n.version): VersionRef {
    return { ws: n.pager.ws, path: n.pager.path, versionId: v.version_id };
  }

  /**
   * Whether a version can be shown in an editor: not binary (P1-FR-52) and
   * not over MAX_EDITOR_BYTES. Otherwise it says why and offers Restore to a
   * copy instead.
   */
  private async viewable(n: VersionNode, v: FileVersion): Promise<boolean> {
    let message: string | undefined;
    if (v.kind === "content" && v.size > MAX_EDITOR_BYTES) {
      message = tooLargeMessage(n.pager.path, v.size);
    } else if (v.kind === "content") {
      const head = await readHead(this.deps.request, this.ref(n, v), this.files);
      if (isBinary(n.pager.path, head.data)) message = binaryMessage(n.pager.path, head.size, v.object_id);
    }
    if (message === undefined) return true;
    const answer = await vscode.window.showInformationMessage(message, RESTORE_COPY_BUTTON);
    if (answer === RESTORE_COPY_BUTTON) await this.restore({ ...n, version: v }, true);
    return false;
  }

  /** A tombstone has no content to diff: says so. */
  private noContent(n: VersionNode): boolean {
    if (n.version.kind !== "tombstone") return false;
    void vscode.window.showInformationMessage("This version is the deletion of the file, so it has no content.");
    return true;
  }

  /** A symlink version against the link now: their targets, in words (a diff would follow the link to its file). */
  private async compareLink(n: VersionNode): Promise<void> {
    const name = nodePath.basename(n.fsPath);
    const then = (await readVersion(this.deps.request, this.ref(n), this.files)).toString("utf8");
    let now: string | undefined;
    try {
      if (lstatSync(n.fsPath).isSymbolicLink()) now = readlinkSync(n.fsPath);
    } catch {
      // Gone: not a link now.
    }
    let message: string;
    if (now === undefined) message = `${name} linked to ${then} in this version; it is not a link now.`;
    else if (now === then) message = `${name} still links to ${now}, as in this version.`;
    else message = `${name} linked to ${then} in this version and links to ${now} now.`;
    void vscode.window.showInformationMessage(message);
  }

  private async diffCurrent(n: VersionNode): Promise<void> {
    if (this.noContent(n) || this.hiddenSecret(n)) return;
    if (n.version.kind === "symlink") {
      await this.compareLink(n);
      return;
    }
    if (!(await this.viewable(n, n.version))) return;
    const left = toUri(versionUri(this.ref(n)));
    if (!existsSync(n.fsPath)) {
      // The file does not exist now: the version alone.
      await vscode.window.showTextDocument(left, { preview: true });
      return;
    }
    if (isBinary(n.fsPath, headOf(n.fsPath))) {
      void vscode.window.showInformationMessage(`${nodePath.basename(n.fsPath)} is binary now. No diff available.`);
      return;
    }
    const title = diffTitle(n.pager.path, n.version.captured_at_ms, "current", this.deps.now());
    await vscode.commands.executeCommand("vscode.diff", left, vscode.Uri.file(n.fsPath), title);
  }

  private async diffPrevious(n: VersionNode): Promise<void> {
    if (this.noContent(n)) return;
    const p = n.pager;
    let previous: FileVersion | undefined;
    for (;;) {
      const i = indexOf(p, n.version);
      previous = i < 0 ? undefined : p.versions.slice(i + 1).find(hasContent);
      if (previous !== undefined || !p.hasMore) break;
      await this.progress(p.loadMore());
      this.emitter.fire(undefined);
    }
    if (previous === undefined) {
      void vscode.window.showInformationMessage(`No earlier version of ${nodePath.basename(p.path)} has content.`);
      return;
    }
    await this.diffVersions(n, previous, n.version);
  }

  private async diffVersion(n: VersionNode): Promise<void> {
    if (this.noContent(n)) return;
    const p = n.pager;
    const others = p.versions.filter((v) => v.version_id !== n.version.version_id && hasContent(v));
    if (others.length === 0) {
      void vscode.window.showInformationMessage(`No other version of ${nodePath.basename(p.path)} has content.`);
      return;
    }
    const now = this.deps.now();
    const picked = await vscode.window.showQuickPick(
      others.map((v) => {
        const row = versionRow(v, p.older(indexOf(p, v)), {
          now,
          secret: p.secret,
          revealed: true,
          action: p.action(v.action_id),
        });
        return { label: row.label, description: row.description, version: v };
      }),
      { placeHolder: `Compare the version of ${versionTime(n.version.captured_at_ms, now)} with` },
    );
    if (picked === undefined) return;
    const [older, newer] = picked.version.seq < n.version.seq ? [picked.version, n.version] : [n.version, picked.version];
    await this.diffVersions(n, older, newer);
  }

  /** The native diff editor, the older version on the left. */
  private async diffVersions(n: VersionNode, older: FileVersion, newer: FileVersion): Promise<void> {
    if (this.hiddenSecret(n)) return;
    if (!(await this.viewable(n, older)) || !(await this.viewable(n, newer))) return;
    const title = diffTitle(n.pager.path, older.captured_at_ms, newer.captured_at_ms, this.deps.now());
    await vscode.commands.executeCommand(
      "vscode.diff",
      toUri(versionUri(this.ref(n, older))),
      toUri(versionUri(this.ref(n, newer))),
      title,
    );
  }

  private async restore(n: VersionNode, toCopy: boolean): Promise<void> {
    const restore = this.deps.restore;
    if (restore === undefined) {
      void vscode.window.showInformationMessage(NOT_AVAILABLE);
      return;
    }
    await restore({ ws: n.pager.ws, path: n.pager.path, version: n.version }, toCopy);
  }

  private visibility(visible: boolean): void {
    if (visible) {
      if (this.poll === undefined) {
        this.poll = setInterval(() => void this.tick(), POLL_MS);
        void this.tick();
      }
    } else if (this.poll !== undefined) {
      clearInterval(this.poll);
      this.poll = undefined;
    }
  }

  /** While visible, the loaded file is asked again for new versions. */
  private async tick(): Promise<void> {
    const p = this.pager;
    if (p?.loaded !== true) return;
    await p.refresh().catch(() => undefined);
    if (p === this.pager) {
      this.updateMessage();
      this.emitter.fire(undefined);
    }
  }
}

/** Creates the File History view, its commands and the `rewindspace:` content provider. */
export function registerFileHistory(deps: FileHistoryDeps): FileHistoryView {
  return new FileHistory(deps);
}
