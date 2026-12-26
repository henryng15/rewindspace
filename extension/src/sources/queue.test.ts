import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { RpcError } from "../daemon/rpc";
import { ErrorCode, type EventsIngestParams } from "../protocol";
import { EventQueue, QUEUE_DEFAULTS, type QueueOptions, type SourceEvent } from "./queue";

const save = (path: string, at = 1000): SourceEvent => ({ kind: "save", event: { at_ms: at, path } });

/** A daemon that answers each call with what `answer` returns, recording the calls. */
function fakeDaemon(answer: (p: EventsIngestParams) => Promise<unknown> = () => Promise.resolve({})) {
  const calls: EventsIngestParams[] = [];
  return {
    calls,
    send: vi.fn((p: EventsIngestParams) => {
      calls.push(structuredClone(p));
      return answer(p);
    }),
  };
}

function queue(daemon: ReturnType<typeof fakeDaemon>, opts: Partial<QueueOptions> = {}): EventQueue {
  const q = new EventQueue({ send: daemon.send }, { ...QUEUE_DEFAULTS, ...opts });
  queues.push(q);
  return q;
}
const queues: EventQueue[] = [];

beforeEach(() => {
  vi.useFakeTimers();
});

afterEach(() => {
  for (const q of queues.splice(0)) q.dispose();
  vi.useRealTimers();
});

