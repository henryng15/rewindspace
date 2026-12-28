// Unit tests of what the File History view shows and reads (T1.7.3): the
// rows of each version kind with their level words, the pager, the version
// URIs, the content read through object.read (inline, temp file read and
// deleted, too large), binary detection and the Reveal gate.
import { describe, expect, it, vi } from "vitest";

import {
  BINARY_EXTENSIONS,
  FileHistoryPager,
  HISTORY_PAGE_SIZE,
  MAX_EDITOR_BYTES,
  RevealGate,
  SNIFF_BYTES,
  type TempFiles,
  TooLargeError,
  binaryMessage,
  diffTitle,
  globEscape,
  isBinary,
  parseVersionUri,
  readVersion,
  tooLargeMessage,
  versionLevel,
  versionRow,
  versionTime,
  versionUri,
  secretNotProtected,
} from "./fileHistory";
import {
  OBJECT_READ_INLINE_MAX,
  type FileHistoryParams,
  type FileHistoryResult,
  type FileVersion,
  Method,
  type ObjectReadParams,
  type ObjectReadResult,
  type TimelineAction,
  type TimelineListParams,
  type TimelineListResult,
} from "./protocol";
import { type Request } from "./timeline";

// Local times, so the tests do not depend on the machine's time zone.
const now = new Date(2026, 11, 27, 18, 0, 0).getTime();
const at = (d: number, h: number, m: number, s = 0) => new Date(2026, 11, d, h, m, s).getTime();
const WS = "0123456789abcdef0123456789abcdef";
const HASH = "9f3a1c2b".padEnd(64, "0");

/** A version with the defaults below; a field given as undefined is left out. */
function version(over: { [K in keyof FileVersion]?: FileVersion[K] | undefined }): FileVersion {
  const v = {
    version_id: 1,
    seq: 10,
    kind: "content",
    size: 1234,
    mode: 0o100644,
    mtime_ms: at(27, 15, 40, 12),
    captured_at_ms: at(27, 15, 40, 12),
    object_id: HASH,
    restorable: true,
    ...over,
  };
  return Object.fromEntries(Object.entries(v).filter(([, x]) => x !== undefined)) as unknown as FileVersion;
}

const opts = { now, secret: false, revealed: false };

