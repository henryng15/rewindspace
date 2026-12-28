// The restore copy (T1.7.4) against docs/design/EXPERIENCE.md and DESIGN.md:
// each preview variant, singular and plural, the progress, the result, the
// failed restore and the restore rows.
import { describe, expect, it } from "vitest";

import type { RestorePath, RestorePlanResult } from "../protocol";
import {
  type RestoreRecord,
  chooseItems,
  copyPath,
  copyPathProblem,
  failedText,
  failureReason,
  nothingText,
  previewText,
  progressMessage,
  progressTitle,
  restoreRow,
  resultText,
  skippedRow,
} from "./text";

// Sunday 27 December 2026.
const now = new Date(2026, 11, 27, 18, 0, 0).getTime();
const at = (h: number, m: number, s = 0, day = 27) => new Date(2026, 11, day, h, m, s).getTime();
// 38.2 MiB, the size of the EXPERIENCE examples.
const BYTES = 40_055_603;

const paths = (n: number, reason: string, prefix = reason): RestorePath[] =>
  Array.from({ length: n }, (_, i) => ({ path: `${prefix}/${String(i)}`, reason }));

function plan(over: Partial<RestorePlanResult> & { writes?: number } = {}): RestorePlanResult {
  const writes = over.writes ?? over.summary?.files ?? 1;
  const deletes = over.summary?.deletes ?? 0;
  return {
    plan_id: "p1",
    summary: { files: writes, bytes: 2, deletes },
    paused_action: false,
    items_preview: [
      ...Array.from({ length: writes }, (_, i) => ({ path: `w/${String(i)}`, change: "write" as const })),
      ...Array.from({ length: deletes }, (_, i) => ({ path: `d/${String(i)}`, change: "delete" as const })),
    ],
    not_restorable: [],
    uncovered: [],
    ...over,
  };
}

const ctx = { to: at(15, 41, 58), now, words: "action" as const, maxFileMiB: 32 };

