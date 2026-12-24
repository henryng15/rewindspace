
/** Where the daemon keeps its socket and log (docs/02-architecture.md section 2.2). */
export interface DaemonPaths {
  stateDir: string;
  socket: string;
  logDir: string;
}

export function daemonPaths(_env: NodeJS.ProcessEnv): DaemonPaths {
  throw new Error("not implemented");
}

export function locateDaemon(
  _extensionRoot: string,
  _platform: string = process.platform,
  _arch: string = process.arch,
): string | undefined {
  throw new Error("not implemented");
}
