import { describe, expect, it } from "vitest";

import type { WorkspaceStatusResult } from "../protocol";
import { storageRows } from "./storage";
import { summarize } from "./text";

const GiB = 1024 ** 3;
const NOW = new Date(2026, 11, 27, 15, 30, 0);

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

const sum = (name: string, status?: WorkspaceStatusResult, reachable = true) =>
  summarize({ name, path: `/w/${name}`, status }, reachable, NOW);

describe("storageRows (DESIGN Storage view rows, P1-FR-74)", () => {
  it("shows Used and Retention for one folder", () => {
    expect(storageRows([sum("app", st())], () => 7)).toEqual([{ label: "Used 1.2 GiB of 5.0 GiB" }, { label: "Retention 7 days" }]);
    expect(storageRows([sum("app", st({ quota_bytes: 0 }))], () => 1)).toEqual([
      { label: "Used 1.2 GiB" },
      { label: "Retention 1 day" },
    ]);
  });

  it("shows a retention the quota shortened", () => {
    const short = st({ reasons: [{ cause: "retention_shortened", count: 3 }] });
    expect(storageRows([sum("app", short)], () => 7)).toEqual([
      { label: "Used 1.2 GiB of 5.0 GiB" },
      { label: "Retention 3 days", description: "shortened to stay under the quota" },
    ]);
  });

  it("explains a folder with no status instead of showing numbers", () => {
    expect(storageRows([sum("app")], () => 7)).toEqual([{ label: "This folder is not protected" }]);
    expect(storageRows([sum("app", st(), false)], () => 7)).toEqual([{ label: "Background service not reachable" }]);
  });

  it("gives one parent row per folder of a multi-root window", () => {
    expect(storageRows([sum("app", st()), sum("lib")], (p) => (p === "/w/app" ? 14 : 7))).toEqual([
      { label: "app", children: [{ label: "Used 1.2 GiB of 5.0 GiB" }, { label: "Retention 14 days" }] },
      { label: "lib", children: [{ label: "This folder is not protected" }] },
    ]);
  });

  it("is empty with no folder open", () => {
    expect(storageRows([], () => 7)).toEqual([]);
  });
});
