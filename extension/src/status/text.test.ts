import { describe, expect, it } from "vitest";

import type { StatusCause, StatusReason, WorkspaceStatusResult } from "../protocol";
import { formatTime, noteText, presentBar, reasonText, summarize, type BarOptions, type RootView } from "./text";

const GiB = 1024 ** 3;
// 15:30 local time; times in these tests are local, so they hold in any time zone.
const NOW = new Date(2026, 11, 27, 15, 30, 0);
const opts: BarOptions = { maxFileMiB: () => 32 };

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

const root = (status?: WorkspaceStatusResult, name = "app"): RootView => ({ name, path: `/home/dev/${name}`, status });
const reason = (cause: StatusCause, count?: number, items?: StatusReason["items"]): StatusReason => ({
  cause,
  ...(count === undefined ? {} : { count }),
  ...(items === undefined ? {} : { items }),
});
const bar = (roots: RootView[], reachable = true, o: BarOptions = opts) => presentBar(roots, reachable, NOW, o);

describe("formatTime", () => {
  it("writes today as HH:MM, the last 7 days with the weekday and older with the date", () => {
    expect(formatTime(new Date(2026, 11, 27, 15, 2, 59).getTime(), NOW)).toBe("15:02");
    expect(formatTime(new Date(2026, 11, 27, 0, 5).getTime(), NOW)).toBe("00:05");
    // 27 Dec 2026 is a Sunday.
    expect(formatTime(new Date(2026, 11, 21, 15, 42).getTime(), NOW)).toBe("Mon 15:42");
    expect(formatTime(new Date(2026, 11, 20, 9, 7).getTime(), NOW)).toBe("20 Dec 09:07");
    expect(formatTime(new Date(2025, 0, 3, 9, 7).getTime(), NOW)).toBe("3 Jan 09:07");
  });
});

describe("reasonText (EXPERIENCE status reasons)", () => {
  it("gives the {reason} of each cause that changes the state", () => {
    const s = st({ store_bytes: 4.6 * GiB, quota_bytes: 5 * GiB });
    const cases: [StatusReason, string][] = [
      [reason("unwatched_dirs", 1204), "1,204 folders have no live watch and are checked every 30 s"],
      [reason("unwatched_dirs", 1), "1 folder has no live watch and is checked every 30 s"],
      [reason("backpressure", 3), "3 folders are checked by scan until a full scan of each succeeds"],
      [reason("backpressure", 1), "1 folder is checked by scan until a full scan of it succeeds"],
      [reason("capture_slow"), "Capture is running behind. The newest changes may not be saved yet"],
      [reason("quota_near"), "History uses 4.6 GiB of 5.0 GiB"],
      [reason("scrub_corrupt", 3), "3 stored copies failed verification and cannot be restored"],
      [reason("scrub_corrupt", 1), "1 stored copy failed verification and cannot be restored"],
      [reason("memory_ceiling"), "Memory limit reached (256 MiB), initial capture is paused"],
      [
        reason("quota_reached", 12),
        "History quota reached (5.0 GiB), new changes to the 12 largest files are not captured",
      ],
      [reason("quota_reached", 1), "History quota reached (5.0 GiB), new changes to the largest file are not captured"],
      [reason("quota_reached"), "History quota exceeded (5.0 GiB), new changes are not captured"],
      [
        reason("store_permissions"),
        "The history store is not used: a folder or file in it is open to other users or cannot be checked",
      ],
      [reason("folder_access_denied"), "macOS does not let Rewindspace read this folder. New changes are not captured"],
      [reason("store_disk_full"), "The disk holding the history is full"],
      [reason("store_deleted"), "The history store was deleted. Earlier history is gone"],
      [
        reason("store_damaged"),
        "The history store is damaged: its store.toml is missing or not valid. Nothing in it was changed",
      ],
      [reason("unregistered"), "This folder is no longer protected. Its earlier history is kept"],
      [reason("disabled"), "Protection is turned off for this folder (rewindspace.enabled). New changes are not captured"],
      [reason("unsupported_fs"), "This folder is on a filesystem Rewindspace does not support"],
      [
        reason("unsupported_subtree", 2, [
          { path: "data", detail: "tmpfs" },
          { path: "win", detail: "drvfs" },
        ]),
        "2 folders are on a filesystem Rewindspace does not support and are not protected: data (tmpfs), win (drvfs)",
      ],
      [
        reason("unsupported_subtree", 5, [
          { path: "a", detail: "tmpfs" },
          { path: "b", detail: "nfs4" },
          { path: "c", detail: "drvfs" },
        ]),
        "5 folders are on a filesystem Rewindspace does not support and are not protected: a (tmpfs), b (nfs4), c (drvfs) and 2 more",
      ],
      [
        reason("unsupported_subtree", 1, [{ path: "data", detail: "tmpfs" }]),
        "1 folder is on a filesystem Rewindspace does not support and is not protected: data (tmpfs)",
      ],
    ];
    for (const [r, want] of cases) expect(reasonText(r, s), r.cause).toBe(want);
  });

  it("gives no {reason} for the causes that do not change the state", () => {
    for (const c of [
      "user_excluded",
      "retention_shortened",
      "key_file",
      "git_objects_unprotected",
      "workspace_unreadable",
    ] as const) {
      expect(reasonText(reason(c, 2), st()), c).toBeUndefined();
    }
  });
});

