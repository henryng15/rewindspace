// Node integration tests against the real Go daemon (phase-0 section 6):
// spawn through the extension's spawn code, detach, reconnect, and the
// exit-3 window. They build cmd/rewindspaced with `go build`, so they need
// Go on PATH; without it they are skipped with a message.
import { spawn, spawnSync } from "node:child_process";
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, readlinkSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import * as path from "node:path";
import { fileURLToPath } from "node:url";
import { buildSync } from "esbuild";
import type { ExtensionContext } from "vscode";
import { afterAll, afterEach, beforeAll, describe, expect, it, vi } from "vitest";

import { activate } from "../extension";

import { Method, PROTOCOL_VERSION, type HelloResult, type StatusResult } from "../protocol";
import { DaemonClient, type DaemonState } from "./client";
import { daemonPaths } from "./paths";
import { RpcClient } from "./rpc";
import { connectSocket, spawnDaemon, type SpawnedDaemon } from "./spawn";

const statusTexts: string[] = [];
// The real `vscode` module exists only inside the extension host.
vi.mock("vscode", () => ({
  StatusBarAlignment: { Left: 1, Right: 2 },
  commands: { registerCommand: () => ({ dispose: () => undefined }) },
  workspace: { workspaceFolders: undefined, onDidSaveTextDocument: () => ({ dispose: () => undefined }) },
  extensions: { getExtension: () => undefined },
  window: {
    onDidStartTerminalShellExecution: () => ({ dispose: () => undefined }),
    onDidEndTerminalShellExecution: () => ({ dispose: () => undefined }),
    createStatusBarItem: () => ({
      set text(t: string) {
        statusTexts.push(t);
      },
      show: () => undefined,
      dispose: () => undefined,
    }),
    showErrorMessage: (m: string) => {
      throw new Error(`unexpected error message: ${m}`);
    },
  },
}));

const repoRoot = fileURLToPath(new URL("../../../", import.meta.url));
const hasGo = spawnSync("go", ["version"], { stdio: "ignore" }).status === 0;
if (!hasGo) {
  console.warn("Skipping daemon integration tests: Go is not on PATH, so cmd/rewindspaced cannot be built.");
}

let buildDir = "";
let daemonBin = "";
let spawnBundle = "";

beforeAll(() => {
  if (!hasGo) return;
  buildDir = mkdtempSync(path.join(tmpdir(), "rws-it-build-"));
  daemonBin = path.join(buildDir, "rewindspaced");
  const go = spawnSync("go", ["build", "-o", daemonBin, "./cmd/rewindspaced"], { cwd: repoRoot, encoding: "utf8" });
  if (go.status !== 0) throw new Error(`go build failed: ${go.stderr}`);
  // The detach test runs the spawn code in a separate Node process, so it
  // needs the TypeScript as plain JavaScript.
  spawnBundle = path.join(buildDir, "spawn.cjs");
  buildSync({
    entryPoints: [fileURLToPath(new URL("./spawn.ts", import.meta.url))],
    bundle: true,
    platform: "node",
    format: "cjs",
    outfile: spawnBundle,
    logLevel: "silent",
  });
}, 180_000);

afterAll(() => {
  if (buildDir !== "") rmSync(buildDir, { recursive: true, force: true });
});

// Everything a test starts, so afterEach can stop it even when it fails.
const pids = new Set<number>();
const clients: DaemonClient[] = [];
const dirs: string[] = [];

afterEach(() => {
  for (const c of clients.splice(0)) c.dispose();
  for (const pid of pids) {
    try {
      process.kill(pid, "SIGKILL");
    } catch {
      // Already gone.
    }
  }
  pids.clear();
  for (const d of dirs.splice(0)) rmSync(d, { recursive: true, force: true });
});

function tempEnv(): NodeJS.ProcessEnv {
  const dir = mkdtempSync(path.join(tmpdir(), "rws-it-"));
  dirs.push(dir);
  return { ...process.env, HOME: dir, XDG_RUNTIME_DIR: path.join(dir, "run"), XDG_STATE_HOME: path.join(dir, "state") };
}

function track(d: SpawnedDaemon): SpawnedDaemon {
  if (d.pid !== undefined) pids.add(d.pid);
  return d;
}

function alive(pid: number): boolean {
  try {
    process.kill(pid, 0);
    return true;
  } catch {
    return false;
  }
}

/** One hello and one status over a fresh connection. */
async function helloAndStatus(socketPath: string): Promise<{ hello: HelloResult; status: StatusResult }> {
  const sock = await connectSocket(socketPath);
  if (sock === undefined) throw new Error(`no daemon on ${socketPath}`);
  const rpc = new RpcClient(sock);
  try {
    const hello = await rpc.request<HelloResult>(Method.Hello, {
      client: "vscode",
      client_version: "0.0.0-test",
      protocol: PROTOCOL_VERSION,
    });
    const status = await rpc.request<StatusResult>(Method.Status, {});
    return { hello, status };
  } finally {
    rpc.close();
  }
}

