// What the File History view shows and reads (T1.7.3, P1-FR-44, P1-FR-50,
// P1-FR-52, P1-FR-53): the version rows of DESIGN.md "File History view",
// the pager over file.history, the `rewindspace:` version URIs, the content
// read through object.read, binary detection and the Reveal gate of secret
// files. Free of `vscode`; fileHistoryView.ts puts it in the workbench.

import {
  type FileHistoryParams,
  type FileHistoryResult,
  type FileVersion,
  Method,
  type ObjectReadParams,
  type ObjectReadResult,
  type TimelineListParams,
  type TimelineListResult,
} from "./protocol";
import { formatBytes } from "./purge";
import { LEVEL_WORDS, type Level, type Request, formatTime, fullTime, kindWords, reasonText } from "./timeline";

/** Versions per file.history page, as the Timeline pages its actions. */
export const HISTORY_PAGE_SIZE = 200;

/**
 * The largest version the extension loads into an editor (provisional
 * decision of 2026-12-27): VS Code itself treats files from 50 MiB up as
 * large and turns features off. A larger version is refused with a message
 * that offers Restore to a copy instead.
 */
export const MAX_EDITOR_BYTES = 50 * 1024 * 1024;

/** The head read to tell a binary file, as Git does: a NUL byte in the first 8 KiB. */
export const SNIFF_BYTES = 8192;

/** object.read of a temp file of up to MAX_EDITOR_BYTES takes longer than the default timeout. */
export const READ_TIMEOUT_MS = 60_000;

/** The authority of version URIs; the Timeline's file rows use `timeline`. */
export const VERSION_AUTHORITY = "version";
export const SCHEME = "rewindspace";

/** A version of a path of a workspace. */
export interface VersionRef {
  ws: string;
  path: string;
  versionId: number;
}

/** The parts of a vscode.Uri, so this file stays free of `vscode`. */
export interface UriParts {
  scheme: string;
  authority: string;
  path: string;
  query: string;
}

/**
 * The URI of a version: `rewindspace://version/<workspace id>/<path>?version=<id>`.
 * The path ends with the file name, so the editor picks the file's language.
 */
export function versionUri(ref: VersionRef): UriParts {
  return {
    scheme: SCHEME,
    authority: VERSION_AUTHORITY,
    path: `/${ref.ws}/${ref.path}`,
    query: `version=${String(ref.versionId)}`,
  };
}

/** The version a URI names; undefined for any other URI. */
export function parseVersionUri(u: UriParts): VersionRef | undefined {
  if (u.scheme !== SCHEME || u.authority !== VERSION_AUTHORITY) return undefined;
  const m = /^\/([0-9a-f]{32})\/(.+)$/.exec(u.path);
  const id = new URLSearchParams(u.query).get("version");
  if (m === null || id === null || !/^[1-9][0-9]*$/.test(id)) return undefined;
  const [, ws, path] = m;
  if (ws === undefined || path === undefined) return undefined;
  return { ws, path, versionId: Number(id) };
}

/** L3 (`verified copy`) for a version a restore can put back, L0 (`not copied`) otherwise (spec section 2). */
export function versionLevel(v: FileVersion): Level {
  return v.restorable ? 3 : 0;
}

const two = (n: number) => String(n).padStart(2, "0");

/** DESIGN times with seconds, since versions of one file are often seconds apart: `15:42:07`, `Mon 15:42:07`. */
export function versionTime(ms: number, now: number): string {
  return `${formatTime(ms, now)}:${two(new Date(ms).getSeconds())}`;
}

const clock = (ms: number) => {
  const d = new Date(ms);
  return `${two(d.getHours())}:${two(d.getMinutes())}:${two(d.getSeconds())}`;
};

const basename = (p: string) => p.slice(p.lastIndexOf("/") + 1);

/** The action a version is in, as timeline.list gives it. */
export interface ActionLabel {
  kind: string;
  label: string;
}

/** The version just older than a row: none (the oldest of all), or not loaded yet. */
export type Older = FileVersion | "none" | "unknown";

/** version-unrestorable is matched by no menu: no diff and no restore (EXPERIENCE "Corrupt object"). */
export type VersionContext =
  | "version-content"
  | "version-secret"
  | "version-tombstone"
  | "version-missed"
  | "version-unrestorable";

export interface VersionRow {
  label: string;
  description: string;
  /** Lines; the first is one sentence. */
  tooltip: string[];
  accessibility: string;
  icon: string;
  /** The contextValue of the tree item, which the menus match. */
  context: VersionContext;
}

export interface RowOptions {
  now: number;
  /** The path is a secret file (file.history `secret`). */
  secret: boolean;
  /** The user revealed it in this window session. */
  revealed: boolean;
  action?: ActionLabel | undefined;
}