describe("versionRow", () => {
  it("reads a modified content version with its time, size, action and verified copy (L3)", () => {
    const v = version({ action_id: 4 });
    const row = versionRow(v, version({ version_id: 0, seq: 5 }), {
      ...opts,
      action: { kind: "terminal_command", label: "npm test" },
    });
    expect(row.label).toBe("15:40:12  Modified");
    expect(row.description).toBe("1.2 KiB · Terminal npm test · verified copy");
    expect(row.icon).toBe("pass");
    expect(row.context).toBe("version-content");
    expect(row.tooltip[0]).toBe("Modified at Sun 27 Dec 2026 15:40:12.");
    expect(row.tooltip).toContain(`Hash ${HASH}.`);
    expect(row.tooltip).toContain("Level L3: verified copy.");
    expect(row.accessibility).toBe("15:40:12, modified, 1.2 KiB, Terminal npm test, verified copy");
  });

  it("reads Created for the oldest version and for one after a tombstone, Modified while older ones are not loaded", () => {
    expect(versionRow(version({}), "none", opts).label).toBe("15:40:12  Created");
    expect(versionRow(version({}), version({ kind: "tombstone", size: 0 }), opts).label).toBe("15:40:12  Created");
    expect(versionRow(version({}), "unknown", opts).label).toBe("15:40:12  Modified");
    expect(versionRow(version({}), version({ kind: "missed", size: 0 }), opts).label).toBe("15:40:12  Modified");
  });

  it("reads a tombstone as Deleted with trash and its level", () => {
    const row = versionRow(version({ kind: "tombstone", size: 0, object_id: undefined }), "unknown", opts);
    expect(row.label).toBe("15:40:12  Deleted");
    expect(row.description).toBe("verified copy");
    expect(row.icon).toBe("trash");
    expect(row.context).toBe("version-tombstone");
    expect(row.tooltip).toContain("Restoring this version deletes the file.");
  });

  it("reads a missed marker as Not captured with the time of the newer change, not copied (L0)", () => {
    const row = versionRow(
      version({ kind: "missed", size: 0, object_id: undefined, restorable: false, reason: "missed_version", captured_at_ms: at(27, 15, 41, 55) }),
      "unknown",
      opts,
    );
    expect(row.label).toBe("15:41:55  Not captured: newer change at 15:41:55");
    expect(row.description).toBe("not copied");
    expect(row.icon).toBe("eye-closed");
    expect(row.context).toBe("version-missed");
    expect(row.tooltip[0]).toBe("A newer change at 15:41:55 was not captured.");
    expect(row.tooltip).toContain("Level L0: not copied.");
  });

  it("reads a version that is not restorable with its reason, circle-slash and not copied", () => {
    const expired = versionRow(version({ restorable: false, reason: "history_expired" }), "unknown", opts);
    expect(expired.description).toBe("1.2 KiB · older than the retention · not copied");
    expect(expired.icon).toBe("circle-slash");
    expect(expired.tooltip).toContain("Not restorable: older than the retention.");
    // No diff and no restore offer matches it (EXPERIENCE "Corrupt object": excluded from restore offers).
    expect(expired.context).toBe("version-unrestorable");
    const corrupt = versionRow(version({ restorable: false, reason: "corrupt" }), "unknown", opts);
    expect(corrupt.description).toBe("1.2 KiB · copy failed verification · not copied");
    expect(corrupt.context).toBe("version-unrestorable");
    // Also for a secret file, and for a tombstone past the retention.
    expect(versionRow(version({ restorable: false, reason: "corrupt" }), "unknown", { ...opts, secret: true }).context).toBe(
      "version-unrestorable",
    );
    const tomb = versionRow(
      version({ kind: "tombstone", size: 0, object_id: undefined, restorable: false, reason: "history_expired" }),
      "unknown",
      opts,
    );
    expect(tomb.context).toBe("version-unrestorable");
    expect(tomb.icon).toBe("circle-slash");
    expect(tomb.description).toBe("older than the retention · not copied");
    expect(versionLevel(version({ restorable: false }))).toBe(0);
    expect(versionLevel(version({}))).toBe(3);
  });

  it("reads a symlink with its target size", () => {
    expect(versionRow(version({ kind: "symlink", size: 9 }), "unknown", opts).description).toBe(
      "symlink, 9 bytes · verified copy",
    );
  });

  it("shows a secret version with lock until it is revealed", () => {
    const hidden = versionRow(version({}), "unknown", { ...opts, secret: true });
    expect(hidden.icon).toBe("lock");
    expect(hidden.context).toBe("version-secret");
    expect(hidden.tooltip).toContain("Secret file: its content shows after Reveal diff.");
    expect(hidden.accessibility).toContain("secret file, hidden until revealed");
    const shown = versionRow(version({}), "unknown", { ...opts, secret: true, revealed: true });
    expect(shown.icon).toBe("pass");
    expect(shown.context).toBe("version-content");
  });

  it("gives older times their day", () => {
    expect(versionTime(at(25, 9, 5, 3), now)).toBe("Fri 09:05:03");
    expect(versionTime(at(27, 9, 5, 3), now)).toBe("09:05:03");
  });
});

describe("version URIs", () => {
  it("names the workspace, the path and the version, and parses back", () => {
    const u = versionUri({ ws: WS, path: "src/auth.py", versionId: 42 });
    expect(u).toEqual({ scheme: "rewindspace", authority: "version", path: `/${WS}/src/auth.py`, query: "version=42" });
    expect(parseVersionUri(u)).toEqual({ ws: WS, path: "src/auth.py", versionId: 42 });
  });

  it("refuses other URIs", () => {
    expect(parseVersionUri({ scheme: "file", authority: "", path: `/${WS}/a`, query: "version=1" })).toBeUndefined();
    expect(parseVersionUri({ scheme: "rewindspace", authority: "timeline", path: `/${WS}/a`, query: "version=1" })).toBeUndefined();
    expect(parseVersionUri({ scheme: "rewindspace", authority: "version", path: "/nothex/a", query: "version=1" })).toBeUndefined();
    expect(parseVersionUri({ scheme: "rewindspace", authority: "version", path: `/${WS}/a`, query: "version=x" })).toBeUndefined();
    expect(parseVersionUri({ scheme: "rewindspace", authority: "version", path: `/${WS}/`, query: "version=1" })).toBeUndefined();
  });
});