describe("previewText (EXPERIENCE Restore preview)", () => {
  it("gives the Restore preview of an action undo with conflicts and files without a copy", () => {
    const p = plan({
      summary: { files: 198, bytes: BYTES, deletes: 0 },
      not_restorable: [...paths(2, "changed_by_other_action"), ...paths(16, "missed_version")],
    });
    expect(previewText(p, ctx)).toEqual({
      message: "Restore 198 files to 15:41:58?",
      detail:
        "38.2 MiB will be written. 2 files changed after this action and will be skipped. 16 files have no copy. The current state is saved first, so you can undo this restore.",
      button: "Restore 198 files",
    });
  });

  it("takes the singular for counts of one", () => {
    const p = plan({ not_restorable: [...paths(1, "changed_since"), ...paths(1, "corrupt")] });
    expect(previewText(p, ctx)).toEqual({
      message: "Restore 1 file to 15:41:58?",
      detail:
        "2 bytes will be written. 1 file changed after this action and will be skipped. 1 file has no copy. The current state is saved first, so you can undo this restore.",
      button: "Restore 1 file",
    });
  });

  it("counts the files the restore deletes, and leaves out the bytes when it writes none", () => {
    expect(previewText(plan({ summary: { files: 1, bytes: 6, deletes: 1 } }), ctx).detail).toBe(
      "6 bytes will be written. 1 file will be deleted. The current state is saved first, so you can undo this restore.",
    );
    const del = previewText(plan({ summary: { files: 0, bytes: 0, deletes: 2 } }), ctx);
    expect(del.message).toBe("Restore 2 files to 15:41:58?");
    expect(del.detail).toBe("2 files will be deleted. The current state is saved first, so you can undo this restore.");
  });

  it("says why other files cannot be restored", () => {
    const p = plan({ not_restorable: [...paths(2, "permission_denied"), ...paths(1, "is_directory")] });
    expect(previewText(p, ctx).detail).toBe(
      "2 bytes will be written. 3 files cannot be restored (permission denied, now a folder). The current state is saved first, so you can undo this restore.",
    );
    expect(previewText(plan({ not_restorable: paths(1, "file_folder_swap") }), ctx).detail).toBe(
      "2 bytes will be written. 1 file cannot be restored (a file and a folder swapped). The current state is saved first, so you can undo this restore.",
    );
  });

  it("gives the Restore preview, not all covered, and makes no undo promise for those files", () => {
    const p = plan({ writes: 5, uncovered: paths(3, "over_size") });
    expect(previewText(p, ctx).detail).toBe(
      "2 bytes will be written. The current state is saved first, except 3 files that cannot be saved (over 32 MiB). Changes to those 3 cannot be undone.",
    );
    const one = plan({ uncovered: paths(1, "over_size") });
    expect(previewText(one, { ...ctx, maxFileMiB: 64 }).detail).toBe(
      "2 bytes will be written. The current state is saved first, except 1 file that cannot be saved (over 64 MiB). Changes to that file cannot be undone.",
    );
    const two = plan({ writes: 3, uncovered: [...paths(1, "over_size"), ...paths(1, "secret_file")] });
    expect(previewText(two, ctx).detail).toContain("except 2 files that cannot be saved (over 32 MiB, secret file).");
  });

  it("gives the Restore preview, paused action, with the pause time", () => {
    const p = plan({ writes: 150, paused_action: true, not_restorable: paths(64, "no_copy_before_pause") });
    expect(previewText(p, { ...ctx, pausedAt: at(15, 2) })).toEqual({
      message: "Bring back 150 files as they were before the pause (15:02)?",
      detail:
        "Rewindspace did not save changes made while protection was paused. 64 files have no copy from before the pause. The current state is saved first, so you can undo this restore.",
      button: "Restore 150 files",
    });
  });

  it("adds the conflicts to the paused preview, and leaves out a pause time it does not know", () => {
    const p = plan({
      writes: 150,
      paused_action: true,
      not_restorable: [...paths(64, "no_copy_before_pause"), ...paths(3, "changed_by_other_action")],
    });
    const t = previewText(p, ctx);
    expect(t.message).toBe("Bring back 150 files as they were before the pause?");
    expect(t.detail).toBe(
      "Rewindspace did not save changes made while protection was paused. 64 files have no copy from before the pause. 3 files changed after protection was resumed and will be skipped. The current state is saved first, so you can undo this restore.",
    );
  });

  it("takes the singular in the paused preview", () => {
    const p = plan({ paused_action: true, not_restorable: [...paths(1, "no_copy_before_pause"), ...paths(1, "changed_since")] });
    const t = previewText(p, { ...ctx, pausedAt: at(15, 2) });
    expect(t.message).toBe("Bring back 1 file as it was before the pause (15:02)?");
    expect(t.detail).toBe(
      "Rewindspace did not save changes made while protection was paused. 1 file has no copy from before the pause. 1 file changed after protection was resumed and will be skipped. The current state is saved first, so you can undo this restore.",
    );
    expect(t.button).toBe("Restore 1 file");
  });

  it("uses the checkpoint wording for an Undo restore", () => {
    const p = plan({ writes: 4, not_restorable: [...paths(2, "changed_since"), ...paths(1, "quota_reached")] });
    expect(previewText(p, { ...ctx, words: "restore" }).detail).toBe(
      "2 bytes will be written. 2 files changed since the plan or their last capture and will be skipped. 1 file has no copy. The current state is saved first, so you can undo this restore.",
    );
    const one = plan({ not_restorable: paths(1, "changed_since") });
    expect(previewText(one, { ...ctx, words: "restore" }).detail).toContain(
      "1 file changed since the plan or its last capture and will be skipped.",
    );
  });

  it("names the day of a time before today", () => {
    expect(previewText(plan(), { ...ctx, to: at(15, 41, 58, 26) }).message).toBe("Restore 1 file to Sat 15:41:58?");
  });

  it("says the created files it keeps, apart from those that cannot be restored (T1.7.13)", () => {
    const promise = "The current state is saved first, so you can undo this restore.";
    const one = plan({ not_restorable: paths(1, "absence_unknown") });
    expect(previewText(one, ctx).detail).toBe(
      `2 bytes will be written. 1 file that appeared during this action will be kept: Rewindspace cannot be sure it was not there before. ${promise}`,
    );
    const three = plan({ not_restorable: [...paths(3, "absence_unknown"), ...paths(1, "is_directory")] });
    expect(previewText(three, ctx).detail).toBe(
      `2 bytes will be written. 3 files that appeared during this action will be kept: Rewindspace cannot be sure they were not there before. 1 file cannot be restored (now a folder). ${promise}`,
    );
    expect(previewText(plan({ not_restorable: paths(1, "is_directory") }), ctx).detail).not.toContain("kept");
  });

  it("says the kept line only for an action (T1.7.13 review)", () => {
    const one = plan({ not_restorable: paths(1, "absence_unknown") });
    const detail = previewText(one, { ...ctx, words: "restore" }).detail;
    expect(detail).not.toContain("kept");
    expect(detail).toContain("1 file cannot be restored (not known to be new).");
  });
});

