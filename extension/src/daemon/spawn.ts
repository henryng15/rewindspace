// Starting the daemon and reaching its socket. Kept free of `vscode` so the
// integration test can run it in a plain Node process.
import { spawn } from "node:child_process";
import { closeSync, mkdirSync, openSync } from "node:fs";
import { connect, type Socket } from "node:net";
import * as path from "node:path";

import { daemonPaths } from "./paths";

/** rewindspaced exits 3 when another daemon holds daemon.lock (P0-FR-02). */
export const EXIT_ALREADY_RUNNING = 3;

export interface SpawnedDaemon {
  readonly pid: number | undefined;
  /** The exit code; null if it died from a signal or could not be run at all. */
  readonly exited: Promise<number | null>;
}

/**
 * Starts the daemon so that it outlives VS Code (P0-FR-05): `detached` puts
 * it in a new session (setsid), so a signal to the extension host's process
 * group does not reach it, and `unref` lets the extension host exit first.
 * stdout and stderr go to daemon.log, where a Go panic would end up; the
 * daemon holds no pipe to this process, so nothing breaks when it exits.
 */
export function spawnDaemon(binary: string, env: NodeJS.ProcessEnv): SpawnedDaemon {
  let out: number | "ignore" = "ignore";
  try {
    const { logDir } = daemonPaths(env);
    mkdirSync(logDir, { recursive: true, mode: 0o700 });
    out = openSync(path.join(logDir, "daemon.log"), "a", 0o600);
  } catch {
    // The daemon reports its own log problems; start it without the log.
  }
  try {
    // cwd "/": a long-lived daemon should not pin the extension host's
    // working directory, which may be inside a workspace.
    const child = spawn(binary, [], { cwd: "/", detached: true, stdio: ["ignore", out, out], env });
    const exited = new Promise<number | null>((resolve) => {
      child.once("exit", (code) => {
        resolve(code);
      });
      child.once("error", () => {
        resolve(null);
      });
    });
    child.unref();
    return { pid: child.pid, exited };
  } finally {
    // The child has its own copy of the descriptor by now.
    if (typeof out === "number") closeSync(out);
  }
}

/**
 * Connects to the daemon socket. Resolves undefined when nobody listens
 * (no socket file, a stale one, or no answer within timeoutMs).
 */
export function connectSocket(socketPath: string, timeoutMs = 1000): Promise<Socket | undefined> {
  return new Promise((resolve) => {
    const sock = connect(socketPath);
    const timer = setTimeout(() => {
      sock.destroy();
      resolve(undefined);
    }, timeoutMs);
    sock.once("connect", () => {
      clearTimeout(timer);
      resolve(sock);
    });
    // Stays attached after connect too, so a later error never goes
    // unhandled; destroy then emits 'close', which the RpcClient handles.
    sock.once("error", () => {
      clearTimeout(timer);
      sock.destroy();
      resolve(undefined);
    });
  });
}
