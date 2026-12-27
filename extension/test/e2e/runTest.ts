// Runs the extension tests in a real VS Code (T1.7.0, @vscode/test-electron).
//
// It stages the extension as the VSIX lays it out (package.json,
// dist/extension.js, media/, bin/linux-x64/rewindspaced built from this repo), opens
// a temporary folder in a downloaded VS Code, and loads out/test/e2e/<entry>.js
// in the extension host: index (the mocha suite) by default, or the entry
// named by the first argument (s5Probe for spike S5, listingCapture for the
// Marketplace screenshots of T1.8.5, activationTime for P1-NFR-12, which gets
// a running daemon and an extension with no activationEvents). XDG_RUNTIME_DIR,
// XDG_STATE_HOME and XDG_DATA_HOME point into the temporary folder, and the
// session bus nowhere, so the daemon the extension starts never touches the
// user's own store or keychain. VS Code needs a display: run it under
// xvfb-run where there is none. Downloads go to .vscode-test/ (ignored by
// git).
//
// The test files are staged inside the extension (out/test/e2e/), so their
// `vscode` is the extension's own API object and a test can answer the
// extension's prompts by replacing window functions (T1.7.8). The folder is
// opened through a .code-workspace file, so a test can add a second folder
// without the extension host restarting. The mocha suite also gets a
// temporary HOME and a HISTFILE in the temporary folder; the S5 probe keeps
// the real HOME, which it needs for one bash run.
import { spawnSync } from "node:child_process";
import {
  copyFileSync,
  cpSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  readdirSync,
  readFileSync,
  readlinkSync,
  rmSync,
  symlinkSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import * as path from "node:path";

import { runTests } from "@vscode/test-electron";

import { daemonPaths } from "../../src/daemon/paths";
import { RpcClient } from "../../src/daemon/rpc";
import { connectSocket, spawnDaemon } from "../../src/daemon/spawn";
import { Method } from "../../src/protocol";

// This file runs as out/test/e2e/runTest.js.
const extensionRoot = path.resolve(__dirname, "..", "..", "..");
const repoRoot = path.resolve(extensionRoot, "..");

/** User settings of the listing screenshot capture (listingCapture.ts). */
const LISTING_SETTINGS = {
  "window.newWindowDimensions": "fullscreen",
  "window.dialogStyle": "custom",
  "window.commandCenter": false,
  "chat.disableAIFeatures": true,
  "workbench.startupEditor": "none",
  "workbench.tips.enabled": false,
  "workbench.welcomePage.walkthroughs.openOnInstall": false,
  "workbench.layoutControl.enabled": false,
  "editor.minimap.enabled": false,
  "editor.lightbulb.enabled": "off",
  // The demo project has no node_modules: no type errors on the picture.
  "typescript.validate.enable": false,
  "telemetry.telemetryLevel": "off",
  "update.mode": "none",
  "extensions.ignoreRecommendations": true,
  "git.enabled": false,
};

/** How long the daemon gets to exit after daemon.shutdown before it is killed. */
const SHUTDOWN_WAIT_MS = 10_000;

/** Starts the staged daemon and waits until it listens (activationTime). */
async function startDaemon(binary: string, env: NodeJS.ProcessEnv, socket: string): Promise<void> {
  let exit: number | null | undefined;
  void spawnDaemon(binary, env).exited.then((code) => {
    exit = code;
  });
  const deadline = Date.now() + 30_000;
  for (;;) {
    const sock = await connectSocket(socket);
    if (sock !== undefined) {
      sock.destroy();
      return;
    }
    if (exit !== undefined) throw new Error(`the daemon exited at once, code ${String(exit)}`);
    if (Date.now() > deadline) throw new Error(`no daemon on ${socket}`);
    await new Promise((resolve) => setTimeout(resolve, 100));
  }
}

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
    ...(entry === "s5Probe"
      ? {}
      : {
          HOME: path.join(tmp, "home"),
          HISTFILE: path.join(tmp, "history"),
        }),
  };
  const socket = daemonPaths(env).socket;
  try {
    const stage = path.join(tmp, "extension");
    mkdirSync(path.join(stage, "dist"), { recursive: true });
    copyFileSync(path.join(extensionRoot, "package.json"), path.join(stage, "package.json"));
    copyFileSync(path.join(extensionRoot, "dist", "extension.js"), path.join(stage, "dist", "extension.js"));
    // The icon and the walkthrough media (T1.7.7), which .vscodeignore ships.
    cpSync(path.join(extensionRoot, "media"), path.join(stage, "media"), { recursive: true });
    const tests = path.join(stage, "out", "test", "e2e");
    cpSync(__dirname, tests, { recursive: true });
    // mocha, which the test bundles leave external.
    symlinkSync(path.join(extensionRoot, "node_modules"), path.join(stage, "node_modules"));
    const go = spawnSync("go", ["build", "-o", env.RWS_E2E_DAEMON, "./cmd/rewindspaced"], {
      cwd: repoRoot,
      encoding: "utf8",
    });
    if (go.status !== 0) throw new Error(`go build failed: ${go.error?.message ?? go.stderr}`);
    mkdirSync(env.XDG_RUNTIME_DIR, { mode: 0o700 });
    if (env.HOME !== undefined) mkdirSync(env.HOME);
    if (entry === "activationTime") {
      // Only the test's own call activates the extension, so it can time it.
      const file = path.join(stage, "package.json");
      const manifest = JSON.parse(readFileSync(file, "utf8")) as Record<string, unknown>;
      delete manifest.activationEvents;
      writeFileSync(file, JSON.stringify(manifest));
      await startDaemon(env.RWS_E2E_DAEMON, { ...process.env, ...env }, socket);
    }
    const workspace = path.join(tmp, "workspace");
    mkdirSync(workspace);
    const workspaceFile = path.join(tmp, "e2e.code-workspace");
    writeFileSync(workspaceFile, JSON.stringify({ folders: [{ path: "workspace" }] }));
    if (entry === "listingCapture") {
      // A window that fills the screen, with dialogs drawn inside it and
      // nothing on screen that is not about Rewindspace (T1.8.5).
      const user = path.join(tmp, "user-data", "User");
      mkdirSync(user, { recursive: true });
      writeFileSync(path.join(user, "settings.json"), JSON.stringify(LISTING_SETTINGS));
    }

    await runTests({
      extensionDevelopmentPath: stage,
      extensionTestsPath: path.join(tests, `${entry}.js`),
      extensionTestsEnv: env,
      launchArgs: [
        workspaceFile,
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
