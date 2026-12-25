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
  WorkspaceProbe: "workspace.probe",
  WorkspaceRegister: "workspace.register",
  SettingsSet: "settings.set",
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
  /** A failure of the daemon itself, for example a failed disk write. */
  InternalError: -32603,
  /** Error data is a ProtocolMismatchData. */
  ProtocolMismatch: -32001,
  /** workspace.register on a refused filesystem; error data is an UnsupportedFilesystemData. */
  UnsupportedFilesystem: -32004,
  /** workspace.register on a damaged store; error data is a StoreDamagedData. */
  StoreDamaged: -32005,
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

/** workspace.probe writes nothing. */
export interface WorkspaceProbeParams {
  root: string;
}

/** What the default scope keeps under root, secret files excluded. */
export interface ProbeEstimate {
  files: number;
  bytes: number;
  dirs: number;
  /** The walk was cut short or skipped a part of the tree: the counts are lower bounds. */
  partial: boolean;
}

/** The inotify watch budget check (Phase 1 section 5.4). */
export interface ProbeWatches {
  in_use: number;
  max: number;
  warn: boolean;
}

export interface WorkspaceProbeResult {
  fs_type: string;
  supported: boolean;
  /** EXPERIENCE copy of a refused filesystem. */
  reason?: string;
  /** Set only on a supported filesystem. */
  estimate?: ProbeEstimate;
  /** Set only on a supported filesystem, and absent there too when the daemon cannot read /proc. */
  watches?: ProbeWatches;
}

export interface WorkspaceRegisterParams {
  root: string;
  protect_secrets: boolean;
}

export interface WorkspaceRegisterResult {
  /** 32 lowercase hex digits. */
  workspace_id: string;
}

/**
 * The Phase 1 settings of docs/02-architecture.md section 8, without the
 * "rewindspace." prefix.
 */
export type SettingKey =
  | "enabled"
  | "maxFileSizeMiB"
  | "quotaGiB"
  | "retentionDays"
  | "exclude"
  | "protectSecrets"
  | "protectGitDir"
  | "riskyAction.minDeletedFiles"
  | "riskyAction.minChangedMiB";

export interface SettingsSetParams {
  /** 32 lowercase hex digits; required, Phase 1 has no global settings. */
  workspace_id: string;
  key: SettingKey;
  /** The JSON value of the setting. */
  value: unknown;
}

export type SettingsSetResult = Record<string, never>;

/** Error data of ErrorCode.UnsupportedFilesystem. */
export interface UnsupportedFilesystemData {
  /** The resolved real path. */
  root: string;
  fs_type: string;
  reason: string;
}

export type StoreDamagedReason = "store_toml_missing" | "store_toml_invalid" | "workspace_unreadable";

/** Error data of ErrorCode.StoreDamaged. */
export interface StoreDamagedData {
  reason: StoreDamagedReason;
}