/** `Terminal npm test`; the kind alone when the action has no label. */
function actionText(a: ActionLabel | undefined): string {
  if (a === undefined) return "";
  const kind = kindWords(a.kind).short;
  return a.label === "" ? kind : `${kind} ${a.label}`;
}

/**
 * A row of the File History view, as DESIGN.md "File History view":
 * `{time}  {Modified | Created | Deleted | Not captured}` with the size, the
 * action and the level in words. A content version is Created when nothing
 * older exists or the older one is a tombstone; while older versions are not
 * loaded it reads Modified.
 */
export function versionRow(v: FileVersion, older: Older, o: RowOptions): VersionRow {
  const time = versionTime(v.captured_at_ms, o.now);
  const level = versionLevel(v);
  const words = LEVEL_WORDS[level];
  const action = actionText(o.action);
  const why = v.restorable || v.kind === "missed" ? "" : reasonText(v.reason ?? "");
  const tooltip: string[] = [];
  let what: string;
  let icon: string;
  let context: VersionContext;
  let size = "";

  if (v.kind === "missed") {
    what = `Not captured: newer change at ${clock(v.captured_at_ms)}`;
    icon = "eye-closed";
    context = "version-missed";
    tooltip.push(`A newer change at ${clock(v.captured_at_ms)} was not captured.`);
  } else if (v.kind === "tombstone") {
    what = "Deleted";
    icon = v.restorable ? "trash" : "circle-slash";
    context = v.restorable ? "version-tombstone" : "version-unrestorable";
    tooltip.push(`Deleted at ${fullTime(v.captured_at_ms)}.`);
    if (v.restorable) tooltip.push("Restoring this version deletes the file.");
  } else {
    const created = older === "none" || (typeof older === "object" && older.kind === "tombstone");
    what = created ? "Created" : "Modified";
    size = v.kind === "symlink" ? `symlink, ${formatBytes(v.size)}` : formatBytes(v.size);
    const hidden = o.secret && !o.revealed;
    icon = !v.restorable ? "circle-slash" : hidden ? "lock" : "pass";
    context = !v.restorable ? "version-unrestorable" : hidden ? "version-secret" : "version-content";
    tooltip.push(`${what} at ${fullTime(v.captured_at_ms)}.`);
    tooltip.push(`Size ${size}.`);
    if (v.object_id !== undefined) tooltip.push(`Hash ${v.object_id}.`);
    if (hidden) tooltip.push("Secret file: its content shows after Reveal diff.");
  }
  if (action !== "") tooltip.push(`Action: ${action}.`);
  if (why !== "") tooltip.push(`Not restorable: ${why}.`);
  tooltip.push(`Level L${String(level)}: ${words}.`);

  const description = [size, action, why, words].filter((s) => s !== "").join(" · ");
  const spoken = [time, what.toLowerCase(), size, action, why, words];
  if (o.secret && !o.revealed && context === "version-secret") spoken.push("secret file, hidden until revealed");
  return {
    label: `${time}  ${what}`,
    description,
    tooltip,
    accessibility: spoken.filter((s) => s !== "").join(", "),
    icon,
    context,
  };
}