describe("FileHistoryPager", () => {
  /** A daemon of n versions of one path, seqs 10, 20, ...; versions in action 7 every third. */
  function daemon(n: number, extra: { secret?: boolean; timelineFails?: boolean; notProtected?: boolean } = {}) {
    const all = Array.from({ length: n }, (_, i) =>
      version({ version_id: i + 1, seq: (i + 1) * 10, ...(i % 3 === 0 ? { action_id: 7 } : {}) }),
    ).reverse();
    const calls: { method: string; params: unknown }[] = [];
    const request = ((method: string, params: unknown) => {
      calls.push({ method, params });
      if (method === Method.TimelineList) {
        if (extra.timelineFails === true) return Promise.reject(new Error("boom"));
        const a = { action_id: 7, kind: "editor_session", label: "" } as TimelineAction;
        return Promise.resolve({ actions: [a] } satisfies TimelineListResult);
      }
      const p = params as FileHistoryParams;
      const page = all.filter((v) => p.before_seq === undefined || v.seq < p.before_seq).slice(0, p.limit);
      const last = page[page.length - 1];
      const more = last !== undefined && all.some((v) => v.seq < last.seq);
      const res: FileHistoryResult = { secret: extra.secret ?? false, versions: page };
      if (more) res.next_before_seq = last.seq;
      if (extra.notProtected === true) res.not_protected = "secret_file";
      return Promise.resolve(res);
    }) as Request;
    return { all, calls, request };
  }

  it("loads pages of HISTORY_PAGE_SIZE newest first and the next with Load older versions", async () => {
    const d = daemon(HISTORY_PAGE_SIZE + 5);
    const p = new FileHistoryPager(d.request, WS, "src/a.txt");
    await p.refresh();
    expect(p.loaded).toBe(true);
    expect(p.versions).toHaveLength(HISTORY_PAGE_SIZE);
    expect(p.versions[0]?.seq).toBe((HISTORY_PAGE_SIZE + 5) * 10);
    expect(p.hasMore).toBe(true);
    expect(p.older(HISTORY_PAGE_SIZE - 1)).toBe("unknown");
    const first = d.calls[0]?.params as FileHistoryParams;
    expect(first).toEqual({ workspace_id: WS, path: "src/a.txt", limit: HISTORY_PAGE_SIZE });

    await p.loadMore();
    expect(p.versions).toHaveLength(HISTORY_PAGE_SIZE + 5);
    expect(p.hasMore).toBe(false);
    expect(p.older(HISTORY_PAGE_SIZE + 4)).toBe("none");
    expect(p.versions.map((v) => v.seq)).toEqual(d.all.map((v) => v.seq));
    const more = d.calls.filter((c) => c.method === Method.FileHistory)[1]?.params as FileHistoryParams;
    expect(more.before_seq).toBe(d.all[HISTORY_PAGE_SIZE - 1]?.seq);
  });

  it("merges a refresh with new versions and keeps the older pages", async () => {
    const d = daemon(HISTORY_PAGE_SIZE + 5);
    const p = new FileHistoryPager(d.request, WS, "a");
    await p.refresh();
    await p.loadMore();
    d.all.unshift(version({ version_id: 999, seq: 99_999 }));
    await p.refresh();
    expect(p.versions[0]?.version_id).toBe(999);
    expect(p.versions).toHaveLength(HISTORY_PAGE_SIZE + 6);
  });

  it("asks timeline.list once per page for the labels of the actions, with the path as an exact glob", async () => {
    const d = daemon(4);
    const p = new FileHistoryPager(d.request, WS, "src/[x]*.txt");
    await p.refresh();
    const tl = d.calls.filter((c) => c.method === Method.TimelineList);
    expect(tl).toHaveLength(1);
    expect(tl[0]?.params as TimelineListParams).toEqual({
      workspace_id: WS,
      before_seq: 41,
      limit: 500,
      filter: { path: "src/[[]x][*].txt" },
    });
    expect(p.action(7)).toEqual({ kind: "editor_session", label: "" });
    expect(p.action(undefined)).toBeUndefined();
    // Known labels are not asked again.
    await p.refresh();
    expect(d.calls.filter((c) => c.method === Method.TimelineList)).toHaveLength(1);
  });

  it("records not_protected and words it as EXPERIENCE File not protected", async () => {
    const d = daemon(2, { secret: true, notProtected: true });
    const p = new FileHistoryPager(d.request, WS, "conf/.env");
    await p.refresh();
    expect(p.notProtected).toBe("secret_file");
    expect(secretNotProtected(p.path)).toBe(".env is not protected: secret file.");
  });

  it("keeps the versions when timeline.list fails, and records the secret flag", async () => {
    const d = daemon(2, { secret: true, timelineFails: true });
    const p = new FileHistoryPager(d.request, WS, ".env");
    await p.refresh();
    expect(p.versions).toHaveLength(2);
    expect(p.action(7)).toBeUndefined();
    expect(p.secret).toBe(true);
  });

  it("keeps the error of a failed load", async () => {
    const p = new FileHistoryPager(() => Promise.reject(new Error("unknown workspace")), WS, "a");
    await expect(p.refresh()).rejects.toThrow("unknown workspace");
    expect(p.loaded).toBe(false);
    expect(p.error).toBe("unknown workspace");
  });

  it("escapes only the glob characters", () => {
    expect(globEscape("a/b.txt")).toBe("a/b.txt");
    expect(globEscape("a?*[].txt")).toBe("a[?][*][[]].txt");
  });
});