async function shutdown(socketPath: string): Promise<void> {
  const sock = await connectSocket(socketPath);
  if (sock === undefined) throw new Error(`no daemon on ${socketPath}`);
  const rpc = new RpcClient(sock);
  await rpc.request(Method.Shutdown, {});
  await rpc.closed;
}

async function waitUntil(what: string, ok: () => boolean | Promise<boolean>, timeoutMs: number): Promise<void> {
  const end = Date.now() + timeoutMs;
  while (!(await ok())) {
    if (Date.now() > end) throw new Error(`timed out after ${String(timeoutMs)} ms waiting for ${what}`);
    await new Promise((r) => setTimeout(r, 20));
  }
}

const socketUp = (socketPath: string) => async () => {
  const s = await connectSocket(socketPath);
  s?.destroy();
  return s !== undefined;
};

/** Runs spawnDaemon in its own Node process group and returns the daemon pid. */
async function spawnFromChild(env: NodeJS.ProcessEnv, exitRightAway: boolean) {
  const script = `
    const { spawnDaemon } = require(${JSON.stringify(spawnBundle)});
    const d = spawnDaemon(${JSON.stringify(daemonBin)}, process.env);
    process.stdout.write(String(d.pid) + "\\n", () => {
      if (${String(exitRightAway)}) process.exit(0);
      setInterval(() => {}, 1000);
    });`;
  const parent = spawn(process.execPath, ["-e", script], { env, detached: true, stdio: ["ignore", "pipe", "inherit"] });
  if (parent.pid === undefined) throw new Error("could not start the parent process");
  pids.add(parent.pid);
  let out = "";
  const ended = new Promise<void>((resolve) => parent.stdout.on("end", resolve));
  parent.stdout.on("data", (b: Buffer) => {
    out += b.toString();
  });
  const exited = new Promise<void>((resolve) => parent.once("exit", () => {
    resolve();
  }));
  await waitUntil("the daemon pid from the parent", () => out.includes("\n"), 5000);
  const daemonPid = Number(out.trim());
  pids.add(daemonPid);
  return { parentPid: parent.pid, daemonPid, exited, ended };
}

/** The session id of a process, from /proc/<pid>/stat. */
function sessionOf(pid: number): number {
  const stat = readFileSync(`/proc/${String(pid)}/stat`, "utf8");
  const fields = stat.slice(stat.lastIndexOf(")") + 2).split(" ");
  return Number(fields[3]);
}

describe.skipIf(!hasGo)("daemon spawn against the real binary (P0-FR-05)", () => {
  it("keeps the daemon running after the spawning process exits", async () => {
    const env = tempEnv();
    const { socket } = daemonPaths(env);
    const { parentPid, daemonPid, exited, ended } = await spawnFromChild(env, true);

    await exited;
    // The daemon holds none of the parent's pipes: stdout ends with the parent.
    await ended;
    expect(alive(parentPid)).toBe(false);
    await waitUntil("the daemon socket", socketUp(socket), 5000);
    expect(alive(daemonPid)).toBe(true);
    expect(sessionOf(daemonPid)).toBe(daemonPid); // its own session (setsid)
    expect(readlinkSync(`/proc/${String(daemonPid)}/cwd`)).toBe("/");
    const { hello, status } = await helloAndStatus(socket);
    expect(hello.protocol).toBe(PROTOCOL_VERSION);
    expect(status.pid).toBe(daemonPid);

    await shutdown(socket);
    await waitUntil("the daemon to exit", () => !alive(daemonPid), 10_000);
  }, 30_000);

  it("keeps the daemon running when the spawning process group is killed", async () => {
    const env = tempEnv();
    const { socket } = daemonPaths(env);
    const { parentPid, daemonPid, exited } = await spawnFromChild(env, false);
    await waitUntil("the daemon socket", socketUp(socket), 5000);

    // What happens to the VS Code server's process group on WSL Remote.
    process.kill(-parentPid, "SIGKILL");
    await exited;
    await new Promise((r) => setTimeout(r, 200));
    expect(alive(daemonPid)).toBe(true);
    expect((await helloAndStatus(socket)).status.pid).toBe(daemonPid);

    await shutdown(socket);
    await waitUntil("the daemon to exit", () => !alive(daemonPid), 10_000);
  }, 30_000);
});