describe("nothingText", () => {
  it("says nothing can be restored, with the count", () => {
    expect(nothingText(plan({ writes: 0, not_restorable: paths(16, "missed_version") }))).toBe(
      "Nothing to restore: 16 files cannot be restored. The Timeline lists the reason for each.",
    );
    expect(nothingText(plan({ writes: 0, not_restorable: paths(1, "missed_version") }))).toBe(
      "Nothing to restore: 1 file cannot be restored. The Timeline lists the reason for each.",
    );
    expect(nothingText(plan({ writes: 0 }))).toBe("Nothing to restore: the files already hold that content.");
  });
});

describe("progress (EXPERIENCE Restore progress)", () => {
  it("gives the title and the message", () => {
    expect(progressTitle(198)).toBe("Restoring 198 files");
    expect(progressTitle(1)).toBe("Restoring 1 file");
    expect(progressMessage(120, 198)).toBe("120 of 198");
    expect(progressMessage(1200, 2000)).toBe("1,200 of 2,000");
  });
});

describe("resultText (EXPERIENCE Restore done, with conflicts, current state not saved)", () => {
  it("says how many files were restored", () => {
    expect(resultText(198, [], "action")).toBe("Restored 198 files.");
    expect(resultText(1, [], "action")).toBe("Restored 1 file.");
  });

  it("gives the Restore with conflicts text by wording", () => {
    expect(resultText(198, paths(2, "conflict"), "restore")).toBe(
      "Restored 196 files. 2 were skipped because they changed since the plan or their last capture.",
    );
    expect(resultText(198, paths(2, "conflict"), "action")).toBe(
      "Restored 196 files. 2 were skipped because they changed after this action.",
    );
    expect(resultText(198, paths(1, "conflict"), "action")).toBe(
      "Restored 197 files. 1 was skipped because it changed after this action.",
    );
    expect(resultText(150, paths(1, "conflict"), "paused")).toBe(
      "Restored 149 files. 1 was skipped because it changed after protection was resumed.",
    );
  });

  it("gives the current state not saved text", () => {
    expect(resultText(198, paths(2, "quota_reached"), "restore")).toBe(
      "Restored 196 files. 2 were skipped because their current state could not be saved first (history quota reached).",
    );
    expect(resultText(2, paths(1, "unstable"), "action")).toBe(
      "Restored 1 file. 1 was skipped because its current state could not be saved first (still changing).",
    );
  });

  it("puts every kind of skip in the second sentence", () => {
    const skipped = [...paths(2, "conflict"), ...paths(1, "quota_reached"), ...paths(1, "permission_denied")];
    expect(resultText(198, skipped, "action")).toBe(
      "Restored 194 files. 2 were skipped because they changed after this action, 1 because its current state could not be saved first (history quota reached), 1 because it could not be restored (permission denied).",
    );
  });
});

describe("failedText (EXPERIENCE Restore failed)", () => {
  it("says where the restore stopped and why", () => {
    expect(failedText(120, 198, "restore apply: items 120 to 197: write data/x: no space left on device")).toBe(
      "Restore stopped at 120 of 198 files: the disk is full. Restored files stay restored; the rest are unchanged.",
    );
    expect(failedText(0, 1, undefined)).toBe(
      "Restore stopped at 0 of 1 file: unknown error. Restored files stay restored; the rest are unchanged.",
    );
  });

  it("gives a reason in words for the usual errors, else the error", () => {
    expect(failureReason("restore apply: items 1000 to 1199: syncfs: input/output error")).toBe("the disk reported a write error");
    expect(failureReason("rename x: read-only file system")).toBe("the disk is read-only");
    expect(failureReason("open x: permission denied")).toBe("permission denied");
    expect(failureReason("write x: disk quota exceeded")).toBe("the disk quota is reached");
    expect(failureReason("boom")).toBe("boom");
    expect(failureReason("")).toBe("unknown error");
  });
});

function record(over: Partial<RestoreRecord> = {}): RestoreRecord {
  return {
    ws: "ws1",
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
  };
}