describe("EventQueue", () => {
  it("sends one call per folder after the flush delay, each list in order", async () => {
    const d = fakeDaemon();
    const q = queue(d);
    q.push("/a", save("x.go", 1));
    q.push("/b", save("y.go", 2));
    q.push("/a", { kind: "command", event: { id: "w-1", line: "make", cwd: ".", start_ms: 3 } });
    q.push("/a", save("z.go", 4));
    q.push("/a", { kind: "git", event: { at_ms: 5, repo: ".", branch: "main", commit: "" } });
    await vi.advanceTimersByTimeAsync(QUEUE_DEFAULTS.flushMs - 1);
    expect(d.calls).toHaveLength(0);
    await vi.advanceTimersByTimeAsync(1);
    expect(d.calls).toStrictEqual([
      {
        root: "/a",
        saves: [
          { at_ms: 1, path: "x.go" },
          { at_ms: 4, path: "z.go" },
        ],
        commands: [{ id: "w-1", line: "make", cwd: ".", start_ms: 3 }],
        git: [{ at_ms: 5, repo: ".", branch: "main", commit: "" }],
      },
      { root: "/b", saves: [{ at_ms: 2, path: "y.go" }] },
    ]);
    expect(q.size).toBe(0);
  });

  it("keeps at most `capacity` events while the daemon is away, dropping the oldest, and reports the drops per folder", async () => {
    let away = true;
    const d = fakeDaemon(() => (away ? Promise.reject(new Error("not connected to the background service")) : Promise.resolve({})));
    const q = queue(d, { capacity: 3 });
    for (let i = 1; i <= 5; i++) q.push(i === 1 ? "/b" : "/a", save(`f${String(i)}`, i));
    expect(q.size).toBe(3);
    expect(q.dropped).toBe(2);
    await vi.advanceTimersByTimeAsync(QUEUE_DEFAULTS.flushMs);
    // Nothing was lost to the failed call: it is tried again later.
    expect(q.size).toBe(3);
    away = false;
    await vi.advanceTimersByTimeAsync(QUEUE_DEFAULTS.retryMs);
    const last = d.calls.at(-1);
    expect(last).toStrictEqual({
      root: "/a",
      saves: [
        { at_ms: 3, path: "f3" },
        { at_ms: 4, path: "f4" },
        { at_ms: 5, path: "f5" },
      ],
      dropped: 1, // f2; the drop of f1 is reported with the next call for /b
    } satisfies EventsIngestParams);
  });

  it("counts a drop for the folder of the dropped event and sends it once", async () => {
    let away = true;
    const d = fakeDaemon(() => (away ? Promise.reject(new Error("timeout")) : Promise.resolve({})));
    const q = queue(d, { capacity: 2 });
    q.push("/b", save("old"));
    q.push("/a", save("x"));
    q.push("/a", save("y")); // drops /b's
    away = false;
    await vi.advanceTimersByTimeAsync(QUEUE_DEFAULTS.flushMs);
    expect(d.calls).toStrictEqual([
      {
        root: "/a",
        saves: [
          { at_ms: 1000, path: "x" },
          { at_ms: 1000, path: "y" },
        ],
      },
    ]);
    q.push("/b", save("new"));
    await vi.advanceTimersByTimeAsync(QUEUE_DEFAULTS.flushMs);
    expect(d.calls.at(-1)).toStrictEqual({ root: "/b", saves: [{ at_ms: 1000, path: "new" }], dropped: 1 });
    q.push("/b", save("newer"));
    await vi.advanceTimersByTimeAsync(QUEUE_DEFAULTS.flushMs);
    expect(d.calls.at(-1)).toStrictEqual({ root: "/b", saves: [{ at_ms: 1000, path: "newer" }] });
  });

  it("drops a call the daemon refused and goes on with the next folder", async () => {
    const d = fakeDaemon((p) =>
      p.root === "/unprotected"
        ? Promise.reject(new RpcError(ErrorCode.InvalidParams, "Invalid params: /unprotected is not a protected folder"))
        : Promise.resolve({}),
    );
    const q = queue(d);
    q.push("/unprotected", save("a"));
    q.push("/unprotected", save("b"));
    q.push("/ok", save("c"));
    await vi.advanceTimersByTimeAsync(QUEUE_DEFAULTS.flushMs);
    expect(d.calls.map((c) => c.root)).toStrictEqual(["/unprotected", "/ok"]);
    expect(q.rejected).toBe(2);
    expect(q.size).toBe(0);
    await vi.advanceTimersByTimeAsync(10 * QUEUE_DEFAULTS.retryMs);
    expect(d.calls).toHaveLength(2);
  });

  it("splits a folder's events into calls of at most batchMax events and batchBytes bytes", async () => {
    const d = fakeDaemon();
    const q = queue(d, { batchMax: 3, batchBytes: 200 });
    for (let i = 0; i < 7; i++) q.push("/a", save(`f${String(i)}`));
    await vi.advanceTimersByTimeAsync(QUEUE_DEFAULTS.flushMs);
    expect(d.calls.map((c) => c.saves?.length)).toStrictEqual([3, 3, 1]);

    d.calls.length = 0;
    const long = "x".repeat(150);
    q.push("/a", save(long));
    q.push("/a", save(long));
    await vi.advanceTimersByTimeAsync(QUEUE_DEFAULTS.flushMs);
    // Each event alone is over half the byte budget: one per call.
    expect(d.calls.map((c) => c.saves?.length)).toStrictEqual([1, 1]);
  });

  it("counts the byte budget in UTF-8 bytes, not UTF-16 units (review of T1.3.1)", async () => {
    const d = fakeDaemon();
    const q = queue(d, { batchBytes: 200 });
    // Each event is about 87 UTF-16 units of JSON but about 147 bytes of UTF-8.
    q.push("/a", save("é".repeat(60)));
    q.push("/a", save("é".repeat(60)));
    await vi.advanceTimersByTimeAsync(QUEUE_DEFAULTS.flushMs);
    expect(d.calls.map((c) => c.saves?.length)).toStrictEqual([1, 1]);
  });

  it("runs one call at a time and sends what arrives meanwhile after it", async () => {
    let release: (() => void) | undefined;
    const d = fakeDaemon(
      () =>
        new Promise<unknown>((resolve) => {
          release = () => {
            resolve({});
          };
        }),
    );
    const q = queue(d);
    q.push("/a", save("x"));
    await vi.advanceTimersByTimeAsync(QUEUE_DEFAULTS.flushMs);
    q.push("/a", save("y"));
    await vi.advanceTimersByTimeAsync(QUEUE_DEFAULTS.flushMs * 4);
    expect(d.calls).toHaveLength(1);
    expect(q.size).toBe(2);
    release?.();
    await vi.advanceTimersByTimeAsync(0);
    expect(d.calls).toHaveLength(2);
    release?.();
    await vi.advanceTimersByTimeAsync(0);
    expect(d.calls.map((c) => c.saves)).toStrictEqual([[{ at_ms: 1000, path: "x" }], [{ at_ms: 1000, path: "y" }]]);
    expect(q.size).toBe(0);
  });

  it("puts a failed call back in front, still bounded", async () => {
    let away = true;
    const d = fakeDaemon(() => (away ? Promise.reject(new Error("connection to the background service closed")) : Promise.resolve({})));
    const q = queue(d, { capacity: 3, batchMax: 2 });
    q.push("/a", save("1"));
    q.push("/a", save("2"));
    await vi.advanceTimersByTimeAsync(QUEUE_DEFAULTS.flushMs); // fails; "1" and "2" go back
    q.push("/a", save("3"));
    q.push("/a", save("4")); // the queue is full: "1" is dropped
    expect(q.size).toBe(3);
    expect(q.dropped).toBe(1);
    away = false;
    await vi.advanceTimersByTimeAsync(QUEUE_DEFAULTS.retryMs);
    expect(d.calls.slice(1).flatMap((c) => c.saves?.map((s) => s.path))).toStrictEqual(["2", "3", "4"]);
    expect(d.calls[1]?.dropped).toBe(1);
  });

  it("sends nothing after dispose", async () => {
    const d = fakeDaemon();
    const q = queue(d);
    q.push("/a", save("x"));
    q.dispose();
    q.push("/a", save("y"));
    await vi.advanceTimersByTimeAsync(10 * QUEUE_DEFAULTS.retryMs);
    expect(d.calls).toHaveLength(0);
  });
});
