import { describe, expect, it, vi } from "vitest";

import type { StatusReason, WorkspaceStatusResult } from "../protocol";
import {
  SERVICE_STOPPED,
  StatusNotifier,
  causeNote,
  statusAct,
  type StatusButton,
  type StatusNote,
} from "./status";

const GiB = 1024 ** 3;
const ROOT = "/home/dev/app";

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

const degraded = (...reasons: StatusReason[]) => st({ state: "degraded", reasons });
const unprotected = (...reasons: StatusReason[]) => st({ state: "unprotected", reasons });

/** A notifier whose shown notifications are recorded; press answers each with that label. */
function setup(press?: string, memory: Set<string> = new Set()) {
  const shown: { severity: string; message: string; labels: string[] }[] = [];
  const acted: { button: StatusButton; note: StatusNote }[] = [];
  const n = new StatusNotifier({
    show: (severity, message, labels) => {
      shown.push({ severity, message, labels });
      return Promise.resolve(press);
    },
    act: (button, note) => acted.push({ button, note }),
    memory,
  });
  const one = (s: WorkspaceStatusResult | undefined) => {
    n.update([{ name: "app", path: ROOT, status: s }]);
  };
  return { n, shown, acted, one, memory, messages: () => shown.map((x) => x.message) };
}

describe("causeNote (EXPERIENCE status reasons)", () => {
  const row = (r: StatusReason, s: WorkspaceStatusResult = degraded(r)) => {
    const note = causeNote(r, s, ROOT);
    return note === undefined
      ? undefined
      : { severity: note.severity, message: note.message, labels: note.buttons.map((b) => b.label), section: note.section };
  };

  it("gives the Degraded copy, a warning, its buttons and its report section", () => {
    expect(row({ cause: "unwatched_dirs", count: 1204 })).toEqual({
      severity: "warning",
      message: "Rewindspace cannot watch 1,204 folders (inotify limit). They are checked every 30 s instead.",
      labels: ["How to fix"],
      section: "coverage",
    });
    expect(row({ cause: "backpressure", count: 3 })).toEqual({
      severity: "warning",
      message:
        "Rewindspace may have missed changes in 3 folders. They are checked by scan until a full scan of each succeeds.",
      labels: ["Why"],
      section: "status",
    });
    expect(row({ cause: "capture_slow" })).toEqual({
      severity: "warning",
      message: "Capture is running behind. The newest changes may not be saved yet.",
      labels: ["Why"],
      section: "status",
    });
    expect(row({ cause: "quota_near" }, st({ state: "degraded", store_bytes: 4.6 * GiB, reasons: [{ cause: "quota_near" }] }))).toEqual({
      severity: "warning",
      message: "Rewindspace history is near its quota: 4.6 GiB of 5.0 GiB.",
      labels: ["Open Storage"],
      section: "storage",
    });
    expect(row({ cause: "scrub_corrupt", count: 3 })).toEqual({
      severity: "warning",
      message: "Rewindspace found 3 stored copies that failed verification. They cannot be restored.",
      labels: ["Show"],
      section: "status",
    });
    expect(row({ cause: "memory_ceiling" })).toEqual({
      severity: "warning",
      message: "Rewindspace reached its memory limit (256 MiB). Initial capture is paused.",
      labels: ["Why"],
      section: "status",
    });
    expect(row({ cause: "unsupported_subtree", count: 2, items: [{ path: "data", detail: "tmpfs" }] })).toEqual({
      severity: "warning",
      message:
        "Rewindspace cannot protect 2 folders in this workspace because they are on a filesystem it does not support. Move them, or exclude them to accept that they are not protected.",
      labels: ["Why"],
      section: "coverage",
    });
  });

  it("takes the singular for counts of one", () => {
    const msg = (r: StatusReason) => causeNote(r, degraded(r), ROOT)?.message;
    expect(msg({ cause: "unwatched_dirs", count: 1 })).toBe(
      "Rewindspace cannot watch 1 folder (inotify limit). It is checked every 30 s instead.",
    );
    expect(msg({ cause: "backpressure", count: 1 })).toBe(
      "Rewindspace may have missed changes in 1 folder. It is checked by scan until a full scan of it succeeds.",
    );
    expect(msg({ cause: "scrub_corrupt", count: 1 })).toBe(
      "Rewindspace found 1 stored copy that failed verification. It cannot be restored.",
    );
    expect(msg({ cause: "unsupported_subtree", count: 1 })).toBe(
      "Rewindspace cannot protect 1 folder in this workspace because it is on a filesystem it does not support. Move it, or exclude it to accept that it is not protected.",
    );
    const q = { cause: "quota_reached", count: 1 } as const;
    expect(causeNote(q, unprotected(q), ROOT)?.message).toBe(
      "Rewindspace history reached its 5.0 GiB quota. New changes to the largest file are not captured.",
    );
  });

  it("gives the Unprotected copy, an error, its buttons and its report section", () => {
    const urow = (r: StatusReason) => row(r, unprotected(r));
    expect(urow({ cause: "quota_reached", count: 12 })).toEqual({
      severity: "error",
      message: "Rewindspace history reached its 5.0 GiB quota. New changes to the 12 largest files are not captured.",
      labels: ["Open Storage"],
      section: "storage",
    });
    expect(urow({ cause: "quota_reached" })).toEqual({
      severity: "error",
      message: "Rewindspace history is over its 5.0 GiB quota. New changes are not captured.",
      labels: ["Open Storage"],
      section: "storage",
    });
    expect(urow({ cause: "store_permissions" })).toEqual({
      severity: "error",
      message:
        "Rewindspace is not capturing changes: a folder or file in its history store is open to other users or cannot be checked (wider than 0700 for folders or 0600 for files, owned by another user, a symbolic link, or a folder it cannot read). Nothing in it was changed.",
      labels: ["Why"],
      section: "status",
    });
    expect(urow({ cause: "folder_access_denied" })).toEqual({
      severity: "error",
      message: `Rewindspace is not capturing changes in ${ROOT}: macOS does not let it read this folder. Allow access in System Settings, Privacy & Security.`,
      labels: ["Why"],
      section: "status",
    });
    expect(urow({ cause: "store_disk_full" })).toEqual({
      severity: "error",
      message:
        "Rewindspace stopped capturing new changes: the disk holding its history is full. Existing history is kept.",
      labels: ["Open Storage"],
      section: "storage",
    });
    expect(urow({ cause: "store_damaged" })).toEqual({
      severity: "error",
      message:
        "Rewindspace is not capturing changes: its history store is damaged (store.toml is missing or not valid). Nothing in it was changed.",
      labels: ["Why"],
      section: "status",
    });
    expect(urow({ cause: "unsupported_fs" })).toEqual({
      severity: "error",
      message: `Rewindspace cannot protect ${ROOT}: this folder is on a filesystem Rewindspace does not support.`,
      labels: ["Learn more"],
      section: "status",
    });
  });

  it("gives none where EXPERIENCE has none: store deleted, unregistered, user rules and an unreadable database", () => {
    expect(row({ cause: "store_deleted" }, unprotected({ cause: "store_deleted" }))).toBeUndefined();
    expect(row({ cause: "unregistered" }, unprotected({ cause: "unregistered" }))).toBeUndefined();
    for (const cause of ["user_excluded", "workspace_unreadable"] as const) {
      expect(row({ cause, count: 2 }, st({ reasons: [{ cause, count: 2 }] }))).toBeUndefined();
    }
  });

  it("gives the warning of the causes that do not change the state (decision of 2026-12-27)", () => {
    const nrow = (r: StatusReason) => row(r, st({ reasons: [r] }));
    expect(nrow({ cause: "retention_shortened", count: 3 })).toEqual({
      severity: "warning",
      message: "Rewindspace shortened history to 3 days to stay under its 5.0 GiB quota.",
      labels: ["Open Storage"],
      section: "storage",
    });
    expect(nrow({ cause: "retention_shortened", count: 1 })?.message).toBe(
      "Rewindspace shortened history to 1 day to stay under its 5.0 GiB quota.",
    );
    expect(nrow({ cause: "key_file" })).toEqual({
      severity: "warning",
      message: "Rewindspace stores its encryption key in a 0600 file because no OS keychain was found.",
      labels: ["Why"],
      section: "status",
    });
    expect(nrow({ cause: "git_objects_unprotected" })).toEqual({
      severity: "warning",
      message:
        "Rewindspace cannot protect this repository's Git objects because it cannot hard-link them into its history store (for example, the store is on another filesystem). Your files and Git refs are still protected wherever the rest of the workspace is.",
      labels: ["Why"],
      section: "status",
    });
  });

  it("names the service stopping with Restart and Show logs, as an error", () => {
    expect(SERVICE_STOPPED).toMatchObject({
      severity: "error",
      message: "Rewindspace is not capturing changes: the background service stopped.",
      buttons: [
        { label: "Restart", button: "restart" },
        { label: "Show logs", button: "showLogs" },
      ],
    });
  });
});

