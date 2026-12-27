// Keeps the workspace.status of each registered folder of the window
// (T1.7.5): asked when a folder is tracked and on each connection, updated
// by status.changed, and asked again every POLL_MS for the lag and the
// usage, which status.changed does not send. Free of `vscode`.

import type { DaemonState } from "../daemon/client";
import { RpcError } from "../daemon/rpc";
import { ErrorCode, Method, type StatusChangedParams, type WorkspaceStatusResult } from "../protocol";

/** How often workspace.status is asked (provisional). */
export const POLL_MS = 5000;
/** The poll period in use; a field so tests can raise it. */
export const timing = { pollMs: POLL_MS };
/** Failed asks in a row after which a status no longer counts (DESIGN: never Protected from cached state). */
export const STALE_AFTER = 2;
/** How long the status bar stays hidden after activation while statuses are missing (DESIGN). */
export const FIRST_SHOW_MS = 2000;

export interface TrackerDeps {
  request<R>(method: string, params: unknown): Promise<R>;
  /** Called after anything shown may have changed. */
  changed(): void;
}

export class StatusTracker {
  /** Workspace id by folder path. */
  private readonly ids = new Map<string, string>();
  /** Status by workspace id, of the current connection only. */
  private readonly statuses = new Map<string, WorkspaceStatusResult>();
  /** Bumped by every status taken for an id, so an older answer never replaces a newer one. */
  private readonly gens = new Map<string, number>();
  /** Failed asks in a row, by workspace id. */
  private readonly misses = new Map<string, number>();
  private state: DaemonState | undefined;
  /** Bumped on every connection change; an answer of an older connection is dropped. */
  private session = 0;
  private waited = false;
  private readonly firstShow: ReturnType<typeof setTimeout>;
  private poll: ReturnType<typeof setInterval> | undefined;

  constructor(private readonly deps: TrackerDeps) {
    this.firstShow = setTimeout(() => {
      this.waited = true;
      this.deps.changed();
    }, FIRST_SHOW_MS);
  }

  /** True while connected to the background service. */
  get reachable(): boolean {
    return this.state === "connected";
  }

  setConnection(state: DaemonState): void {
    if (state === this.state) return;
    this.state = state;
    this.session++;
    this.statuses.clear();
    this.misses.clear();
    clearInterval(this.poll);
    this.poll = undefined;
    if (state === "connected") {
      this.poll = setInterval(() => {
        this.refreshAll();
      }, timing.pollMs);
      this.refreshAll();
    }
    this.deps.changed();
  }

  /** Follows the folder at path, registered as workspaceId. */
  track(path: string, workspaceId: string): void {
    const old = this.ids.get(path);
    if (old !== undefined && old !== workspaceId) this.statuses.delete(old);
    this.ids.set(path, workspaceId);
    if (this.reachable) this.refresh(workspaceId);
  }

  untrack(path: string): void {
    const id = this.ids.get(path);
    if (id === undefined) return;
    this.ids.delete(path);
    if (![...this.ids.values()].includes(id)) this.statuses.delete(id);
    this.deps.changed();
  }

  /** A status.changed notification. */
  notify(p: StatusChangedParams): void {
    if (!this.reachable || ![...this.ids.values()].includes(p.workspace_id)) return;
    this.take(p.workspace_id, p);
  }

  /** The last status of the folder at path, never one from before the current connection. */
  status(path: string): WorkspaceStatusResult | undefined {
    const id = this.ids.get(path);
    return id === undefined || this.stale(path) ? undefined : this.statuses.get(id);
  }

  /** True while the status of the folder at path no longer refreshes (review S2). */
  stale(path: string): boolean {
    const id = this.ids.get(path);
    return id !== undefined && (this.misses.get(id) ?? 0) >= STALE_AFTER;
  }

  /**
   * Whether the status bar may show: FIRST_SHOW_MS after the tracker was
   * made, once the service is known not to run, or once every folder of
   * paths has a status.
   */
  ready(paths: readonly string[]): boolean {
    if (this.waited || this.state === "not running") return true;
    return this.reachable && paths.length > 0 && paths.every((p) => this.status(p) !== undefined);
  }

  dispose(): void {
    clearTimeout(this.firstShow);
    clearInterval(this.poll);
    this.poll = undefined;
    this.session++;
  }

  private refreshAll(): void {
    for (const id of new Set(this.ids.values())) this.refresh(id);
  }

  private refresh(id: string): void {
    const session = this.session;
    const gen = this.gens.get(id) ?? 0;
    this.deps.request<WorkspaceStatusResult>(Method.WorkspaceStatus, { workspace_id: id }).then(
      (s) => {
        if (this.current(session, id) && (this.gens.get(id) ?? 0) === gen) this.take(id, s);
      },
      (err: unknown) => {
        if (!this.current(session, id)) return;
        // A workspace the daemon no longer knows (purged, or unregistered
        // and deleted) is shown as not protected.
        if (err instanceof RpcError && err.code === ErrorCode.InvalidParams) {
          this.statuses.delete(id);
          this.misses.delete(id);
          this.deps.changed();
          return;
        }
        // Other errors (a timeout of a daemon that hangs with its socket
        // open) keep the last status for one miss; after STALE_AFTER in a
        // row the folder is shown as not reachable.
        const n = (this.misses.get(id) ?? 0) + 1;
        this.misses.set(id, n);
        if (n === STALE_AFTER) this.deps.changed();
      },
    );
  }

  private current(session: number, id: string): boolean {
    return session === this.session && [...this.ids.values()].includes(id);
  }

  private take(id: string, s: WorkspaceStatusResult): void {
    this.gens.set(id, (this.gens.get(id) ?? 0) + 1);
    this.misses.delete(id);
    this.statuses.set(id, s);
    this.deps.changed();
  }
}
