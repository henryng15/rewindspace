import type { Socket } from "node:net";

export const EXIT_ALREADY_RUNNING = 3;

export interface SpawnedDaemon {
  readonly pid: number | undefined;
  readonly exited: Promise<number | null>;
}

export function spawnDaemon(_binary: string, _env: NodeJS.ProcessEnv): SpawnedDaemon {
  throw new Error("not implemented");
}

export function connectSocket(_socketPath: string, _timeoutMs = 1000): Promise<Socket | undefined> {
  return Promise.reject(new Error("not implemented"));
}