describe("readVersion", () => {
  /** A daemon serving one content, inline up to OBJECT_READ_INLINE_MAX and in temp files above, as object.read does. */
  function store(content: Buffer) {
    const reads: ObjectReadParams[] = [];
    const temps = new Map<string, Buffer>();
    let n = 0;
    const request = ((method: string, params: unknown) => {
      expect(method).toBe(Method.ObjectRead);
      const p = params as ObjectReadParams;
      reads.push(p);
      const data = content.subarray(p.offset, p.offset + p.length);
      const res: ObjectReadResult = { eof: p.offset + p.length >= content.length, size: content.length };
      if (data.length <= OBJECT_READ_INLINE_MAX) res.data_b64 = data.toString("base64");
      else {
        const name = `/run/rewindspace/tmp/read-${String(n++)}`;
        temps.set(name, data);
        res.temp_path = name;
      }
      return Promise.resolve(res);
    }) as Request;
    const read = vi.fn((p: string) => {
      const b = temps.get(p);
      return b === undefined ? Promise.reject(new Error("ENOENT")) : Promise.resolve(b);
    });
    const remove = vi.fn((p: string) => {
      temps.delete(p);
      return Promise.resolve();
    });
    const files: TempFiles = { read: (p) => read(p), remove: (p) => remove(p) };
    return { reads, temps, request, files, read, remove };
  }

  const ref = { ws: WS, versionId: 3 };

  it("reads a small version inline in one call", async () => {
    const s = store(Buffer.from("hello\n"));
    expect((await readVersion(s.request, ref, s.files)).toString()).toBe("hello\n");
    expect(s.reads).toEqual([{ workspace_id: WS, version_id: 3, offset: 0, length: SNIFF_BYTES }]);
    expect(s.read).not.toHaveBeenCalled();
  });

  it("reads an empty version", async () => {
    const s = store(Buffer.alloc(0));
    expect(await readVersion(s.request, ref, s.files)).toHaveLength(0);
  });

  it("reads the rest of a version up to 512 KiB inline in one more call", async () => {
    const content = Buffer.alloc(400 * 1024, 0x61);
    const s = store(content);
    expect((await readVersion(s.request, ref, s.files)).equals(content)).toBe(true);
    expect(s.reads).toHaveLength(2);
    expect(s.reads[1]).toEqual({ workspace_id: WS, version_id: 3, offset: SNIFF_BYTES, length: content.length - SNIFF_BYTES });
    expect(s.read).not.toHaveBeenCalled();
  });

  it("reads a larger version through a temp file, then deletes it", async () => {
    const content = Buffer.alloc(3 * 1024 * 1024 + 17, 0x62);
    const s = store(content);
    expect((await readVersion(s.request, ref, s.files)).equals(content)).toBe(true);
    expect(s.read).toHaveBeenCalledTimes(1);
    expect(s.remove).toHaveBeenCalledTimes(1);
    expect(s.temps.size).toBe(0);
  });

  it("deletes the temp file when reading it fails", async () => {
    const s = store(Buffer.alloc(2 * 1024 * 1024));
    s.read.mockImplementation(() => Promise.reject(new Error("EIO")));
    await expect(readVersion(s.request, ref, s.files)).rejects.toThrow("EIO");
    expect(s.remove).toHaveBeenCalledTimes(1);
    expect(s.temps.size).toBe(0);
  });

  it("refuses a version over the limit after the head read, without loading it", async () => {
    const s = store(Buffer.alloc(3 * 1024 * 1024));
    const err = await readVersion(s.request, ref, s.files, 2 * 1024 * 1024).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(TooLargeError);
    expect((err as Error).message).toBe("This version is too large to open in the editor (3.0 MiB; the limit is 2.0 MiB).");
    expect(s.reads).toHaveLength(1);
    expect(s.read).not.toHaveBeenCalled();
    expect(MAX_EDITOR_BYTES).toBe(50 * 1024 * 1024);
  });
});

