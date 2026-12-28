import { Duplex } from "node:stream";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { ErrorCode, Method, PROTOCOL_VERSION } from "../protocol";
import { DaemonClient, type ClientDeps, type DaemonState } from "./client";
import { NotSentError } from "./rpc";
import type { SpawnedDaemon } from "./spawn";

// A fake daemon end of one connection. It answers hello and status, or
// fails hello with a protocol mismatch.
function fakeConnection(
  opts: { mismatch?: boolean; onHello?: (params: unknown) => void; helloDelayMs?: number } = {},
): Duplex {
  const socket: Duplex = new Duplex({
    read() {
      // Replies are pushed from write().
    },
    write(chunk: Buffer, _encoding, callback) {
      for (const line of chunk.toString("utf8").split("\n")) {
        if (line === "") continue;
        const req = JSON.parse(line) as { id: number; method: string; params: unknown };
        let reply: unknown;
        if (req.method === Method.Hello && opts.mismatch) {
          reply = {
            jsonrpc: "2.0",
            id: req.id,
            error: { code: ErrorCode.ProtocolMismatch, message: "protocol_mismatch", data: { daemon_protocol: 2, client_protocol: 1 } },
          };
        } else if (req.method === Method.Hello) {
          opts.onHello?.(req.params);
          reply = { jsonrpc: "2.0", id: req.id, result: { daemon_version: "dev", protocol: 1, capabilities: [] } };
        } else {
          reply = { jsonrpc: "2.0", id: req.id, result: { daemon_version: "dev", protocol: 1, uptime_ms: 1, pid: 42 } };
        }
        const out = JSON.stringify(reply) + "\n";
        if (req.method === Method.Hello && opts.helloDelayMs !== undefined) {
          setTimeout(() => socket.push(out), opts.helloDelayMs);
        } else {
          socket.push(out);
        }
      }
      callback();
    },
  });
  return socket;
}

const never = new Promise<number | null>(() => undefined);
const child = (exited: Promise<number | null> = never): SpawnedDaemon => ({ pid: 1234, exited });

interface Harness {
  client: DaemonClient;
  states: DaemonState[];
  errors: string[];
  connectTimes: number[];
  spawnTimes: number[];
}

function harness(connect: () => Duplex | undefined, spawn: () => SpawnedDaemon = () => child()): Harness {
  const h: Harness = { states: [], errors: [], connectTimes: [], spawnTimes: [] } as unknown as Harness;
  const deps: ClientDeps = {
    connect: () => {
      h.connectTimes.push(Date.now());
      return Promise.resolve(connect());
    },
    spawn: () => {
      h.spawnTimes.push(Date.now());
      return spawn();
    },
    onState: (s) => h.states.push(s),
    onError: (m) => h.errors.push(m),
  };
  h.client = new DaemonClient("1.2.3", deps);
  return h;
}

const diffs = (xs: number[]) => xs.slice(1).map((x, i) => x - (xs[i] ?? 0));

let clients: DaemonClient[] = [];
beforeEach(() => {
  vi.useFakeTimers();
  clients = [];
});
afterEach(() => {
  for (const c of clients) c.dispose();
  vi.useRealTimers();
});
function start(h: Harness): Harness {
  clients.push(h.client);
  h.client.start();
  return h;
}

