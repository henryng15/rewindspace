// IPC types shared with the daemon, written by hand to match the Go types in
// internal/proto. Golden files in testdata/protocol keep the two in sync
// (docs/phases/phase-0-foundation.md section 4.2): change a type, its golden
// file and the Go type together.

/** Protocol major version; daemon.hello fails with ProtocolMismatch otherwise. */
export const PROTOCOL_VERSION = 1;

export const Method = {
  Hello: "daemon.hello",
  Status: "daemon.status",
  Shutdown: "daemon.shutdown",
} as const;

/**
 * Error codes. JSON-RPC 2.0 standard codes are listed only where the daemon
 * returns them; codes defined by Rewindspace stay in -32000..-32099. The
 * numbers are part of the protocol and never change.
 */
export const ErrorCode = {
  ParseError: -32700,
  InvalidRequest: -32600,
  MethodNotFound: -32601,
  InvalidParams: -32602,
  /** Error data is a ProtocolMismatchData. */
  ProtocolMismatch: -32001,
} as const;

export interface HelloParams {
  /** Client name, for example "vscode" or "rws". */
  client: string;
  client_version: string;
  /** The client's PROTOCOL_VERSION. */
  protocol: number;
}

export interface HelloResult {
  daemon_version: string;
  protocol: number;
  /** Empty in Phase 0. */
  capabilities: string[];
}

export type StatusParams = Record<string, never>;

/** What `rws status` prints. */
export interface StatusResult {
  daemon_version: string;
  protocol: number;
  uptime_ms: number;
  pid: number;
}

/** Sent before the extension starts a newer daemon. */
export type ShutdownReason = "upgrade";

export interface ShutdownParams {
  reason?: ShutdownReason;
}

/** Empty; the daemon replies, then exits. */
export type ShutdownResult = Record<string, never>;

/** Error data of ErrorCode.ProtocolMismatch. */
export interface ProtocolMismatchData {
  daemon_protocol: number;
  client_protocol: number;
}
