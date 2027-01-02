import { readdirSync, readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";

import {
  type ActionRiskyParams,
  ErrorCode,
  Method,
  PROTOCOL_VERSION,
  type CheckpointBarrierParams,
  type CheckpointBarrierResult,
  type CheckpointCreateParams,
  type CheckpointCreateResult,
  type EventsIngestParams,
  type EventsIngestResult,
  type RestoreApplyingData,
  type WorkspacePauseParams,
  type WorkspacePauseResult,
  type WorkspacePausedData,
  type WorkspaceResumeParams,
  type WorkspaceResumeResult,
  type HelloParams,
  type HistoryPurgeParams,
  type HistoryPurgePrepareParams,
  type HistoryPurgePrepareResult,
  type HistoryPurgeResult,
  type HelloResult,
  type ProtocolMismatchData,
  type SettingsSetParams,
  type SettingsSetResult,
  type ShutdownParams,
  type ShutdownResult,
  type StatusChangedParams,
  type StatusParams,
  type StatusResult,
  type StoreDamagedData,
  type StorePermissionsData,
  type FolderAccessDeniedData,
  type TimelineListParams,
  type TimelineAction,
  type TimelineListResult,
  type TimelineGapsParams,
  type TimelineGapsResult,
  type ActionGetParams,
  type ActionGetResult,
  type FileHistoryParams,
  type FileHistoryResult,
  type ObjectReadParams,
  type ObjectReadResult,
  type RestoreApplyParams,
  type RestoreApplyResult,
  type RestoreInProgressData,
  type RestorePlanParams,
  type RestorePlanResult,
  type RestoreProgressParams,
  type RestoreUndoParams,
  type RestoreListParams,
  type RestoreListResult,
  type RestoreUndoResult,
  type UnsupportedFilesystemData,
  type WorkspaceProbeParams,
  type WorkspaceProbeResult,
  type WorkspaceRegisterParams,
  type WorkspaceRegisterResult,
  type WorkspaceUnregisterParams,
  type WorkspaceUnregisterResult,
  type WorkspaceStatusParams,
  type WorkspaceStatusResult,
  type WorkspaceReportParams,
  type WorkspaceReportResult,
  type StorageUsageParams,
  type StorageUsageResult,
  type StorageGCParams,
  type StorageGCResult,
  type StorageGCFinishedParams,
  type GCInProgressData,
  type CaptureNotRunningData,
  Notification,
} from "./protocol";

// Shared with the Go tests (internal/proto/proto_test.go).
const goldenDir = new URL("../../testdata/protocol/", import.meta.url);

// Makes every property required, also in nested objects and array elements,
// so a typed sample has to spell out optional fields too.
type DeepRequired<T> = T extends readonly (infer U)[]
  ? DeepRequired<U>[]
  : T extends object
    ? { [K in keyof T]-?: DeepRequired<T[K]> }
    : T;

// One typed sample per golden file. `satisfies` makes tsc reject a missing
// field, an extra field or a value outside a literal type; the test below
// makes vitest reject any difference from the golden file. An action
// leaves out the optional fields its kind never sets (the goldenAbsent list
// of internal/proto/proto_test.go): its Omit names them.
const samples: Record<string, unknown> = {
  [`${Method.Hello}.params.json`]: {
    client: "vscode",
    client_version: "0.1.0",
    protocol: 1,
  } satisfies DeepRequired<HelloParams>,
  [`${Method.Hello}.result.json`]: {
    daemon_version: "0.1.0",
    protocol: 1,
    capabilities: [],
  } satisfies DeepRequired<HelloResult>,
  [`${Method.Status}.params.json`]: {} satisfies DeepRequired<StatusParams>,
  [`${Method.Status}.result.json`]: {
    daemon_version: "0.1.0",
    protocol: 1,
    uptime_ms: 86400000,
    pid: 4242,
  } satisfies DeepRequired<StatusResult>,
  [`${Method.Shutdown}.params.json`]: {
    reason: "upgrade",
  } satisfies DeepRequired<ShutdownParams>,
  [`${Method.Shutdown}.result.json`]: {} satisfies DeepRequired<ShutdownResult>,
  [`${Method.CheckpointBarrier}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
    timeout_ms: 5000,
  } satisfies DeepRequired<CheckpointBarrierParams>,
  [`${Method.CheckpointBarrier}.result.json`]: {
    checkpoint_id: 42,
    barrier_ok: false,
    duration_ms: 5000,
    gaps: [{ path: "vendor/cache", reason: "unsupported_filesystem", fs_type: "tmpfs" }],
  } satisfies DeepRequired<CheckpointBarrierResult>,
  [`${Method.WorkspaceProbe}.params.json`]: {
    root: "/home/ana/projects/app",
  } satisfies DeepRequired<WorkspaceProbeParams>,
  [`${Method.WorkspaceProbe}.result.json`]: {
    fs_type: "ext4",
    supported: true,
    reason: "Set only when supported is false; a golden file sets every field.",
    estimate: { files: 20000, bytes: 356515840, dirs: 1800, partial: false },
    watches: { in_use: 14000, max: 524288, warn: false },
  } satisfies DeepRequired<WorkspaceProbeResult>,
  [`${Method.WorkspaceRegister}.params.json`]: {
    root: "/home/ana/projects/app",
    protect_secrets: false,
  } satisfies DeepRequired<WorkspaceRegisterParams>,
  [`${Method.WorkspaceRegister}.result.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
  } satisfies DeepRequired<WorkspaceRegisterResult>,
  [`${Method.WorkspaceUnregister}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
    keep_history: true,
  } satisfies DeepRequired<WorkspaceUnregisterParams>,
  [`${Method.WorkspaceUnregister}.result.json`]: {} satisfies DeepRequired<WorkspaceUnregisterResult>,
  [`${Method.SettingsSet}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
    key: "exclude",
    value: ["dist/", "*.log"],
  } satisfies DeepRequired<SettingsSetParams>,
  [`${Method.SettingsSet}.result.json`]: {} satisfies DeepRequired<SettingsSetResult>,
  [`${Method.WorkspaceStatus}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
  } satisfies DeepRequired<WorkspaceStatusParams>,
  [`${Method.WorkspaceStatus}.result.json`]: {
    state: "paused",
    reasons: [
      {
        cause: "unsupported_subtree",
        count: 2,
        items: [
          { path: "data", detail: "tmpfs" },
          { path: "win", detail: "drvfs" },
        ],
      },
    ],
    paused_at: 1766677320000,
    lag_ms_p99: 210,
    queue_depth: 3,
    ingest: { files_total: 20000, files_protected: 12400, untracked_done: true },
    store_bytes: 4939212390,
    quota_bytes: 5368709120,
    unprotected: { excluded: 2, oversize: 0, unwatched_dirs: 0 },
    gaps_recent: 1,
  } satisfies DeepRequired<WorkspaceStatusResult>,
  [`${Notification.StatusChanged}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
    state: "paused",
    reasons: [
      {
        cause: "unsupported_subtree",
        count: 2,
        items: [
          { path: "data", detail: "tmpfs" },
          { path: "win", detail: "drvfs" },
        ],
      },
    ],
    paused_at: 1766677320000,
    lag_ms_p99: 210,
    queue_depth: 3,
    ingest: { files_total: 20000, files_protected: 12400, untracked_done: true },
    store_bytes: 4939212390,
    quota_bytes: 5368709120,
    unprotected: { excluded: 2, oversize: 0, unwatched_dirs: 0 },
    gaps_recent: 1,
  } satisfies DeepRequired<StatusChangedParams>,
  "error.protocol_mismatch.data.json": {
    daemon_protocol: 1,
    client_protocol: 2,
  } satisfies DeepRequired<ProtocolMismatchData>,
  "error.folder_access_denied.data.json": {
    root: "/Users/dev/Documents/app",
  } satisfies DeepRequired<FolderAccessDeniedData>,
  "error.unsupported_filesystem.data.json": {
    root: "/mnt/c/work/app",
    fs_type: "9p",
    reason:
      "WSL does not report file changes on Windows drives. Move the project into the Linux filesystem, for example ~/projects.",
  } satisfies DeepRequired<UnsupportedFilesystemData>,
  "error.store_damaged.data.json": {
    reason: "store_toml_missing",
  } satisfies DeepRequired<StoreDamagedData>,
  "error.store_permissions.data.json": {
    path: "/home/user/.local/share/rewindspace/store.toml",
  } satisfies DeepRequired<StorePermissionsData>,
  [`${Method.WorkspacePause}.params.json`]: { workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374" } satisfies DeepRequired<WorkspacePauseParams>,
  [`${Method.WorkspacePause}.result.json`]: { state: "paused" } satisfies DeepRequired<WorkspacePauseResult>,
  [`${Method.WorkspaceResume}.params.json`]: { workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374" } satisfies DeepRequired<WorkspaceResumeParams>,
  [`${Method.WorkspaceResume}.result.json`]: { state: "catching_up" } satisfies DeepRequired<WorkspaceResumeResult>,
  [`${Method.HistoryPurgePrepare}.params.json`]: { workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374", root: "/home/dev/app", all: true } satisfies DeepRequired<HistoryPurgePrepareParams>,
  [`${Method.HistoryPurgePrepare}.result.json`]: {
    confirm_token: "9b1c4f7a2e6d4a0bb3f8c5d1e7a90246",
    workspaces: [{ workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374", root: "/home/dev/app", unregistered: false }],
    bytes: 1288490189,
  } satisfies DeepRequired<HistoryPurgePrepareResult>,
  [`${Method.HistoryPurge}.params.json`]: { workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374", all: true, confirm_token: "9b1c4f7a2e6d4a0bb3f8c5d1e7a90246" } satisfies DeepRequired<HistoryPurgeParams>,
  [`${Method.HistoryPurge}.result.json`]: {} satisfies DeepRequired<HistoryPurgeResult>,
  "error.workspace_paused.data.json": { workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374", paused_at: 1766677320000 } satisfies DeepRequired<WorkspacePausedData>,
  "error.restore_applying.data.json": { workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374", restore_id: 7 } satisfies DeepRequired<RestoreApplyingData>,
  [`${Method.TimelineList}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
    before_seq: 1200,
    limit: 200,
    filter: { path: "src/*.py", kinds: ["terminal_command", "external_burst"], since_ms: 1766670000000, until_ms: 1766677320000 },
  } satisfies DeepRequired<TimelineListParams>,
  [`${Method.TimelineGaps}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
    since_ms: 1766670000000,
    limit: 200,
  } satisfies DeepRequired<TimelineGapsParams>,
  [`${Method.TimelineGaps}.result.json`]: {
    gaps: [
      { from_ms: 1766677200000, to_ms: 1766677260000, reason: "daemon_stopped" },
      { from_ms: 1766671000000, scope: "dist", reason: "backpressure" },
    ],
    more: true,
  } satisfies TimelineGapsResult,
  [`${Method.TimelineList}.result.json`]: {
    actions: [
      {
        action_id: 18,
        kind: "manual_checkpoint",
        label: "before the refactor",
        started_seq: 1200,
        started_at_ms: 1766677260000,
        files: 0,
        created: 0,
        modified: 0,
        deleted: 0,
        bytes_changed: 0,
        paused: false,
        risky: false,
        while_not_running: false,
        restorable: 0,
        barrier_ok: true,
      } satisfies Omit<DeepRequired<TimelineAction>, "ended_seq" | "ended_at_ms" | "path">,
      {
        action_id: 17,
        kind: "terminal_command",
        label: "rm -rf dist/ data/",
        started_seq: 1180,
        ended_seq: 1199,
        started_at_ms: 1766677200000,
        ended_at_ms: 1766677201500,
        files: 1,
        path: "data/users.csv",
        created: 0,
        modified: 0,
        deleted: 1,
        bytes_changed: 40055,
        paused: false,
        risky: true,
        while_not_running: false,
        restorable: 1,
      } satisfies Omit<DeepRequired<TimelineAction>, "barrier_ok">,
    ],
    next_before_seq: 1180,
  } satisfies Required<TimelineListResult>,
  [`${Method.EventsIngest}.params.json`]: {
    root: "/home/dev/app",
    saves: [{ at_ms: 1766677200000, path: "src/main.go" }],
    commands: [
      {
        id: "5f3a9c1e-17",
        line: "rm -rf dist/ data/",
        cwd: ".",
        start_ms: 1766677201000,
        end_ms: 1766677201500,
        exit_code: 0,
      },
    ],
    git: [{ at_ms: 1766677202000, repo: ".", branch: "fix", commit: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a3743f2a9c4e" }],
    dropped: 3,
  } satisfies DeepRequired<EventsIngestParams>,
  [`${Method.EventsIngest}.result.json`]: {} satisfies DeepRequired<EventsIngestResult>,
  [`${Notification.ActionRisky}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
    root: "/home/dev/app",
    action_id: 17,
    kind: "terminal_command",
    label: "rm -rf dist/ data/",
    started_at_ms: 1766677200000,
    started_seq: 1180,
    update: true,
    change: "deleted",
    files: 214,
    bytes: 40055603,
    restorable: 198,
    not_restorable: { missed_version: 13, changed_by_other_action: 3 },
    paused: false,
  } satisfies DeepRequired<ActionRiskyParams>,
  [`${Method.RestorePlan}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
    kind: "checkpoint",
    version_id: 1204,
    action_id: 17,
    paths: ["data/users.csv"],
    checkpoint_id: 42,
    subtree: "data",
    exact: true,
    dest: "data/users.restored.csv",
    restore_id: 7,
  } satisfies DeepRequired<RestorePlanParams>,
  [`${Method.RestorePlan}.result.json`]: {
    plan_id: "9b1c0e7a2f4d4c8e8a6b5d3f1e0c2a47",
    summary: { files: 198, bytes: 40055001, deletes: 2 },
    paused_action: false,
    items_preview: [{ path: "data/users.csv", change: "write" }],
    not_restorable: [{ path: "data/cache.bin", reason: "missed_version" }],
    uncovered: [{ path: "data/dump.sql", reason: "over_size" }],
  } satisfies DeepRequired<RestorePlanResult>,
  [`${Method.RestoreApply}.params.json`]: {
    plan_id: "9b1c0e7a2f4d4c8e8a6b5d3f1e0c2a47",
    conflict_policy: "skip",
  } satisfies DeepRequired<RestoreApplyParams>,
  [`${Method.RestoreApply}.result.json`]: { restore_id: 7 } satisfies DeepRequired<RestoreApplyResult>,
  [`${Method.RestoreUndo}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
    restore_id: 7,
  } satisfies DeepRequired<RestoreUndoParams>,
  [`${Method.RestoreList}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
    since_ms: 1766677200000,
  } satisfies DeepRequired<RestoreListParams>,
  [`${Method.RestoreList}.result.json`]: {
    daemon_started_at_ms: 1766677260000,
    restores: [
      {
        restore_id: 7,
        state: "committed",
        created_at_ms: 1766677201000,
        finished_at_ms: 1766677259000,
        recovered: {
          outcome: "resumed",
          done: 197,
          total: 198,
          skipped: [{ path: "src/auth.py", reason: "conflict" }],
          unreported: 100,
        },
      },
    ],
  } satisfies DeepRequired<RestoreListResult>,
  [`${Method.RestoreUndo}.result.json`]: {
    plan_id: "5e2a7c9b0d1f4e6a8c3b2d4f6a8e0c1b",
    summary: { files: 196, bytes: 40050001, deletes: 0 },
    paused_action: false,
    items_preview: [{ path: "data/users.csv", change: "write" }],
    not_restorable: [{ path: "data/big.bin", reason: "quota_reached" }],
    uncovered: [{ path: "data/dump.sql", reason: "over_size" }],
  } satisfies DeepRequired<RestoreUndoResult>,
  [`${Notification.RestoreProgress}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
    restore_id: 7,
    plan_id: "9b1c0e7a2f4d4c8e8a6b5d3f1e0c2a47",
    state: "failed",
    done: 1000,
    total: 1200,
    skipped: [{ path: "src/auth.py", reason: "conflict" }],
    error: "restore apply: items 1000 to 1199: syncfs: input/output error",
  } satisfies DeepRequired<RestoreProgressParams>,
  [`${Method.ActionGet}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
    action_id: 17,
  } satisfies DeepRequired<ActionGetParams>,
  [`${Method.ActionGet}.result.json`]: {
    action: {
      action_id: 17,
      kind: "terminal_command",
      label: "sed -i s/a/b/ data/users.csv",
      started_seq: 1180,
      ended_seq: 1199,
      started_at_ms: 1766677200000,
      ended_at_ms: 1766677201500,
      files: 1,
      path: "data/users.csv",
      created: 0,
      modified: 1,
      deleted: 0,
      bytes_changed: 40055,
      paused: false,
      risky: false,
      while_not_running: false,
      restorable: 1,
    } satisfies Omit<DeepRequired<TimelineAction>, "barrier_ok">,
    files: [
      {
        path: "data/users.csv",
        change: "modified",
        before: 1170,
        after: 1195,
        restorable: false,
        reason: "history_expired",
      },
    ] satisfies DeepRequired<ActionGetResult["files"]>,
  } satisfies Required<ActionGetResult>,
  [`${Method.FileHistory}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
    path: "data/users.csv",
    before_seq: 1300,
    limit: 100,
  } satisfies DeepRequired<FileHistoryParams>,
  [`${Method.FileHistory}.result.json`]: {
    secret: true,
    not_protected: "secret_file",
    versions: [
      {
        version_id: 1195,
        seq: 1199,
        kind: "content",
        size: 40055,
        mode: 33188,
        mtime_ms: 1766677201400,
        captured_at_ms: 1766677201450,
        action_id: 17,
        object_id: "9b1f0c3e5a7d2468ace0f1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f6",
        restorable: false,
        reason: "history_expired",
      },
    ],
    next_before_seq: 1199,
  } satisfies DeepRequired<FileHistoryResult>,
  [`${Method.ObjectRead}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
    version_id: 1195,
    offset: 0,
    length: 524288,
  } satisfies DeepRequired<ObjectReadParams>,
  [`${Method.ObjectRead}.result.json`]: {
    data_b64: "aWQsbmFtZQo=",
    temp_path: "/run/user/1000/rewindspace/tmp/object-2734912845",
    eof: true,
    size: 8,
  } satisfies DeepRequired<ObjectReadResult>,
  [`${Method.CheckpointCreate}.params.json`]: {
    workspace_id: "4f9c2a1be07d43c5a8e6b1d2f3c4a5b6",
    label: "before the refactor",
  } satisfies DeepRequired<CheckpointCreateParams>,
  [`${Method.CheckpointCreate}.result.json`]: {
    checkpoint_id: 43,
    seq: 1200,
    barrier_ok: false,
    gaps: [{ path: "vendor/cache", reason: "unsupported_filesystem", fs_type: "tmpfs" }],
  } satisfies DeepRequired<CheckpointCreateResult>,
  "error.restore_in_progress.data.json": {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
  } satisfies DeepRequired<RestoreInProgressData>,
  [`${Method.WorkspaceReport}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
  } satisfies DeepRequired<WorkspaceReportParams>,
  [`${Method.WorkspaceReport}.result.json`]: {
    coverage: {
      in_scope: 1840,
      protected: 1838,
      excluded: [
        { class: "excluded_default", rule: "node_modules/", folders: 3, files: 0 },
        { class: "excluded_secret", rule: ".env", folders: 0, files: 1 },
      ],
      max_file_bytes: 33554432,
      oversize: [{ path: "data/dump.sql", size: 52428800 }],
      oversize_total: 1,
      unwatched: ["vendor/big"],
      unwatched_total: 1,
      partial: false,
    },
    last_durable_ms: 1766677201500,
    gaps: [{ from_ms: 1766670000000, to_ms: 1766670004000, scope: "vendor/big", reason: "backpressure" }],
    gaps_total: 1,
  } satisfies DeepRequired<WorkspaceReportResult>,
  [`${Method.StorageUsage}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
  } satisfies DeepRequired<StorageUsageParams>,
  [`${Method.StorageUsage}.result.json`]: {
    total_bytes: 52690944,
    pack_bytes: 50331648,
    content_bytes: 20971520,
    chunk_bytes: 25165824,
    manifest_bytes: 4096,
    unreferenced_bytes: 4190208,
    metadata_bytes: 2097152,
    git_link_bytes: 262144,
    other_bytes: 0,
    top_paths: [{ path: "data/dump.sql", bytes: 25169920, versions: 3 }],
  } satisfies DeepRequired<StorageUsageResult>,
  [`${Method.StorageGC}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
    aggressive: true,
  } satisfies DeepRequired<StorageGCParams>,
  [`${Method.StorageGC}.result.json`]: {} satisfies DeepRequired<StorageGCResult>,
  [`${Notification.StorageGCFinished}.params.json`]: {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
    freed_bytes: 8388608,
    busy: true,
    error: "storage.gc stopped: the capture of the workspace stopped, its history was purged or the daemon stopped; what it removed stays removed",
  } satisfies DeepRequired<StorageGCFinishedParams>,
  "error.gc_in_progress.data.json": {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
  } satisfies DeepRequired<GCInProgressData>,
  "error.capture_not_running.data.json": {
    workspace_id: "3f2a9c4e1b7d40e8a6c5f0d9e2b1a374",
  } satisfies DeepRequired<CaptureNotRunningData>,
};

function readGolden(file: string): unknown {
  return JSON.parse(readFileSync(new URL(file, goldenDir), "utf8"));
}

describe("protocol golden files", () => {
  it.each(Object.keys(samples))("%s equals its typed sample", (file) => {
    expect(samples[file]).toStrictEqual(readGolden(file));
  });

  it("has a typed sample for every golden file", () => {
    const onDisk = readdirSync(goldenDir)
      .filter((f) => f.endsWith(".json"))
      .sort();
    expect(Object.keys(samples).sort()).toStrictEqual(onDisk);
  });

  it("fails when the golden file lacks a field of the sample", () => {
    const golden = readGolden(`${Method.Hello}.params.json`) as Record<string, unknown>;
    delete golden.client_version;
    expect(samples[`${Method.Hello}.params.json`]).not.toStrictEqual(golden);
  });

  it("fails when the golden file has a field the sample lacks", () => {
    const golden = readGolden(`${Method.Hello}.params.json`) as Record<string, unknown>;
    golden.extra = true;
    expect(samples[`${Method.Hello}.params.json`]).not.toStrictEqual(golden);
  });

  it("makes tsc reject a sample with a missing field or a wrong literal", () => {
    // The checks are the @ts-expect-error lines: `npm run build` (tsc) fails
    // if either sample compiles.
    // @ts-expect-error: client_version is missing
    const missing = { client: "vscode", protocol: 1 } satisfies DeepRequired<HelloParams>;
    // @ts-expect-error: "reboot" is not a shutdown reason
    const wrongLiteral = { reason: "reboot" } satisfies DeepRequired<ShutdownParams>;
    // @ts-expect-error: an optional field is still required in a sample
    const optionalLeftOut = {} satisfies DeepRequired<ShutdownParams>;
    expect([missing, wrongLiteral, optionalLeftOut]).toHaveLength(3);
  });
});

describe("protocol constants", () => {
  it("uses protocol major version 1", () => {
    expect(PROTOCOL_VERSION).toBe(1);
  });

  it("pins every error code number", () => {
    expect(ErrorCode).toStrictEqual({
      ParseError: -32700,
      InvalidRequest: -32600,
      MethodNotFound: -32601,
      InvalidParams: -32602,
      InternalError: -32603,
      ProtocolMismatch: -32001,
      WorkspacePaused: -32002,
      RestoreApplying: -32003,
      UnsupportedFilesystem: -32004,
      StoreDamaged: -32005,
      StorePermissions: -32006,
      FolderAccessDenied: -32010,
      RestoreInProgress: -32007,
      GCInProgress: -32008,
      CaptureNotRunning: -32009,
    });
  });

  it("keeps custom error codes in -32099..-32000", () => {
    const standard: readonly number[] = [-32700, -32600, -32601, -32602, -32603];
    for (const code of Object.values(ErrorCode) as number[]) {
      if (!standard.includes(code)) {
        expect(code).toBeGreaterThanOrEqual(-32099);
        expect(code).toBeLessThanOrEqual(-32000);
      }
    }
  });
});