describe("DaemonClient hello", () => {
  it("connects to a running daemon without spawning and says hello", async () => {
    const hellos: unknown[] = [];
    const h = start(harness(() => fakeConnection({ onHello: (p) => hellos.push(p) }), () => {
      throw new Error("must not spawn");
    }));
    await vi.advanceTimersByTimeAsync(0);

    expect(h.states).toEqual(["connected"]);
    expect(h.client.state).toBe("connected");
    expect(hellos).toEqual([{ client: "vscode", client_version: "1.2.3", protocol: PROTOCOL_VERSION }]);
    await expect(h.client.request(Method.Status, {})).resolves.toMatchObject({ pid: 42 });
  });

  it("stops and explains a protocol mismatch without retrying", async () => {
    const h = start(harness(() => fakeConnection({ mismatch: true })));
    await vi.advanceTimersByTimeAsync(0);

    expect(h.states).toEqual(["not running"]);
    expect(h.errors).toEqual([
      "Rewindspace cannot use its background service: protocol mismatch: the background service speaks protocol 2, this extension speaks protocol 1",
    ]);
    await vi.advanceTimersByTimeAsync(60_000);
    expect(h.connectTimes).toHaveLength(1);
  });

  it("rejects request() while not connected", async () => {
    const h = start(harness(() => undefined, () => child(Promise.resolve(1))));
    await vi.advanceTimersByTimeAsync(200);
    await expect(h.client.request(Method.Status, {})).rejects.toThrow("not connected");
    await expect(h.client.request(Method.Status, {})).rejects.toBeInstanceOf(NotSentError);
  });
});

describe("DaemonClient reconnect backoff (P0-FR-06)", () => {
  it("retries after 250 ms doubling to 8 s, says hello again and resets to 250 ms", async () => {
    let hellos = 0;
    const sockets: Duplex[] = [];
    let calls = 0;
    const h = start(harness(() => {
      calls++;
      // 1st connect works, 2nd-7th are refused, 8th and 9th work.
      if (calls === 1 || calls >= 8) {
        const s = fakeConnection({ onHello: () => hellos++ });
        sockets.push(s);
        return s;
      }
      return undefined;
    }, () => {
      throw new Error("reconnect must not spawn");
    }));
    await vi.advanceTimersByTimeAsync(0);
    expect(h.client.state).toBe("connected");

    const drop1 = Date.now();
    sockets[0]?.destroy();
    await vi.advanceTimersByTimeAsync(0);
    expect(h.client.state).toBe("not running");

    await vi.advanceTimersByTimeAsync(250 + 500 + 1000 + 2000 + 4000 + 8000 + 8000);
    expect(h.connectTimes).toHaveLength(8);
    expect(diffs([drop1, ...h.connectTimes.slice(1)])).toEqual([250, 500, 1000, 2000, 4000, 8000, 8000]);
    expect(h.client.state).toBe("connected");
    expect(hellos).toBe(2);

    const drop2 = Date.now();
    sockets[1]?.destroy();
    await vi.advanceTimersByTimeAsync(250);
    expect(h.connectTimes).toHaveLength(9);
    expect((h.connectTimes[8] ?? 0) - drop2).toBe(250);
    expect(hellos).toBe(3);
    expect(h.states).toEqual(["connected", "not running", "connected", "not running", "connected"]);
  });

  it("treats a connection that closes during hello as a drop, without resetting the delay", async () => {
    let first: Duplex | undefined;
    const h = start(harness(() => {
      if (first === undefined) {
        first = fakeConnection();
        return first;
      }
      // Later connects accept, then close before answering hello.
      const s: Duplex = new Duplex({
        read() {
          // Never answers.
        },
        write(_chunk, _encoding, callback) {
          callback();
          s.destroy();
        },
      });
      return s;
    }));
    await vi.advanceTimersByTimeAsync(0);
    expect(h.client.state).toBe("connected");

    const drop = Date.now();
    first?.destroy();
    await vi.advanceTimersByTimeAsync(250 + 500 + 1000);
    expect(diffs([drop, ...h.connectTimes.slice(1)])).toEqual([250, 500, 1000]);
    expect(h.client.state).toBe("not running");
    expect(h.states).toEqual(["connected", "not running"]);
  });

  it("stops retrying after dispose", async () => {
    const h = start(harness(() => undefined, () => child(Promise.resolve(1))));
    await vi.advanceTimersByTimeAsync(1000);
    const n = h.connectTimes.length;
    h.client.dispose();
    await vi.advanceTimersByTimeAsync(60_000);
    expect(h.connectTimes).toHaveLength(n);
  });
});

