import type { Duplex } from "node:stream";

export const MAX_LINE_BYTES = 1 << 20;
export const DEFAULT_TIMEOUT_MS = 5000;

export class RpcError extends Error {
  constructor(
    readonly code: number,
    message: string,
    readonly data?: unknown,
  ) {
    super(message);
    this.name = "RpcError";
  }
}

export class RpcClient {
  readonly closed: Promise<void>;

  constructor(_socket: Duplex) {
    this.closed = new Promise(() => undefined);
  }

  request<R>(_method: string, _params: unknown, _timeoutMs = DEFAULT_TIMEOUT_MS): Promise<R> {
    return Promise.reject(new Error("not implemented"));
  }

  close(): void {
    throw new Error("not implemented");
  }
}
