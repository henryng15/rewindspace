// The "Rewindspace: Pause Protection" and "Rewindspace: Resume Protection"
// commands (P1-FR-93, T1.7.8), and the message of a checkpoint or restore
// command that the daemon refuses with workspace_paused. Free of `vscode`;
// the extension passes callbacks for the UI.

import { RpcError } from "./daemon/rpc";
import {
  ErrorCode,
  Method,
  type WorkspacePauseParams,
  type WorkspacePauseResult,
  type WorkspaceResumeParams,
  type WorkspaceResumeResult,
  type WorkspaceStatusParams,
  type WorkspaceStatusResult,
} from "./protocol";
import type { Folder } from "./register";

export interface ResumeDeps {
  /** A daemon request; timeoutMs overrides the client's default of 5 s. */
  request<R>(method: string, params: unknown, timeoutMs?: number): Promise<R>;
  /** An information message with buttons; the button pressed, or undefined when dismissed. */
  info(message: string, buttons: readonly string[]): Promise<string | undefined>;
  error(message: string): void;
}

export interface PauseDeps extends ResumeDeps {
  /** The folders of the window. */
  folders(): readonly Folder[];
  /** The workspace id of a folder registered in this session (Registrar.workspaceId). */
  workspaceId(path: string): string | undefined;
  /** Whether the daemon connection is up. */
  connected(): boolean;
  /** Whether the folder was answered Protect (its registration may not have answered yet). */
  remembered(path: string): boolean;
  /** The path of the window folder that holds the active editor, if any. */
  activeFolder(): string | undefined;
  pick(folders: readonly Folder[], placeHolder: string): Promise<Folder | undefined>;
}

/** The commands that the daemon refuses with workspace_paused while protection is paused. */
export type PausedCommand = "checkpoint" | "restore";

/**
 * Pauses the folder of the active editor, or of the window, or the one
 * picked (EXPERIENCE: Pause Protection), and offers Resume.
 */
export async function pauseProtection(d: PauseDeps): Promise<void> {
  const target = await chooseFolder(d, "Pause protection of which folder?");
  if (target === undefined) return;
  try {
    await d.request<WorkspacePauseResult>(Method.WorkspacePause, {
      workspace_id: target.id,
    } satisfies WorkspacePauseParams);
  } catch (err) {
    d.error(
      err instanceof RpcError && (err.code === ErrorCode.RestoreApplying || err.code === ErrorCode.RestoreInProgress)
        ? `Rewindspace cannot pause protection for ${target.name} while a restore is being applied.`
        : `Rewindspace could not pause protection for ${target.name}: ${message(err)}`,
    );
    return;
  }
  // Not awaited: a toast that moves to the notification center never
  // answers, and the command must still finish (review nit 6).
  void d
    .info(`Protection paused for ${target.name}. New changes are not captured until you resume.`, ["Resume"])
    .then((answer) => (answer === "Resume" ? resume(d, target.name, target.id) : undefined));
}

/**
 * Resumes the folder chosen as for pauseProtection (EXPERIENCE: Resume
 * Protection), or the registered folder of workspaceId, which the
 * Timeline's Paused row passes.
 */
export async function resumeProtection(d: PauseDeps, workspaceId?: string): Promise<void> {
  const given = workspaceId === undefined ? undefined : d.folders().find((f) => d.workspaceId(f.path) === workspaceId);
  const target =
    given !== undefined && workspaceId !== undefined
      ? { name: given.name, id: workspaceId }
      : await chooseFolder(d, "Resume protection of which folder?");
  if (target !== undefined) await resume(d, target.name, target.id);
}

/**
 * The EXPERIENCE copy for a checkpoint or restore command that the daemon
 * refused with workspace_paused; undefined for any other error, which the
 * command reports in its own way.
 */
export function pausedRefusal(err: unknown, command: PausedCommand, name: string): string | undefined {
  if (!(err instanceof RpcError) || err.code !== ErrorCode.WorkspacePaused) return undefined;
  return command === "checkpoint"
    ? `Protection is paused for ${name}, so no checkpoint was created.`
    : `Protection is paused for ${name}. Resume it to restore files.`;
}

/**
 * Shows pausedRefusal's copy with Resume, which resumes the workspace the
 * error names. Returns false, showing nothing, for any other error. The
 * message is not awaited, so the command that failed can finish.
 */
export function showPausedRefusal(err: unknown, command: PausedCommand, name: string, d: ResumeDeps): boolean {
  const text = pausedRefusal(err, command, name);
  if (text === undefined) return false;
  const data = (err as RpcError).data as { workspace_id?: unknown } | undefined;
  const id = typeof data?.workspace_id === "string" ? data.workspace_id : undefined;
  void d
    .info(text, id === undefined ? [] : ["Resume"])
    .then((answer) => (answer === "Resume" && id !== undefined ? resume(d, name, id) : undefined))
    .catch((e: unknown) => {
      d.error(`Rewindspace could not resume protection for ${name}: ${message(e)}`);
    });
  return true;
}

/** Resumes a paused workspace; one that is not paused is left alone and said so (review nit 3). */
async function resume(d: ResumeDeps, name: string, id: string): Promise<void> {
  try {
    const s = await d.request<WorkspaceStatusResult>(Method.WorkspaceStatus, {
      workspace_id: id,
    } satisfies WorkspaceStatusParams);
    if (s.paused_at === undefined) {
      void d.info(`Protection is not paused for ${name}.`, []);
      return;
    }
    await d.request<WorkspaceResumeResult>(Method.WorkspaceResume, { workspace_id: id } satisfies WorkspaceResumeParams);
  } catch (err) {
    d.error(`Rewindspace could not resume protection for ${name}: ${message(err)}`);
    return;
  }
  void d.info(`Protection resumed for ${name}. Checking for changes made while paused.`, []);
}

/**
 * The folder a command acts on (EXPERIENCE: Pause Protection and Resume
 * Protection; Create Checkpoint, T1.7.9, chooses it the same way): the registered folder of the active editor; else, in a
 * multi-root window, the one picked from the registered folders; else the
 * window's folder. With no registered folder it says why: the daemon is
 * not reachable, a folder answered Protect is not registered yet (or its
 * registration failed), or no folder is protected (review nit 4).
 */
export async function chooseFolder(
  d: PauseDeps,
  placeHolder: string,
): Promise<{ name: string; id: string } | undefined> {
  const folders = d.folders();
  const registered = folders.filter((f) => d.workspaceId(f.path) !== undefined);
  if (registered.length === 0) {
    if (!d.connected()) d.error("Rewindspace cannot reach its background service. Try again in a moment.");
    else if (folders.some((f) => d.remembered(f.path))) {
      void d.info("Rewindspace has not started protecting the folders of this window yet.", []);
    } else void d.info("Rewindspace does not protect any folder of this window.", []);
    return undefined;
  }
  const active = d.activeFolder();
  let folder = registered.find((f) => f.path === active);
  if (folder === undefined) folder = folders.length > 1 ? await d.pick(registered, placeHolder) : registered[0];
  const id = folder === undefined ? undefined : d.workspaceId(folder.path);
  return folder === undefined || id === undefined ? undefined : { name: folder.name, id };
}

function message(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}