describe("DaemonClient restart (T1.7.6, the Restart button)", () => {
  it("spawns again at once after the daemon stopped, then connects", async () => {
    let up = true;
    let sock: Duplex | undefined;
    const h = start(harness(() => {
      if (!up) return undefined;
      sock = fakeConnection();
      return sock;
    }));
    await vi.advanceTimersByTimeAsync(0);
    expect(h.client.state).toBe("connected");
    up = false;
    sock?.destroy();
    await vi.advanceTimersByTimeAsync(10_000);
    expect(h.client.state).toBe("not running");
    expect(h.spawnTimes).toHaveLength(0);

    const pressed = Date.now();
    h.client.restart();
    await vi.advanceTimersByTimeAsync(0);
    expect(h.spawnTimes).toEqual([pressed]);
    expect(h.client.state).toBe("starting");
    up = true;
    await vi.advanceTimersByTimeAsync(100);
    expect(h.client.state).toBe("connected");
    expect(h.states).toEqual(["connected", "not running", "starting", "connected"]);
  });

  it("forgets a press made while the loop was already reconnecting, so a later drop only reconnects (review nit 1)", async () => {
    let calls = 0;
    let sock: Duplex | undefined;
    const h = start(harness(() => {
      calls++;
      // 1st connect works; 2nd answers hello only after 1 s; later ones find no daemon.
      if (calls === 1) sock = fakeConnection();
      else if (calls === 2) sock = fakeConnection({ helloDelayMs: 1000 });
      else return undefined;
      return sock;
    }));
    await vi.advanceTimersByTimeAsync(0);
    expect(h.client.state).toBe("connected");
    sock?.destroy();
    await vi.advanceTimersByTimeAsync(250);
    // The second connect is saying hello: still not running.
    expect(calls).toBe(2);
    expect(h.client.state).toBe("not running");
    h.client.restart();
    await vi.advanceTimersByTimeAsync(1000);
    expect(h.client.state).toBe("connected");

    sock?.destroy();
    await vi.advanceTimersByTimeAsync(10_000);
    expect(h.client.state).toBe("not running");
    expect(h.spawnTimes).toHaveLength(0);
  });

  it("starts the ended loop again after a protocol mismatch, which tells why if it still fails (review nit 1)", async () => {
    let mismatch = true;
    const h = start(harness(() => fakeConnection({ mismatch })));
    await vi.advanceTimersByTimeAsync(0);
    expect(h.states).toEqual(["not running"]);
    expect(h.errors).toHaveLength(1);

    h.client.restart();
    await vi.advanceTimersByTimeAsync(0);
    expect(h.errors).toHaveLength(2);
    expect(h.errors[1]).toMatch(/^Rewindspace cannot use its background service: protocol mismatch/);
    expect(h.client.state).toBe("not running");

    mismatch = false;
    h.client.restart();
    await vi.advanceTimersByTimeAsync(0);
    expect(h.client.state).toBe("connected");
  });

  it("does nothing while connected", async () => {
    const h = start(harness(() => fakeConnection()));
    await vi.advanceTimersByTimeAsync(0);
    h.client.restart();
    await vi.advanceTimersByTimeAsync(1000);
    expect(h.spawnTimes).toHaveLength(0);
    expect(h.states).toEqual(["connected"]);
  });
});

