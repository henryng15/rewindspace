// The protection summary of a Timeline action (P1-FR-41, T1.4.6). Free of
// `vscode`; the Timeline view (T1.7.2) shows its text as the action's badge.

import { type TimelineAction } from "./protocol";

/**
 * The badge text of the action's protection summary: restorable files out of the
 * action's files, or undefined while the daemon has not computed it yet
 * ("not known yet": no badge).
 */
export function protectionBadge(a: TimelineAction): string | undefined {
  return a.restorable === undefined ? undefined : `${String(a.restorable)}/${String(a.files)}`;
}
