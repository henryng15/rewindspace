// The "Rewindspace: Create Checkpoint" command (P1-FR-45, T1.7.9). Free of
// `vscode`; the extension passes callbacks for the UI.

import { type PauseDeps, chooseFolder, showPausedRefusal } from "./pause";
import {
  type BarrierGap,
  type CheckpointCreateParams,
  type CheckpointCreateResult,
  Method,
} from "./protocol";
import { LEVEL_WORDS } from "./timeline";

export interface CheckpointDeps extends PauseDeps {
  /** An InputBox; the text entered, or undefined when dismissed. */
  input(prompt: string, placeHolder: string): Promise<string | undefined>;
  warn(message: string): void;
  /** Asks the Timeline for its newest rows, so the checkpoint row shows at once. */
  refresh(): Promise<void>;
  /** Runs task, the checkpoint.create request, under a progress notification titled title. */
  progress(title: string, task: () => Promise<CheckpointCreateResult>): Promise<CheckpointCreateResult>;
  /** The workspace ids with a checkpoint.create in flight, shared by every run of the command. */
  inFlight: Set<string>;
}

/**
 * The client timeout of checkpoint.create. The daemon runs the barrier for
 * up to 5 s before it stores the checkpoint, so the client's default of 5 s
 * would give up on every barrier that runs to its deadline (review B1).
 */
const CHECKPOINT_CREATE_TIMEOUT_MS = 30_000;

/** EXPERIENCE Barrier gap: at most this many gap lines, then `and {n} more`. */
const MAX_GAP_LINES = 5;

/**
 * Creates a checkpoint of the folder chosen as Pause Protection chooses it,
 * with the label entered, and says its level. The daemon checks the label
 * (trimmed, at most 256 bytes, no control character) and its reason is
 * shown when it refuses one. A run for a folder that already has one in
 * flight is ignored (review nit 2). Its message is not awaited, so the
 * command finishes once the Timeline shows the checkpoint row.
 */
export async function createCheckpoint(d: CheckpointDeps): Promise<void> {
  const target = await chooseFolder(d, "Create a checkpoint of which folder?");
  if (target === undefined || d.inFlight.has(target.id)) return;
  const label = await d.input(`Label of the checkpoint of ${target.name} (optional)`, "For example: before the refactor");
  if (label === undefined || d.inFlight.has(target.id)) return;
  let r: CheckpointCreateResult;
  d.inFlight.add(target.id);
  try {
    r = await d.progress(`Creating a checkpoint of ${target.name}...`, () =>
      d.request<CheckpointCreateResult>(
        Method.CheckpointCreate,
        { workspace_id: target.id, label } satisfies CheckpointCreateParams,
        CHECKPOINT_CREATE_TIMEOUT_MS,
      ),
    );
  } catch (err) {
    if (!showPausedRefusal(err, "checkpoint", target.name, d)) {
      d.error(`Rewindspace could not create a checkpoint for ${target.name}: ${err instanceof Error ? err.message : String(err)}`);
    }
    return;
  } finally {
    d.inFlight.delete(target.id);
  }
  const trimmed = label.trim();
  const created = trimmed === "" ? `Created a checkpoint for ${target.name}.` : `Created checkpoint "${trimmed}" for ${target.name}.`;
  // L2 only when the barrier held (spec section 2, T1.7.2); L1 otherwise.
  if (r.barrier_ok) void d.info(`${created} Level: ${LEVEL_WORDS[2]}.`, []);
  else d.warn([`${created} Level: ${LEVEL_WORDS[1]}.`, ...gapLines(r.gaps, target.name)].join(" "));
  await d.refresh();
}

/**
 * The EXPERIENCE Barrier gap copy, one line per gap, at most MAX_GAP_LINES,
 * then `and {n} more.` A gap on the folder root (path ".") names the folder
 * (review nit 1).
 */
function gapLines(gaps: readonly BarrierGap[], name: string): string[] {
  const lines = gaps.slice(0, MAX_GAP_LINES).map((g) => `Checkpoint incomplete: ${gapText(g, name)}.`);
  if (gaps.length > MAX_GAP_LINES) lines.push(`and ${String(gaps.length - MAX_GAP_LINES)} more.`);
  return lines;
}

function gapText(g: BarrierGap, name: string): string {
  const p = g.path === "." ? name : (g.path ?? "");
  switch (g.reason) {
    case "timeout":
      return "the workspace was not fully checked in time";
    case "permission_denied":
      return `${p} could not be read (permission denied)`;
    case "scan_failed":
      return `${p} could not be scanned`;
    case "unsupported_filesystem":
      return `${p} is on an unsupported filesystem (${g.fs_type ?? "unknown"})`;
    case "young":
      return `${p} changed moments ago and could not be checked again in time`;
  }
}
