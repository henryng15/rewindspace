// The restore demo of the walkthrough (T1.7.7) against the real Go daemon:
// it runs end to end, and afterwards neither the store nor the disk holds
// anything of it. It builds cmd/rewindspaced with `go build`, so it needs Go
// on PATH; without it it is skipped with a message.
import { spawnSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readdirSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import * as path from "node:path";
import { fileURLToPath } from "node:url";
import { afterAll, afterEach, beforeAll, describe, expect, it } from "vitest";

import { DEMO_PREFIX, type DemoRecord, nodeDemoFs, runDemo } from "../demo";
import { Method, type WorkspaceProbeResult } from "../protocol";
import { DaemonClient } from "./client";
import { daemonPaths } from "./paths";
import { connectSocket, spawnDaemon } from "./spawn";

const repoRoot = fileURLToPath(new URL("../../../", import.meta.url));
const hasGo = spawnSync("go", ["version"], { stdio: "ignore" }).status === 0;
if (!hasGo) {
  console.warn("Skipping the restore demo integration test: Go is not on PATH, so cmd/rewindspaced cannot be built.");
}

let buildDir = "";
let daemonBin = "";
const pids = new Set<number>();
const clients: DaemonClient[] = [];
const dirs: string[] = [];

beforeAll(() => {
  if (!hasGo) return;
  buildDir = mkdtempSync(path.join(tmpdir(), "rws-demo-build-"));
  daemonBin = path.join(buildDir, "rewindspaced");
  const go = spawnSync("go", ["build", "-o", daemonBin, "./cmd/rewindspaced"], { cwd: repoRoot, encoding: "utf8" });
  if (go.status !== 0) throw new Error(`go build failed: ${go.stderr}`);
}, 180_000);

afterAll(() => {
  if (buildDir !== "") rmSync(buildDir, { recursive: true, force: true });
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

const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

describe.skipIf(!hasGo)("restore demo against the real daemon (T1.7.7)", () => {
  it("saves, deletes and restores demo.txt, then leaves nothing in the store or on disk", async (ctx) => {
    const home = mkdtempSync(path.join(tmpdir(), "rws-demo-"));
    dirs.push(home);
    // Every daemon path in the temporary HOME, and no session bus, so the
    // key goes to a 0600 file there and never to the developer's keychain.
    const env: NodeJS.ProcessEnv = {
      ...process.env,
      HOME: home,
      XDG_RUNTIME_DIR: path.join(home, "run"),
      XDG_STATE_HOME: path.join(home, "state"),
      XDG_DATA_HOME: path.join(home, "data"),
      DBUS_SESSION_BUS_ADDRESS: `unix:path=${path.join(home, "no-bus")}`,
    };
    const { socket } = daemonPaths(env);
    const c = new DaemonClient("0.0.0-test", {
      connect: () => connectSocket(socket),
      spawn: () => {
        const d = spawnDaemon(daemonBin, env);
        if (d.pid !== undefined) pids.add(d.pid);
        return d;
      },
      onState: () => undefined,
      onError: () => undefined,
    });
    clients.push(c);
    c.start();
    for (let i = 0; i < 100 && c.state !== "connected"; i++) await sleep(100);
    expect(c.state).toBe("connected");

    const parent = path.join(home, "tmp");
    mkdirSync(parent);
    const probe = await c.request<WorkspaceProbeResult>(Method.WorkspaceProbe, { root: parent });
    if (!probe.supported) {
      console.warn(`Skipping: ${parent} is on ${probe.fs_type}, which registration refuses.`);
      ctx.skip();
    }

    const infos: string[] = [];
    const errors: string[] = [];
    const steps: string[] = [];
    let pending: DemoRecord[] = [];
    const ok = await runDemo({
      request: (method, params, timeoutMs) => c.request(method, params, timeoutMs),
      connected: () => c.state === "connected",
      tempDir: () => parent,
      fs: nodeDemoFs,
      pending: {
        list: () => pending,
        save: (records) => {
          pending = records;
          return Promise.resolve();
        },
      },
      sleep,
      now: () => Date.now(),
      progress: (m) => steps.push(m),
      info: (m) => infos.push(m),
      error: (m) => errors.push(m),
    });
    expect(errors).toEqual([]);
    expect(ok).toBe(true);
    expect(infos).toEqual([
      "Restore demo done: demo.txt was saved, deleted, then restored with the same text. The temporary demo folder was removed.",
    ]);
    expect(steps).toContain("Restoring demo.txt");
    expect(pending).toEqual([]);

    // Nothing on disk, and no workspace left in the store, whose workspaces
    // folder the registration created.
    expect(readdirSync(parent).filter((n) => n.startsWith(DEMO_PREFIX))).toEqual([]);
    const workspaces = path.join(home, "data", "rewindspace", "workspaces");
    expect(existsSync(workspaces)).toBe(true);
    expect(readdirSync(workspaces)).toEqual([]);

    await c.request(Method.Shutdown, {});
  }, 90_000);
});
