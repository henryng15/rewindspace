// Tests of the File History view (T1.7.3) against the VS Code API, mocked
// here as the other extension tests do: the rows of the active editor's
// file, paging, the `rewindspace:` content provider, the diff commands and
// their URIs, binary and too-large files, the Reveal gate of secret files
// and the restore actions until the restore flow takes them.
import { mkdirSync, mkdtempSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import * as path from "node:path";
import type * as vscodeTypes from "vscode";
import { type Mock, afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { HIDDEN_TEXT, MAX_EDITOR_BYTES, NOT_AVAILABLE, RESTORE_COPY_BUTTON } from "./fileHistory";
import {
  CMD,
  FILE_HISTORY_VIEW,
  type FileHistoryView,
  type HistoryNode,
  type RestoreTarget,
  registerFileHistory,
} from "./fileHistoryView";
import { POLL_MS } from "./timelineView";
import {
  type FileHistoryParams,
  type FileHistoryResult,
  type FileVersion,
  Method,
  type ObjectReadParams,
  type ObjectReadResult,
} from "./protocol";
import { type Request } from "./timeline";

interface FakeView {
  id: string;
  message: string | undefined;
  description: string | undefined;
  selection: HistoryNode[];
  fireVisible(visible: boolean): void;
}

const mock = vi.hoisted(() => ({
  commands: new Map<string, (...args: unknown[]) => unknown>(),
  executed: [] as unknown[][],
  views: [] as unknown[],
  providers: new Map<string, unknown>(),
  editorListeners: [] as ((e: unknown) => void)[],
  activeEditor: undefined as { document: unknown } | undefined,
  infos: [] as { message: string; buttons: string[] }[],
  infoAnswers: [] as (string | undefined)[],
  warnings: [] as { message: string; options: unknown; buttons: string[] }[],
  warningAnswers: [] as (string | undefined)[],
  errors: [] as string[],
  quickPicks: [] as unknown[],
  shown: [] as unknown[],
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
    command?: { command: string; arguments?: unknown[] };
    contextValue?: string;
    accessibilityInformation?: { label: string };
    constructor(
      public label: string,
      public collapsibleState = 0,
    ) {}
  }
  class ThemeIcon {
    constructor(readonly id: string) {}
  }
  const uri = (c: { scheme: string; authority?: string; path?: string; query?: string }) => ({
    scheme: c.scheme,
    authority: c.authority ?? "",
    path: c.path ?? "",
    query: c.query ?? "",
    fsPath: c.path ?? "",
    toString() {
      return `${c.scheme}://${c.authority ?? ""}${c.path ?? ""}${c.query ? `?${c.query}` : ""}`;
    },
  });
  return {
    EventEmitter,
    TreeItem,
    ThemeIcon,
    TreeItemCollapsibleState: { None: 0, Collapsed: 1, Expanded: 2 },
    Uri: { from: uri, file: (p: string) => uri({ scheme: "file", path: p }) },
    commands: {
      registerCommand: (id: string, fn: (...args: unknown[]) => unknown) => {
        mock.commands.set(id, fn);
        return { dispose: () => mock.commands.delete(id) };
      },
      executeCommand: (...args: unknown[]) => {
        mock.executed.push(args);
        return Promise.resolve();
      },
    },
    workspace: {
      registerTextDocumentContentProvider: (scheme: string, p: unknown) => {
        mock.providers.set(scheme, p);
        return { dispose: () => mock.providers.delete(scheme) };
      },
    },
    window: {
      get activeTextEditor() {
        return mock.activeEditor;
      },
      onDidChangeActiveTextEditor: (l: (e: unknown) => void) => {
        mock.editorListeners.push(l);
        return { dispose: () => undefined };
      },
      createTreeView: (id: string) => {
        const vis = new EventEmitter<{ visible: boolean }>();
        const view = {
          id,
          message: undefined,
          description: undefined,
          selection: [],
          visible: false,
          onDidChangeVisibility: vis.event,
          fireVisible(v: boolean) {
            view.visible = v;
            vis.fire({ visible: v });
          },
          dispose: () => undefined,
        };
        mock.views.push(view);
        return view;
      },
      withProgress: (_opts: unknown, task: () => Promise<unknown>) => task(),
      showInformationMessage: (message: string, ...buttons: string[]) => {
        mock.infos.push({ message, buttons });
        return Promise.resolve(mock.infoAnswers.shift());
      },
      showWarningMessage: (message: string, options: unknown, ...buttons: string[]) => {
        mock.warnings.push({ message, options, buttons });
        return Promise.resolve(mock.warningAnswers.shift());
      },
      showErrorMessage: (message: string) => {
        mock.errors.push(message);
        return Promise.resolve(undefined);
      },
      showQuickPick: (items: unknown) => {
        const pick = mock.quickPicks.shift();
        return Promise.resolve(typeof pick === "function" ? (pick as (i: unknown) => unknown)(items) : pick);
      },
      showTextDocument: (u: unknown) => {
        mock.shown.push(u);
        return Promise.resolve();
      },
    },
  };
});

const now = new Date(2026, 11, 27, 18, 0, 0).getTime();
const at = (h: number, m: number, s: number) => new Date(2026, 11, 27, h, m, s).getTime();
const WS = "0123456789abcdef0123456789abcdef";

function version(id: number, over: Partial<FileVersion> = {}): FileVersion {
  return {
    version_id: id,
    seq: id * 10,
    kind: "content",
    size: 6,
    mode: 0o100644,
    mtime_ms: at(15, 40, id),
    captured_at_ms: at(15, 40, id),
    object_id: "ab".repeat(32),
    restorable: true,
    ...over,
  };
}

/** A stand-in daemon: the versions of each path and the content of each version. */
class Daemon {
  versions = new Map<string, FileVersion[]>();
  secret = new Set<string>();
  notProtected = new Set<string>();
  content = new Map<number, Buffer>();
  calls: { method: string; params: unknown }[] = [];
  fail: string | undefined;

  request: Request = <R>(method: string, params: unknown): Promise<R> => {
    this.calls.push({ method, params });
    if (this.fail !== undefined) return Promise.reject(new Error(this.fail));
    if (method === Method.TimelineList) return Promise.resolve({ actions: [] } as R);
    if (method === Method.FileHistory) {
      const p = params as FileHistoryParams;
      const all = this.versions.get(p.path) ?? [];
      const page = all.filter((v) => p.before_seq === undefined || v.seq < p.before_seq).slice(0, p.limit);
      const last = page[page.length - 1];
      const res: FileHistoryResult = { secret: this.secret.has(p.path), versions: page };
      if (last !== undefined && all.some((v) => v.seq < last.seq)) res.next_before_seq = last.seq;
      if (this.notProtected.has(p.path)) res.not_protected = "secret_file";
      return Promise.resolve(res as R);
    }
    if (method === Method.ObjectRead) {
      const p = params as ObjectReadParams;
      const c = this.content.get(p.version_id);
      if (c === undefined) return Promise.reject(new Error("unknown version"));
      const data = c.subarray(p.offset, p.offset + p.length);
      const res: ObjectReadResult = { data_b64: data.toString("base64"), eof: p.offset + p.length >= c.length, size: c.length };
      return Promise.resolve(res as R);
    }
    return Promise.reject(new Error(`unexpected ${method}`));
  };

  reads(): number {
    return this.calls.filter((c) => c.method === Method.ObjectRead).length;
  }
}

let dir = "";
let daemon: Daemon;
let view: FileHistoryView;
let restore: Mock<(target: RestoreTarget, toCopy: boolean) => Promise<void>> | undefined;

function fakeView(): FakeView {
  const v = mock.views.find((x) => (x as FakeView).id === FILE_HISTORY_VIEW);
  if (v === undefined) throw new Error("no File History view");
  return v as FakeView;
}

function open(rel: string, content = "now!\n"): string {
  const file = path.join(dir, rel);
  writeFileSync(file, content);
  return file;
}

function start(opts: { withRestore?: boolean; registered?: () => boolean } = {}) {
  restore = opts.withRestore === true ? vi.fn((_t: RestoreTarget, _c: boolean) => Promise.resolve()) : undefined;
  const registered = opts.registered ?? (() => true);
  view = registerFileHistory({
    request: daemon.request,
    workspaces: () => (registered() ? [{ id: WS, name: "app", path: dir }] : []),
    now: () => now,
    restore,
  });
}

async function rows(): Promise<{ node: HistoryNode; item: vscodeTypes.TreeItem }[]> {
  const nodes = (await view.getChildren()) ?? [];
  return Promise.all(nodes.map(async (node) => ({ node, item: await view.getTreeItem(node) })));
}

async function versionNodes(): Promise<HistoryNode[]> {
  return (await rows()).filter((r) => r.node.type === "version").map((r) => r.node);
}

const run = (id: string, ...args: unknown[]) => {
  const f = mock.commands.get(id);
  if (f === undefined) throw new Error(`no command ${id}`);
  return f(...args) as Promise<void>;
};

const diffs = () => mock.executed.filter((e) => e[0] === "vscode.diff");
const str = (u: unknown) => String(u);

beforeEach(() => {
  mock.commands.clear();
  mock.executed.length = 0;
  mock.views.length = 0;
  mock.providers.clear();
  mock.editorListeners.length = 0;
  mock.activeEditor = undefined;
  mock.infos.length = 0;
  mock.infoAnswers.length = 0;
  mock.warnings.length = 0;
  mock.warningAnswers.length = 0;
  mock.errors.length = 0;
  mock.quickPicks.length = 0;
  mock.shown.length = 0;
  dir = mkdtempSync(path.join(tmpdir(), "rws-fh-"));
  daemon = new Daemon();
});

afterEach(() => {
  view.dispose();
  rmSync(dir, { recursive: true, force: true });
  expect(mock.errors).toEqual([]);
});

describe("File History view", () => {
  it("follows the active editor and lists every version kind newest first", async () => {
    daemon.versions.set("notes.txt", [
      version(4, { kind: "missed", size: 0, restorable: false, reason: "missed_version" }),
      version(3, { kind: "tombstone", size: 0 }),
      version(2),
      version(1),
    ]);
    start();
    expect(fakeView().message).toBe("Open a file to see its versions.");
    const file = open("notes.txt");
    for (const l of mock.editorListeners) l({ document: { uri: { scheme: "file", fsPath: file } } });
    const r = await rows();
    expect(r.map((x) => x.item.label)).toEqual([
      "15:40:04  Not captured: newer change at 15:40:04",
      "15:40:03  Deleted",
      "15:40:02  Modified",
      "15:40:01  Created",
    ]);
    expect(r.map((x) => x.item.contextValue)).toEqual([
      "version-missed",
      "version-tombstone",
      "version-content",
      "version-content",
    ]);
    expect(r[2]?.item.description).toBe("6 bytes · verified copy");
    expect(fakeView().message).toBeUndefined();
    expect(fakeView().description).toBe("notes.txt");
    expect(daemon.calls[0]).toEqual({
      method: Method.FileHistory,
      params: { workspace_id: WS, path: "notes.txt", limit: 200 },
    });
  });

  it("says when the file has no versions, or is outside every protected folder", async () => {
    start();
    await view.showFile(open("empty.txt"));
    expect(await rows()).toEqual([]);
    expect(fakeView().message).toBe("No versions of empty.txt yet.");
    await view.showFile("/elsewhere/x.txt");
    expect(await rows()).toEqual([]);
    expect(fakeView().message).toBe("x.txt is not in a protected folder.");
  });

  it("pages with Load older versions", async () => {
    daemon.versions.set(
      "big.txt",
      Array.from({ length: 205 }, (_, i) => version(205 - i)),
    );
    start();
    await view.showFile(open("big.txt"));
    let r = await rows();
    expect(r).toHaveLength(201);
    const more = r[200];
    expect(more?.item.label).toBe("Load older versions");
    expect(more?.item.command?.command).toBe(CMD.loadMore);
    await run(CMD.loadMore);
    r = await rows();
    expect(r).toHaveLength(205);
    expect(r[204]?.item.label).toBe("15:40:01  Created");
  });

  it("shows a load error as a row that retries", async () => {
    daemon.fail = "unknown workspace";
    start();
    await view.showFile(open("a.txt"));
    const r = await rows();
    expect(r.map((x) => x.item.label)).toEqual(["Could not load the File History: unknown workspace"]);
    expect(r[0]?.item.command?.command).toBe(CMD.retry);
    daemon.fail = undefined;
    daemon.versions.set("a.txt", [version(1)]);
    await run(CMD.retry);
    expect((await rows()).map((x) => x.item.label)).toEqual(["15:40:01  Created"]);
  });

  it("opens a version against the current file on click, from rewindspace: on the left", async () => {
    daemon.versions.set("src/auth.py", [version(2), version(1)]);
    daemon.content.set(2, Buffer.from("two\n"));
    start();
    // A file in a folder of the workspace.
    mkdirSync(path.join(dir, "src"));
    const nested = open("src/auth.py");
    await view.showFile(nested);
    const r = await rows();
    const click = r[0]?.item.command;
    expect(click?.command).toBe(CMD.diffCurrent);
    await run(CMD.diffCurrent, ...((click?.arguments ?? []) as unknown[]));
    expect(diffs()).toHaveLength(1);
    const [, left, right, title] = diffs()[0] ?? [];
    expect(str(left)).toBe(`rewindspace://version/${WS}/src/auth.py?version=2`);
    expect(str(right)).toBe(`file://${nested}`);
    expect(title).toBe("auth.py (15:40:02) ↔ current");
    // The left side reads through object.read.
    const provider = mock.providers.get("rewindspace") as vscodeTypes.TextDocumentContentProvider;
    expect(await provider.provideTextDocumentContent(left as vscodeTypes.Uri, {} as vscodeTypes.CancellationToken)).toBe("two\n");
  });

  it("opens the version alone when the file does not exist now", async () => {
    daemon.versions.set("gone.txt", [version(1)]);
    daemon.content.set(1, Buffer.from("old\n"));
    start();
    await view.showFile(path.join(dir, "gone.txt"));
    const [node] = await versionNodes();
    await run(CMD.diffCurrent, node);
    expect(diffs()).toHaveLength(0);
    expect(mock.shown.map(str)).toEqual([`rewindspace://version/${WS}/gone.txt?version=1`]);
  });

  it("diffs with the previous version that has content, skipping a tombstone and a missed marker", async () => {
    daemon.versions.set("a.txt", [
      version(4),
      version(3, { kind: "missed", size: 0, restorable: false, reason: "missed_version" }),
      version(2, { kind: "tombstone", size: 0 }),
      version(1),
    ]);
    for (const id of [1, 4]) daemon.content.set(id, Buffer.from(`v${String(id)}\n`));
    start();
    await view.showFile(open("a.txt"));
    const [node] = await versionNodes();
    await run(CMD.diffPrevious, node);
    const [, left, right, title] = diffs()[0] ?? [];
    expect(str(left)).toBe(`rewindspace://version/${WS}/a.txt?version=1`);
    expect(str(right)).toBe(`rewindspace://version/${WS}/a.txt?version=4`);
    expect(title).toBe("a.txt (15:40:01) ↔ (15:40:04)");
  });

  it("loads older pages to find the previous version", async () => {
    daemon.versions.set("a.txt", [
      version(300),
      ...Array.from({ length: 250 }, (_, i) => version(299 - i, { kind: "tombstone", size: 0 })),
      version(1),
    ]);
    for (const id of [1, 300]) daemon.content.set(id, Buffer.from("x\n"));
    start();
    await view.showFile(open("a.txt"));
    const [node] = await versionNodes();
    await run(CMD.diffPrevious, node);
    expect(str(diffs()[0]?.[1])).toBe(`rewindspace://version/${WS}/a.txt?version=1`);
  });

  it("says so when no earlier version has content", async () => {
    daemon.versions.set("a.txt", [version(1)]);
    daemon.content.set(1, Buffer.from("x\n"));
    start();
    await view.showFile(open("a.txt"));
    await run(CMD.diffPrevious, (await versionNodes())[0]);
    expect(diffs()).toHaveLength(0);
    expect(mock.infos.map((i) => i.message)).toEqual(["No earlier version of a.txt has content."]);
  });

  it("diffs with a version picked in a QuickPick, the older one on the left", async () => {
    daemon.versions.set("a.txt", [version(3), version(2), version(1, { kind: "tombstone", size: 0 })]);
    for (const id of [2, 3]) daemon.content.set(id, Buffer.from("x\n"));
    start();
    await view.showFile(open("a.txt"));
    const nodes = await versionNodes();
    let offered: { label: string }[] = [];
    mock.quickPicks.push((items: { label: string }[]) => {
      offered = items;
      return items[0];
    });
    // From the older version: the picked newer one goes on the right.
    await run(CMD.diffVersion, nodes[1]);
    expect(offered.map((i) => i.label)).toEqual(["15:40:03  Modified"]);
    const [, left, right] = diffs()[0] ?? [];
    expect(str(left)).toBe(`rewindspace://version/${WS}/a.txt?version=2`);
    expect(str(right)).toBe(`rewindspace://version/${WS}/a.txt?version=3`);
  });

  it("offers no diff for a binary file: size, hash and Restore to a copy instead", async () => {
    daemon.versions.set("data.dat", [version(1, { size: 4, object_id: "9f3a1c2b".padEnd(64, "0") })]);
    daemon.content.set(1, Buffer.from([0x89, 0x50, 0x00, 0x47]));
    start();
    await view.showFile(open("data.dat"));
    mock.infoAnswers.push(RESTORE_COPY_BUTTON);
    await run(CMD.diffCurrent, (await versionNodes())[0]);
    expect(diffs()).toHaveLength(0);
    expect(mock.infos).toEqual([
      { message: "data.dat is binary (4 bytes, hash 9f3a1c2b…). No diff available.", buttons: [RESTORE_COPY_BUTTON] },
      { message: NOT_AVAILABLE, buttons: [] },
    ]);
  });

  it("refuses a version too large for the editor without reading it", async () => {
    daemon.versions.set("dump.sql", [version(1, { size: MAX_EDITOR_BYTES + 10 * 1024 * 1024 })]);
    start();
    await view.showFile(open("dump.sql"));
    await run(CMD.diffCurrent, (await versionNodes())[0]);
    expect(diffs()).toHaveLength(0);
    expect(daemon.reads()).toBe(0);
    expect(mock.infos[0]?.message).toBe(
      "dump.sql is too large to open in the editor (60.0 MiB; the limit is 50.0 MiB). No diff available.",
    );
  });

  it("says a secret file is not protected, also when older versions are listed", async () => {
    daemon.notProtected.add(".env");
    daemon.notProtected.add("old/.env");
    daemon.versions.set("old/.env", [version(1)]);
    start();
    await view.showFile(open(".env"));
    expect(await rows()).toEqual([]);
    expect(fakeView().message).toBe(".env is not protected: secret file.");
    mkdirSync(path.join(dir, "old"));
    await view.showFile(open("old/.env"));
    expect(await rows()).toHaveLength(1);
    expect(fakeView().message).toBe(".env is not protected: secret file.");
    // Opted in: the next page has no not_protected.
    daemon.notProtected.clear();
    await view.refresh();
    await rows();
    expect(fakeView().message).toBeUndefined();
  });

  it("hides a secret file until the Reveal diff click, with no modal, then shows its diff for the window session", async () => {
    daemon.versions.set(".env", [version(2), version(1)]);
    daemon.secret.add(".env");
    daemon.content.set(1, Buffer.from("TOKEN=one\n"));
    daemon.content.set(2, Buffer.from("TOKEN=two\n"));
    start();
    await view.showFile(open(".env", "TOKEN=now\n"));
    let r = await rows();
    expect(r[0]?.item.contextValue).toBe("version-secret");
    expect((r[0]?.item.iconPath as { id: string }).id).toBe("lock");
    expect(r[0]?.item.command).toBeUndefined();

    // The document of a version holds no content before Reveal.
    const provider = mock.providers.get("rewindspace") as vscodeTypes.TextDocumentContentProvider & {
      onDidChange: vscodeTypes.Event<vscodeTypes.Uri>;
    };
    const uri = { scheme: "rewindspace", authority: "version", path: `/${WS}/.env`, query: "version=2" } as unknown as vscodeTypes.Uri;
    expect(await provider.provideTextDocumentContent(uri, {} as vscodeTypes.CancellationToken)).toBe(HIDDEN_TEXT);
    expect(daemon.reads()).toBe(0);
    const changed: string[] = [];
    provider.onDidChange((u) => changed.push(u.path));

    // A diff command on a hidden row reveals nothing: it points to Reveal diff.
    await run(CMD.diffPrevious, r[0]?.node);
    expect(mock.infos.map((i) => i.message)).toEqual(["Use Reveal diff to show the content of the secret file .env."]);
    expect(diffs()).toHaveLength(0);
    expect(daemon.reads()).toBe(0);

    // The Reveal diff click is the explicit Reveal (P1-FR-53): the diff opens with no modal,
    // the hidden document is asked again, and the row shows its content.
    await run(CMD.reveal, r[0]?.node);
    expect(mock.warnings).toEqual([]);
    expect(diffs()).toHaveLength(1);
    expect(changed).toEqual([`/${WS}/.env`]);
    expect(await provider.provideTextDocumentContent(uri, {} as vscodeTypes.CancellationToken)).toBe("TOKEN=two\n");
    r = await rows();
    expect(r[0]?.item.contextValue).toBe("version-content");

    // Revealed for the window session.
    await run(CMD.diffPrevious, r[0]?.node);
    expect(diffs()).toHaveLength(2);
    expect(mock.warnings).toEqual([]);
  });

  it("asks file.history whether a version opened from elsewhere is secret", async () => {
    daemon.versions.set("key.pem", [version(1)]);
    daemon.secret.add("key.pem");
    daemon.content.set(1, Buffer.from("-----BEGIN-----\n"));
    start();
    const provider = mock.providers.get("rewindspace") as vscodeTypes.TextDocumentContentProvider;
    const uri = { scheme: "rewindspace", authority: "version", path: `/${WS}/key.pem`, query: "version=1" } as unknown as vscodeTypes.Uri;
    expect(await provider.provideTextDocumentContent(uri, {} as vscodeTypes.CancellationToken)).toBe(HIDDEN_TEXT);
    expect(daemon.calls[0]).toEqual({ method: Method.FileHistory, params: { workspace_id: WS, path: "key.pem", limit: 500 } });
    expect(daemon.reads()).toBe(0);
  });

  it("refuses a crafted URI whose version belongs to another path, so a secret version never shows under a plain path", async () => {
    daemon.versions.set(".env", [version(7)]);
    daemon.secret.add(".env");
    daemon.versions.set("notes.txt", [version(1)]);
    daemon.content.set(7, Buffer.from("TOKEN=secret\n"));
    daemon.content.set(1, Buffer.from("notes\n"));
    start();
    // The view shows notes.txt, so its versions are loaded.
    await view.showFile(open("notes.txt"));
    await rows();
    const provider = mock.providers.get("rewindspace") as vscodeTypes.TextDocumentContentProvider;
    const crafted = { scheme: "rewindspace", authority: "version", path: `/${WS}/notes.txt`, query: "version=7" } as unknown as vscodeTypes.Uri;
    await expect(provider.provideTextDocumentContent(crafted, {} as vscodeTypes.CancellationToken)).rejects.toThrow(
      "Version 7 is not a version of notes.txt.",
    );
    // Not loaded in the view either: asked of the daemon, still refused.
    const other = { scheme: "rewindspace", authority: "version", path: `/${WS}/b.txt`, query: "version=7" } as unknown as vscodeTypes.Uri;
    await expect(provider.provideTextDocumentContent(other, {} as vscodeTypes.CancellationToken)).rejects.toThrow(
      "Version 7 is not a version of b.txt.",
    );
    expect(daemon.reads()).toBe(0);
    // The real path still works.
    const good = { scheme: "rewindspace", authority: "version", path: `/${WS}/notes.txt`, query: "version=1" } as unknown as vscodeTypes.Uri;
    expect(await provider.provideTextDocumentContent(good, {} as vscodeTypes.CancellationToken)).toBe("notes\n");
  });

  it("offers no diff, no restore and no click on a version that cannot be restored, and shows why", async () => {
    daemon.versions.set("a.txt", [
      version(3, { restorable: false, reason: "corrupt" }),
      version(2, { kind: "tombstone", size: 0, restorable: false, reason: "history_expired" }),
      version(1, { restorable: false, reason: "history_expired" }),
    ]);
    start({ withRestore: true });
    await view.showFile(open("a.txt"));
    const r = await rows();
    expect(r.map((x) => x.item.contextValue)).toEqual(["version-unrestorable", "version-unrestorable", "version-unrestorable"]);
    expect(r.map((x) => x.item.command)).toEqual([undefined, undefined, undefined]);
    expect(r[0]?.item.description).toBe("6 bytes · copy failed verification · not copied");
    // Run directly anyway (no menu offers them): nothing reaches the daemon or the restore flow.
    await run(CMD.diffCurrent, r[0]?.node);
    await run(CMD.restore, r[0]?.node);
    await run(CMD.restoreCopy, r[1]?.node);
    expect(diffs()).toHaveLength(0);
    expect(daemon.reads()).toBe(0);
    expect(restore).not.toHaveBeenCalled();
    expect(mock.infos.map((i) => i.message)).toEqual([
      "This version cannot be restored: copy failed verification.",
      "This version cannot be restored: copy failed verification.",
      "This version cannot be restored: older than the retention.",
    ]);
  });

  it("shows the history of an editor open at startup once its folder is registered", async () => {
    daemon.versions.set("a.txt", [version(1)]);
    let registered = false;
    const file = open("a.txt");
    mock.activeEditor = { document: { uri: { scheme: "file", fsPath: file } } };
    start({ registered: () => registered });
    expect(await rows()).toEqual([]);
    expect(fakeView().message).toBe("a.txt is not in a protected folder.");
    registered = true;
    view.workspacesChanged();
    expect((await rows()).map((x) => x.item.label)).toEqual(["15:40:01  Created"]);
    expect(fakeView().message).toBeUndefined();
  });

  it("asks again every 5 s while visible, and stops once hidden", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    try {
      daemon.versions.set("a.txt", [version(1)]);
      start();
      await view.showFile(open("a.txt"));
      await rows();
      const asked = () => daemon.calls.filter((c) => c.method === Method.FileHistory).length;
      // Visible: it asks at once, and again every POLL_MS.
      fakeView().fireVisible(true);
      await vi.advanceTimersByTimeAsync(0);
      expect(asked()).toBe(2);
      daemon.versions.set("a.txt", [version(2), version(1)]);
      await vi.advanceTimersByTimeAsync(POLL_MS - 1);
      expect(asked()).toBe(2);
      await vi.advanceTimersByTimeAsync(1);
      expect(asked()).toBe(3);
      expect((await rows()).map((x) => x.item.label)).toEqual(["15:40:02  Modified", "15:40:01  Created"]);
      fakeView().fireVisible(false);
      const before = asked();
      await vi.advanceTimersByTimeAsync(3 * POLL_MS);
      expect(asked()).toBe(before);
    } finally {
      vi.useRealTimers();
    }
  });

  it("knows a root file whose name starts with .. is in the folder", async () => {
    daemon.versions.set("..foo", [version(1)]);
    start();
    await view.showFile(open("..foo"));
    expect((await rows()).map((x) => x.item.label)).toEqual(["15:40:01  Created"]);
  });

  it("reports a failed restore as a restore error", async () => {
    daemon.versions.set("a.txt", [version(1)]);
    start({ withRestore: true });
    restore?.mockImplementation(() => Promise.reject(new Error("disk full")));
    await view.showFile(open("a.txt"));
    await run(CMD.restore, (await versionNodes())[0]);
    expect(mock.errors.splice(0)).toEqual(["Rewindspace could not restore the version: disk full"]);
  });

  it("compares a symlink version's target with the link's target now, not with the file it points to", async () => {
    daemon.versions.set("link", [version(2, { kind: "symlink", size: 8 }), version(1, { kind: "symlink", size: 8 })]);
    daemon.content.set(2, Buffer.from("target-a"));
    daemon.content.set(1, Buffer.from("target-b"));
    start();
    open("target-b", "content of b\n");
    symlinkSync("target-b", path.join(dir, "link"));
    await view.showFile(path.join(dir, "link"));
    const [newer, older] = await versionNodes();
    await run(CMD.diffCurrent, newer);
    await run(CMD.diffCurrent, older);
    expect(diffs()).toHaveLength(0);
    expect(mock.infos.map((i) => i.message)).toEqual([
      "link linked to target-a in this version and links to target-b now.",
      "link still links to target-b, as in this version.",
    ]);
  });

  it("says restore is not available yet until the restore flow takes it", async () => {
    daemon.versions.set("a.txt", [version(1)]);
    start();
    await view.showFile(open("a.txt"));
    const [node] = await versionNodes();
    await run(CMD.restore, node);
    await run(CMD.restoreCopy, node);
    expect(mock.infos.map((i) => i.message)).toEqual([NOT_AVAILABLE, NOT_AVAILABLE]);
  });

  it("hands Restore This Version and Restore to a copy to the restore flow", async () => {
    daemon.versions.set("a.txt", [version(1)]);
    start({ withRestore: true });
    await view.showFile(open("a.txt"));
    const [node] = await versionNodes();
    await run(CMD.restore, node);
    await run(CMD.restoreCopy, node);
    expect(restore?.mock.calls).toEqual([
      [{ ws: WS, path: "a.txt", version: version(1) }, false],
      [{ ws: WS, path: "a.txt", version: version(1) }, true],
    ]);
  });

  it("Show File History shows the file given and focuses the view", async () => {
    daemon.versions.set("a.txt", [version(1)]);
    start();
    const file = open("a.txt");
    await run(CMD.show, { scheme: "file", fsPath: file });
    expect(mock.executed).toContainEqual([`${FILE_HISTORY_VIEW}.focus`]);
    expect((await rows()).map((x) => x.item.label)).toEqual(["15:40:01  Created"]);
  });
});
