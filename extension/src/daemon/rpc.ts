// Newline-delimited JSON-RPC 2.0 client for the daemon socket
// (docs/02-architecture.md section 5).
import type { Duplex } from "node:stream";

import { ErrorCode, type ProtocolMismatchData } from "../protocol";

/** The daemon reads lines of at most 1 MiB, newline included: the most a request may be. */
export const MAX_LINE_BYTES = 1 << 20;
export const DEFAULT_TIMEOUT_MS = 5000;
/**
 * Responses and notifications may be longer: a restore plan lists every item
 * (T1.7.4 review B1), so the client reads lines of up to 64 MiB. Requests
 * stay within MAX_LINE_BYTES.
 */
export const MAX_INCOMING_LINE_BYTES = 64 * MAX_LINE_BYTES;

const requestLine = (id: number, method: string, params: unknown) => JSON.stringify({ jsonrpc: "2.0", id, method, params });

/** Whether a request of method with params fits in the daemon's line limit. */
export function requestFits(method: string, params: unknown): boolean {
  return Buffer.byteLength(requestLine(Number.MAX_SAFE_INTEGER, method, params)) + 1 <= MAX_LINE_BYTES;
}

/** The error of a request the connection closed on before its answer. */
export const CONNECTION_CLOSED = "connection to the background service closed";

/** The error of a request that was never written: the daemon cannot have acted on it. */
export class NotSentError extends Error {}

function isMismatchData(data: unknown): data is ProtocolMismatchData {
  return (
    typeof data === "object" &&
    data !== null &&
    typeof (data as ProtocolMismatchData).daemon_protocol === "number" &&
    typeof (data as ProtocolMismatchData).client_protocol === "number"
  );
}

/** An error response from the daemon. */
export class RpcError extends Error {
  constructor(
    readonly code: number,
    message: string,
    readonly data?: unknown,
  ) {
    super(
      code === ErrorCode.ProtocolMismatch && isMismatchData(data)
        ? `protocol mismatch: the background service speaks protocol ${String(data.daemon_protocol)}, this extension speaks protocol ${String(data.client_protocol)}`
        : message,
    );
    this.name = "RpcError";
  }
}

interface Pending {
  resolve(value: unknown): void;
  reject(err: Error): void;
  timer: ReturnType<typeof setTimeout>;
}

interface Response {
  id?: unknown;
  result?: unknown;
  error?: { code?: unknown; message?: unknown; data?: unknown };
}

/**
 * One connection. Requests carry increasing numeric ids and each has a
 * timeout. A response line over the limit or one that is not JSON means the
 * stream can no longer be trusted, so the connection is closed.
 */
export class RpcClient {
  /** Resolves once the socket is closed, for any reason. */
  readonly closed: Promise<void>;

  private nextId = 1;
  private readonly pending = new Map<number, Pending>();
  private partial: Buffer[] = [];
  private partialBytes = 0;
  private isClosed = false;

  /** onNotification receives each notification: a line with a method and no id. */
  constructor(
    private readonly socket: Duplex,
    private readonly onNotification?: (method: string, params: unknown) => void,
  ) {
    this.closed = new Promise((resolve) => {
      socket.once("close", () => {
        this.isClosed = true;
        this.rejectAll(new Error(CONNECTION_CLOSED));
        resolve();
      });
    });
    socket.on("data", (chunk: Buffer) => {
      this.onData(chunk);
    });
    // A half-closed stream cannot answer anything any more.
    socket.on("end", () => {
      socket.destroy();
    });
    // 'close' follows every error; this listener keeps it from being thrown.
    socket.on("error", () => undefined);
  }

  request<R>(method: string, params: unknown, timeoutMs = DEFAULT_TIMEOUT_MS): Promise<R> {
    if (this.isClosed || this.socket.destroyed) return Promise.reject(new NotSentError(CONNECTION_CLOSED));
    const id = this.nextId++;
    const line = requestLine(id, method, params);
    if (Buffer.byteLength(line) + 1 > MAX_LINE_BYTES) {
      return Promise.reject(new Error(`${method} request is longer than 1 MiB`));
    }
    return new Promise<R>((resolve, reject) => {
      const timer = setTimeout(() => {
        this.pending.delete(id);
        reject(new Error(`${method} timed out after ${String(timeoutMs)} ms`));
      }, timeoutMs);
      this.pending.set(id, { resolve, reject, timer });
      this.socket.write(line + "\n");
    });
  }

  close(): void {
    this.socket.destroy();
  }

  private onData(chunk: Buffer): void {
    let start = 0;
    for (let nl = chunk.indexOf(10); nl !== -1; nl = chunk.indexOf(10, start)) {
      const part = chunk.subarray(start, nl);
      if (this.partialBytes + part.length > MAX_INCOMING_LINE_BYTES) {
        this.fail("response line longer than 64 MiB");
        return;
      }
      const line = this.partialBytes === 0 ? part : Buffer.concat([...this.partial, part]);
      this.partial = [];
      this.partialBytes = 0;
      this.onLine(line.toString("utf8"));
      if (this.socket.destroyed) return;
      start = nl + 1;
    }
    const rest = chunk.subarray(start);
    if (this.partialBytes + rest.length > MAX_INCOMING_LINE_BYTES) {
      this.fail("response line longer than 64 MiB");
      return;
    }
    if (rest.length > 0) {
      this.partial.push(rest);
      this.partialBytes += rest.length;
    }
  }

  private onLine(line: string): void {
    if (line.trim() === "") return;
    let msg: unknown;
    try {
      msg = JSON.parse(line);
    } catch {
      this.fail("response is not valid JSON");
      return;
    }
    if (typeof msg !== "object" || msg === null || Array.isArray(msg)) {
      this.fail("response is not a JSON object");
      return;
    }
    const res = msg as Response & { method?: unknown; params?: unknown };
    if (typeof res.method === "string" && res.id === undefined) {
      this.onNotification?.(res.method, res.params);
      return;
    }
    let id: number | undefined;
    if (typeof res.id === "number") {
      id = res.id;
    } else if (res.id === null && res.error !== undefined) {
      // The daemon answers a request it could not read with id null.
      // Requests on one connection are answered in order, so it belongs to
      // the oldest one still waiting.
      id = this.pending.keys().next().value;
    }
    // Replies to timed-out requests end here.
    const p = id === undefined ? undefined : this.pending.get(id);
    if (id === undefined || p === undefined) return;
    this.pending.delete(id);
    clearTimeout(p.timer);
    if (res.error !== undefined) {
      const e = res.error;
      const code = typeof e.code === "number" ? e.code : 0;
      p.reject(new RpcError(code, typeof e.message === "string" ? e.message : "unknown error", e.data));
    } else {
      p.resolve(res.result);
    }
  }

  private fail(reason: string): void {
    this.rejectAll(new Error(reason));
    this.socket.destroy();
  }

  private rejectAll(err: Error): void {
    for (const p of this.pending.values()) {
      clearTimeout(p.timer);
      p.reject(err);
    }
    this.pending.clear();
  }
}
