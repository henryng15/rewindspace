import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { RpcError } from "../daemon/rpc";
import { ErrorCode, Method, type WorkspaceStatusResult } from "../protocol";
import { FIRST_SHOW_MS, POLL_MS, StatusTracker, timing } from "./tracker";

const ID_A = "a".repeat(32);
const ID_B = "b".repeat(32);

function st(over: Partial<WorkspaceStatusResult> = {}): WorkspaceStatusResult {
  return {
    state: "protected",
    reasons: [],
    lag_ms_p99: 300,
    queue_depth: 0,
    store_bytes: 0,
    quota_bytes: 0,
    unprotected: { excluded: 0, oversize: 0, unwatched_dirs: 0 },
    gaps_recent: 0,
    ...over,
  };
}

/** A daemon stand-in: answers workspace.status from `answers`, by id. */
function setup() {
  const answers = new Map<string, () => Promise<WorkspaceStatusResult>>();
  const calls: unknown[] = [];
  const changed = vi.fn();
  const request = vi.fn((method: string, params: unknown) => {
    expect(method).toBe(Method.WorkspaceStatus);
    calls.push(params);
    const id = (params as { workspace_id: string }).workspace_id;
    const answer = answers.get(id);
    return answer === undefined ? Promise.reject(new Error("no answer")) : answer();
  });
  const tracker = new StatusTracker({ request: request as never, changed });
  return { tracker, answers, calls, changed, request };
}

beforeEach(() => {
  vi.useFakeTimers();
});
afterEach(() => {
  vi.useRealTimers();
});