describe("isBinary", () => {
  it("finds a NUL byte in the first 8 KiB", () => {
    expect(isBinary("data.dat", Buffer.from([0x89, 0x50, 0x00, 0x01]))).toBe(true);
    expect(isBinary("notes.txt", Buffer.from("plain text\n"))).toBe(false);
    const late = Buffer.alloc(SNIFF_BYTES + 10, 0x61);
    late[SNIFF_BYTES + 5] = 0;
    expect(isBinary("late.txt", late)).toBe(false);
  });

  it("knows binary extensions whatever the content, case ignored", () => {
    expect(isBinary("img/logo.PNG", Buffer.from("text"))).toBe(true);
    expect(isBinary("a.pdf", Buffer.alloc(0))).toBe(true);
    expect(BINARY_EXTENSIONS.has("png")).toBe(true);
    expect(isBinary(".png", Buffer.from("text"))).toBe(false);
  });
});

describe("RevealGate", () => {
  it("reveals a path on the Reveal diff click, for the window session, with no other question", () => {
    const gate = new RevealGate();
    expect(gate.isRevealed(WS, ".env")).toBe(false);
    gate.reveal(WS, ".env");
    expect(gate.isRevealed(WS, ".env")).toBe(true);
    expect(gate.isRevealed(WS, "other.pem")).toBe(false);
    expect(gate.isRevealed("f".repeat(32), ".env")).toBe(false);
  });
});

describe("messages", () => {
  it("says a binary file has no diff, with its size and hash", () => {
    expect(binaryMessage("img/logo.png", 2_202_009, HASH)).toBe("logo.png is binary (2.1 MiB, hash 9f3a1c2b…). No diff available.");
  });

  it("says a version is too large for the editor", () => {
    expect(tooLargeMessage("dump.sql", 120 * 1024 * 1024)).toBe(
      "dump.sql is too large to open in the editor (120.0 MiB; the limit is 50.0 MiB). No diff available.",
    );
  });

  it("titles a diff with the times, the older side first", () => {
    expect(diffTitle("src/auth.py", at(27, 15, 40, 12), "current", now)).toBe("auth.py (15:40:12) ↔ current");
    expect(diffTitle("src/auth.py", at(27, 15, 38, 1), at(27, 15, 40, 12), now)).toBe("auth.py (15:38:01) ↔ (15:40:12)");
  });
});