describe.skipIf(!hasGo)("DaemonClient against the real binary (P0-FR-05, P0-FR-06)", () => {
  function client(env: NodeJS.ProcessEnv, spawned: SpawnedDaemon[] = []) {
    const { socket } = daemonPaths(env);
    const states: DaemonState[] = [];
    const errors: string[] = [];
    const exits: (number | null)[] = [];
    const c = new DaemonClient("0.0.0-test", {
      connect: () => connectSocket(socket),
      spawn: () => {
        const d = track(spawnDaemon(daemonBin, env));
        spawned.push(d);
        void d.exited.then((code) => exits.push(code));
        return d;
      },
      onState: (s) => states.push(s),
      onError: (e) => errors.push(e),
    });
    clients.push(c);
    return { c, states, errors, exits, socket, spawned };
  }

  it("spawns on start, reconnects after the daemon is killed and restarted", async () => {
    const env = tempEnv();
    const { c, states, errors, socket, spawned } = client(env);

    let t0 = performance.now();
    c.start();
    await waitUntil("connected", () => c.state === "connected", 10_000);
    console.log(`cold start: spawn to connected in ${(performance.now() - t0).toFixed(0)} ms`);
    const first = await c.request<StatusResult>(Method.Status, {});
    expect(first.pid).toBe(spawned[0]?.pid);
    expect(states).toEqual(["starting", "connected"]);

    process.kill(first.pid, "SIGKILL");
    await waitUntil("not running", () => c.state === "not running", 5000);
    // A drop only reconnects; it does not spawn a new daemon.
    await new Promise((r) => setTimeout(r, 1000));
    expect(spawned).toHaveLength(1);
    expect(existsSync(socket)).toBe(true); // SIGKILL leaves a stale socket file

    const restarted = track(spawnDaemon(daemonBin, env));
    await waitUntil("reconnected", () => c.state === "connected", 10_000);
    const second = await c.request<StatusResult>(Method.Status, {});
    expect(second.pid).toBe(restarted.pid);
    expect(states).toEqual(["starting", "connected", "not running", "connected"]);
    expect(errors).toEqual([]);

    // A second client finds the running daemon without spawning.
    const other = client(env);
    t0 = performance.now();
    other.c.start();
    await waitUntil("second client connected", () => other.c.state === "connected", 5000);
    console.log(`warm start: connect and hello in ${(performance.now() - t0).toFixed(1)} ms`);
    expect(other.spawned).toHaveLength(0);

    await c.request(Method.Shutdown, {});
    expect(await restarted.exited).toBe(0);
  }, 40_000);

  it("keeps retrying while another daemon holds the lock without a socket (exit-3 window)", async () => {
    const env = tempEnv();
    const { socket } = daemonPaths(env);
    const old = track(spawnDaemon(daemonBin, env));
    await waitUntil("the old daemon socket", socketUp(socket), 5000);
    // The old daemon now looks like one in its shutdown window: it holds
    // daemon.lock but its socket is gone, so a new daemon exits 3.
    rmSync(socket);

    const { c, states, errors, exits, spawned } = client(env);
    c.start();
    await waitUntil("a spawn that exits 3", () => exits.includes(3), 5000);
    expect(c.state).toBe("starting");
    expect(alive(old.pid ?? 0)).toBe(true);

    // The old daemon finishes shutting down and releases the lock.
    process.kill(old.pid ?? 0, "SIGTERM");
    expect(await old.exited).toBe(0);
    await waitUntil("connected", () => c.state === "connected", 15_000);

    const status = await c.request<StatusResult>(Method.Status, {});
    expect(status.pid).not.toBe(old.pid);
    expect(status.pid).toBe(spawned.at(-1)?.pid);
    expect(spawned.length).toBeGreaterThanOrEqual(2);
    expect(states).toEqual(["starting", "connected"]);
    expect(errors).toEqual([]);

    await c.request(Method.Shutdown, {});
    expect(await spawned.at(-1)?.exited).toBe(0);
  }, 40_000);
});

describe.skipIf(!hasGo)("activate against the real binary", () => {
  it("spawns the bundled daemon, shows connected and leaves it running on dispose", async () => {
    const env = tempEnv();
    const { socket } = daemonPaths(env);
    const root = path.join(env.HOME ?? "", "ext");
    const bin = path.join(root, "bin", `${process.platform}-${process.arch}`, "rewindspaced");
    mkdirSync(path.dirname(bin), { recursive: true });
    copyFileSync(daemonBin, bin);

    const saved = process.env;
    process.env = env;
    const context = { subscriptions: [], extensionPath: root, extension: { packageJSON: { version: "0.0.0" } } };
    try {
      activate(context as unknown as ExtensionContext);
    } finally {
      process.env = saved;
    }
    try {
      await waitUntil("Rewindspace: connected", () => statusTexts.at(-1) === "Rewindspace: connected", 10_000);
      expect(statusTexts).toEqual(["Rewindspace: starting", "Rewindspace: connected"]);
      const { status } = await helloAndStatus(socket);
      pids.add(status.pid);
    } finally {
      for (const d of context.subscriptions as { dispose(): void }[]) d.dispose();
    }

    // Deactivation closes the connection only; the daemon keeps running.
    await new Promise((r) => setTimeout(r, 200));
    const { status } = await helloAndStatus(socket);
    expect(alive(status.pid)).toBe(true);
    await shutdown(socket);
    await waitUntil("the daemon to exit", () => !alive(status.pid), 10_000);
  }, 30_000);
});
