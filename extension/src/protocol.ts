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
  WorkspaceUnregister: "workspace.unregister",
  SettingsSet: "settings.set",
  WorkspaceStatus: "workspace.status",
  CheckpointBarrier: "checkpoint.barrier",
  WorkspacePause: "workspace.pause",
  WorkspaceResume: "workspace.resume",
  HistoryPurgePrepare: "history.purge.prepare",
  HistoryPurge: "history.purge",
  TimelineList: "timeline.list",
  TimelineGaps: "timeline.gaps",
  EventsIngest: "events.ingest",
  RestorePlan: "restore.plan",
  RestoreApply: "restore.apply",
  RestoreUndo: "restore.undo",
  RestoreList: "restore.list",
  ActionGet: "action.get",
  FileHistory: "file.history",
  ObjectRead: "object.read",
  WorkspaceReport: "workspace.report",
  StorageUsage: "storage.usage",
  StorageGC: "storage.gc",
  CheckpointCreate: "checkpoint.create",
} as const;

/** Notifications the daemon sends, with no id, after a successful daemon.hello. */
export const Notification = {
  StatusChanged: "status.changed",
  ActionRisky: "action.risky",
  RestoreProgress: "restore.progress",
  StorageGCFinished: "storage.gc.finished",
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
  /** A call that needs protection on a paused workspace; error data is a WorkspacePausedData. */
  WorkspacePaused: -32002,
  /** workspace.pause while a restore is Applying; error data is a RestoreApplyingData. */
  RestoreApplying: -32003,
  /** workspace.register on a refused filesystem; error data is an UnsupportedFilesystemData. */
  UnsupportedFilesystem: -32004,
  /** workspace.register on a damaged store; error data is a StoreDamagedData. */
  StoreDamaged: -32005,
  /** The store is open to other users and not used (P1-FR-81); error data is a StorePermissionsData. */
  StorePermissions: -32006,
  /** A folder that macOS does not let the daemon read; error data is a FolderAccessDeniedData. */
  FolderAccessDenied: -32010,
  /** restore.apply or restore.undo while a restore of the workspace runs; error data is a RestoreInProgressData. */
  RestoreInProgress: -32007,
  /** storage.gc while a run for the workspace goes on; error data is a GCInProgressData. */
  GCInProgress: -32008,
  /** storage.gc on a registered workspace whose capture failed to start; error data is a CaptureNotRunningData. */
  CaptureNotRunning: -32009,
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

/** Stops protecting a workspace (P1-FR-08). */
export interface WorkspaceUnregisterParams {
  /** 32 lowercase hex digits. */
  workspace_id: string;
  /** Required: true keeps the history, false deletes it. */
  keep_history: boolean;
}

export type WorkspaceUnregisterResult = Record<string, never>;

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

/** Error data of ErrorCode.StorePermissions. */
export interface StorePermissionsData {
  /** The first entry of the store found too open. */
  path: string;
}

/** Error data of ErrorCode.FolderAccessDenied. */
export interface FolderAccessDeniedData {
  root: string;
}

export interface WorkspaceStatusParams {
  /** 32 lowercase hex digits. */
  workspace_id: string;
}

/** The states of docs/01-protection-guarantees.md section 7. */
export type WorkspaceState = "protected" | "catching_up" | "degraded" | "paused" | "unprotected";

/** The cause ids of docs/design/EXPERIENCE.md, status reasons, that the daemon sends. */
export type StatusCause =
  | "unwatched_dirs"
  | "backpressure"
  | "capture_slow"
  | "user_excluded"
  | "quota_near"
  | "scrub_corrupt"
  | "memory_ceiling"
  | "quota_reached"
  | "retention_shortened"
  | "key_file"
  | "git_objects_unprotected"
  | "store_permissions"
  | "store_disk_full"
  | "store_deleted"
  | "store_damaged"
  | "workspace_unreadable"
  | "unsupported_subtree"
  | "unsupported_fs"
  | "unregistered"
  | "disabled"
  | "folder_access_denied";

/** A folder a status reason names. */
export interface StatusItem {
  /** Relative to the workspace root. */
  path: string;
  /** For example the filesystem type. */
  detail: string;
}

export interface StatusReason {
  cause: StatusCause;
  /** The number the cause's copy names; absent when it names none. */
  count?: number;
  /** At most 3 folders, for a cause whose copy names them. */
  items?: StatusItem[];
}

export interface UnprotectedCounts {
  /** Folders excluded by a user rule (user_excluded). */
  excluded: number;
  /** Files over the size limit. */
  oversize: number;
  /** Folders counted under unwatched_dirs. */
  unwatched_dirs: number;
}

export interface IngestProgress {
  files_total: number;
  files_protected: number;
  untracked_done: boolean;
}

export interface WorkspaceStatusResult {
  state: WorkspaceState;
  /** Worst state first. */
  reasons: StatusReason[];
  /** Unix milliseconds; set only while paused. */
  paused_at?: number;
  lag_ms_p99: number;
  queue_depth: number;
  ingest?: IngestProgress;
  store_bytes: number;
  quota_bytes: number;
  unprotected: UnprotectedCounts;
  /** Gap records open now or ended in the last 24 h. */
  gaps_recent: number;
}

/** status.changed: sent when the state, the reasons or paused_at change. */
export interface StatusChangedParams extends WorkspaceStatusResult {
  workspace_id: string;
}

/**
 * action.risky: sent once per risky action (P1-FR-46, P1-FR-93; phase 1
 * section 5.6, "Risky action").
 */
export interface ActionRiskyParams {
  workspace_id: string;
  /** The workspace root: a window shows only the risky actions of its own folders. */
  root: string;
  /** Absent for an action still open (sent after 3 s), also one taken while paused. */
  action_id?: number;
  kind: string;
  /** Masked, as in timeline.list. */
  label: string;
  started_at_ms: number;
  /** started_seq of the action when first sent; an update repeats it. 0 while paused, where the update repeats the kind and started_at_ms first sent. */
  started_seq: number;
  /** The last notification of an action first sent while open: it closed, action_id names its row. Not shown again. */
  update: boolean;
  /** "deleted": risky by what it deleted, and files counts the deleted files; "changed": every file it changed. */
  change: "deleted" | "changed";
  files: number;
  /** Size of those files. */
  bytes: number;
  /** Of files, how many can be restored; while paused, how many have a copy from before the pause that the undo puts back. */
  restorable: number;
  /** The others of files by restore.Planner reason id, only those above 0; absent when all are restorable or the count failed. */
  not_restorable?: Partial<Record<string, number>>;
  paused: boolean;
}

export interface CheckpointBarrierParams {
  workspace_id: string;
  /** Bounds the barrier; 0 is the default, 5000. */
  timeout_ms: number;
}

export type BarrierReason =
  | "timeout"
  | "permission_denied"
  | "unsupported_filesystem"
  | "scan_failed"
  | "young";

export interface BarrierGap {
  /** Relative to the workspace root; absent for timeout. */
  path?: string;
  reason: BarrierReason;
  /** Set for unsupported_filesystem. */
  fs_type?: string;
}

export interface CheckpointBarrierResult {
  checkpoint_id: number;
  barrier_ok: boolean;
  duration_ms: number;
  gaps: BarrierGap[];
}

export interface WorkspacePauseParams {
  /** 32 lowercase hex digits. */
  workspace_id: string;
}

export interface WorkspacePauseResult {
  state: WorkspaceState;
}

export interface WorkspaceResumeParams {
  /** 32 lowercase hex digits. */
  workspace_id: string;
}

export interface WorkspaceResumeResult {
  state: WorkspaceState;
}

/** Error data of ErrorCode.WorkspacePaused. */
export interface WorkspacePausedData {
  workspace_id: string;
  /** Unix milliseconds. */
  paused_at: number;
}

/** Error data of ErrorCode.RestoreApplying. */
export interface RestoreApplyingData {
  workspace_id: string;
  restore_id: number;
}

/** What a purge would delete (P1-FR-83): exactly one field is set. */
export interface HistoryPurgePrepareParams {
  workspace_id?: string;
  /** Absolute path of a registered workspace root. */
  root?: string;
  all?: boolean;
}

export interface PurgeWorkspace {
  workspace_id: string;
  /** Empty for a workspace folder that no registered root uses; the purge removes it entirely. */
  root: string;
  /** History kept by an unregister: root is no longer protected by it, and the purge removes it entirely. */
  unregistered: boolean;
}

export interface HistoryPurgePrepareResult {
  /** Good for one history.purge of this scope, for a short time. */
  confirm_token: string;
  workspaces: PurgeWorkspace[];
  /** History on disk. */
  bytes: number;
}

/** Deletes history: the scope the token was issued for. */
export interface HistoryPurgeParams {
  workspace_id?: string;
  all?: boolean;
  confirm_token: string;
}

export type HistoryPurgeResult = Record<string, never>;

// Timeline (T1.3.6).

/** The largest TimelineListParams.limit. */
export const TIMELINE_MAX_LIMIT = 500;

/** Action kinds of Phase 1 (docs/02-architecture.md section 4.2). */
export type ActionKind =
  | "terminal_command"
  | "git_op"
  | "editor_session"
  | "external_burst"
  | "restore"
  | "manual_checkpoint";

export interface TimelineListParams {
  /** 32 lowercase hex digits. */
  workspace_id: string;
  /** The next_before_seq of the previous page; absent for the first page. */
  before_seq?: number;
  /** 1 to TIMELINE_MAX_LIMIT. */
  limit: number;
  filter?: TimelineFilter;
}

/** Narrows the Timeline (P1-FR-43). An unset field does not filter. */
export interface TimelineFilter {
  /** Glob over workspace-relative paths: `*` matches any run of characters, `/` included (SQLite GLOB). */
  path?: string;
  kinds?: ActionKind[];
  /** Unix milliseconds: actions that started in [since_ms, until_ms). */
  since_ms?: number;
  until_ms?: number;
}

export interface TimelineListResult {
  /** Newest first. */
  actions: TimelineAction[];
  /** Absent on the last page. */
  next_before_seq?: number;
}

export interface TimelineAction {
  action_id: number;
  kind: ActionKind;
  /** Command line, reflog line or checkpoint label with known token patterns masked; empty when none. */
  label: string;
  started_seq: number;
  /** Absent while the action is open. */
  ended_seq?: number;
  started_at_ms: number;
  /** Absent while the action is open. */
  ended_at_ms?: number;
  files: number;
  /** The file, when the action changed one. */
  path?: string;
  created: number;
  modified: number;
  deleted: number;
  /** Size after the action of created and modified files plus size before it of deleted ones. */
  bytes_changed: number;
  /** The risky action detector found the action risky when it was written (T1.3.4). */
  risky: boolean;
  /** The action started while protection was paused. */
  paused: boolean;
  /**
   * Files whose history holds what an undo puts back (P1-FR-41); while paused, those with a copy from before the pause that its undo puts back.
   * Absent from timeline.list while the daemon has not computed it yet; action.get always gives it.
   */
  restorable?: number;
  /** A manual_checkpoint only: its barrier found every covered path durable (L2); absent for other kinds. */
  barrier_ok?: boolean;
  /** Its changes were found when the daemon started: made while Rewindspace was not running (T1.7.11). */
  while_not_running: boolean;
}

// Timeline gap rows (T1.7.11).

/** The largest TimelineGapsParams.limit. */
export const TIMELINE_MAX_GAPS = 200;

/** The gaps open now or ended at or after since_ms. */
export interface TimelineGapsParams {
  workspace_id: string;
  since_ms: number;
  /** 1 to TIMELINE_MAX_GAPS. */
  limit: number;
}

export interface TimelineGapsResult {
  /** Newest start first. */
  gaps: ReportGap[];
  /** Older gaps match too. */
  more: boolean;
}

// Event sources (T1.3.1).

/** Limits of events.ingest; a call over any of them is refused whole with InvalidParams. */
export const EVENTS_MAX_PER_CALL = 256;
export const EVENTS_MAX_PATH_BYTES = 4096;
export const EVENTS_MAX_LINE_BYTES = 16 * 1024;
export const EVENTS_MAX_ID_BYTES = 64;
export const EVENTS_MAX_BRANCH_BYTES = 1024;

/** The events of one workspace folder, each list in the order they were seen. */
export interface EventsIngestParams {
  /** The workspace folder; it must be a protected (registered) folder. */
  root: string;
  saves?: EditorSaveEvent[];
  commands?: TerminalCommandEvent[];
  git?: GitStateEvent[];
  /** Events of this folder dropped since the last accepted call because the queue was full. */
  dropped?: number;
}

export interface EditorSaveEvent {
  at_ms: number;
  /** Relative to the root, with "/" separators. */
  path: string;
}

/** The start or the end of a terminal command (shell integration); the end repeats the start's fields. */
export interface TerminalCommandEvent {
  /** The same in the start and the end of one command. */
  id: string;
  /** Cut to EVENTS_MAX_LINE_BYTES; empty when unknown. */
  line: string;
  /** Relative to the root, "." the root itself, "" outside the root or unknown. */
  cwd: string;
  start_ms: number;
  /** Absent in the start of a command. */
  end_ms?: number;
  /** Absent in the start and when the shell reported none. */
  exit_code?: number;
}

/** A HEAD change the VS Code Git extension reported. */
export interface GitStateEvent {
  at_ms: number;
  /** Repository root relative to the root, "." the root itself, "" when it is above the root. */
  repo: string;
  /** "" when HEAD is detached or unknown. */
  branch: string;
  /** Hex commit id, "" when unknown. */
  commit: string;
}

export type EventsIngestResult = Record<string, never>;

// Restore (T1.4.6).

/** Error data of ErrorCode.RestoreInProgress. */
export interface RestoreInProgressData {
  workspace_id: string;
}

export type RestoreKind = "file" | "action_undo" | "selection" | "checkpoint" | "to_copy" | "resume";

/**
 * Asks for a restore plan. kind says which other fields it needs: file a
 * version_id; action_undo an action_id; selection an action_id and paths;
 * checkpoint a checkpoint_id, with subtree and exact optional; to_copy a
 * version_id and dest; resume a restore_id (a failed restore, resumed with
 * its conflict policy).
 */
export interface RestorePlanParams {
  workspace_id: string;
  kind: RestoreKind;
  version_id?: number;
  action_id?: number;
  /** Workspace-relative paths of the action. */
  paths?: string[];
  checkpoint_id?: number;
  /** Workspace-relative folder or file; absent for the whole workspace. */
  subtree?: string;
  /** Also delete the files created after the checkpoint. */
  exact?: boolean;
  /** Workspace-relative path that must not exist. */
  dest?: string;
  /** The failed restore a resume plan names. */
  restore_id?: number;
}

export interface RestorePlanResult {
  /** Kept by the daemon until the plan is applied or the daemon stops. */
  plan_id: string;
  summary: RestoreSummary;
  /** The undo of an action taken while paused. */
  paused_action: boolean;
  /** Every item, by path. */
  items_preview: RestoreItem[];
  not_restorable: RestorePath[];
  /** Items whose current content cannot be saved first. */
  uncovered: RestorePath[];
}

export interface RestoreSummary {
  files: number;
  bytes: number;
  deletes: number;
}

export interface RestoreItem {
  path: string;
  change: "write" | "delete";
}

export interface RestorePath {
  path: string;
  reason: string;
}

export interface RestoreApplyParams {
  plan_id: string;
  conflict_policy: "skip" | "overwrite";
}

/** Returned once the pre-restore checkpoint is taken; restore.progress notifications follow. */
export interface RestoreApplyResult {
  restore_id: number;
}

export interface RestoreUndoParams {
  workspace_id: string;
  restore_id: number;
}

/** The plan that undoes the restore, with the preview restore.plan gives (T1.7.4). */
export type RestoreUndoResult = RestorePlanResult;

export type RestoreState = "applying" | "committed" | "failed" | "rolled_back";

/** Sent after each batch of a restore and when it ends. */
export interface RestoreProgressParams {
  workspace_id: string;
  restore_id: number;
  plan_id: string;
  state: RestoreState;
  done: number;
  total: number;
  /** Once the restore ends: the items left as they were. */
  skipped?: RestorePath[];
  /** Why the restore failed. */
  error?: string;
}

/** Asks for the restores of a workspace recorded at or after since_ms (T1.7.12). */
export interface RestoreListParams {
  workspace_id: string;
  since_ms: number;
}

export interface RestoreListResult {
  /** When this daemon started: a restore recorded before it was recorded by an earlier one. */
  daemon_started_at_ms: number;
  /** Newest first, at most 20. */
  restores: RestoreListItem[];
}

export interface RestoreListItem {
  restore_id: number;
  state: RestoreState;
  created_at_ms: number;
  /** Set once the restore is committed or rolled back. */
  finished_at_ms?: number;
  /** Set when a start of this daemon resumed it or rolled it back; kept in memory only. */
  recovered?: RestoreRecovered;
}

export interface RestoreRecovered {
  outcome: "resumed" | "rolled_back";
  /** total without the items of skipped. */
  done: number;
  total: number;
  /** The items the resume or the rollback left as they were. */
  skipped: RestorePath[];
  /** Items a resumed restore was done with before the interruption: whether one was skipped is not recorded. */
  unreported: number;
}

export interface ActionGetParams {
  workspace_id: string;
  action_id: number;
}

export interface ActionGetResult {
  action: TimelineAction;
  /** By path. */
  files: ActionFile[];
}

export interface ActionFile {
  path: string;
  /** "temporary": created and deleted inside the action. */
  change: "created" | "modified" | "deleted" | "temporary";
  /** Version right before the action; absent when there was no content. */
  before?: number;
  /** Version at the end of the action; absent when there is no content. */
  after?: number;
  /** The history holds what an undo of the action puts back. */
  restorable: boolean;
  /** Why it is not restorable. */
  reason?: string;
}

/** Largest file.history limit. */
export const FILE_HISTORY_MAX_LIMIT = 500;

/** Largest range object.read returns inline; a larger one comes in a temp file. */
export const OBJECT_READ_INLINE_MAX = 512 * 1024;

export interface FileHistoryParams {
  workspace_id: string;
  /** Relative to the workspace root, with "/" separators; absolute paths and ".." are refused. */
  path: string;
  /** The next_before_seq of the previous page; absent for the first page. */
  before_seq?: number;
  /** 1 to FILE_HISTORY_MAX_LIMIT. */
  limit: number;
}

/** One page of the versions of a path, newest first. */
export interface FileHistoryResult {
  /** The path matches a secret pattern: show its content only after an explicit Reveal (P1-FR-53). */
  secret: boolean;
  /**
   * The workspace's current capture scope does not keep the path: a secret
   * file that is not opted in. Absent otherwise, and when no capture runs.
   */
  not_protected?: "secret_file";
  versions: FileVersion[];
  /** before_seq of the next page; absent on the last page. */
  next_before_seq?: number;
}

/** "symlink": the content is the link target; "missed": a change that was never read. */
export type VersionKind = "content" | "symlink" | "tombstone" | "missed";

export interface FileVersion {
  version_id: number;
  seq: number;
  kind: VersionKind;
  /** Size, st_mode and mtime the capture read; 0 for a tombstone and a missed marker. */
  size: number;
  mode: number;
  mtime_ms: number;
  captured_at_ms: number;
  /** The Timeline action of the version; absent when it is in none. */
  action_id?: number;
  /** Id of the stored content (64 hex digits), the hash summary of a binary file; absent without content. */
  object_id?: string;
  /** A restore of this version can put back what it recorded. */
  restorable: boolean;
  /** Why not: "missed_version", "corrupt" or "history_expired". */
  reason?: string;
}

export interface ObjectReadParams {
  workspace_id: string;
  version_id: number;
  /** 0 or more. */
  offset: number;
  /** 1 or more. */
  length: number;
}

/**
 * The range asked, cut at the end of the content: inline in data_b64 when it
 * is at most OBJECT_READ_INLINE_MAX bytes, else in temp_path (mode 0600),
 * which the client deletes once read.
 */
export interface ObjectReadResult {
  data_b64?: string;
  temp_path?: string;
  /** The range reaches the end of the content. */
  eof: boolean;
  /** Length of the whole content. */
  size: number;
}

/** Bounds of the lists of workspace.report and storage.usage. */
export const REPORT_MAX_ITEMS = 20;
export const REPORT_MAX_GAPS = 50;
export const USAGE_MAX_PATHS = 20;

export interface WorkspaceReportParams {
  workspace_id: string;
}

/** The Protection Report of a workspace (P1-FR-92). */
export interface WorkspaceReportResult {
  /** Absent while no capture of the workspace runs (kept history, a stopped capture). */
  coverage?: ReportCoverage;
  /** Capture time of the newest version stored; 0 when none. */
  last_durable_ms: number;
  /** Open now or ended in the last 7 days, newest start first, at most REPORT_MAX_GAPS of gaps_total. */
  gaps: ReportGap[];
  gaps_total: number;
}

export interface ReportCoverage {
  /** In-scope regular files at or below the per-file limit, and symlinks. */
  in_scope: number;
  /** Of those, the files whose content on disk now has a durable version. Absent while paused. */
  protected?: number;
  /** Out of scope, by class and rule. */
  excluded: ReportExclusion[];
  max_file_bytes: number;
  /** Largest first, at most REPORT_MAX_ITEMS of oversize_total. */
  oversize: ReportFile[];
  oversize_total: number;
  /** Folders without a watch, sorted, at most REPORT_MAX_ITEMS of unwatched_total. */
  unwatched: string[];
  unwatched_total: number;
  /** The walk stopped at its time budget or could not read a folder: the counts are lower bounds. */
  partial: boolean;
}

export type ExclusionClass = "excluded_default" | "excluded_user" | "excluded_secret" | "unsupported_subtree";

export interface ReportExclusion {
  class: ExclusionClass;
  rule: string;
  folders: number;
  files: number;
}

export interface ReportFile {
  path: string;
  size: number;
}

export interface ReportGap {
  from_ms: number;
  /** Absent while open. */
  to_ms?: number;
  /** Absent for the whole workspace. */
  scope?: string;
  reason: string;
}

export interface StorageUsageParams {
  workspace_id: string;
}

/** What the history of a workspace uses on disk (P1-FR-74). */
export interface StorageUsageResult {
  total_bytes: number;
  pack_bytes: number;
  content_bytes: number;
  chunk_bytes: number;
  manifest_bytes: number;
  unreferenced_bytes: number;
  metadata_bytes: number;
  git_link_bytes: number;
  other_bytes: number;
  /** Largest first, at most USAGE_MAX_PATHS. */
  top_paths: UsagePath[];
}

export interface UsagePath {
  path: string;
  bytes: number;
  versions: number;
}

export interface StorageGCParams {
  workspace_id: string;
  /** Also compact the sealed packs that are half live or more; never shortens retention. */
  aggressive: boolean;
}

/** Returned once the run started; storage.gc.finished follows. */
export type StorageGCResult = Record<string, never>;

/** Sent when a run of storage.gc ends. */
export interface StorageGCFinishedParams {
  workspace_id: string;
  /** How much the pack files shrank over the run. */
  freed_bytes: number;
  /** A failed restore held GC back. */
  busy: boolean;
  /** Why the run failed or stopped; what it removed stays removed. */
  error?: string;
}

/** Error data of ErrorCode.GCInProgress. */
export interface GCInProgressData {
  workspace_id: string;
}

/** Error data of ErrorCode.CaptureNotRunning. */
export interface CaptureNotRunningData {
  workspace_id: string;
}

// Manual checkpoints (T1.4.7).

/** Longest label of checkpoint.create, in bytes of UTF-8, after trimming. */
export const CHECKPOINT_MAX_LABEL_BYTES = 256;

export interface CheckpointCreateParams {
  workspace_id: string;
  /** Names the checkpoint on the Timeline; empty for none. Trimmed; at most CHECKPOINT_MAX_LABEL_BYTES bytes, no control character. */
  label: string;
}

export interface CheckpointCreateResult {
  checkpoint_id: number;
  /** The started_seq of its manual_checkpoint action on the Timeline. */
  seq: number;
  barrier_ok: boolean;
  /** Empty when barrier_ok. */
  gaps: BarrierGap[];
}
