// Keeps one connection to the daemon: connect, spawn when nobody answers,
// say hello, reconnect with backoff (phase-0 section 4.1, P0-FR-05, P0-FR-06).
// Free of `vscode`; the extension passes callbacks for the UI.
import type { Duplex } from "node:stream";

import { ErrorCode, Method, PROTOCOL_VERSION, type HelloParams, type HelloResult } from "../protocol";
import { Backoff } from "./backoff";
import { RpcClient, RpcError, NotSentError } from "./rpc";
import { EXIT_ALREADY_RUNNING, type SpawnedDaemon } from "./spawn";

export type DaemonState = "starting" | "connected" | "not running";

export const READY_POLL_MS = 100;
export const READY_TIMEOUT_MS = 5000;
export const HELLO_TIMEOUT_MS = 5000;

export interface ClientDeps {
  /** Resolves undefined when no daemon listens. */
  connect(): Promise<Duplex | undefined>;
  spawn(): SpawnedDaemon;
  onState(state: DaemonState): void;
  /** A message for the user. */
  onError(message: string): void;
  /** A notification of the daemon (status.changed, action.risky). */
  onNotification?(method: string, params: unknown): void;
}

/**
 * Spawning happens once, on start, and again only while a spawned daemon
 * exits 3: another daemon holds the lock, either still binding its socket or
 * still shutting down (it removes the socket first and releases the lock up
 * to 5 s later). A drop after a working session only reconnects.
 */
export class DaemonClient {
  private current: DaemonState | undefined;
  private rpc: RpcClient | undefined;
  private disposed = false;
  private readonly backoff = new Backoff();
  private wake: (() => void) | undefined;
  /** Set by restart(): the next attempt may spawn the daemon; cleared once connected. */
  private respawn = false;
  /** True while the connection loop runs; it ends after a protocol mismatch. */
  private running = false;

  constructor(
    private readonly clientVersion: string,
    private readonly deps: ClientDeps,
  ) {}

  get state(): DaemonState | undefined {
    return this.current;
  }

  start(): void {
    this.running = true;
    this.run()
      .catch((err: unknown) => {
        this.deps.onError(`Rewindspace stopped connecting to its background service: ${String(err)}`);
      })
      .finally(() => {
        this.running = false;
      });
  }

  request<R>(method: string, params: unknown = {}, timeoutMs?: number): Promise<R> {
    if (this.rpc === undefined || this.current !== "connected") {
      return Promise.reject(new NotSentError("not connected to the background service"));
    }
    return this.rpc.request<R>(method, params, timeoutMs);
  }

  /**
   * Starts the daemon again while it is not running (the Restart button of
   * EXPERIENCE, service stopped): the next attempt may spawn it.
   */
  restart(): void {
    if (this.disposed || this.current !== "not running") return;
    this.respawn = true;
    this.backoff.reset();
    // After a protocol mismatch the loop has ended: run it again, and it
    // tells why if the mismatch is still there.
    if (this.running) this.wake?.();
    else this.start();
  }

  /** Stops reconnecting and closes the connection. The daemon keeps running. */
  dispose(): void {
    this.disposed = true;
    this.rpc?.close();
    this.wake?.();
  }

  private async run(): Promise<void> {
    let maySpawn = true;
    while (!this.disposed) {
      if (this.respawn) {
        this.respawn = false;
        maySpawn = true;
      }
      let sock = await this.deps.connect();
      if (sock === undefined && maySpawn && !this.stopped()) {
        this.setState("starting");
        const r = await this.spawnAndWait();
        sock = r.sock;
        maySpawn = sock === undefined && r.exitCode === EXIT_ALREADY_RUNNING;
        const failed = sock === undefined && r.exitCode !== undefined && r.exitCode !== EXIT_ALREADY_RUNNING;
        if (failed && !this.stopped()) {
          const why = r.exitCode === null ? "it did not start" : `exit code ${String(r.exitCode)}`;
          this.deps.onError(`Rewindspace could not start its background service (${why}).`);
        }
      }
      if (this.stopped()) {
        sock?.destroy();
        return;
      }
      if (sock !== undefined) {
        maySpawn = false;
        if ((await this.session(sock)) === "stop") return;
      }
      // While a respawn is still due, the daemon is still starting.
      if (!maySpawn) this.setState("not running");
      await this.sleep(this.backoff.next());
    }
  }

  /** Spawns the daemon, then polls the socket every 100 ms for up to 5 s. */
  private async spawnAndWait(): Promise<{ sock: Duplex | undefined; exitCode: number | null | undefined }> {
    let exitCode: number | null | undefined;
    try {
      void this.deps.spawn().exited.then((code) => {
        exitCode = code;
      });
    } catch {
      exitCode = null;
    }
    const deadline = Date.now() + READY_TIMEOUT_MS;
    while (!this.disposed && Date.now() < deadline) {
      await this.sleep(READY_POLL_MS);
      if (this.stopped()) break;
      const sock = await this.deps.connect();
      if (sock !== undefined) return { sock, exitCode: undefined };
      // An exited daemon will not bind any more; stop waiting for it.
      if (exitCode !== undefined) return { sock: undefined, exitCode };
    }
    return { sock: undefined, exitCode };
  }

  /** Says hello, then holds the connection until it closes. */
  private async session(sock: Duplex): Promise<"stop" | "closed"> {
    const rpc = new RpcClient(sock, (method, params) => this.deps.onNotification?.(method, params));
    const params: HelloParams = { client: "vscode", client_version: this.clientVersion, protocol: PROTOCOL_VERSION };
    try {
      await rpc.request<HelloResult>(Method.Hello, params, HELLO_TIMEOUT_MS);
    } catch (err) {
      rpc.close();
      if (err instanceof RpcError && err.code === ErrorCode.ProtocolMismatch) {
        // Retrying cannot help until one side is upgraded.
        this.setState("not running");
        this.deps.onError(`Rewindspace cannot use its background service: ${err.message}`);
        return "stop";
      }
      return "closed";
    }
    if (this.stopped()) {
      rpc.close();
      return "stop";
    }
    this.rpc = rpc;
    this.backoff.reset();
    // A press of Restart made while this attempt was under way is spent:
    // a later drop only reconnects.
    this.respawn = false;
    this.setState("connected");
    await rpc.closed;
    this.rpc = undefined;
    return "closed";
  }

  // A method, not the field, so TypeScript does not narrow `disposed` across
  // awaits; dispose() can run during any of them.
  private stopped(): boolean {
    return this.disposed;
  }

  private setState(state: DaemonState): void {
    if (this.disposed || state === this.current) return;
    this.current = state;
    this.deps.onState(state);
  }

  /** A delay that dispose() cuts short. */
  private sleep(ms: number): Promise<void> {
    return new Promise((resolve) => {
      const done = () => {
        clearTimeout(timer);
        this.wake = undefined;
        resolve();
      };
      const timer = setTimeout(done, ms);
      this.wake = done;
    });
  }
}
