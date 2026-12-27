// Runs the extension tests in a real VS Code (T1.7.0, @vscode/test-electron).
//
// It stages the extension as the VSIX lays it out (package.json,
// dist/extension.js, bin/linux-x64/rewindspaced built from this repo), opens
// a temporary folder in a downloaded VS Code, and loads out/test/e2e/<entry>.js
// in the extension host: index (the mocha suite) by default, or the entry
// named by the first argument (s5Probe for spike S5). XDG_RUNTIME_DIR,
// XDG_STATE_HOME and XDG_DATA_HOME point into the temporary folder, and the
// session bus nowhere, so the daemon the extension starts never touches the
// user's own store or keychain. VS Code needs a display: run it under
// xvfb-run where there is none. Downloads go to .vscode-test/ (ignored by
// git).
import { spawnSync } from "node:child_process";
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, readlinkSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import * as path from "node:path";

import { runTests } from "@vscode/test-electron";

import { daemonPaths } from "../../src/daemon/paths";
import { RpcClient } from "../../src/daemon/rpc";
import { connectSocket } from "../../src/daemon/spawn";
import { Method } from "../../src/protocol";

// This file runs as out/test/e2e/runTest.js.
const extensionRoot = path.resolve(__dirname, "..", "..", "..");
const repoRoot = path.resolve(extensionRoot, "..");

/** How long the daemon gets to exit after daemon.shutdown before it is killed. */
const SHUTDOWN_WAIT_MS = 10_000;

/**
 * Stops the daemon the test started: daemon.shutdown, bounded, then SIGKILL
 * for any process still running the staged binary (a daemon that is wedged,
 * or never answered on its socket).
 */
async function stopDaemon(socket: string, binary: string): Promise<void> {
  const sock = await connectSocket(socket);
  if (sock !== undefined) {
    const rpc = new RpcClient(sock);
    let timer: NodeJS.Timeout | undefined;
    const timedOut = new Promise<void>((resolve) => {
      timer = setTimeout(resolve, SHUTDOWN_WAIT_MS);
    });
    rpc.request(Method.Shutdown, {}).catch(() => undefined);
    await Promise.race([rpc.closed, timedOut]);
    clearTimeout(timer);
    rpc.close();
  }
  for (const pid of readdirSync("/proc").filter((n) => /^\d+$/.test(n))) {
    let exe: string;
    try {
      exe = readlinkSync(`/proc/${pid}/exe`);
    } catch {
      continue; // gone, or another user's process
    }
    if (exe === binary) {
      try {
        process.kill(Number(pid), "SIGKILL");
      } catch {
        // exited meanwhile
      }
    }
  }
}

async function main(): Promise<number> {
  const entry = process.argv[2] ?? "index";
  const tmp = mkdtempSync(path.join(tmpdir(), "rws-e2e-"));
  const env = {
    XDG_RUNTIME_DIR: path.join(tmp, "run"),
    XDG_STATE_HOME: path.join(tmp, "state"),
    XDG_DATA_HOME: path.join(tmp, "data"),
    // No session bus: a daemon that registers a folder keeps its key in a
    // 0600 file under the temporary folder, never in the user's keychain.
    DBUS_SESSION_BUS_ADDRESS: `unix:path=${path.join(tmp, "no-bus")}`,
    // The test checks that the daemon running is this one.
    RWS_E2E_DAEMON: path.join(tmp, "extension", "bin", "linux-x64", "rewindspaced"),
  };
  const socket = daemonPaths(env).socket;
  try {
    const stage = path.join(tmp, "extension");
    mkdirSync(path.join(stage, "dist"), { recursive: true });
    copyFileSync(path.join(extensionRoot, "package.json"), path.join(stage, "package.json"));
    copyFileSync(path.join(extensionRoot, "dist", "extension.js"), path.join(stage, "dist", "extension.js"));
    const go = spawnSync("go", ["build", "-o", env.RWS_E2E_DAEMON, "./cmd/rewindspaced"], {
      cwd: repoRoot,
      encoding: "utf8",
    });
    if (go.status !== 0) throw new Error(`go build failed: ${go.error?.message ?? go.stderr}`);
    mkdirSync(env.XDG_RUNTIME_DIR, { mode: 0o700 });
    const workspace = path.join(tmp, "workspace");
    mkdirSync(workspace);

    await runTests({
      extensionDevelopmentPath: stage,
      extensionTestsPath: path.join(__dirname, `${entry}.js`),
      extensionTestsEnv: env,
      launchArgs: [
        workspace,
        "--user-data-dir",
        path.join(tmp, "user-data"),
        "--extensions-dir",
        path.join(tmp, "extensions"),
        // The extension declares no untrusted-workspace support, so a
        // Restricted Mode window would not activate it.
        "--disable-workspace-trust",
        "--disable-gpu",
        "--skip-welcome",
        "--skip-release-notes",
      ],
    });
    return 0;
  } catch (err) {
    console.error(err);
    const log = path.join(daemonPaths(env).logDir, "daemon.log");
    if (existsSync(log)) console.error(`daemon.log:\n${readFileSync(log, "utf8")}`);
    return 1;
  } finally {
    // The daemon outlives VS Code (P0-FR-05), so stop it here.
    await stopDaemon(socket, env.RWS_E2E_DAEMON);
    rmSync(tmp, { recursive: true, force: true });
  }
}

void main().then((code) => {
  process.exitCode = code;
});
