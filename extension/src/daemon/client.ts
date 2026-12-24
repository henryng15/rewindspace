import type { Duplex } from "node:stream";

import type { SpawnedDaemon } from "./spawn";

export type DaemonState = "starting" | "connected" | "not running";

export const READY_POLL_MS = 100;
export const READY_TIMEOUT_MS = 5000;
export const HELLO_TIMEOUT_MS = 5000;

export interface ClientDeps {
  connect(): Promise<Duplex | undefined>;
  spawn(): SpawnedDaemon;
  onState(state: DaemonState): void;
  onError(message: string): void;
}

export class DaemonClient {
  constructor(
    private readonly clientVersion: string,
    private readonly deps: ClientDeps,
  ) {}

  get state(): DaemonState | undefined {
    return undefined;
  }

  start(): void {
    throw new Error("not implemented");
  }

  request<R>(_method: string, _params?: unknown): Promise<R> {
    return Promise.reject(new Error("not implemented"));
  }

  dispose(): void {
    throw new Error("not implemented");
  }
}