describe("StatusNotifier scenarios (once per cause per window session)", () => {
  it("protected, degraded, protected, degraded by the same cause, then by another cause", () => {
    const { one, shown, messages } = setup();
    one(st());
    expect(shown).toEqual([]);
    one(degraded({ cause: "unwatched_dirs", count: 1204 }));
    expect(shown).toEqual([
      {
        severity: "warning",
        message: "Rewindspace cannot watch 1,204 folders (inotify limit). They are checked every 30 s instead.",
        labels: ["How to fix"],
      },
    ]);
    one(st());
    // The same cause again, even with another count, is not shown again.
    one(degraded({ cause: "unwatched_dirs", count: 1300 }));
    expect(shown).toHaveLength(1);
    one(degraded({ cause: "unwatched_dirs", count: 1300 }, { cause: "capture_slow" }));
    expect(messages().slice(1)).toEqual(["Capture is running behind. The newest changes may not be saved yet."]);
    // A poll of the same status shows nothing more.
    one(degraded({ cause: "unwatched_dirs", count: 1300 }, { cause: "capture_slow" }));
    expect(shown).toHaveLength(2);
  });

  it("notifies a folder already Degraded at the first status of the session", () => {
    const { one, messages } = setup();
    one(degraded({ cause: "memory_ceiling" }));
    expect(messages()).toEqual(["Rewindspace reached its memory limit (256 MiB). Initial capture is paused."]);
  });

  it("shows each cause of the state in the order the daemon gives them, worst first", () => {
    const { one, messages } = setup();
    one(degraded({ cause: "scrub_corrupt", count: 2 }, { cause: "backpressure", count: 3 }));
    expect(messages()).toEqual([
      "Rewindspace found 2 stored copies that failed verification. They cannot be restored.",
      "Rewindspace may have missed changes in 3 folders. They are checked by scan until a full scan of each succeeds.",
    ]);
  });

  it("shows only the causes of the current state: an Unprotected folder's Degraded causes wait until it is Degraded", () => {
    const { one, shown } = setup();
    one(unprotected({ cause: "store_disk_full" }, { cause: "quota_near" }));
    expect(shown.map((s) => [s.severity, s.message])).toEqual([
      [
        "error",
        "Rewindspace stopped capturing new changes: the disk holding its history is full. Existing history is kept.",
      ],
    ]);
    one(degraded({ cause: "quota_near" }));
    expect(shown.map((s) => s.severity)).toEqual(["error", "warning"]);
    expect(shown[1]?.message).toBe("Rewindspace history is near its quota: 1.2 GiB of 5.0 GiB.");
  });

  it("shows no Degraded cause while Paused, Catching up or Protected, nor a cause without copy", () => {
    const { one, shown } = setup();
    one(st({ state: "paused", paused_at: 1, reasons: [{ cause: "unwatched_dirs", count: 3 }] }));
    one(st({ state: "catching_up", reasons: [{ cause: "user_excluded", count: 2 }] }));
    one(st({ reasons: [{ cause: "quota_near" }] }));
    expect(shown).toEqual([]);
  });

  it("shows nothing for an Unprotected cause without copy, nor a folder without status", () => {
    const { one, shown } = setup();
    one(unprotected({ cause: "unregistered" }));
    one(unprotected({ cause: "store_deleted" }));
    one(undefined);
    expect(shown).toEqual([]);
  });

  it("Unprotected with no cause id: an error naming the folder with Why at Status, once per session per folder (decision of 2026-12-27)", async () => {
    const { n, one, shown, acted } = setup("Why");
    // A cause that does not change the state is no cause of the Unprotected state.
    one(unprotected({ cause: "user_excluded", count: 2 }));
    expect(shown).toEqual([
      { severity: "error", message: "Rewindspace: New changes are not captured in app.", labels: ["Why"] },
    ]);
    await Promise.resolve();
    await Promise.resolve();
    expect(acted[0]?.button).toBe("report");
    expect(acted[0]?.note.section).toBe("status");
    one(st());
    one(unprotected());
    expect(shown).toHaveLength(1);
    n.update([
      { name: "app", path: ROOT, status: unprotected() },
      { name: "lib", path: "/home/dev/lib", status: unprotected() },
    ]);
    expect(shown.map((x) => x.message)).toEqual([
      "Rewindspace: New changes are not captured in app.",
      "Rewindspace: New changes are not captured in lib.",
    ]);
  });

  it("key_file and git_objects_unprotected: once per folder, in any state, remembered across a reload", () => {
    const memory = new Set<string>();
    const first = setup(undefined, memory);
    first.one(st({ reasons: [{ cause: "key_file" }, { cause: "git_objects_unprotected" }] }));
    expect(first.messages()).toEqual([
      "Rewindspace stores its encryption key in a 0600 file because no OS keychain was found.",
      "Rewindspace cannot protect this repository's Git objects because it cannot hard-link them into its history store (for example, the store is on another filesystem). Your files and Git refs are still protected wherever the rest of the workspace is.",
    ]);
    first.one(st({ state: "paused", paused_at: 1, reasons: [{ cause: "key_file" }] }));
    expect(first.shown).toHaveLength(2);
    // Another folder is told once too.
    first.n.update([{ name: "lib", path: "/home/dev/lib", status: st({ reasons: [{ cause: "key_file" }] }) }]);
    expect(first.shown).toHaveLength(3);

    // A reload: a new notifier with the same memory shows neither again.
    const second = setup(undefined, memory);
    second.one(st({ reasons: [{ cause: "key_file" }, { cause: "git_objects_unprotected" }] }));
    expect(second.shown).toEqual([]);
  });

  it("retention_shortened: once per new days value per folder, remembered across a reload", () => {
    const memory = new Set<string>();
    const first = setup(undefined, memory);
    const shortened = (days: number) => st({ reasons: [{ cause: "retention_shortened", count: days }] });
    first.one(shortened(3));
    first.one(shortened(3));
    first.one(shortened(1));
    expect(first.messages()).toEqual([
      "Rewindspace shortened history to 3 days to stay under its 5.0 GiB quota.",
      "Rewindspace shortened history to 1 day to stay under its 5.0 GiB quota.",
    ]);
    const second = setup(undefined, memory);
    second.one(shortened(1));
    second.one(shortened(3));
    expect(second.shown).toEqual([]);
  });

  it("multi-root: one notification per cause across the folders, each new cause shown", () => {
    const { n, messages } = setup();
    const disk = unprotected({ cause: "store_disk_full" });
    n.update([
      { path: "/w/app", status: disk },
      { path: "/w/lib", status: disk },
      { path: "/w/docs", status: undefined },
    ]);
    expect(messages()).toEqual([
      "Rewindspace stopped capturing new changes: the disk holding its history is full. Existing history is kept.",
    ]);
    n.update([
      { path: "/w/app", status: degraded({ cause: "unwatched_dirs", count: 5 }) },
      { path: "/w/lib", status: degraded({ cause: "unwatched_dirs", count: 9 }) },
    ]);
    // Once per cause, with the count of every folder that has it, named (review nit 2).
    expect(messages().slice(1)).toEqual([
      "Rewindspace cannot watch 14 folders of app and lib (inotify limit). They are checked every 30 s instead.",
    ]);
    n.update([
      { path: "/w/app", status: st() },
      { path: "/w/lib", status: degraded({ cause: "unsupported_subtree", count: 1 }) },
    ]);
    expect(messages()).toHaveLength(3);
  });

  it("multi-root: backpressure names its folders, singular for one folder of one root (review nit 2)", () => {
    const { n, messages } = setup();
    n.update([
      { name: "app", path: "/w/app", status: degraded({ cause: "backpressure", count: 1 }) },
      { name: "lib", path: "/w/lib", status: st() },
      { name: "docs", path: "/w/docs", status: st({ state: "paused", paused_at: 1, reasons: [{ cause: "backpressure", count: 4 }] }) },
    ]);
    expect(messages()).toEqual([
      "Rewindspace may have missed changes in 1 folder of app. It is checked by scan until a full scan of it succeeds.",
    ]);
  });

  it("multi-root: three folders are named with commas and and", () => {
    const { n, messages } = setup();
    n.update([
      { name: "app", path: "/w/app", status: degraded({ cause: "unwatched_dirs", count: 1 }) },
      { name: "lib", path: "/w/lib", status: degraded({ cause: "unwatched_dirs", count: 2 }) },
      { name: "docs", path: "/w/docs", status: degraded({ cause: "unwatched_dirs", count: 3 }) },
    ]);
    expect(messages()).toEqual([
      "Rewindspace cannot watch 6 folders of app, lib and docs (inotify limit). They are checked every 30 s instead.",
    ]);
  });

  it("unsupported_fs is told once per folder, since its copy names the folder (review nit 2)", () => {
    const { n, messages } = setup();
    const fs = unprotected({ cause: "unsupported_fs" });
    n.update([
      { name: "app", path: "/w/app", status: fs },
      { name: "lib", path: "/w/lib", status: fs },
    ]);
    n.update([{ name: "app", path: "/w/app", status: fs }]);
    expect(messages()).toEqual([
      "Rewindspace cannot protect /w/app: this folder is on a filesystem Rewindspace does not support.",
      "Rewindspace cannot protect /w/lib: this folder is on a filesystem Rewindspace does not support.",
    ]);
  });

  it("connection lost: the service stopping is shown once, a reconnect brings no repeat of a cause already shown", () => {
    const { n, one, shown } = setup();
    n.connection("starting");
    n.connection("connected");
    one(degraded({ cause: "capture_slow" }));
    expect(shown).toHaveLength(1);

    n.connection("not running");
    one(undefined);
    expect(shown[1]).toEqual({
      severity: "error",
      message: "Rewindspace is not capturing changes: the background service stopped.",
      labels: ["Restart", "Show logs"],
    });

    n.connection("connected");
    one(degraded({ cause: "capture_slow" }));
    n.connection("not running");
    n.connection("connected");
    expect(shown).toHaveLength(2);
  });

  it("does not call a service that never connected stopped: the client reports a failed start itself", () => {
    const { n, shown } = setup();
    n.connection("starting");
    n.connection("not running");
    n.connection("not running");
    expect(shown).toEqual([]);
  });

  it("acts on the button pressed with the note shown", async () => {
    const { one, acted } = setup("How to fix");
    one(degraded({ cause: "unwatched_dirs", count: 7 }));
    await Promise.resolve();
    await Promise.resolve();
    expect(acted).toHaveLength(1);
    expect(acted[0]?.button).toBe("report");
    expect(acted[0]?.note).toMatchObject({ cause: "unwatched_dirs", section: "coverage" });
  });

  it("does nothing when the notification is dismissed", async () => {
    const { one, acted, shown } = setup(undefined);
    one(degraded({ cause: "capture_slow" }));
    await Promise.resolve();
    await Promise.resolve();
    expect(shown).toHaveLength(1);
    expect(acted).toEqual([]);
  });
});