describe("restoreRow (DESIGN Restore rows)", () => {
  it("shows a failed restore with Resume and Undo restore", () => {
    const r = restoreRow(record({ state: "failed", done: 120, error: "write: no space left on device" }), now);
    expect(r.label).toBe("Restore stopped at 120 of 198 files: the disk is full");
    expect(r.contextValue).toBe("restore.failed");
    expect(r.icon).toBe("reply");
    expect(r.color).toBe("problemsErrorIcon.foreground");
    expect(r.accessibility).toBe("15:44, restore stopped at 120 of 198 files: the disk is full");
  });

  it("offers Undo restore on a committed restore until an undo starts", () => {
    const r = restoreRow(record({ skipped: paths(2, "conflict") }), now);
    expect(r.label).toBe("Restored 196 files");
    expect(r.description).toBe("15:44 · 2 skipped");
    expect(r.contextValue).toBe("restore.committed");
    expect(restoreRow(record(), now).description).toBe("15:44");
    expect(restoreRow(record({ undone: true }), now).contextValue).toBe("restore");
    expect(restoreRow(record({ state: "failed", undone: true }), now).contextValue).toBe("restore");
    // A restore that wrote nothing has nothing to undo.
    expect(restoreRow(record({ total: 1, skipped: paths(1, "conflict") }), now).contextValue).toBe("restore");
  });

  it("spins while applying and says when the state is not known", () => {
    const r = restoreRow(record({ state: "applying", done: 120 }), now);
    expect(r.label).toBe("Restoring 120 of 198 files");
    expect(r.icon).toBe("sync~spin");
    expect(r.contextValue).toBe("restore");
    const unknown = restoreRow(record({ state: "unknown", done: 120 }), now);
    expect(unknown.label).toBe("Restore of 198 files: state not known, the background service did not answer");
    // Refresh Timeline checks again: the daemon's restore action shows once it was applied (review S3).
    expect(unknown.contextValue).toBe("restore.unknown");
    expect(restoreRow(record({ state: "rolled_back" }), now).label).toBe("Restore of 198 files rolled back");
  });
});

describe("skippedRow (DESIGN Restore rows)", () => {
  it("gives the conflict wording of the restore", () => {
    const s = { path: "src/auth.py", reason: "conflict" };
    expect(skippedRow(s, "action")).toEqual({ label: "src/auth.py", description: "changed after this action, skipped" });
    expect(skippedRow(s, "restore").description).toBe("changed since the plan or its last capture, skipped");
    expect(skippedRow(s, "paused").description).toBe("changed after protection was resumed, skipped");
  });

  it("gives the skipped-not-saved row", () => {
    expect(skippedRow({ path: "data/big.bin", reason: "quota_reached" }, "action")).toEqual({
      label: "data/big.bin",
      description: "current state could not be saved (history quota reached), skipped",
    });
    expect(skippedRow({ path: "x", reason: "permission_denied" }, "action").description).toBe("permission denied, skipped");
  });
});

describe("chooseItems (EXPERIENCE Choose files...)", () => {
  it("lists the items to pick, then the files that cannot be restored with their reason", () => {
    const p = plan({
      items_preview: [
        { path: "a", change: "write" },
        { path: "b", change: "delete" },
        { path: "big", change: "write" },
      ],
      uncovered: [{ path: "big", reason: "over_size" }],
      not_restorable: [
        { path: "c", reason: "changed_by_other_action" },
        { path: "d", reason: "missed_version" },
      ],
    });
    expect(chooseItems(p, "action", 32)).toEqual([
      { path: "a", description: "restore", pickable: true },
      { path: "b", description: "delete", pickable: true },
      { path: "big", description: "restore · current state cannot be saved first (over 32 MiB)", pickable: true },
      { path: "c", description: "changed after this action", pickable: false },
      { path: "d", description: "never captured", pickable: false },
    ]);
  });
});

describe("Restore to a copy (File History, T1.7.4)", () => {
  const at = new Date(2026, 11, 27, 15, 41, 58).getTime();

  it("suggests the file's name with the capture time before its extension, in its folder", () => {
    expect(copyPath("src/auth.py", at)).toBe("src/auth-2026-12-27-154158.py");
    expect(copyPath("Makefile", at)).toBe("Makefile-2026-12-27-154158");
    expect(copyPath("a/.env", at)).toBe("a/.env-2026-12-27-154158");
    expect(copyPath("a/archive.tar.gz", at)).toBe("a/archive.tar-2026-12-27-154158.gz");
  });

  it("accepts only a path inside the folder", () => {
    expect(copyPathProblem("src/auth-copy.py")).toBeUndefined();
    for (const bad of ["", "  ", "/etc/passwd", "../x", "a/../../x", "a/./b"]) {
      expect(copyPathProblem(bad), bad).toBe("Enter a path inside the folder, such as src/name-copy.py.");
    }
  });

  it("previews a copy with its path", () => {
    const p = {
      plan_id: "c",
      summary: { files: 1, bytes: 6, deletes: 0 },
      paused_action: false,
      items_preview: [{ path: "src/auth-copy.py", change: "write" as const }],
      not_restorable: [],
      uncovered: [],
    };
    const now = new Date(2026, 11, 27, 18, 0, 0).getTime();
    expect(previewText(p, { to: at, now, words: "restore", maxFileMiB: 32, copyTo: "src/auth-copy.py" }).message).toBe(
      "Restore a copy from 15:41:58 to src/auth-copy.py?",
    );
  });
});