describe("noteText", () => {
  it("gives the extra tooltip line of the causes that do not change the state", () => {
    expect(noteText(reason("user_excluded", 2))).toBe("2 folders are excluded by your rules and are not protected");
    expect(noteText(reason("user_excluded", 1))).toBe("1 folder is excluded by your rules and is not protected");
    expect(noteText(reason("key_file"))).toBe("Encryption key is in a 0600 file: no OS keychain found");
    expect(noteText(reason("git_objects_unprotected"))).toBe(
      "Git objects are not protected: Rewindspace cannot hard-link them into its history store",
    );
    expect(noteText(reason("workspace_unreadable"))).toBe(
      "A workspace database in the history store cannot be read, so new folders cannot be protected until it can",
    );
    // Only a notification (T1.7.6), no tooltip line.
    expect(noteText(reason("retention_shortened", 3))).toBeUndefined();
    expect(noteText(reason("capture_slow"))).toBeUndefined();
  });
});

describe("summarize", () => {
  it("picks the {reason} of the state by cause and keeps the other causes and the notes", () => {
    const s = st({
      state: "degraded",
      reasons: [reason("scrub_corrupt", 3), reason("unwatched_dirs", 1204), reason("user_excluded", 2), reason("key_file")],
    });
    expect(summarize(root(s), true, NOW)).toEqual({
      name: "app",
      path: "/home/dev/app",
      state: "degraded",
      line: "Rewindspace: Degraded. 3 stored copies failed verification and cannot be restored.",
      reason: "3 stored copies failed verification and cannot be restored",
      more: ["1,204 folders have no live watch and are checked every 30 s"],
      notes: [
        "2 folders are excluded by your rules and are not protected",
        "Encryption key is in a 0600 file: no OS keychain found",
      ],
      registered: true,
      status: s,
    });
  });

  it("names the Unprotected cause even when a Degraded one comes first in the list", () => {
    const s = st({ state: "unprotected", reasons: [reason("scrub_corrupt", 1), reason("store_disk_full")] });
    const sum = summarize(root(s), true, NOW);
    expect(sum.line).toBe("Rewindspace: Unprotected. The disk holding the history is full.");
    expect(sum.more).toEqual(["1 stored copy failed verification and cannot be restored"]);
  });

  it("says that nothing is captured for an Unprotected folder with no cause id", () => {
    const sum = summarize(root(st({ state: "unprotected" })), true, NOW);
    expect(sum.line).toBe("Rewindspace: Unprotected. New changes are not captured.");
  });

  it("gives Paused at {time} from paused_at", () => {
    const pausedAt = new Date(2026, 11, 27, 15, 2).getTime();
    const sum = summarize(root(st({ state: "paused", paused_at: pausedAt })), true, NOW);
    expect(sum.line).toBe(
      "Rewindspace: Paused at 15:02. New changes are not captured until you run Resume Protection.",
    );
    const older = summarize(root(st({ state: "paused", paused_at: new Date(2026, 11, 24, 8, 0).getTime() })), true, NOW);
    expect(older.line).toBe(
      "Rewindspace: Paused at Thu 08:00. New changes are not captured until you run Resume Protection.",
    );
  });

  it("treats a folder with no status as not protected, and every folder as Unprotected while unreachable", () => {
    expect(summarize(root(), true, NOW)).toMatchObject({
      state: "unprotected",
      line: "Rewindspace: Unprotected. This folder is not protected.",
      reason: "This folder is not protected",
      registered: false,
    });
    expect(summarize(root(st()), false, NOW)).toMatchObject({
      state: "unprotected",
      line: "Rewindspace: Unprotected. Background service not reachable.",
      reason: "Background service not reachable",
    });
  });
});

