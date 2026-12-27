// The "Rewindspace: Purge History" command (P1-FR-83). Free of `vscode`;
// the extension passes callbacks for the UI.

import { type HistoryPurgePrepareResult, type HistoryPurgeResult, Method } from "./protocol";

export interface Folder {
  name: string;
  path: string;
}

export interface PurgeDeps {
  folders(): readonly Folder[];
  pick(folders: readonly Folder[]): Promise<Folder | undefined>;
  request<R>(method: string, params: unknown, timeoutMs?: number): Promise<R>;
  /** A modal warning with one button; true when the user pressed it. */
  confirm(message: string, detail: string, button: string): Promise<boolean>;
  info(message: string): void;
  error(message: string): void;
  /** The history of a workspace was deleted (T1.7.4: its restore rows go). */
  purged?(workspaceId: string): void;
}

/** history.purge.prepare only reads; history.purge stops the capture and removes the history. */
export const PREPARE_TIMEOUT_MS = 30_000;
export const PURGE_TIMEOUT_MS = 10 * 60_000;

/** Asks which folder, shows what will be deleted, and deletes only after the modal's button. */
export async function purgeHistory(deps: PurgeDeps): Promise<void> {
  const folders = deps.folders();
  const folder = folders.length > 1 ? await deps.pick(folders) : folders[0];
  if (folders.length === 0) {
    deps.error("Open a folder to delete its history.");
    return;
  }
  if (folder === undefined) return;
  try {
    const prepared = await deps.request<HistoryPurgePrepareResult>(
      Method.HistoryPurgePrepare,
      { root: folder.path },
      PREPARE_TIMEOUT_MS,
    );
    const target = prepared.workspaces[0];
    if (target === undefined) throw new Error(`${folder.path} is not a protected folder`);
    const confirmed = await deps.confirm(
      `Delete all history for ${folder.name}?`,
      `${formatBytes(prepared.bytes)} of versions will be deleted. This cannot be undone.`,
      "Delete history",
    );
    if (!confirmed) return;
    await deps.request<HistoryPurgeResult>(
      Method.HistoryPurge,
      { workspace_id: target.workspace_id, confirm_token: prepared.confirm_token },
      PURGE_TIMEOUT_MS,
    );
    deps.purged?.(target.workspace_id);
  } catch (err) {
    deps.error(`Rewindspace could not delete history: ${err instanceof Error ? err.message : String(err)}`);
    return;
  }
  deps.info(`Deleted all history for ${folder.name}. Files in the folder were not changed.`);
}

/** Sizes as EXPERIENCE writes them: "1.2 GiB", "340.0 MiB". */
export function formatBytes(n: number): string {
  if (n < 1024) return `${String(n)} ${n === 1 ? "byte" : "bytes"}`;
  const units = ["KiB", "MiB", "GiB", "TiB"];
  let v = n / 1024;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v.toFixed(1)} ${units[i] ?? "TiB"}`;
}
