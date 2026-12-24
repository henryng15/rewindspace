import { statSync } from "node:fs";
import * as path from "node:path";

/** Where the daemon keeps its socket and log (docs/02-architecture.md section 2.2). */
export interface DaemonPaths {
  stateDir: string;
  socket: string;
  logDir: string;
}

/**
 * Resolves the daemon paths with the same rules as DefaultPaths in
 * internal/daemon: relative XDG values are ignored, HOME is the fallback.
 * The two sides must agree or the extension looks for the wrong socket.
 */
export function daemonPaths(env: NodeJS.ProcessEnv): DaemonPaths {
  const xdg = (key: string): string => {
    const v = env[key] ?? "";
    return path.isAbsolute(v) ? v : "";
  };
  const home = env.HOME ?? "";
  const runtime = xdg("XDG_RUNTIME_DIR");
  const state = xdg("XDG_STATE_HOME");
  const stateDir = runtime !== "" ? path.join(runtime, "rewindspace") : home !== "" ? path.join(home, ".local", "state", "rewindspace", "run") : "";
  const logDir = state !== "" ? path.join(state, "rewindspace", "logs") : home !== "" ? path.join(home, ".local", "state", "rewindspace", "logs") : "";
  if (stateDir === "" || logDir === "") {
    throw new Error("cannot find the state directory: set HOME or XDG_RUNTIME_DIR and XDG_STATE_HOME");
  }
  return { stateDir, socket: path.join(stateDir, "daemon.sock"), logDir };
}

/**
 * Returns the bundled daemon for this platform, `bin/<platform>-<arch>/rewindspaced`
 * under the extension root (phase-0 section 4.3), or undefined if there is none.
 */
export function locateDaemon(
  extensionRoot: string,
  platform: string = process.platform,
  arch: string = process.arch,
): string | undefined {
  const bin = path.join(extensionRoot, "bin", `${platform}-${arch}`, "rewindspaced");
  return statSync(bin, { throwIfNoEntry: false })?.isFile() ? bin : undefined;
}