describe("presentBar (DESIGN status bar item)", () => {
  it("shows the exact text, tooltip first line and color of each state", () => {
    const pausedAt = new Date(2026, 11, 27, 15, 2).getTime();
    const cases: [WorkspaceStatusResult, string, string, string | undefined][] = [
      [
        st(),
        "$(shield) Protected · 0.3 s",
        "Rewindspace: Protected. Changes become durable in about 0.3 s (p99).",
        undefined,
      ],
      [
        st({ state: "catching_up", ingest: { files_total: 20000, files_protected: 12400, untracked_done: false } }),
        "$(sync~spin) Catching up 62%",
        "Rewindspace: Catching up. 12,400 of 20,000 files captured. Files not yet captured cannot be restored.",
        undefined,
      ],
      [
        st({ state: "degraded", reasons: [reason("unwatched_dirs", 1204)] }),
        "$(warning) Degraded",
        "Rewindspace: Degraded. 1,204 folders have no live watch and are checked every 30 s.",
        "warning",
      ],
      [
        st({ state: "paused", paused_at: pausedAt }),
        "$(debug-pause) Paused",
        "Rewindspace: Paused at 15:02. New changes are not captured until you run Resume Protection.",
        undefined,
      ],
      [
        st({ state: "unprotected", reasons: [reason("store_deleted")] }),
        "$(circle-slash) Unprotected",
        "Rewindspace: Unprotected. The history store was deleted. Earlier history is gone.",
        "error",
      ],
    ];
    for (const [s, text, line, background] of cases) {
      const p = bar([root(s)]);
      expect(p?.text, s.state).toBe(text);
      expect(p?.lines[0]).toBe(line);
      expect(p?.label).toBe(line);
      expect(p?.background).toBe(background);
      expect(p?.command).toBe("rewindspace.showReport");
    }
  });

  it("shows Catching up with no percent during a reconcile scan", () => {
    const p = bar([root(st({ state: "catching_up" }))]);
    expect(p?.text).toBe("$(sync~spin) Catching up");
    expect(p?.lines[0]).toBe("Rewindspace: Catching up. Files not yet captured cannot be restored.");
  });

  it("lists the other causes, the notes, the store usage and the over-size count below the first line", () => {
    const s = st({
      state: "degraded",
      reasons: [reason("unwatched_dirs", 12), reason("capture_slow"), reason("user_excluded", 2)],
      unprotected: { excluded: 2, oversize: 3, unwatched_dirs: 12 },
    });
    expect(bar([root(s)])?.lines).toEqual([
      "Rewindspace: Degraded. 12 folders have no live watch and are checked every 30 s.",
      "Capture is running behind. The newest changes may not be saved yet.",
      "2 folders are excluded by your rules and are not protected.",
      "History uses 1.2 GiB of 5.0 GiB.",
      "3 files over 32 MiB are not protected.",
    ]);
    const one = st({ unprotected: { excluded: 0, oversize: 1, unwatched_dirs: 0 }, quota_bytes: 0 });
    expect(bar([root(one)])?.lines.slice(1)).toEqual(["1 file over 32 MiB is not protected."]);
  });

  it("does not repeat the usage that a quota_near first line already gives (review nit 1)", () => {
    const s = st({ state: "degraded", reasons: [reason("quota_near")], store_bytes: 4.6 * GiB });
    expect(bar([root(s)])?.lines).toEqual(["Rewindspace: Degraded. History uses 4.6 GiB of 5.0 GiB."]);
  });

  it("treats a folder whose status stopped refreshing as not reachable (review S2)", () => {
    const p = bar([{ ...root(st()), unreachable: true }]);
    expect(p?.text).toBe("$(circle-slash) Unprotected");
    expect(p?.lines[0]).toBe("Rewindspace: Unprotected. Background service not reachable.");
  });

  it("shows the worst state of a multi-root window and lists each folder", () => {
    const pausedAt = new Date(2026, 11, 27, 15, 2).getTime();
    const p = bar([
      root(st(), "app"),
      root(st({ state: "paused", paused_at: pausedAt }), "lib"),
      root(st({ state: "degraded", reasons: [reason("capture_slow")] }), "web"),
    ]);
    expect(p?.text).toBe("$(warning) Degraded");
    expect(p?.background).toBe("warning");
    expect(p?.lines).toEqual([
      "Rewindspace: Degraded. Capture is running behind. The newest changes may not be saved yet.",
      "app: Protected. Changes become durable in about 0.3 s (p99).",
      "lib: Paused at 15:02. New changes are not captured until you run Resume Protection.",
      "web: Degraded. Capture is running behind. The newest changes may not be saved yet.",
    ]);
  });

  it("ranks Unprotected over Degraded over Paused over Catching up over Protected", () => {
    const order = [
      st({ state: "unprotected", reasons: [reason("store_disk_full")] }),
      st({ state: "degraded", reasons: [reason("capture_slow")] }),
      st({ state: "paused", paused_at: 1 }),
      st({ state: "catching_up" }),
      st(),
    ];
    for (let i = 0; i < order.length; i++) {
      const roots = order.slice(i).reverse().map((s, j) => root(s, `f${String(j)}`));
      expect(bar(roots)?.text.split(" ")[1]).toBe(["Unprotected", "Degraded", "Paused", "Catching", "Protected"][i]);
    }
  });

  it("offers to protect an unregistered folder only when the protect command exists", () => {
    const without = bar([root()]);
    expect(without?.text).toBe("$(circle-slash) Unprotected");
    expect(without?.lines[0]).toBe("Rewindspace: Unprotected. This folder is not protected.");
    expect(without?.command).toBe("rewindspace.showReport");

    const withCmd = bar([root()], true, { ...opts, protectCommand: "rewindspace.protectFolder" });
    expect(withCmd?.lines[0]).toBe("This folder is not protected. Click to protect it.");
    expect(withCmd?.label).toBe("Rewindspace: Unprotected. This folder is not protected. Click to protect it.");
    expect(withCmd?.command).toBe("rewindspace.protectFolder");
    expect(withCmd?.background).toBe("error");
  });

  it("shows Unprotected, Background service not reachable, while the service does not answer", () => {
    const p = bar([root(st())], false);
    expect(p?.text).toBe("$(circle-slash) Unprotected");
    expect(p?.lines).toEqual(["Rewindspace: Unprotected. Background service not reachable."]);
    expect(p?.background).toBe("error");
  });

  it("shows nothing when no folder is open", () => {
    expect(bar([])).toBeUndefined();
  });
});
