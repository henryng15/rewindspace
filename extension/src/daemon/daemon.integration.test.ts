// Node integration tests against the real Go daemon (phase-0 section 6):
// spawn through the extension's spawn code, detach, reconnect, and the
// exit-3 window. They build cmd/rewindspaced with `go build`, so they need
// Go on PATH; without it they are skipped with a message.
import { spawn, spawnSync } from "node:child_process";
import {
  copyFileSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  readdirSync,
  readFileSync,
  readlinkSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import * as path from "node:path";
import { fileURLToPath } from "node:url";
import { buildSync } from "esbuild";
import type { ExtensionContext } from "vscode";
import { afterAll, afterEach, beforeAll, describe, expect, it, onTestFinished, vi } from "vitest";

import { activate } from "../extension";
import { versionUri } from "../fileHistory";
import { StatusNotifier } from "../notify/status";
import { type Decision, Registrar } from "../register";
import { RestoreFlow } from "../restore/flow";
import { SETTING_KEYS, SettingsSync } from "../settings";

import {
  Method,
  Notification,
  PROTOCOL_VERSION,
  type HelloResult,
  type FileHistoryResult,
  type FileVersion,
  type RestorePlanResult,
  type RestoreProgressParams,
  type TimelineAction,
  type TimelineListResult,
  type WorkspaceStatusResult,
  type HistoryPurgePrepareResult,
  type SettingKey,
  type StatusResult,
  type WorkspaceProbeResult,
  type WorkspaceRegisterResult,
} from "../protocol";
import { storageRows } from "../status/storage";
import { formatTime, presentBar, summarize } from "../status/text";
import { StatusTracker, timing } from "../status/tracker";
import { DaemonClient, type DaemonState } from "./client";
import { daemonPaths } from "./paths";
import { MAX_LINE_BYTES, RpcClient, RpcError } from "./rpc";
import { connectSocket, spawnDaemon, type SpawnedDaemon } from "./spawn";

const statusLabels: string[] = [];
// What the activation test drives: the folders of the window, their
// settings, the listeners activate registers, and the messages it shows.
const fake = vi.hoisted(() => ({
  folders: [] as { name: string; uri: { fsPath: string; scheme: string } }[],
  config: new Map<string, Map<string, unknown>>(),
  configListeners: [] as ((e: { affectsConfiguration(section: string): boolean }) => void)[],
  folderListeners: [] as ((e: { added: unknown[]; removed: { uri: { fsPath: string } }[] }) => void)[],
  warnings: [] as string[],
  // Error messages, which a test expects one by one (T1.7.6: the service stopped).
  errors: [] as string[],
  // The Storage view's tree provider, as activate gives it (T1.7.5).
  storage: undefined as { getChildren(): { label: string }[] } | undefined,
  /** The tree data providers of the views activate creates (T1.7.2). */
  views: new Map<string, unknown>(),
  /** The content providers activate registers, by scheme (T1.7.3). */
  content: new Map<string, unknown>(),
  /** The editor open when activate runs (T1.7.3). */
  activeEditor: undefined as { document: { uri: { scheme: string; fsPath: string } } } | undefined,
  /** The commands activate registers, by id (T1.7.9). */
  commands: new Map<string, (...args: unknown[]) => unknown>(),
  /** Information messages (T1.7.9). */
  infos: [] as string[],
  /** What the InputBox answers (T1.7.9). */
  input: undefined as string | undefined,
}));
// The real `vscode` module exists only inside the extension host.
vi.mock("vscode", () => ({
  StatusBarAlignment: { Left: 1, Right: 2 },
  TreeItemCollapsibleState: { None: 0, Collapsed: 1, Expanded: 2 },
  ThemeColor: class {
    constructor(public id: string) {}
  },
  MarkdownString: class {
    appendText() {
      return this;
    }
    appendMarkdown() {
      return this;
    }
  },
  EventEmitter: class {
    event = () => ({ dispose: () => undefined });
    fire() {
      return undefined;
    }
    dispose() {
      return undefined;
    }
  },
  ProgressLocation: { Notification: 15 },
  TreeItem: class {
    constructor(
      public label: string,
      public collapsibleState = 0,
    ) {}
  },
  ThemeIcon: class {
    constructor(
      readonly id: string,
      readonly color?: unknown,
    ) {}
  },
  Uri: { from: (c: unknown) => c },
  commands: {
    registerCommand: (id: string, f: (...args: unknown[]) => unknown) => {
      fake.commands.set(id, f);
      return { dispose: () => undefined };
    },
    executeCommand: () => Promise.resolve(),
  },
  workspace: {
    get workspaceFolders() {
      return fake.folders.length > 0 ? fake.folders : undefined;
    },
    onDidSaveTextDocument: () => ({ dispose: () => undefined }),
    onDidChangeConfiguration: (l: (typeof fake.configListeners)[number]) => {
      fake.configListeners.push(l);
      return { dispose: () => undefined };
    },
    onDidChangeWorkspaceFolders: (l: (typeof fake.folderListeners)[number]) => {
      fake.folderListeners.push(l);
      return { dispose: () => undefined };
    },
    getConfiguration: (_section: string, scope?: { uri: { fsPath: string } }) => ({
      get: (key: string) => fake.config.get(scope?.uri.fsPath ?? "")?.get(key),
    }),
    registerTextDocumentContentProvider: (scheme: string, p: unknown) => {
      fake.content.set(scheme, p);
      return { dispose: () => undefined };
    },
  },
  extensions: { getExtension: () => undefined },
  window: {
    onDidStartTerminalShellExecution: () => ({ dispose: () => undefined }),
    onDidEndTerminalShellExecution: () => ({ dispose: () => undefined }),
    createStatusBarItem: () => ({
      set accessibilityInformation(a: { label: string }) {
        statusLabels.push(a.label);
      },
      show: () => undefined,
      hide: () => undefined,
      dispose: () => undefined,
    }),
    showInformationMessage: (m: string) => {
      fake.infos.push(m);
      return Promise.resolve(undefined);
    },
    showInputBox: () => Promise.resolve(fake.input),
    showWarningMessage: (m: string) => {
      fake.warnings.push(m);
      return Promise.resolve(undefined);
    },
    showErrorMessage: (m: string) => {
      fake.errors.push(m);
      return Promise.resolve(undefined);
    },
    createTreeView: (id: string, opts: { treeDataProvider: unknown }) => {
      fake.views.set(id, opts.treeDataProvider);
      if (id === "rewindspace.storage") fake.storage = opts.treeDataProvider as typeof fake.storage;
      return { onDidChangeVisibility: () => ({ dispose: () => undefined }), dispose: () => undefined };
    },
    registerFileDecorationProvider: () => ({ dispose: () => undefined }),
    withProgress: (_opts: unknown, task: () => Promise<unknown>) => task(),
    onDidChangeActiveTextEditor: () => ({ dispose: () => undefined }),
    get activeTextEditor() {
      return fake.activeEditor;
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

// An error message no test expects fails the test that showed it (T1.7.6 review S1).
afterEach(() => {
  const unexpected = fake.errors.splice(0);
  expect(unexpected).toEqual([]);
});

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
  it("spawns the bundled daemon, shows nothing with no folder open and leaves it running on dispose", async () => {
    const env = tempEnv();
    const { socket } = daemonPaths(env);
    const root = path.join(env.HOME ?? "", "ext");
    const bin = path.join(root, "bin", `${process.platform}-${process.arch}`, "rewindspaced");
    mkdirSync(path.dirname(bin), { recursive: true });
    copyFileSync(daemonBin, bin);

    const saved = process.env;
    process.env = env;
    const context = {
      subscriptions: [],
      extensionPath: root,
      extension: { packageJSON: { version: "0.0.0" } },
      globalState: { get: () => undefined, update: () => Promise.resolve() },
    };
    try {
      activate(context as unknown as ExtensionContext);
    } finally {
      process.env = saved;
    }
    try {
      await waitUntil("the daemon socket", socketUp(socket), 10_000);
      const { status } = await helloAndStatus(socket);
      pids.add(status.pid);
      // No folder is open, so the status bar item stays hidden (T1.7.5).
      await new Promise((r) => setTimeout(r, 2500));
      expect(statusLabels).toEqual([]);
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

describe.skipIf(!hasGo)("registration and settings against the real daemon (T1.7.1)", () => {
  it("registers a folder, sends every setting and then each change once, all accepted", async (ctx) => {
    const env = tempEnv();
    // Never touch the developer's keychain: without a bus the key goes to a 0600 file.
    env.DBUS_SESSION_BUS_ADDRESS = `unix:path=${path.join(env.HOME ?? "", "no-bus")}`;
    const { socket } = daemonPaths(env);
    const errors: string[] = [];
    const c = new DaemonClient("0.0.0-test", {
      connect: () => connectSocket(socket),
      spawn: () => track(spawnDaemon(daemonBin, env)),
      onState: () => undefined,
      onError: (e) => errors.push(e),
    });
    clients.push(c);
    c.start();
    await waitUntil("connected", () => c.state === "connected", 10_000);

    const folder = mkdtempSync(path.join(env.HOME ?? "", "app-"));
    writeFileSync(path.join(folder, "main.go"), "package main\n");
    const probe = await c.request<WorkspaceProbeResult>(Method.WorkspaceProbe, { root: folder });
    if (!probe.supported) {
      console.warn(`Skipping: ${folder} is on ${probe.fs_type}, which registration refuses.`);
      ctx.skip();
    }

    const values = new Map<SettingKey, unknown>();
    const warnings: string[] = [];
    const sent: unknown[] = [];
    const settings = new SettingsSync({
      read: (_folder, key) => values.get(key),
      request: (method, params) => {
        sent.push(params);
        return c.request(method, params);
      },
      warn: (m) => warnings.push(m),
    });
    let decisions: Record<string, Decision> = {};
    const registrar = () =>
      new Registrar({
        folders: () => [{ name: "app", path: folder }],
        connected: () => c.state === "connected",
        request: (method, params, timeoutMs) => c.request(method, params, timeoutMs),
        decisions: () => decisions,
        saveDecisions: (d) => {
          decisions = d;
          return Promise.resolve();
        },
        protectSecrets: () => null,
        ask: (message) => Promise.resolve(message.startsWith("Protect secret files?") ? "No" : "Protect"),
        warn: (m) => warnings.push(m),
        error: (m) => warnings.push(m),
        registered: (f, id) => settings.sendAll(f.path, id),
      });

    const first = registrar();
    await first.sync();
    const id = first.workspaceId(folder);
    expect(id).toMatch(/^[0-9a-f]{32}$/);
    expect(sent).toHaveLength(SETTING_KEYS.length);
    expect(warnings).toEqual([]);

    sent.length = 0;
    values.set("exclude", ["build/"]);
    values.set("riskyAction.minDeletedFiles", 5);
    values.set("quotaGiB", 2.5);
    await settings.changed();
    await settings.changed();
    expect(sent).toHaveLength(3);
    expect(warnings).toEqual([]);

    // The daemon's own validation reaches the user once.
    values.set("maxFileSizeMiB", 0);
    await settings.changed();
    await settings.changed();
    expect(warnings).toHaveLength(1);
    expect(warnings[0]).toMatch(/^Rewindspace could not apply the setting rewindspace\.maxFileSizeMiB: /);

    // The next session registers the remembered folder again, with the same id and no question.
    const next = registrar();
    await next.sync();
    expect(next.workspaceId(folder)).toBe(id);
    expect(errors).toEqual([]);

    await c.request(Method.Shutdown, {});
  }, 40_000);
});

/** Whether the daemon on socketPath has root registered (history.purge.prepare only reads). */
/** One call over a fresh connection. */
async function call<R>(socketPath: string, method: string, params: unknown): Promise<R> {
  const sock = await connectSocket(socketPath);
  if (sock === undefined) throw new Error(`no daemon on ${socketPath}`);
  const rpc = new RpcClient(sock);
  try {
    await rpc.request(Method.Hello, { client: "vscode", client_version: "0.0.0-test", protocol: PROTOCOL_VERSION });
    return await rpc.request<R>(method, params);
  } finally {
    rpc.close();
  }
}

async function isRegistered(socketPath: string, root: string): Promise<boolean> {
  const sock = await connectSocket(socketPath);
  if (sock === undefined) return false;
  const rpc = new RpcClient(sock);
  try {
    await rpc.request(Method.Hello, { client: "vscode", client_version: "0.0.0-test", protocol: PROTOCOL_VERSION });
    await rpc.request(Method.HistoryPurgePrepare, { root });
    return true;
  } catch (err) {
    if (err instanceof RpcError) return false;
    throw err;
  } finally {
    rpc.close();
  }
}

describe.skipIf(!hasGo)("activate wires registration and settings to the real daemon (T1.7.1 review S4)", () => {
  it("registers on connect and reconnect, sends a changed setting, and stops for a removed folder", async () => {
    const env = tempEnv();
    env.DBUS_SESSION_BUS_ADDRESS = `unix:path=${path.join(env.HOME ?? "", "no-bus")}`;
    const { socket } = daemonPaths(env);
    const ext = path.join(env.HOME ?? "", "ext");
    const bin = path.join(ext, "bin", `${process.platform}-${process.arch}`, "rewindspaced");
    mkdirSync(path.dirname(bin), { recursive: true });
    copyFileSync(daemonBin, bin);
    const one = mkdtempSync(path.join(env.HOME ?? "", "one-"));
    const two = mkdtempSync(path.join(env.HOME ?? "", "two-"));
    const folder = (p: string) => ({ name: path.basename(p), uri: { fsPath: p, scheme: "file" } });
    // Both answered Protect earlier, so no prompt waits.
    let decisions: unknown = {
      [one]: { decision: "protect", protectSecrets: false },
      [two]: { decision: "protect", protectSecrets: false },
    };
    // The notifications remembered across window sessions (T1.7.6 decisions).
    let notified: unknown;
    fake.folders = [folder(one)];
    fake.config = new Map([
      [
        one,
        new Map<string, unknown>([
          ["riskyAction.minChangedMiB", 0],
          ["retentionDays", 14],
        ]),
      ],
    ]);
    fake.configListeners.length = 0;
    fake.folderListeners.length = 0;
    fake.warnings.length = 0;
    fake.errors.length = 0;
    const refused = (key: string) => fake.warnings.some((w) => w.includes(`rewindspace.${key}:`));
    const change = () => {
      for (const l of fake.configListeners) l({ affectsConfiguration: (s) => s === "rewindspace" });
    };

    const savedPoll = timing.pollMs;
    timing.pollMs = 60_000;
    onTestFinished(() => {
      timing.pollMs = savedPoll;
    });
    const saved = process.env;
    process.env = env;
    const context = {
      subscriptions: [] as { dispose(): void }[],
      extensionPath: ext,
      extension: { packageJSON: { version: "0.0.0" } },
      globalState: {
        get: (key: string) => (key === "rewindspace.folders" ? decisions : notified),
        update: (key: string, value: unknown) => {
          if (key === "rewindspace.folders") decisions = value;
          else notified = value;
          return Promise.resolve();
        },
      },
    };
    try {
      activate(context as unknown as ExtensionContext);
    } finally {
      process.env = saved;
    }
    try {
      // On connect: registered, then every setting sent (the last key is refused).
      await waitUntil("the folder registered on connect", () => isRegistered(socket, one), 10_000);
      await waitUntil("every setting sent", () => refused("riskyAction.minChangedMiB"), 10_000);
      // Without a session bus the daemon keeps its key in a file: told once and
      // remembered in globalState (T1.7.6 decisions).
      const keyFile = "Rewindspace stores its encryption key in a 0600 file because no OS keychain was found.";
      await waitUntil("the key file warning", () => fake.warnings.includes(keyFile), 15_000);
      expect(fake.warnings.filter((w) => w === keyFile)).toHaveLength(1);
      expect(notified).toEqual([`${one}\0key_file`]);
      const { status } = await helloAndStatus(socket);
      pids.add(status.pid);
      // The registered folder reaches the status bar (T1.7.5).
      await waitUntil(
        "the status bar showing the folder",
        () => /^Rewindspace: (Protected|Catching up)\./.test(statusLabels.at(-1) ?? ""),
        15_000,
      );

      // status.changed reaches the status bar through activate: the poll is
      // a minute away, so only the notification can show the pause in 3 s
      // (T1.7.5 review S3).
      const prepared = await call<HistoryPurgePrepareResult>(socket, Method.HistoryPurgePrepare, { root: one });
      const id = prepared.workspaces[0]?.workspace_id;
      await call(socket, Method.WorkspacePause, { workspace_id: id });
      await waitUntil("Paused at in the status bar", () => (statusLabels.at(-1) ?? "").startsWith("Rewindspace: Paused at "), 3000);
      await call(socket, Method.WorkspaceResume, { workspace_id: id });

      // The Storage view shows the retention the daemon accepted, not a
      // value it refused (T1.7.5 review nit 3).
      const rows = () => (fake.storage?.getChildren() ?? []).map((r) => r.label);
      expect(rows()).toContain("Retention 14 days");
      fake.config.get(one)?.set("retentionDays", 0);
      change();
      await waitUntil("the refused retention", () => refused("retentionDays"), 10_000);
      expect(rows()).toContain("Retention 14 days");
      fake.config.get(one)?.set("retentionDays", 14);
      change();
      fake.warnings.length = 0;

      // A setting change leads to settings.set (the daemon refuses 0).
      fake.config.get(one)?.set("maxFileSizeMiB", 0);
      change();
      await waitUntil("the changed setting sent", () => refused("maxFileSizeMiB"), 10_000);

      // A removed folder gets no more sends.
      for (const l of fake.folderListeners) l({ added: [], removed: [folder(one)] });
      fake.folders = [];
      // A user-level value, which VS Code gives for a folder no longer in the window.
      fake.config.set("", new Map<string, unknown>([["retentionDays", 0]]));
      fake.config.get(one)?.set("retentionDays", 0);
      change();
      await new Promise((r) => setTimeout(r, 500));
      expect(refused("retentionDays")).toBe(false);

      // A reconnect registers the window's folders again.
      fake.folders = [folder(two)];
      expect(fake.errors).toEqual([]);
      process.kill(status.pid, "SIGKILL");
      await waitUntil("the daemon gone", () => !alive(status.pid), 5000);
      // The service stopping reaches the user through activate (T1.7.6).
      await waitUntil("the service stopped error", () => fake.errors.length > 0, 5000);
      expect(fake.errors).toEqual(["Rewindspace is not capturing changes: the background service stopped."]);
      fake.errors.length = 0;
      track(spawnDaemon(daemonBin, env));
      await waitUntil("the folder registered on reconnect", () => isRegistered(socket, two), 15_000);
    } finally {
      for (const d of context.subscriptions) d.dispose();
    }
    await shutdown(socket);
  }, 40_000);
});

describe.skipIf(!hasGo)("status against the real daemon (T1.7.5)", () => {
  it("shows a registered folder, then Paused at its paused_at, then not paused after resume", async (ctx) => {
    const env = tempEnv();
    // Never touch the developer's keychain: without a bus the key goes to a 0600 file.
    env.DBUS_SESSION_BUS_ADDRESS = `unix:path=${path.join(env.HOME ?? "", "no-bus")}`;
    const { socket } = daemonPaths(env);
    const errors: string[] = [];
    const tracker: StatusTracker = new StatusTracker({ request: (m, p) => c.request(m, p), changed: () => undefined });
    const c = new DaemonClient("0.0.0-test", {
      connect: () => connectSocket(socket),
      spawn: () => track(spawnDaemon(daemonBin, env)),
      onState: (s) => {
        tracker.setConnection(s);
      },
      onError: (e) => errors.push(e),
      onNotification: (method, params) => {
        if (method === "status.changed") tracker.notify(params as never);
      },
    });
    clients.push(c);
    c.start();
    await waitUntil("connected", () => c.state === "connected", 10_000);

    const folder = mkdtempSync(path.join(env.HOME ?? "", "app-"));
    writeFileSync(path.join(folder, "main.go"), "package main\n");
    const probe = await c.request<WorkspaceProbeResult>(Method.WorkspaceProbe, { root: folder });
    if (!probe.supported) {
      console.warn(`Skipping: ${folder} is on ${probe.fs_type}, which registration refuses.`);
      tracker.dispose();
      ctx.skip();
    }
    const { workspace_id: id } = await c.request<WorkspaceRegisterResult>(Method.WorkspaceRegister, {
      root: folder,
      protect_secrets: false,
    });
    tracker.track(folder, id);

    const roots = () => [{ name: "app", path: folder, status: tracker.status(folder) }];
    const text = () => presentBar(roots(), tracker.reachable, new Date(), { maxFileMiB: () => 32 })?.text ?? "";
    await waitUntil("Protected", () => text().startsWith("$(shield) Protected · "), 15_000);
    const used = storageRows([summarize(roots()[0] ?? { name: "", path: "" }, true, new Date())], () => 7);
    expect(used[0]?.label).toMatch(/^Used /);
    expect(used[1]?.label).toBe("Retention 7 days");

    await c.request(Method.WorkspacePause, { workspace_id: id });
    // status.changed brings the pause without waiting for the next poll.
    await waitUntil("Paused", () => text() === "$(debug-pause) Paused", 3000);
    const pausedAt = tracker.status(folder)?.paused_at ?? 0;
    expect(Math.abs(Date.now() - pausedAt)).toBeLessThan(10_000);
    const p = presentBar(roots(), true, new Date(), { maxFileMiB: () => 32 });
    expect(p?.lines[0]).toBe(
      `Rewindspace: Paused at ${formatTime(pausedAt, new Date())}. New changes are not captured until you run Resume Protection.`,
    );

    await c.request(Method.WorkspaceResume, { workspace_id: id });
    await waitUntil("not paused", () => text() !== "$(debug-pause) Paused", 3000);
    expect(tracker.status(folder)?.paused_at).toBeUndefined();
    expect(errors).toEqual([]);

    tracker.dispose();
    await c.request(Method.Shutdown, {});
  }, 40_000);
});

describe.skipIf(!hasGo)("Timeline view against the real daemon (T1.7.2)", () => {
  it("lists a protected folder's action with counts, summary and level, and its files", async () => {
    const env = tempEnv();
    env.DBUS_SESSION_BUS_ADDRESS = `unix:path=${path.join(env.HOME ?? "", "no-bus")}`;
    const { socket } = daemonPaths(env);
    const ext = path.join(env.HOME ?? "", "ext");
    const bin = path.join(ext, "bin", `${process.platform}-${process.arch}`, "rewindspaced");
    mkdirSync(path.dirname(bin), { recursive: true });
    copyFileSync(daemonBin, bin);
    const app = mkdtempSync(path.join(env.HOME ?? "", "app-"));
    fake.folders = [{ name: path.basename(app), uri: { fsPath: app, scheme: "file" } }];
    fake.config = new Map();
    fake.views.clear();
    const decisions = { [app]: { decision: "protect", protectSecrets: false } };
    const context = {
      subscriptions: [] as { dispose(): void }[],
      extensionPath: ext,
      extension: { packageJSON: { version: "0.0.0" } },
      globalState: { get: () => decisions, update: () => Promise.resolve() },
    };
    const saved = process.env;
    process.env = env;
    try {
      activate(context as unknown as ExtensionContext);
    } finally {
      process.env = saved;
    }
    type Node = { type: string };
    type Item = { label: string; description?: string; iconPath?: { id: string } };
    // The tree data provider is the Timeline view itself.
    const provider = fake.views.get("rewindspace.timeline") as {
      refresh(): Promise<void>;
      getChildren(n?: Node): Promise<Node[]>;
      getTreeItem(n: Node): Item;
    };
    expect(provider).toBeDefined();
    try {
      await waitUntil("the folder registered", () => isRegistered(socket, app), 10_000);
      const { status } = await helloAndStatus(socket);
      pids.add(status.pid);
      writeFileSync(path.join(app, "a.txt"), "one\n");
      writeFileSync(path.join(app, "b.txt"), "two\n");

      // The writer closes the burst after it settles; the view asks again until it is listed.
      let rows: Item[] = [];
      let nodes: Node[] = [];
      await waitUntil(
        "an action row with a.txt",
        async () => {
          await provider.refresh();
          nodes = (await provider.getChildren()).filter((n) => n.type === "action");
          rows = nodes.map((n) => provider.getTreeItem(n));
          for (const n of nodes) {
            const files = (await provider.getChildren(n)).map((f) => provider.getTreeItem(f).label);
            if (files.includes("a.txt") && files.includes("b.txt")) return true;
          }
          return false;
        },
        20_000,
      );
      const row = rows.find((r) => /\+2/.test(r.description ?? ""));
      expect(row?.description).toMatch(/^\+2 · 8 bytes · (all 2 restorable|restorable not known yet) · best-effort$/);
      expect(row?.label).toMatch(/^\d\d:\d\d {2}External {2}2 files$/);

      // A stop and a start show a gap row (P1-FR-42, T1.7.11). The
      // extension only reconnects after a stop, so the test starts it.
      await shutdown(socket);
      // Gone, so it holds the lock no longer.
      await waitUntil("the daemon stopped", () => !alive(status.pid), 10_000);
      track(spawnDaemon(bin, env));
      let gap: Item | undefined;
      await waitUntil(
        "a gap row for the time the daemon did not run",
        async () => {
          await provider.refresh();
          const items = (await provider.getChildren()).map((n) => provider.getTreeItem(n));
          gap = items.find((i) => i.description === "Rewindspace was not running");
          return gap !== undefined;
        },
        20_000,
      );
      expect(gap?.label).toMatch(/^Gap \d\d:\d\d - \d\d:\d\d$/);
      expect(gap?.iconPath?.id).toBe("debug-disconnect");
      // The stop was told to the user (T1.7.6).
      expect(fake.errors.splice(0)).toEqual(["Rewindspace is not capturing changes: the background service stopped."]);
    } finally {
      for (const d of context.subscriptions) d.dispose();
    }
    await shutdown(socket);
  }, 60_000);
});

describe.skipIf(!hasGo)("Create Checkpoint against the real daemon (T1.7.9 review B1)", () => {
  it("reports the best-effort checkpoint, not a client timeout, when the barrier runs to its 5 s deadline", async () => {
    const env = tempEnv();
    env.DBUS_SESSION_BUS_ADDRESS = `unix:path=${path.join(env.HOME ?? "", "no-bus")}`;
    const { socket } = daemonPaths(env);
    const ext = path.join(env.HOME ?? "", "ext");
    const bin = path.join(ext, "bin", `${process.platform}-${process.arch}`, "rewindspaced");
    mkdirSync(path.dirname(bin), { recursive: true });
    copyFileSync(daemonBin, bin);
    const app = mkdtempSync(path.join(env.HOME ?? "", "app-"));
    const name = path.basename(app);
    fake.folders = [{ name, uri: { fsPath: app, scheme: "file" } }];
    fake.config = new Map();
    fake.commands.clear();
    fake.infos.length = 0;
    fake.warnings.length = 0;
    fake.input = "busy";
    const decisions = { [app]: { decision: "protect", protectSecrets: false } };
    const context = {
      subscriptions: [] as { dispose(): void }[],
      extensionPath: ext,
      extension: { packageJSON: { version: "0.0.0" } },
      globalState: { get: () => decisions, update: () => Promise.resolve() },
    };
    const saved = process.env;
    process.env = env;
    try {
      activate(context as unknown as ExtensionContext);
    } finally {
      process.env = saved;
    }
    // The command as activate registers it, with the extension's own wiring.
    const run = fake.commands.get("rewindspace.createCheckpoint");
    expect(run).toBeDefined();
    if (run === undefined) return;
    const created = (m: string) => m.startsWith(`Created checkpoint "busy" for ${name}.`);
    try {
      await waitUntil("the folder registered", () => isRegistered(socket, app), 10_000);
      const { status } = await helloAndStatus(socket);
      pids.add(status.pid);
      // Until the extension has the folder's workspace id the command only
      // says so; the first checkpoint, on an empty folder, comes fast.
      await waitUntil(
        "a first checkpoint",
        async () => {
          fake.infos.length = 0;
          await run();
          return fake.infos.some(created);
        },
        15_000,
      );
      // A backlog the barrier cannot clear in its 5 s, as the review reproduced it.
      for (let d = 0; d < 100; d++) mkdirSync(path.join(app, `d${String(d)}`));
      for (let i = 0; i < 40_000; i++) writeFileSync(path.join(app, `d${String(i % 100)}`, `f${String(i)}`), "x");
      fake.infos.length = 0;
      fake.warnings.length = 0;
      const t0 = Date.now();
      await run();
      const ms = Date.now() - t0;
      console.log(`Create Checkpoint with a 40,000 file backlog took ${String(ms)} ms`);
      expect(fake.errors).toEqual([]);
      const warning = fake.warnings.find(created);
      expect(warning).toContain("Level: best-effort.");
      expect(warning).toContain("Checkpoint incomplete: the workspace was not fully checked in time.");
    } finally {
      for (const d of context.subscriptions) d.dispose();
    }
    await shutdown(socket);
  }, 90_000);
});

describe.skipIf(!hasGo)("File History view against the real daemon (T1.7.3)", () => {
  it("lists a file written three times and deleted, and opens the content of its versions", async () => {
    const env = tempEnv();
    env.DBUS_SESSION_BUS_ADDRESS = `unix:path=${path.join(env.HOME ?? "", "no-bus")}`;
    const { socket, stateDir } = daemonPaths(env);
    const ext = path.join(env.HOME ?? "", "ext");
    const bin = path.join(ext, "bin", `${process.platform}-${process.arch}`, "rewindspaced");
    mkdirSync(path.dirname(bin), { recursive: true });
    copyFileSync(daemonBin, bin);
    const app = mkdtempSync(path.join(env.HOME ?? "", "app-"));
    fake.folders = [{ name: path.basename(app), uri: { fsPath: app, scheme: "file" } }];
    fake.config = new Map();
    fake.views.clear();
    fake.content.clear();
    // The file is open in an editor when VS Code starts: the view shows it once registration ends.
    const file = path.join(app, "notes.txt");
    fake.activeEditor = { document: { uri: { scheme: "file", fsPath: file } } };
    onTestFinished(() => {
      fake.activeEditor = undefined;
    });
    const decisions = { [app]: { decision: "protect", protectSecrets: false } };
    const context = {
      subscriptions: [] as { dispose(): void }[],
      extensionPath: ext,
      extension: { packageJSON: { version: "0.0.0" } },
      globalState: { get: () => decisions, update: () => Promise.resolve() },
    };
    const saved = process.env;
    process.env = env;
    try {
      activate(context as unknown as ExtensionContext);
    } finally {
      process.env = saved;
    }
    type Node = { type: string; pager?: { ws: string; path: string }; version?: { version_id: number } };
    type Item = { label: string; description?: string };
    const view = fake.views.get("rewindspace.fileHistory") as {
      showFile(p: string): Promise<void>;
      refresh(): Promise<void>;
      getChildren(n?: Node): Promise<Node[]>;
      getTreeItem(n: Node): Item;
    };
    const content = fake.content.get("rewindspace") as { provideTextDocumentContent(u: unknown): Promise<string> };
    const versions = async () => {
      await view.refresh();
      return (await view.getChildren()).filter((n) => n.type === "version");
    };
    try {
      expect(view).toBeDefined();
      expect(content).toBeDefined();
      await waitUntil("the folder registered", () => isRegistered(socket, app), 10_000);
      const { status } = await helloAndStatus(socket);
      pids.add(status.pid);
      // The third version is over 1 MiB, so object.read hands it over in a temp file.
      const texts = ["one\n", "two two\n", "three\n".repeat(400_000)];
      for (const [i, text] of texts.entries()) {
        writeFileSync(file, text);
        await waitUntil(`version ${String(i + 1)}`, async () => (await versions()).length === i + 1, 20_000);
      }
      rmSync(file);
      let nodes: Node[] = [];
      await waitUntil(
        "the tombstone",
        async () => {
          nodes = await versions();
          return nodes.length === 4;
        },
        20_000,
      );
      const rows = nodes.map((n) => view.getTreeItem(n));
      expect(rows.map((r) => r.label.replace(/^\d\d:\d\d:\d\d {2}/, ""))).toEqual([
        "Deleted",
        "Modified",
        "Modified",
        "Created",
      ]);
      expect(rows[1]?.description).toMatch(/^2\.3 MiB · (.+ · )?verified copy$/);
      expect(rows[2]?.description).toMatch(/^8 bytes · (.+ · )?verified copy$/);
      expect(rows[3]?.description).toMatch(/^4 bytes · (.+ · )?verified copy$/);

      // Each version opens with its exact content, and no temp file is left.
      for (const [i, text] of [...texts].reverse().entries()) {
        const n = nodes[i + 1];
        if (n?.pager === undefined || n.version === undefined) throw new Error("not a version row");
        const uri = versionUri({ ws: n.pager.ws, path: n.pager.path, versionId: n.version.version_id });
        expect(await content.provideTextDocumentContent(uri)).toBe(text);
      }
      expect(readdirSync(path.join(stateDir, "tmp"))).toEqual([]);
    } finally {
      for (const d of context.subscriptions) d.dispose();
    }
    await shutdown(socket);
  }, 60_000);
});

describe.skipIf(!hasGo)("notifications against the real daemon (T1.7.6)", () => {
  it("notifies the quota cause once, the service stopping once, and not the same cause again after a reconnect", async (ctx) => {
    const env = tempEnv();
    // Never touch the developer's keychain: without a bus the key goes to a 0600 file.
    env.DBUS_SESSION_BUS_ADDRESS = `unix:path=${path.join(env.HOME ?? "", "no-bus")}`;
    const { socket } = daemonPaths(env);
    const errors: string[] = [];
    const shown: { severity: string; message: string }[] = [];
    let folder = "";
    const notifier = new StatusNotifier({
      show: (severity, message) => {
        shown.push({ severity, message });
        return Promise.resolve(undefined);
      },
      act: () => undefined,
      memory: new Set<string>(),
    });
    const tracker: StatusTracker = new StatusTracker({
      request: (m, p) => c.request(m, p),
      changed: () => {
        notifier.update([{ path: folder, status: tracker.status(folder) }]);
      },
    });
    const c = new DaemonClient("0.0.0-test", {
      connect: () => connectSocket(socket),
      spawn: () => track(spawnDaemon(daemonBin, env)),
      onState: (s) => {
        tracker.setConnection(s);
        notifier.connection(s);
      },
      onError: (e) => errors.push(e),
      onNotification: (method, params) => {
        if (method === "status.changed") tracker.notify(params as never);
      },
    });
    clients.push(c);
    c.start();
    await waitUntil("connected", () => c.state === "connected", 10_000);

    folder = mkdtempSync(path.join(env.HOME ?? "", "app-"));
    writeFileSync(path.join(folder, "main.go"), "package main\n");
    const probe = await c.request<WorkspaceProbeResult>(Method.WorkspaceProbe, { root: folder });
    if (!probe.supported) {
      console.warn(`Skipping: ${folder} is on ${probe.fs_type}, which registration refuses.`);
      tracker.dispose();
      ctx.skip();
    }
    const { workspace_id: id } = await c.request<WorkspaceRegisterResult>(Method.WorkspaceRegister, {
      root: folder,
      protect_secrets: false,
    });
    tracker.track(folder, id);
    await waitUntil("Protected", () => tracker.status(folder)?.state === "protected", 15_000);
    // Only the warnings of causes that do not change the state, such as the key file without a bus.
    expect(shown.filter((x) => x.severity === "error")).toEqual([]);

    // A quota far below the store's size: the folder is Unprotected by quota_reached.
    await c.request(Method.SettingsSet, { workspace_id: id, key: "quotaGiB", value: 1e-6 });
    const quota = /^Rewindspace history (reached|is over) its [0-9.]+ (bytes|KiB) quota\. New changes/;
    await waitUntil("the quota notification", () => shown.some((x) => quota.test(x.message)), 20_000);
    const quotaShown = shown.filter((x) => quota.test(x.message));
    expect(quotaShown).toHaveLength(1);
    expect(quotaShown[0]?.severity).toBe("error");
    expect(tracker.status(folder)?.reasons.map((r) => r.cause)).toContain("quota_reached");

    // The service stops: one error.
    const { status } = await helloAndStatus(socket);
    pids.add(status.pid);
    const before = shown.length;
    process.kill(status.pid, "SIGKILL");
    await waitUntil("the daemon gone", () => !alive(status.pid), 5000);
    await waitUntil("the service stopped notification", () => shown.length > before, 5000);
    expect(shown.slice(before)).toEqual([
      { severity: "error", message: "Rewindspace is not capturing changes: the background service stopped." },
    ]);

    // Restarted: the folder is still over its quota, which is not shown again.
    c.restart();
    await waitUntil("connected again", () => c.state === "connected", 15_000);
    tracker.track(folder, id);
    await waitUntil(
      "quota_reached again",
      () => tracker.status(folder)?.reasons.some((r) => r.cause === "quota_reached") === true,
      20_000,
    );
    expect(shown.filter((x) => quota.test(x.message))).toHaveLength(1);
    expect(shown.filter((x) => x.message.includes("background service stopped"))).toHaveLength(1);
    expect(errors).toEqual([]);

    tracker.dispose();
    await c.request(Method.Shutdown, {});
  }, 60_000);
});

describe.skipIf(!hasGo)("restore flow against the real daemon (T1.7.4)", () => {
  // A connected client on a fresh HOME with app registered and Protected.
  async function setup(ctx: { skip: () => void }) {
    const env = tempEnv();
    // Never touch the developer's keychain: without a bus the key goes to a 0600 file.
    env.DBUS_SESSION_BUS_ADDRESS = `unix:path=${path.join(env.HOME ?? "", "no-bus")}`;
    const { socket } = daemonPaths(env);
    const errors: string[] = [];
    const box: { flow?: RestoreFlow } = {};
    const c = new DaemonClient("0.0.0-test", {
      connect: () => connectSocket(socket),
      spawn: () => track(spawnDaemon(daemonBin, env)),
      onState: () => undefined,
      onError: (e) => errors.push(e),
      onNotification: (method, params) => {
        if (method === Notification.RestoreProgress) box.flow?.progress(params as RestoreProgressParams);
      },
    });
    clients.push(c);
    c.start();
    await waitUntil("connected", () => c.state === "connected", 10_000);

    const app = mkdtempSync(path.join(env.HOME ?? "", "app-"));
    const probe = await c.request<WorkspaceProbeResult>(Method.WorkspaceProbe, { root: app });
    if (!probe.supported) {
      console.warn(`Skipping: ${app} is on ${probe.fs_type}, which registration refuses.`);
      ctx.skip();
    }
    const { workspace_id: ws } = await c.request<WorkspaceRegisterResult>(Method.WorkspaceRegister, {
      root: app,
      protect_secrets: false,
    });
    const actions = async () =>
      (await c.request<TimelineListResult>(Method.TimelineList, { workspace_id: ws, limit: 10 })).actions;
    // A barrier lifts the initial ingest's rate limit and waits for every file.
    await c.request(Method.CheckpointBarrier, { workspace_id: ws, timeout_ms: 300_000 }, 310_000);
    await waitUntil(
      "Protected",
      async () => (await c.request<WorkspaceStatusResult>(Method.WorkspaceStatus, { workspace_id: ws })).state === "protected",
      15_000,
    );

    const confirms: { message: string; detail: string }[] = [];
    const infos: string[] = [];
    const reports: string[] = [];
    // The answers of Restore to a copy's path prompt.
    const copies: string[] = [];
    const flow = new RestoreFlow({
      request: (method, params, timeoutMs) => c.request(method, params, timeoutMs),
      now: () => Date.now(),
      folderName: () => "app",
      maxFileMiB: () => 32,
      confirm: (message, detail, buttons) => {
        confirms.push({ message, detail });
        return Promise.resolve(buttons[0]);
      },
      choose: () => Promise.resolve(undefined),
      progress: async (_title, task) => {
        await task((m) => reports.push(m));
      },
      info: (message) => {
        infos.push(message);
        return Promise.resolve(undefined);
      },
      error: (message) => {
        errors.push(message);
        return Promise.resolve(undefined);
      },
      changed: () => undefined,
      reveal: () => undefined,
      showAction: () => undefined,
      askPath: () => Promise.resolve(copies.shift()),
    });
    box.flow = flow;
    const barrier = () => c.request(Method.CheckpointBarrier, { workspace_id: ws, timeout_ms: 10_000 }, 15_000);
    return { c, ws, app, actions, barrier, flow, confirms, infos, reports, errors, copies };
  }

  it("plans, previews, applies and undoes an action restore, and the files on disk follow", async (ctx) => {
    const { c, ws, app, actions, barrier, flow, confirms, infos, reports, errors } = await setup(ctx);
    const f = path.join(app, "f");
    const g = path.join(app, "g");
    // As the daemon's own restore IPC test does: f is captured by an action
    // of its own, then a second action changes f and creates g.
    writeFileSync(f, "before");
    await barrier();
    await waitUntil("the action that created f", async () => (await actions()).some((a) => a.path === "f"), 20_000);
    // Past the capture's second read (capture.RecheckDelay, 2 s), outside that action.
    await new Promise((r) => setTimeout(r, 2200));
    writeFileSync(f, "after");
    writeFileSync(g, "g");
    let action: TimelineAction | undefined;
    await waitUntil(
      "the action that changed f and created g",
      async () => {
        action = (await actions()).find((a) => a.modified === 1 && a.created === 1);
        return action !== undefined;
      },
      20_000,
    );
    if (action === undefined) throw new Error("no action");

    await flow.undoAction(ws, action);
    // The preview counts what restore.plan returned: f written back ("before", 6 bytes), g deleted.
    expect(confirms[0]?.message).toMatch(/^Restore 2 files to (\w{3} )?\d\d:\d\d:\d\d\?$/);
    expect(confirms[0]?.detail).toBe(
      "6 bytes will be written. 1 file will be deleted. The current state is saved first, so you can undo this restore.",
    );
    expect(readFileSync(f, "utf8")).toBe("before");
    expect(existsSync(g)).toBe(false);
    await waitUntil("the result", () => infos.includes("Restored 2 files."), 5000);
    expect(reports.at(-1)).toBe("2 of 2");
    const [done] = flow.records(ws);
    expect(done).toMatchObject({ state: "committed", total: 2, skipped: [] });
    if (done === undefined) throw new Error("no restore record");

    await flow.undoRestore(done);
    // Undo restore previews the restore.undo plan: both files back from the pre-restore checkpoint.
    expect(confirms[1]?.detail).toBe("6 bytes will be written. The current state is saved first, so you can undo this restore.");
    expect(readFileSync(f, "utf8")).toBe("after");
    expect(readFileSync(g, "utf8")).toBe("g");
    expect(flow.records(ws)[0]).toMatchObject({ state: "committed", words: "restore" });
    expect(flow.records(ws)[1]?.undone).toBe(true);
    expect(errors).toEqual([]);

    await c.request(Method.Shutdown, {});
  }, 60_000);

  it("restores a version of File History, then a copy of it, and the files on disk follow (T1.7.3 seam)", async (ctx) => {
    const { c, ws, app, actions, barrier, flow, confirms, infos, errors, copies } = await setup(ctx);
    const f = path.join(app, "f");
    writeFileSync(f, "one");
    await barrier();
    await waitUntil("the action that created f", async () => (await actions()).some((a) => a.path === "f"), 20_000);
    // Past the capture's second read (capture.RecheckDelay, 2 s), outside that action.
    await new Promise((r) => setTimeout(r, 2200));
    writeFileSync(f, "two");
    await barrier();
    let versions: FileVersion[] = [];
    await waitUntil(
      "two versions of f",
      async () => {
        versions = (await c.request<FileHistoryResult>(Method.FileHistory, { workspace_id: ws, path: "f", limit: 10 })).versions;
        return versions.filter((v) => v.kind === "content").length >= 2;
      },
      20_000,
    );
    const first = versions.filter((v) => v.kind === "content").at(-1);
    if (first === undefined) throw new Error("no version");

    await flow.restoreVersion({ ws, path: "f", version: first }, false);
    expect(confirms[0]?.message).toMatch(/^Restore 1 file to (\w{3} )?\d\d:\d\d:\d\d\?$/);
    expect(readFileSync(f, "utf8")).toBe("one");
    await waitUntil("the result", () => infos.includes("Restored 1 file."), 5000);

    copies.push("f-copy");
    await flow.restoreVersion({ ws, path: "f", version: first }, true);
    expect(confirms[1]?.message).toMatch(/^Restore a copy from (\w{3} )?\d\d:\d\d:\d\d to f-copy\?$/);
    expect(readFileSync(path.join(app, "f-copy"), "utf8")).toBe("one");
    expect(readFileSync(f, "utf8")).toBe("one");
    expect(errors).toEqual([]);

    await c.request(Method.Shutdown, {});
  }, 60_000);

  it("undoes an action whose plan and undo plan are each over 1 MiB, and keeps the connection (review B1)", async (ctx) => {
    const { c, ws, app, actions, barrier, flow, confirms, infos, errors } = await setup(ctx);
    // 4,000 paths of about 300 characters give a plan line of about 1.3 MiB,
    // as some 17k node_modules-style paths would. Far fewer files keep the
    // capture short and the delete within one inotify queue, so the delete
    // stays one action.
    const N = 4000;
    const files: string[] = [];
    const long = (s: string, n: number) => s.padEnd(n, "-x");
    for (let d = 0; d < 10; d++) {
      const dir = path.join(app, "packages", long(`package-${String(d)}`, 80), "lib", long("generated", 100));
      mkdirSync(dir, { recursive: true });
      for (let i = 0; i < N / 10; i++) {
        const file = path.join(dir, long(`module-${String(i).padStart(4, "0")}`, 100) + ".js");
        // One content for all: the store keeps one object, so the capture is quicker.
        writeFileSync(file, "x");
        files.push(file);
      }
    }
    await c.request(Method.CheckpointBarrier, { workspace_id: ws, timeout_ms: 300_000 }, 310_000);
    await waitUntil(
      "the actions that created every file",
      async () => {
        const all = (await c.request<TimelineListResult>(Method.TimelineList, { workspace_id: ws, limit: 500 })).actions;
        if (all.reduce((n, a) => n + a.created, 0) >= N) return true;
        await new Promise((r) => setTimeout(r, 500));
        return false;
      },
      300_000,
    );
    // Past the capture's second read (capture.RecheckDelay, 2 s), outside those actions.
    await new Promise((r) => setTimeout(r, 2200));
    rmSync(path.join(app, "packages"), { recursive: true, force: true });
    await barrier();
    let action: TimelineAction | undefined;
    await waitUntil(
      "the action that deleted every file",
      async () => {
        action = (await actions()).find((a) => a.deleted === N);
        return action !== undefined;
      },
      120_000,
    );
    if (action === undefined) throw new Error("no action");
    // The test is about replies over 1 MiB: check that the plan is one.
    const planned = await c.request<RestorePlanResult>(
      Method.RestorePlan,
      { workspace_id: ws, kind: "action_undo", action_id: action.action_id },
      60_000,
    );
    expect(Buffer.byteLength(JSON.stringify(planned))).toBeGreaterThan(MAX_LINE_BYTES);

    await flow.undoAction(ws, action);
    expect(confirms[0]?.message).toMatch(/^Restore 4,000 files to /);
    await waitUntil("the result", () => infos.includes("Restored 4,000 files."), 120_000);
    expect(files.filter((x) => !existsSync(x))).toEqual([]);
    expect(c.state).toBe("connected");
    const [done] = flow.records(ws);
    if (done === undefined) throw new Error("no restore record");

    await flow.undoRestore(done);
    expect(confirms[1]?.detail).toBe("4,000 files will be deleted. The current state is saved first, so you can undo this restore.");
    await waitUntil("the undo", () => flow.records(ws)[0]?.state === "committed" && flow.records(ws)[1]?.undone === true, 120_000);
    expect(files.filter((x) => existsSync(x))).toEqual([]);
    expect(c.state).toBe("connected");
    expect(errors).toEqual([]);

    await c.request(Method.Shutdown, {});
  }, 400_000);
});