/** A path as a SQLite GLOB that matches only itself, for the path filter of timeline.list. */
export function globEscape(path: string): string {
  return path.replace(/[*?[]/g, (c) => `[${c}]`);
}

/** Newest first: seq, then version id. */
const newestFirst = (x: FileVersion, y: FileVersion) => y.seq - x.seq || y.version_id - x.version_id;

/**
 * The loaded versions of one path, newest first, as TimelinePager holds the
 * actions of a workspace: one page of HISTORY_PAGE_SIZE at a time, a page
 * asked again replaces what was loaded in its seq range [next_before_seq,
 * before_seq), and when the newest page no longer reaches the newest version
 * loaded, paging starts again from it. Each page also asks timeline.list for
 * the actions of its versions, for their labels; that call failing only
 * leaves the labels out. Requests run one at a time.
 */
export class FileHistoryPager {
  error: string | undefined;
  /** file.history says the path is a secret file. */
  secret = false;
  /** file.history `not_protected` of the last page. */
  notProtected: FileHistoryResult["not_protected"];
  private list: FileVersion[] = [];
  private next: number | undefined;
  private isLoaded = false;
  private readonly labels = new Map<number, ActionLabel>();
  private queue: Promise<unknown> = Promise.resolve();

  constructor(
    private readonly request: Request,
    readonly ws: string,
    readonly path: string,
  ) {}

  get loaded(): boolean {
    return this.isLoaded;
  }

  get versions(): readonly FileVersion[] {
    return this.list;
  }

  get hasMore(): boolean {
    return this.next !== undefined;
  }

  action(id: number | undefined): ActionLabel | undefined {
    return id === undefined ? undefined : this.labels.get(id);
  }

  /** The version older than the one at index i of versions. */
  older(i: number): Older {
    const v = this.list[i + 1];
    if (v !== undefined) return v;
    return this.hasMore ? "unknown" : "none";
  }

  refresh(): Promise<void> {
    return this.run(async () => {
      const page = await this.fetch(undefined);
      const low = page.next_before_seq;
      const newest = this.list[0]?.seq;
      if (low !== undefined && (newest === undefined || low > newest)) {
        this.list = [...page.versions];
        this.next = low;
      } else {
        this.merge(page, undefined);
        if (low === undefined) this.next = undefined;
      }
      this.isLoaded = true;
    });
  }

  loadMore(): Promise<void> {
    return this.run(async () => {
      const before = this.next;
      if (before === undefined) return;
      const page = await this.fetch(before);
      this.merge(page, before);
      this.next = page.next_before_seq;
    });
  }

  private run(task: () => Promise<void>): Promise<void> {
    const next = this.queue.then(task, task);
    this.queue = next.catch(() => undefined);
    return next;
  }

  private async fetch(before: number | undefined): Promise<FileHistoryResult> {
    const params: FileHistoryParams = { workspace_id: this.ws, path: this.path, limit: HISTORY_PAGE_SIZE };
    if (before !== undefined) params.before_seq = before;
    let page: FileHistoryResult;
    try {
      page = await this.request<FileHistoryResult>(Method.FileHistory, params);
      this.error = undefined;
    } catch (err) {
      this.error = err instanceof Error ? err.message : String(err);
      throw err;
    }
    this.secret = page.secret;
    this.notProtected = page.not_protected;
    await this.fetchLabels(page.versions);
    return page;
  }

  /** One timeline.list for the actions of the page's versions whose label is not known yet. */
  private async fetchLabels(versions: readonly FileVersion[]): Promise<void> {
    const wanted = versions.filter((v) => v.action_id !== undefined && !this.labels.has(v.action_id));
    if (wanted.length === 0) return;
    const params: TimelineListParams = {
      workspace_id: this.ws,
      before_seq: Math.max(...wanted.map((v) => v.seq)) + 1,
      limit: 500,
      filter: { path: globEscape(this.path) },
    };
    try {
      const res = await this.request<TimelineListResult>(Method.TimelineList, params);
      for (const a of res.actions) this.labels.set(a.action_id, { kind: a.kind, label: a.label });
    } catch {
      // The rows show no action label; the versions are still right.
    }
  }

  private merge(page: FileHistoryResult, before: number | undefined): void {
    const low = page.next_before_seq ?? -Infinity;
    const high = before ?? Infinity;
    const kept = this.list.filter((v) => v.seq < low || v.seq >= high);
    this.list = [...kept, ...page.versions].sort(newestFirst);
  }
}

/** Extensions of files that are binary whatever their first bytes (images, archives, media, documents, builds). */
export const BINARY_EXTENSIONS: ReadonlySet<string> = new Set([
  "png", "jpg", "jpeg", "gif", "bmp", "ico", "webp", "tif", "tiff", "psd",
  "zip", "gz", "tgz", "bz2", "xz", "zst", "7z", "rar", "tar", "jar", "whl",
  "pdf", "doc", "docx", "xls", "xlsx", "ppt", "pptx", "odt",
  "mp3", "mp4", "wav", "ogg", "flac", "mov", "avi", "mkv", "webm",
  "exe", "dll", "so", "dylib", "o", "a", "class", "pyc", "wasm", "bin",
  "ttf", "otf", "woff", "woff2", "sqlite", "db",
]);

/** A file is binary when its extension is on BINARY_EXTENSIONS or its head holds a NUL byte (P1-FR-52). */
export function isBinary(path: string, head: Uint8Array): boolean {
  const name = basename(path);
  const dot = name.lastIndexOf(".");
  if (dot > 0 && BINARY_EXTENSIONS.has(name.slice(dot + 1).toLowerCase())) return true;
  return head.subarray(0, SNIFF_BYTES).includes(0);
}

/** How the extension reads and deletes the temp files of object.read. */
export interface TempFiles {
  read(path: string): Promise<Uint8Array>;
  remove(path: string): Promise<void>;
}

export class TooLargeError extends Error {
  constructor(
    readonly size: number,
    readonly limit: number,
  ) {
    super(
      `This version is too large to open in the editor (${formatBytes(size)}; the limit is ${formatBytes(limit)}).`,
    );
  }
}

export interface Range {
  data: Buffer;
  /** Length of the whole content. */
  size: number;
  eof: boolean;
}

/**
 * One object.read: inline (base64) or through its temp file, which is read
 * and then deleted, also when the read fails.
 */
export async function readRange(
  request: Request,
  ref: Pick<VersionRef, "ws" | "versionId">,
  offset: number,
  length: number,
  files: TempFiles,
): Promise<Range> {
  const params: ObjectReadParams = { workspace_id: ref.ws, version_id: ref.versionId, offset, length };
  const r = await request<ObjectReadResult>(Method.ObjectRead, params, READ_TIMEOUT_MS);
  let data: Buffer;
  if (r.temp_path !== undefined) {
    try {
      data = Buffer.from(await files.read(r.temp_path));
    } finally {
      await files.remove(r.temp_path).catch(() => undefined);
    }
  } else {
    data = Buffer.from(r.data_b64 ?? "", "base64");
  }
  return { data, size: r.size, eof: r.eof };
}

/** The first SNIFF_BYTES of a version, with its size. */
export function readHead(request: Request, ref: Pick<VersionRef, "ws" | "versionId">, files: TempFiles): Promise<Range> {
  return readRange(request, ref, 0, SNIFF_BYTES, files);
}

/**
 * The whole content of a version, for the editor. A version over limit is
 * refused with TooLargeError after the head read, so a large version is
 * never loaded. The rest after the head comes in one read: inline when it is
 * at most OBJECT_READ_INLINE_MAX (512 KiB, whose base64 fits the client's
 * 1 MiB response line), else in a temp file.
 */
export async function readVersion(
  request: Request,
  ref: Pick<VersionRef, "ws" | "versionId">,
  files: TempFiles,
  limit = MAX_EDITOR_BYTES,
): Promise<Buffer> {
  const head = await readHead(request, ref, files);
  if (head.eof) return head.data;
  if (head.size > limit) throw new TooLargeError(head.size, limit);
  const parts = [head.data];
  let offset = head.data.length;
  for (;;) {
    const r = await readRange(request, ref, offset, Math.max(head.size - offset, 1), files);
    parts.push(r.data);
    offset += r.data.length;
    if (r.eof || r.data.length === 0) break;
    if (offset > limit) throw new TooLargeError(offset, limit);
  }
  return Buffer.concat(parts);
}

/**
 * The secret files revealed in this window session (P1-FR-53): their content
 * and diffs stay hidden until the user clicks Reveal diff, and stay shown
 * until the window closes.
 */
export class RevealGate {
  private readonly shown = new Set<string>();

  isRevealed(ws: string, path: string): boolean {
    return this.shown.has(`${ws}/${path}`);
  }

  /** The Reveal diff click: the explicit Reveal of P1-FR-53, with no other question. */
  reveal(ws: string, path: string): void {
    this.shown.add(`${ws}/${path}`);
  }
}

/** The text a secret version's document holds until Reveal. */
export const HIDDEN_TEXT = "This is a secret file. Its content shows after Reveal diff in the File History view.\n";

export const RESTORE_COPY_BUTTON = "Restore to a copy...";
export const NOT_AVAILABLE = "Restoring from File History is not available yet.";

/** What a diff command on a hidden secret row says: only Reveal diff shows the content. */
export function revealHint(file: string): string {
  return `Use Reveal diff to show the content of the secret file ${basename(file)}.`;
}

/** What a command on a version that cannot be restored says, with the reason in words. */
export function cannotRestore(reason: string | undefined): string {
  return `This version cannot be restored: ${reasonText(reason ?? "")}.`;
}

/** EXPERIENCE "Binary file": `{file} is binary (2.1 MiB, hash 9f3a…). No diff available.` */
export function binaryMessage(file: string, size: number, objectId?: string): string {
  const hash = objectId === undefined ? "" : `, hash ${objectId.slice(0, 8)}…`;
  return `${basename(file)} is binary (${formatBytes(size)}${hash}). No diff available.`;
}

export function tooLargeMessage(file: string, size: number): string {
  return `${basename(file)} is too large to open in the editor (${formatBytes(size)}; the limit is ${formatBytes(MAX_EDITOR_BYTES)}). No diff available.`;
}

/** EXPERIENCE diff title: `auth.py (15:40:12) ↔ current`; the older side first. */
export function diffTitle(file: string, left: number, right: number | "current", now: number): string {
  const r = right === "current" ? "current" : `(${versionTime(right, now)})`;
  return `${basename(file)} (${versionTime(left, now)}) ↔ ${r}`;
}

/** The File History view message with no file, or a file with no versions. */
export const NO_FILE = "Open a file to see its versions.";
export function noVersions(file: string): string {
  return `No versions of ${basename(file)} yet.`;
}
export function notProtected(file: string): string {
  return `${basename(file)} is not in a protected folder.`;
}

/** EXPERIENCE "File not protected", for a secret file that is not opted in. */
export function secretNotProtected(file: string): string {
  return `${basename(file)} is not protected: secret file.`;
}
