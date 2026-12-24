// Stub for the red commit of T0.3.
export const PROTOCOL_VERSION: number = 0;

export const Method = {
  Hello: "daemon.hello",
  Status: "daemon.status",
  Shutdown: "daemon.shutdown",
} as const;

export const ErrorCode = {} as const;

export type HelloParams = Record<string, never>;
export type HelloResult = Record<string, never>;
export type StatusParams = Record<string, never>;
export type StatusResult = Record<string, never>;
export type ShutdownParams = Record<string, never>;
export type ShutdownResult = Record<string, never>;
export type ProtocolMismatchData = Record<string, never>;