describe("StatusTracker", () => {
  it("asks workspace.status when a folder is tracked while connected, and on each connection", async () => {
    const { tracker, answers, calls, changed } = setup();
    answers.set(ID_A, () => Promise.resolve(st()));
    tracker.track("/w/app", ID_A);
    // Not connected yet: nothing is asked.
    expect(calls).toEqual([]);

    tracker.setConnection("connected");
    expect(tracker.reachable).toBe(true);
    await vi.advanceTimersByTimeAsync(0);
    expect(calls).toEqual([{ workspace_id: ID_A }]);
    expect(tracker.status("/w/app")?.state).toBe("protected");
    expect(changed).toHaveBeenCalled();

    answers.set(ID_B, () => Promise.resolve(st({ state: "catching_up" })));
    tracker.track("/w/lib", ID_B);
    await vi.advanceTimersByTimeAsync(0);
    expect(calls).toContainEqual({ workspace_id: ID_B });
    expect(tracker.status("/w/lib")?.state).toBe("catching_up");
    tracker.dispose();
  });

  it("never keeps a status from before the connection dropped", async () => {
    const { tracker, answers } = setup();
    answers.set(ID_A, () => Promise.resolve(st()));
    tracker.setConnection("connected");
    tracker.track("/w/app", ID_A);
    await vi.advanceTimersByTimeAsync(0);
    expect(tracker.status("/w/app")).toBeDefined();

    tracker.setConnection("not running");
    expect(tracker.reachable).toBe(false);
    expect(tracker.status("/w/app")).toBeUndefined();

    // A reconnect asks again before anything is shown.
    answers.set(ID_A, () => Promise.resolve(st({ state: "paused", paused_at: 5 })));
    tracker.setConnection("connected");
    expect(tracker.status("/w/app")).toBeUndefined();
    await vi.advanceTimersByTimeAsync(0);
    expect(tracker.status("/w/app")?.state).toBe("paused");
    tracker.dispose();
  });

  it("drops an answer that arrives after the connection dropped", async () => {
    const { tracker, answers } = setup();
    let resolve: (s: WorkspaceStatusResult) => void = () => undefined;
    answers.set(ID_A, () => new Promise((r) => (resolve = r)));
    tracker.setConnection("connected");
    tracker.track("/w/app", ID_A);
    tracker.setConnection("not running");
    resolve(st());
    await vi.advanceTimersByTimeAsync(0);
    expect(tracker.status("/w/app")).toBeUndefined();
    tracker.dispose();
  });

  it("takes status.changed for a tracked workspace and ignores other workspaces", async () => {
    const { tracker, answers, changed } = setup();
    answers.set(ID_A, () => Promise.resolve(st()));
    tracker.setConnection("connected");
    tracker.track("/w/app", ID_A);
    await vi.advanceTimersByTimeAsync(0);
    changed.mockClear();

    tracker.notify({ workspace_id: ID_A, ...st({ state: "paused", paused_at: 1766845320000 }) });
    expect(tracker.status("/w/app")).toMatchObject({ state: "paused", paused_at: 1766845320000 });
    expect(changed).toHaveBeenCalledOnce();

    tracker.notify({ workspace_id: ID_B, ...st({ state: "degraded" }) });
    expect(changed).toHaveBeenCalledOnce();
    tracker.dispose();
  });

  it("keeps a status.changed that arrives while an older answer is on its way", async () => {
    const { tracker, answers } = setup();
    let resolve: (s: WorkspaceStatusResult) => void = () => undefined;
    answers.set(ID_A, () => new Promise((r) => (resolve = r)));
    tracker.setConnection("connected");
    tracker.track("/w/app", ID_A);
    tracker.notify({ workspace_id: ID_A, ...st({ state: "paused", paused_at: 9 }) });
    resolve(st());
    await vi.advanceTimersByTimeAsync(0);
    expect(tracker.status("/w/app")?.state).toBe("paused");
    tracker.dispose();
  });

  it("asks again every POLL_MS while connected, for the lag and the usage", async () => {
    const { tracker, answers, calls } = setup();
    let lag = 100;
    answers.set(ID_A, () => Promise.resolve(st({ lag_ms_p99: lag })));
    tracker.setConnection("connected");
    tracker.track("/w/app", ID_A);
    await vi.advanceTimersByTimeAsync(0);
    expect(calls).toHaveLength(1);

    lag = 700;
    await vi.advanceTimersByTimeAsync(POLL_MS);
    expect(calls).toHaveLength(2);
    expect(tracker.status("/w/app")?.lag_ms_p99).toBe(700);

    tracker.setConnection("not running");
    await vi.advanceTimersByTimeAsync(3 * POLL_MS);
    expect(calls).toHaveLength(2);
    tracker.dispose();
  });

  it("forgets a workspace the daemon no longer knows", async () => {
    const { tracker, answers } = setup();
    answers.set(ID_A, () => Promise.resolve(st()));
    tracker.setConnection("connected");
    tracker.track("/w/app", ID_A);
    await vi.advanceTimersByTimeAsync(0);

    answers.set(ID_A, () => Promise.reject(new RpcError(ErrorCode.InvalidParams, "not registered")));
    await vi.advanceTimersByTimeAsync(POLL_MS);
    expect(tracker.status("/w/app")).toBeUndefined();
    expect(tracker.stale("/w/app")).toBe(false);
    tracker.dispose();
  });

  it("marks a status stale after two failed asks in a row, and fresh again after an answer (review S2)", async () => {
    const { tracker, answers, changed } = setup();
    answers.set(ID_A, () => Promise.resolve(st()));
    tracker.setConnection("connected");
    tracker.track("/w/app", ID_A);
    await vi.advanceTimersByTimeAsync(0);

    answers.set(ID_A, () => Promise.reject(new Error("request timed out")));
    await vi.advanceTimersByTimeAsync(POLL_MS);
    // One miss is kept: the next poll may answer.
    expect(tracker.stale("/w/app")).toBe(false);
    expect(tracker.status("/w/app")?.state).toBe("protected");

    changed.mockClear();
    await vi.advanceTimersByTimeAsync(POLL_MS);
    expect(tracker.stale("/w/app")).toBe(true);
    // Never shown as Protected from a status that no longer refreshes.
    expect(tracker.status("/w/app")).toBeUndefined();
    expect(changed).toHaveBeenCalled();

    answers.set(ID_A, () => Promise.resolve(st({ state: "degraded" })));
    await vi.advanceTimersByTimeAsync(POLL_MS);
    expect(tracker.stale("/w/app")).toBe(false);
    expect(tracker.status("/w/app")?.state).toBe("degraded");
    tracker.dispose();
  });

  it("polls at timing.pollMs, which a test can raise", async () => {
    const { tracker, answers, calls } = setup();
    answers.set(ID_A, () => Promise.resolve(st()));
    const saved = timing.pollMs;
    timing.pollMs = 3 * POLL_MS;
    try {
      tracker.setConnection("connected");
      tracker.track("/w/app", ID_A);
      await vi.advanceTimersByTimeAsync(POLL_MS);
      expect(calls).toHaveLength(1);
      await vi.advanceTimersByTimeAsync(2 * POLL_MS);
      expect(calls).toHaveLength(2);
    } finally {
      timing.pollMs = saved;
      tracker.dispose();
    }
  });

  it("untrack stops following a folder", async () => {
    const { tracker, answers } = setup();
    answers.set(ID_A, () => Promise.resolve(st()));
    tracker.setConnection("connected");
    tracker.track("/w/app", ID_A);
    await vi.advanceTimersByTimeAsync(0);
    tracker.untrack("/w/app");
    expect(tracker.status("/w/app")).toBeUndefined();
    tracker.notify({ workspace_id: ID_A, ...st() });
    expect(tracker.status("/w/app")).toBeUndefined();
    tracker.dispose();
  });

  it("is ready after FIRST_SHOW_MS, once every folder has a status, or once the service is not running", async () => {
    const { tracker, answers, changed } = setup();
    answers.set(ID_A, () => Promise.resolve(st()));
    expect(tracker.ready(["/w/app"])).toBe(false);
    tracker.setConnection("connected");
    tracker.track("/w/app", ID_A);
    expect(tracker.ready(["/w/app"])).toBe(false);
    await vi.advanceTimersByTimeAsync(0);
    expect(tracker.ready(["/w/app"])).toBe(true);
    // A folder with no status (not registered) waits for FIRST_SHOW_MS.
    expect(tracker.ready(["/w/app", "/w/other"])).toBe(false);
    changed.mockClear();
    await vi.advanceTimersByTimeAsync(FIRST_SHOW_MS);
    expect(tracker.ready(["/w/app", "/w/other"])).toBe(true);
    expect(changed).toHaveBeenCalled();
    tracker.dispose();

    const other = setup().tracker;
    other.setConnection("not running");
    expect(other.ready(["/w/app"])).toBe(true);
    other.dispose();
  });
});