describe("statusAct", () => {
  const deps = () => ({ report: vi.fn(), openStorage: vi.fn(), restart: vi.fn(), showLogs: vi.fn() });
  const note = (r: StatusReason, s: WorkspaceStatusResult) => causeNote(r, s, ROOT) as StatusNote;

  it("opens the Protection Report at the cause's section for Why, How to fix, Show and Learn more", () => {
    const d = deps();
    statusAct("report", note({ cause: "unwatched_dirs", count: 2 }, degraded()), d);
    statusAct("report", note({ cause: "capture_slow" }, degraded()), d);
    statusAct("report", note({ cause: "unsupported_fs" }, unprotected()), d);
    expect(d.report.mock.calls).toEqual([["coverage"], ["status"], ["status"]]);
  });

  it("opens the Storage view, restarts the service and shows the logs", () => {
    const d = deps();
    statusAct("openStorage", note({ cause: "quota_near" }, degraded()), d);
    statusAct("restart", SERVICE_STOPPED, d);
    statusAct("showLogs", SERVICE_STOPPED, d);
    expect(d.openStorage).toHaveBeenCalledTimes(1);
    expect(d.restart).toHaveBeenCalledTimes(1);
    expect(d.showLogs).toHaveBeenCalledTimes(1);
    expect(d.report).not.toHaveBeenCalled();
  });
});