describe("DaemonClient spawn and ready wait (P0-FR-05)", () => {
  it("spawns when no daemon answers, shows starting, then polls every 100 ms", async () => {
    let calls = 0;
    const h = start(harness(() => (++calls > 11 ? fakeConnection() : undefined)));
    await vi.advanceTimersByTimeAsync(0);
    expect(h.states).toEqual(["starting"]);
    expect(h.spawnTimes).toHaveLength(1);

    await vi.advanceTimersByTimeAsync(1100);
    expect(h.states).toEqual(["starting", "connected"]);
    // First connect at activation, then 11 polls 100 ms apart after the spawn.
    expect(h.connectTimes).toHaveLength(12);
    expect(diffs(h.connectTimes.slice(1))).toEqual(Array<number>(10).fill(100));
    expect((h.connectTimes[1] ?? 0) - (h.spawnTimes[0] ?? 0)).toBe(100);
  });

  it("gives up waiting after 5 s, shows not running and keeps reconnecting without a second spawn", async () => {
    const h = start(harness(() => undefined));
    await vi.advanceTimersByTimeAsync(4999);
    expect(h.client.state).toBe("starting");
    await vi.advanceTimersByTimeAsync(1);
    expect(h.client.state).toBe("not running");
    expect(h.connectTimes).toHaveLength(1 + 50);

    await vi.advanceTimersByTimeAsync(250);
    expect(h.connectTimes).toHaveLength(52);
    await vi.advanceTimersByTimeAsync(60_000);
    expect(h.spawnTimes).toHaveLength(1);
    expect(h.states).toEqual(["starting", "not running"]);
  });

  it("stops waiting when the spawned daemon fails and reports its exit code", async () => {
    const h = start(harness(() => undefined, () => child(Promise.resolve(1))));
    await vi.advanceTimersByTimeAsync(100);
    expect(h.client.state).toBe("not running");
    expect(h.errors).toEqual(["Rewindspace could not start its background service (exit code 1)."]);
    await vi.advanceTimersByTimeAsync(60_000);
    expect(h.spawnTimes).toHaveLength(1);
  });

  it("reports nothing when disposed while waiting for a spawned daemon", async () => {
    let exit: (code: number) => void = () => undefined;
    const h = start(harness(() => undefined, () => child(new Promise((r) => (exit = r)))));
    await vi.advanceTimersByTimeAsync(50);
    h.client.dispose();
    exit(1);
    await vi.advanceTimersByTimeAsync(60_000);
    expect(h.errors).toEqual([]);
    expect(h.states).toEqual(["starting"]);
    expect(h.connectTimes).toHaveLength(1);
  });

  it("reports a daemon that could not be run at all", async () => {
    const h = start(harness(() => undefined, () => child(Promise.resolve(null))));
    await vi.advanceTimersByTimeAsync(100);
    expect(h.errors).toEqual(["Rewindspace could not start its background service (it did not start)."]);
  });

  it("treats exit 3 as another daemon still holding the lock: stays starting and respawns with backoff", async () => {
    // Spawns 1-3 exit 3 (an old daemon is still shutting down); spawn 4 binds.
    let spawns = 0;
    let bound = false;
    const h = start(harness(
      () => (bound ? fakeConnection() : undefined),
      () => {
        spawns++;
        if (spawns < 4) return child(Promise.resolve(3));
        bound = true;
        return child();
      },
    ));
    await vi.advanceTimersByTimeAsync(10_000);

    expect(h.spawnTimes).toHaveLength(4);
    // Each exit is seen at the next 100 ms poll, then the backoff delay runs.
    expect(diffs(h.spawnTimes)).toEqual([100 + 250, 100 + 500, 100 + 1000]);
    expect(h.states).toEqual(["starting", "connected"]);
    expect(h.errors).toEqual([]);
  });

  it("connects to the daemon that won the lock when its own spawn exits 3", async () => {
    // Two windows race: the other window's daemon binds 300 ms later.
    const t0 = Date.now();
    const h = start(harness(
      () => (Date.now() - t0 >= 300 ? fakeConnection() : undefined),
      () => child(Promise.resolve(3)),
    ));
    await vi.advanceTimersByTimeAsync(1000);
    expect(h.client.state).toBe("connected");
    expect(h.states).toEqual(["starting", "connected"]);
  });
});
