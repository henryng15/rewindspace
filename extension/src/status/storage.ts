// The rows of the Storage view (DESIGN.md, Storage view rows; P1-FR-74).
// Free of `vscode`.

import { formatBytes } from "../purge";
import { daysText, retention } from "./report";
import type { RootSummary } from "./text";

export interface StorageRow {
  label: string;
  description?: string;
  children?: StorageRow[];
}

function rowsOf(r: RootSummary, days: number): StorageRow[] {
  const s = r.status;
  if (s === undefined || !r.registered) return [{ label: r.reason ?? "This folder is not protected" }];
  const used =
    s.quota_bytes > 0 ? `Used ${formatBytes(s.store_bytes)} of ${formatBytes(s.quota_bytes)}` : `Used ${formatBytes(s.store_bytes)}`;
  const ret = retention(r, days);
  const retRow: StorageRow = { label: `Retention ${daysText(ret.days)}` };
  if (ret.shortened) retRow.description = "shortened to stay under the quota";
  return [{ label: used }, retRow];
}

/** The rows of the folders of the window; a multi-root window gets one parent row per folder. */
export function storageRows(roots: readonly RootSummary[], retentionDays: (path: string) => number): StorageRow[] {
  if (roots.length === 1 && roots[0] !== undefined) return rowsOf(roots[0], retentionDays(roots[0].path));
  return roots.map((r) => ({ label: r.name, children: rowsOf(r, retentionDays(r.path)) }));
}
