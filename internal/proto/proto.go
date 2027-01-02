// Package proto holds the IPC types shared by the daemon and its clients:
// the params and result of each JSON-RPC method and the error codes.
//
// The TypeScript side mirrors these types by hand in extension/src/protocol.ts.
// Golden files in testdata/protocol keep the two in sync (docs/phases/
// phase-0-foundation.md section 4.2): change a type, its golden file and the
// TypeScript type together.
package proto

import "encoding/json"

// ProtocolVersion is the protocol major version. Client and daemon must
// agree on it; daemon.hello fails with CodeProtocolMismatch otherwise.
const ProtocolVersion = 1

// Method names.
const (
	MethodHello    = "daemon.hello"
	MethodStatus   = "daemon.status"
	MethodShutdown = "daemon.shutdown"

	MethodWorkspaceProbe    = "workspace.probe"
	MethodWorkspaceRegister = "workspace.register"
	// MethodWorkspaceUnregister stops protecting a workspace (P1-FR-08).
	MethodWorkspaceUnregister = "workspace.unregister"

	MethodSettingsSet = "settings.set"

	MethodWorkspaceStatus = "workspace.status"

	MethodCheckpointBarrier = "checkpoint.barrier"

	MethodWorkspacePause  = "workspace.pause"
	MethodWorkspaceResume = "workspace.resume"

	MethodHistoryPurgePrepare = "history.purge.prepare"
	MethodHistoryPurge        = "history.purge"
)

// Notification names: the daemon sends these, with no id, to every
// connection that opened with a successful daemon.hello.
const (
	// NotifyStatusChanged carries a StatusChangedParams when the state,
	// the reasons or paused_at of a workspace change.
	NotifyStatusChanged = "status.changed"
	// NotifyActionRisky carries an ActionRiskyParams when an action is
	// risky (P1-FR-46, P1-FR-93, T1.3.4), once per action.
	NotifyActionRisky = "action.risky"
)

// Error codes. The JSON-RPC 2.0 standard codes are listed only where the
// daemon returns them; codes defined by Rewindspace stay in -32000..-32099.
// The numbers are part of the protocol and never change.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603 // a failure of the daemon itself, for example a failed disk write

	// CodeProtocolMismatch: the client's protocol major version differs
	// from the daemon's. The error data is a ProtocolMismatchData.
	CodeProtocolMismatch = -32001
	// CodeWorkspacePaused: a call that needs protection on a paused
	// workspace (P1-FR-93). The error data is a WorkspacePausedData.
	CodeWorkspacePaused = -32002
	// CodeRestoreApplying: workspace.pause while a restore of the
	// workspace is Applying (P1-FR-93). The error data is a
	// RestoreApplyingData.
	CodeRestoreApplying = -32003
	// CodeUnsupportedFilesystem: workspace.register on a path the mount
	// classifier refuses (P1-FR-02). The error data is an
	// UnsupportedFilesystemData.
	CodeUnsupportedFilesystem = -32004
	// CodeStoreDamaged: workspace.register when store.toml is missing
	// while the store holds data, or is not valid. The error data is a
	// StoreDamagedData.
	CodeStoreDamaged = -32005
	// CodeStorePermissions: the store has a directory or file open to
	// other users, a symbolic link or an entry owned by another user, and
	// the daemon does not use it (P1-FR-81). Returned by workspace.register,
	// and by settings.set, workspace.pause and workspace.resume while the
	// store is refused. The error data is a StorePermissionsData.
	CodeStorePermissions = -32006
	// CodeFolderAccessDenied: workspace.probe or workspace.register on a
	// folder that macOS does not let the daemon read, or does not answer
	// about within the time limit (spec section 7, TCC). The error data is
	// a FolderAccessDeniedData. A registered root is not refused: its
	// status says folder_access_denied.
	CodeFolderAccessDenied = -32010
)

// Reasons of StoreDamagedData.
const (
	StoreTOMLMissing = "store_toml_missing"
	StoreTOMLInvalid = "store_toml_invalid"
	// WorkspaceUnreadable: a workspace database exists but cannot be read
	// or gives no root, and the root is not registered.
	WorkspaceUnreadable = "workspace_unreadable"
)

// HelloParams opens every connection.
type HelloParams struct {
	Client        string `json:"client"`         // client name, for example "vscode" or "rws"
	ClientVersion string `json:"client_version"` // client build version
	Protocol      int    `json:"protocol"`       // the client's ProtocolVersion
}

// HelloResult answers a hello whose protocol matches.
type HelloResult struct {
	DaemonVersion string   `json:"daemon_version"`
	Protocol      int      `json:"protocol"`
	Capabilities  []string `json:"capabilities"` // empty in Phase 0; send [], not null
}

// StatusParams is empty.
type StatusParams struct{}

// StatusResult is what `rws status` prints.
type StatusResult struct {
	DaemonVersion string `json:"daemon_version"`
	Protocol      int    `json:"protocol"`
	UptimeMS      int64  `json:"uptime_ms"`
	PID           int    `json:"pid"`
}

// ShutdownParams asks the daemon to exit.
type ShutdownParams struct {
	// Reason is logged by the daemon. Optional; the extension sends
	// "upgrade" before it starts a newer daemon.
	Reason string `json:"reason,omitempty"`
}

// ShutdownResult is empty; the daemon replies, then exits.
type ShutdownResult struct{}

// ProtocolMismatchData is the error data of CodeProtocolMismatch.
type ProtocolMismatchData struct {
	DaemonProtocol int `json:"daemon_protocol"`
	ClientProtocol int `json:"client_protocol"`
}

// WorkspaceProbeParams asks what registering root would cover. The probe
// writes nothing.
type WorkspaceProbeParams struct {
	Root string `json:"root"`
}

// WorkspaceProbeResult answers workspace.probe (docs/phases/
// phase-1-workspace-protection.md section 6).
type WorkspaceProbeResult struct {
	FSType    string `json:"fs_type"` // type of the mount that holds root
	Supported bool   `json:"supported"`
	// Reason is the EXPERIENCE copy of a refused filesystem; empty when
	// supported.
	Reason string `json:"reason,omitempty"`
	// Estimate is set only on a supported filesystem. Watches is too, and
	// it is also absent when /proc cannot be read (the daemon logs why).
	Estimate *ProbeEstimate `json:"estimate,omitempty"`
	Watches  *ProbeWatches  `json:"watches,omitempty"`
}

// ProbeEstimate is what the default scope keeps under root, secret files
// excluded. Partial is set when the walk was cut short or skipped a part
// of the tree (a nested mount, an unreadable folder): the counts are then
// lower bounds.
type ProbeEstimate struct {
	Files   int64 `json:"files"`
	Bytes   int64 `json:"bytes"`
	Dirs    int64 `json:"dirs"`
	Partial bool  `json:"partial"`
}

// ProbeWatches is the inotify watch budget check (phase 1 section 5.4).
type ProbeWatches struct {
	InUse int64 `json:"in_use"` // watches of this user in use
	Max   int64 `json:"max"`    // fs.inotify.max_user_watches
	// Warn: in_use plus the directories the daemon does not watch yet
	// exceeds 80% of max.
	Warn bool `json:"warn"`
}

// WorkspaceRegisterParams registers root. Registering a root again
// returns its workspace id and stores the new ProtectSecrets.
type WorkspaceRegisterParams struct {
	Root           string `json:"root"`
	ProtectSecrets bool   `json:"protect_secrets"`
}

// WorkspaceRegisterResult names the workspace.
type WorkspaceRegisterResult struct {
	WorkspaceID string `json:"workspace_id"` // 32 lowercase hex digits
}

// WorkspaceUnregisterParams stops protecting one workspace (P1-FR-08,
// T1.2.17). KeepHistory is required: true keeps the history, which stays
// readable by id, and false deletes it.
type WorkspaceUnregisterParams struct {
	WorkspaceID string `json:"workspace_id"`
	KeepHistory *bool  `json:"keep_history"`
}

// WorkspaceUnregisterResult is empty.
type WorkspaceUnregisterResult struct{}

// UnsupportedFilesystemData is the error data of CodeUnsupportedFilesystem.
type UnsupportedFilesystemData struct {
	Root   string `json:"root"`    // the resolved real path
	FSType string `json:"fs_type"` // the mount type, word for word
	Reason string `json:"reason"`  // the EXPERIENCE copy of its class
}

// StoreDamagedData is the error data of CodeStoreDamaged.
type StoreDamagedData struct {
	Reason string `json:"reason"` // StoreTOMLMissing, StoreTOMLInvalid or WorkspaceUnreadable
}

// StorePermissionsData is the error data of CodeStorePermissions.
type StorePermissionsData struct {
	Path string `json:"path"` // the first entry of the store found too open
}

// SettingsSetParams sets one setting of a workspace (T1.2.15). Key is a
// Phase 1 setting of docs/02-architecture.md section 8 without its
// "rewindspace." prefix, such as "exclude" or
// "riskyAction.minDeletedFiles". Value is its JSON value.
type SettingsSetParams struct {
	WorkspaceID string          `json:"workspace_id"`
	Key         string          `json:"key"`
	Value       json.RawMessage `json:"value"`
}

// SettingsSetResult is empty.
type SettingsSetResult struct{}

// WorkspaceStatusParams asks for the status of one workspace.
type WorkspaceStatusParams struct {
	WorkspaceID string `json:"workspace_id"`
}

// Status states (docs/01-protection-guarantees.md section 7).
const (
	StateProtected   = "protected"
	StateCatchingUp  = "catching_up"
	StateDegraded    = "degraded"
	StatePaused      = "paused"
	StateUnprotected = "unprotected"
)

// WorkspaceStatusResult is the status of one workspace (docs/phases/
// phase-1-workspace-protection.md section 6).
type WorkspaceStatusResult struct {
	State string `json:"state"` // one of the State constants
	// Reasons holds one entry per cause, worst state first. Its cause ids
	// are those of docs/design/EXPERIENCE.md, status reasons.
	Reasons []StatusReason `json:"reasons"`
	// PausedAt is the time of the pause in Unix milliseconds, set only
	// while the state is paused.
	PausedAt int64 `json:"paused_at,omitempty"`
	// LagMSP99 is the p99 time from the last event on a file to its
	// durable version, over the reads of the last minute; 0 when none.
	LagMSP99   int64 `json:"lag_ms_p99"`
	QueueDepth int64 `json:"queue_depth"` // paths with a change waiting to be read
	// Ingest is the progress of the initial ingest, absent once it is done.
	Ingest     *IngestProgress `json:"ingest,omitempty"`
	StoreBytes int64           `json:"store_bytes"` // bytes the workspace store holds on disk
	QuotaBytes int64           `json:"quota_bytes"`
	// Unprotected counts what is not protected without changing the state.
	Unprotected UnprotectedCounts `json:"unprotected"`
	// GapsRecent counts the gap records open now or ended in the last 24 h.
	GapsRecent int64 `json:"gaps_recent"`
}

// IngestProgress is the progress of the initial ingest.
type IngestProgress struct {
	FilesTotal     int64 `json:"files_total"`     // in-scope files and links the ingest found
	FilesProtected int64 `json:"files_protected"` // of those, the ones with a version
	UntrackedDone  bool  `json:"untracked_done"`  // every untracked and ignored file has a version
}

// StatusReason is one cause of the status.
type StatusReason struct {
	Cause string `json:"cause"`
	// Count is the number the cause's copy names (folders, stored copies,
	// files, days), absent when it names none.
	Count int64 `json:"count,omitempty"`
	// Items names at most 3 folders for a cause whose copy names them.
	Items []StatusItem `json:"items,omitempty"`
}

// StatusItem is a folder a status reason names.
type StatusItem struct {
	Path   string `json:"path"`   // relative to the workspace root
	Detail string `json:"detail"` // for example the filesystem type
}

// UnprotectedCounts counts what is not protected.
type UnprotectedCounts struct {
	Excluded      int64 `json:"excluded"`       // folders excluded by a user rule (user_excluded)
	Oversize      int64 `json:"oversize"`       // files over the size limit
	UnwatchedDirs int64 `json:"unwatched_dirs"` // folders counted under unwatched_dirs
}

// StatusChangedParams is the status.changed notification: the workspace
// id and the fields of WorkspaceStatusResult, which it repeats (the
// golden check rejects embedded structs; a test keeps the two in step).
type StatusChangedParams struct {
	WorkspaceID string            `json:"workspace_id"`
	State       string            `json:"state"`
	Reasons     []StatusReason    `json:"reasons"`
	PausedAt    int64             `json:"paused_at,omitempty"`
	LagMSP99    int64             `json:"lag_ms_p99"`
	QueueDepth  int64             `json:"queue_depth"`
	Ingest      *IngestProgress   `json:"ingest,omitempty"`
	StoreBytes  int64             `json:"store_bytes"`
	QuotaBytes  int64             `json:"quota_bytes"`
	Unprotected UnprotectedCounts `json:"unprotected"`
	GapsRecent  int64             `json:"gaps_recent"`
}

// StatusChanged returns the status.changed notification of workspace id
// with status st.
func StatusChanged(id string, st WorkspaceStatusResult) StatusChangedParams {
	return StatusChangedParams{
		WorkspaceID: id, State: st.State, Reasons: st.Reasons, PausedAt: st.PausedAt,
		LagMSP99: st.LagMSP99, QueueDepth: st.QueueDepth, Ingest: st.Ingest, StoreBytes: st.StoreBytes,
		QuotaBytes: st.QuotaBytes, Unprotected: st.Unprotected, GapsRecent: st.GapsRecent,
	}
}

// The values of ActionRiskyParams.Change.
const (
	RiskyDeleted = "deleted"
	RiskyChanged = "changed"
)

// ActionRiskyParams is the action.risky notification (T1.3.4, phase 1
// section 5.6 "Risky action"): what the EXPERIENCE text of the risky
// notification needs.
type ActionRiskyParams struct {
	WorkspaceID string `json:"workspace_id"`
	// Root is the workspace root, so a window shows only the risky
	// actions of its own folders.
	Root string `json:"root"`
	// ActionID is the actions row. It is absent for an action still open
	// (notified after 3 s), also one taken while paused, which has no row
	// yet.
	ActionID int64  `json:"action_id,omitempty"`
	Kind     string `json:"kind"`  // an action kind, as in timeline.list
	Label    string `json:"label"` // masked, as in timeline.list
	// StartedAtMS is when the first change of the action happened.
	StartedAtMS int64 `json:"started_at_ms"`
	// StartedSeq is the started_seq of the action when it was first sent;
	// an update repeats it, so it names the notification. It is 0 for an
	// action taken while paused, whose update repeats the Kind and
	// StartedAtMS first sent instead.
	StartedSeq int64 `json:"started_seq"`
	// Update says that this is the second and last notification of an
	// action first sent while open: it closed and was written, and
	// ActionID names its row. It is not shown again.
	Update bool `json:"update"`
	// Change is RiskyDeleted when the action is risky by what it deleted,
	// else RiskyChanged. Files counts the files the text names: the
	// deleted ones, or every file the action changed; Bytes is their size.
	Change string `json:"change"`
	Files  int64  `json:"files"`
	Bytes  int64  `json:"bytes"`
	// Restorable counts those of Files that can be brought back as they
	// were before the action, by the rule of action.get. While paused it
	// counts the files with a copy from before the pause that the undo of
	// the action puts back.
	Restorable int64 `json:"restorable"`
	// NotRestorable counts the others of Files by the reason id of
	// restore.Planner, of the same plan as Restorable (T1.7.14). Only
	// reasons with a count are listed: it is absent when every file is
	// restorable, and when the count failed.
	NotRestorable map[string]int64 `json:"not_restorable,omitempty"`
	Paused        bool             `json:"paused"` // the action was taken while paused
}

// CheckpointBarrierParams asks for a barrier (spec section 2.2).
type CheckpointBarrierParams struct {
	WorkspaceID string `json:"workspace_id"`
	// TimeoutMS bounds the barrier; 0 is the default, 5000.
	TimeoutMS int64 `json:"timeout_ms"`
}

// CheckpointBarrierResult is the checkpoint a barrier stored.
type CheckpointBarrierResult struct {
	CheckpointID int64 `json:"checkpoint_id"`
	// BarrierOK says every path the barrier covers is durable.
	BarrierOK  bool         `json:"barrier_ok"`
	DurationMS int64        `json:"duration_ms"`
	Gaps       []BarrierGap `json:"gaps"` // empty, not null, when BarrierOK
}

// Reasons of a BarrierGap.
const (
	BarrierTimeout               = "timeout"
	BarrierPermissionDenied      = "permission_denied"
	BarrierUnsupportedFilesystem = "unsupported_filesystem"
	BarrierScanFailed            = "scan_failed"
	BarrierYoung                 = "young"
)

// BarrierGap is a folder or file that a barrier does not cover.
type BarrierGap struct {
	// Path is relative to the workspace root, "." for the root itself,
	// and absent for timeout, which covers the whole workspace.
	Path   string `json:"path,omitempty"`
	Reason string `json:"reason"`            // one of the Barrier constants
	FSType string `json:"fs_type,omitempty"` // for unsupported_filesystem
}

// WorkspacePauseParams pauses the protection of one workspace (P1-FR-93).
type WorkspacePauseParams struct {
	WorkspaceID string `json:"workspace_id"`
}

// WorkspacePauseResult is the state of the workspace after the pause.
type WorkspacePauseResult struct {
	State string `json:"state"` // one of the State constants
}

// WorkspaceResumeParams resumes the protection of one workspace.
type WorkspaceResumeParams struct {
	WorkspaceID string `json:"workspace_id"`
}

// WorkspaceResumeResult is the state of the workspace after the resume.
type WorkspaceResumeResult struct {
	State string `json:"state"` // one of the State constants
}

// WorkspacePausedData is the error data of CodeWorkspacePaused.
type WorkspacePausedData struct {
	WorkspaceID string `json:"workspace_id"`
	PausedAt    int64  `json:"paused_at"` // Unix milliseconds
}

// RestoreApplyingData is the error data of CodeRestoreApplying.
type RestoreApplyingData struct {
	WorkspaceID string `json:"workspace_id"`
	RestoreID   int64  `json:"restore_id"`
}

// HistoryPurgePrepareParams names what a purge would delete (P1-FR-83).
// Exactly one of the three is set.
type HistoryPurgePrepareParams struct {
	WorkspaceID string `json:"workspace_id,omitempty"`
	// Root is the absolute path of a registered workspace root.
	Root string `json:"root,omitempty"`
	All  bool   `json:"all,omitempty"`
}

// HistoryPurgePrepareResult is what the user confirms. It deletes nothing.
type HistoryPurgePrepareResult struct {
	// ConfirmToken is good for one history.purge of this scope, for a
	// short time.
	ConfirmToken string           `json:"confirm_token"`
	Workspaces   []PurgeWorkspace `json:"workspaces"`
	Bytes        int64            `json:"bytes"` // history on disk
}

// PurgeWorkspace is one history a purge deletes.
type PurgeWorkspace struct {
	WorkspaceID string `json:"workspace_id"`
	// Root is empty for a workspace folder that no registered root uses
	// (its database cannot be read or is missing, or it gives a root
	// another workspace has): the purge then removes it entirely.
	Root string `json:"root"`
	// Unregistered is set for the history kept by an unregister
	// (T1.2.17): Root is no longer protected by it, and the purge removes
	// it entirely.
	Unregistered bool `json:"unregistered"`
}

// HistoryPurgeParams deletes history. Exactly one of WorkspaceID and All
// is set, the same scope as the one the token was issued for.
type HistoryPurgeParams struct {
	WorkspaceID  string `json:"workspace_id,omitempty"`
	All          bool   `json:"all,omitempty"`
	ConfirmToken string `json:"confirm_token"`
}

// HistoryPurgeResult is empty.
type HistoryPurgeResult struct{}

// Timeline (T1.3.6). Kept in a block of its own.

// MethodTimelineList lists the actions of a workspace, newest first, one
// page at a time.
const MethodTimelineList = "timeline.list"

// TimelineMaxLimit is the largest TimelineListParams.Limit.
const TimelineMaxLimit = 500

// TimelineListParams asks for one page of the Timeline (docs/phases/
// phase-1-workspace-protection.md section 6).
type TimelineListParams struct {
	WorkspaceID string `json:"workspace_id"`
	// BeforeSeq, when set, lists only the actions that started before this
	// seq: pass the NextBeforeSeq of the previous page. Absent for the
	// first page.
	BeforeSeq *int64 `json:"before_seq,omitempty"`
	Limit     int    `json:"limit"` // 1 to TimelineMaxLimit
	// Filter, when set, lists only the actions that match every field it
	// sets.
	Filter *TimelineFilter `json:"filter,omitempty"`
}

// TimelineFilter narrows the Timeline (P1-FR-43). An unset field does not
// filter.
type TimelineFilter struct {
	// Path keeps the actions that changed a file whose workspace-relative
	// path matches this glob: "*" matches any run of characters, "/"
	// included, "?" one character and "[...]" one of a set, case
	// sensitive (SQLite GLOB).
	Path string `json:"path,omitempty"`
	// Kinds keeps the actions of these kinds, TimelineAction.Kind values.
	Kinds []string `json:"kinds,omitempty"`
	// SinceMS and UntilMS keep the actions that started in [SinceMS,
	// UntilMS), Unix milliseconds.
	SinceMS int64 `json:"since_ms,omitempty"`
	UntilMS int64 `json:"until_ms,omitempty"`
}

// TimelineListResult is one page of actions, newest first.
type TimelineListResult struct {
	Actions []TimelineAction `json:"actions"` // empty, not null, when none
	// NextBeforeSeq is the BeforeSeq of the next page, absent on the last
	// page.
	NextBeforeSeq *int64 `json:"next_before_seq,omitempty"`
}

// TimelineAction is one action of the Timeline (P1-FR-41).
type TimelineAction struct {
	ActionID int64 `json:"action_id"`
	// Kind is one of terminal_command, git_op, editor_session,
	// external_burst, restore, manual_checkpoint (docs/02-architecture.md
	// section 4.2 lists the Phase 2 kinds after them).
	Kind string `json:"kind"`
	// Label is the command line, the reflog line or the checkpoint label,
	// with known token patterns masked; empty when the action has none.
	Label      string `json:"label"`
	StartedSeq int64  `json:"started_seq"`
	// EndedSeq and EndedAtMS are absent while the action is open.
	EndedSeq    int64 `json:"ended_seq,omitempty"`
	StartedAtMS int64 `json:"started_at_ms"`
	EndedAtMS   int64 `json:"ended_at_ms,omitempty"`
	// Files counts the files the action changed; Path names the file when
	// it is one.
	Files int64  `json:"files"`
	Path  string `json:"path,omitempty"`
	// Created, Modified and Deleted count the files by their state before
	// and after the action; a file created and deleted inside it is in
	// none of them.
	Created  int64 `json:"created"`
	Modified int64 `json:"modified"`
	Deleted  int64 `json:"deleted"`
	// BytesChanged adds the size after the action of each created or
	// modified file and the size before it of each deleted one.
	BytesChanged int64 `json:"bytes_changed"`
	// Paused says the action started while protection was paused.
	Paused bool `json:"paused"`
	// Risky says the risky action detector found the action risky when it
	// was written (T1.3.4).
	Risky bool `json:"risky"`
	// Restorable counts the files of the action whose history holds what
	// an undo of the action puts back (P1-FR-41); for an action taken
	// while paused, the files with a copy from before the pause that its
	// undo puts back. Absent from timeline.list while not known yet (the
	// daemon computes it in the background); action.get always gives it.
	Restorable *int64 `json:"restorable,omitempty"`
	// BarrierOK is set for a manual_checkpoint only: its barrier found
	// everything changed before it durable (spec section 2.2), so the
	// checkpoint is L2; false, it is best-effort (T1.4.7).
	BarrierOK *bool `json:"barrier_ok,omitempty"`
	// WhileNotRunning says the changes of the action were found by the
	// scan at a start of the daemon: they were made while Rewindspace was
	// not running (S-19, T1.7.11).
	WhileNotRunning bool `json:"while_not_running"`
}

// Timeline gap rows (T1.7.11). Kept in a block of its own.

// MethodTimelineGaps lists the gaps of a workspace, newest start first
// (P1-FR-42).
const MethodTimelineGaps = "timeline.gaps"

// TimelineMaxGaps is the largest TimelineGapsParams.Limit.
const TimelineMaxGaps = 200

// TimelineGapsParams asks for the gaps open now or ended at or after
// SinceMS, Unix milliseconds.
type TimelineGapsParams struct {
	WorkspaceID string `json:"workspace_id"`
	SinceMS     int64  `json:"since_ms"`
	Limit       int    `json:"limit"` // 1 to TimelineMaxGaps
}

// TimelineGapsResult is the gaps, newest start first.
type TimelineGapsResult struct {
	Gaps []ReportGap `json:"gaps"` // empty, not null, when none
	// More says older gaps than these match too.
	More bool `json:"more"`
}

// Event sources (T1.3.1). Kept in a block of its own.

// MethodEventsIngest stores the editor saves, terminal commands and Git
// state changes the extension saw in one workspace folder.
const MethodEventsIngest = "events.ingest"

// Limits of events.ingest (docs/phases/phase-1-workspace-protection.md
// section 5.6, "Event sources"). A call over any of them is refused whole,
// except EventsMaxFutureMS, which clamps a time instead.
const (
	EventsMaxPerCall     = 256       // saves, commands and git together
	EventsMaxPathBytes   = 4096      // path, cwd and repo
	EventsMaxLineBytes   = 16 << 10  // a command line
	EventsMaxIDBytes     = 64        // a command id
	EventsMaxBranchBytes = 1024      // a branch name
	EventsMaxFutureMS    = 60 * 1000 // a later time than the daemon's clock plus this is stored as that bound
)

// EventsIngestParams holds the events of one workspace folder, each list in
// the order the extension saw them.
type EventsIngestParams struct {
	// Root is the workspace folder, resolved as workspace.register
	// resolves it; it must be a registered root.
	Root     string                 `json:"root"`
	Saves    []EditorSaveEvent      `json:"saves,omitempty"`
	Commands []TerminalCommandEvent `json:"commands,omitempty"`
	Git      []GitStateEvent        `json:"git,omitempty"`
	// Dropped counts the events of this folder the extension dropped
	// since its last accepted call, because its queue was full.
	Dropped int64 `json:"dropped,omitempty"`
}

// EditorSaveEvent is a save of a file in VS Code.
type EditorSaveEvent struct {
	AtMS int64 `json:"at_ms"`
	// Path is relative to the root, with '/' separators.
	Path string `json:"path"`
}

// TerminalCommandEvent is the start or the end of a terminal command seen
// by VS Code shell integration. The end repeats what the start said, since
// the start may have been dropped.
type TerminalCommandEvent struct {
	// ID is the same in the start and the end of one command.
	ID string `json:"id"`
	// Line is the command line as VS Code reports it, cut to
	// EventsMaxLineBytes; empty when it is unknown.
	Line string `json:"line"`
	// Cwd is the working folder relative to the root, "." the root
	// itself, "" outside the root or unknown.
	Cwd     string `json:"cwd"`
	StartMS int64  `json:"start_ms"`
	// EndMS is absent in the start of a command; ExitCode is absent in
	// the start and when the shell reported none.
	EndMS    int64  `json:"end_ms,omitempty"`
	ExitCode *int64 `json:"exit_code,omitempty"`
}

// GitStateEvent is a change of HEAD that the VS Code Git extension
// reported for a repository.
type GitStateEvent struct {
	AtMS int64 `json:"at_ms"`
	// Repo is the repository root relative to the root, "." the root
	// itself, "" when the repository root is above the root.
	Repo string `json:"repo"`
	// Branch is the branch HEAD names, "" when it is detached or unknown;
	// Commit is the commit HEAD points to in hex, "" when unknown.
	Branch string `json:"branch"`
	Commit string `json:"commit"`
}

// EventsIngestResult is empty: the events are stored.
type EventsIngestResult struct{}

// Restore (T1.4.6). Kept in a block of its own.

// The restore methods and their notification (docs/phases/
// phase-1-workspace-protection.md section 6).
const (
	// MethodRestorePlan builds a restore plan and keeps it in the daemon's
	// memory under its plan_id until it is applied or the daemon stops.
	MethodRestorePlan = "restore.plan"
	// MethodRestoreApply takes the pre-restore checkpoint and applies a
	// plan, or resumes its failed restore.
	MethodRestoreApply = "restore.apply"
	// MethodRestoreUndo plans the undo of a committed or failed restore.
	MethodRestoreUndo = "restore.undo"
	// MethodActionGet returns one action of the Timeline with its files.
	MethodActionGet = "action.get"

	// NotifyRestoreProgress carries a RestoreProgressParams after each
	// batch of a restore and when it ends.
	NotifyRestoreProgress = "restore.progress"
)

// CodeRestoreInProgress: restore.apply or restore.undo while a restore
// operation of the workspace runs (provisional decision of 2026-12-26).
// The error data is a RestoreInProgressData.
const CodeRestoreInProgress = -32007

// RestoreInProgressData is the error data of CodeRestoreInProgress.
type RestoreInProgressData struct {
	WorkspaceID string `json:"workspace_id"`
}

// Plan kinds of RestorePlanParams.Kind.
const (
	RestoreKindFile        = "file"
	RestoreKindActionUndo  = "action_undo"
	RestoreKindSelection   = "selection"
	RestoreKindCheckpoint  = "checkpoint"
	RestoreKindToCopy      = "to_copy"
	RestoreKindRestoreUndo = "restore_undo" // only from restore.undo
	// RestoreKindResume names a failed restore by its RestoreID; applied,
	// it resumes that restore with its conflict policy.
	RestoreKindResume = "resume"
)

// RestorePlanParams asks for a restore plan of one workspace. Kind says
// which other fields it needs: file a VersionID; action_undo an ActionID;
// selection an ActionID and Paths; checkpoint a CheckpointID, with Subtree
// and Exact optional; to_copy a VersionID and Dest; resume a RestoreID.
type RestorePlanParams struct {
	WorkspaceID string `json:"workspace_id"`
	Kind        string `json:"kind"`
	VersionID   int64  `json:"version_id,omitempty"`
	ActionID    int64  `json:"action_id,omitempty"`
	// Paths are workspace-relative paths of the action.
	Paths        []string `json:"paths,omitempty"`
	CheckpointID int64    `json:"checkpoint_id,omitempty"`
	// Subtree is a workspace-relative folder or file; absent for the
	// whole workspace.
	Subtree string `json:"subtree,omitempty"`
	// Exact also deletes the files created after the checkpoint.
	Exact bool `json:"exact,omitempty"`
	// Dest is the workspace-relative path to write the copy to; it must
	// not exist.
	Dest string `json:"dest,omitempty"`
	// RestoreID is the failed restore a resume plan names.
	RestoreID int64 `json:"restore_id,omitempty"`
}

// RestorePlanResult is a plan for the preview.
type RestorePlanResult struct {
	PlanID  string         `json:"plan_id"`
	Summary RestoreSummary `json:"summary"`
	// PausedAction: the undo of an action taken while paused.
	PausedAction bool `json:"paused_action"`
	// ItemsPreview lists every item, by path.
	ItemsPreview []RestoreItem `json:"items_preview"`
	// NotRestorable lists the paths left as they are, Uncovered the items
	// whose current content cannot be saved first. Empty, not null, when
	// none.
	NotRestorable []RestorePath `json:"not_restorable"`
	Uncovered     []RestorePath `json:"uncovered"`
}

// RestoreSummary counts the items of a plan.
type RestoreSummary struct {
	Files   int64 `json:"files"`   // items that write a file
	Bytes   int64 `json:"bytes"`   // size of the content to write
	Deletes int64 `json:"deletes"` // items that delete a path
}

// RestoreItem is one path a plan changes.
type RestoreItem struct {
	Path   string `json:"path"`
	Change string `json:"change"` // "write" or "delete"
}

// RestorePath is a path and why it is listed.
type RestorePath struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// RestoreApplyParams applies a plan.
type RestoreApplyParams struct {
	PlanID         string `json:"plan_id"`
	ConflictPolicy string `json:"conflict_policy"` // "skip" or "overwrite"
}

// RestoreApplyResult names the restore once the pre-restore checkpoint is
// taken and the restore recorded; restore.progress notifications follow.
type RestoreApplyResult struct {
	RestoreID int64 `json:"restore_id"`
}

// RestoreUndoParams asks for the plan that undoes a restore.
type RestoreUndoParams struct {
	WorkspaceID string `json:"workspace_id"`
	RestoreID   int64  `json:"restore_id"`
}

// RestoreUndoResult is the plan to apply with restore.apply, with the
// preview restore.plan returns, so the Undo restore preview shows the
// plan's own counts (T1.7.4).
type RestoreUndoResult = RestorePlanResult

// States of RestoreProgressParams.State.
const (
	RestoreApplying   = "applying"
	RestoreCommitted  = "committed"
	RestoreFailed     = "failed"
	RestoreRolledBack = "rolled_back"
)

// RestoreProgressParams is the progress of a restore that restore.apply
// started.
type RestoreProgressParams struct {
	WorkspaceID string `json:"workspace_id"`
	RestoreID   int64  `json:"restore_id"`
	PlanID      string `json:"plan_id"`
	State       string `json:"state"` // one of the restore states above
	// Done counts the items done with, out of Total.
	Done  int64 `json:"done"`
	Total int64 `json:"total"`
	// Skipped lists, once the restore ends, the items left as they were
	// with their reason.
	Skipped []RestorePath `json:"skipped,omitempty"`
	// Error says why a restore failed.
	Error string `json:"error,omitempty"`
}

// Restore list (T1.7.12).

// MethodRestoreList lists the recent restores of a workspace, with how the
// daemon's start recovered the interrupted ones.
const MethodRestoreList = "restore.list"

// Outcomes of RestoreRecovered.
const (
	RecoveredResumed    = "resumed"
	RecoveredRolledBack = "rolled_back"
)

// RestoreListParams asks for the restores of a workspace recorded at or
// after SinceMS.
type RestoreListParams struct {
	WorkspaceID string `json:"workspace_id"`
	SinceMS     int64  `json:"since_ms"`
}

// RestoreListResult lists restores, newest first, at most 20.
type RestoreListResult struct {
	// DaemonStartedAtMS is when this daemon started: a restore recorded
	// before it was recorded by an earlier one.
	DaemonStartedAtMS int64             `json:"daemon_started_at_ms"`
	Restores          []RestoreListItem `json:"restores"`
}

// RestoreListItem is one restore.
type RestoreListItem struct {
	RestoreID   int64  `json:"restore_id"`
	State       string `json:"state"` // one of the restore states above
	CreatedAtMS int64  `json:"created_at_ms"`
	// FinishedAtMS is set once the restore is committed or rolled back.
	FinishedAtMS int64 `json:"finished_at_ms,omitempty"`
	// Recovered is set when a start of this daemon resumed it or rolled it
	// back. The daemon keeps it in memory only.
	Recovered *RestoreRecovered `json:"recovered,omitempty"`
}

// RestoreRecovered says how an interrupted restore ended.
type RestoreRecovered struct {
	Outcome string `json:"outcome"` // "resumed" or "rolled_back"
	// Done is Total without the items of Skipped.
	Done  int64 `json:"done"`
	Total int64 `json:"total"`
	// Skipped lists the items the resume or the rollback left as they were.
	Skipped []RestorePath `json:"skipped"`
	// Unreported counts the items a resumed restore was done with before it
	// was interrupted: whether one of them was skipped is not recorded.
	Unreported int64 `json:"unreported"`
}

// ActionGetParams asks for one action of a workspace.
type ActionGetParams struct {
	WorkspaceID string `json:"workspace_id"`
	ActionID    int64  `json:"action_id"`
}

// ActionGetResult is an action and its files.
type ActionGetResult struct {
	Action TimelineAction `json:"action"`
	Files  []ActionFile   `json:"files"` // by path
}

// ActionFile is one file of an action.
type ActionFile struct {
	Path string `json:"path"`
	// Change is "created", "modified", "deleted" or "temporary" (created
	// and deleted inside the action), as the Timeline counts it.
	Change string `json:"change"`
	// Before and After are the versions of the file right before the
	// action and at its end, absent when there is no content then.
	Before int64 `json:"before,omitempty"`
	After  int64 `json:"after,omitempty"`
	// Restorable says the history holds what an undo of the action puts
	// back; for an action taken while paused, a copy from before the
	// pause. Reason says why not.
	Restorable bool   `json:"restorable"`
	Reason     string `json:"reason,omitempty"`
}

// File History reads (T1.4.7). Kept in a block of its own.

// The read methods of the File History view (docs/phases/
// phase-1-workspace-protection.md section 6). Both only read.
const (
	// MethodFileHistory lists the versions of one path, newest first, one
	// page at a time.
	MethodFileHistory = "file.history"
	// MethodObjectRead reads a range of the content of one version.
	MethodObjectRead = "object.read"
)

// FileHistoryMaxLimit is the largest FileHistoryParams.Limit.
const FileHistoryMaxLimit = 500

// ObjectReadInlineMax is the largest range object.read returns inline in
// DataB64; a larger one comes in a temp file (provisional decision of
// 2026-12-27). In base64 with its JSON wrapper the response line stays
// under the 1 MiB line limit of docs/02-architecture.md section 5.
const ObjectReadInlineMax = 512 << 10

// FileHistoryParams asks for one page of the versions of a path.
type FileHistoryParams struct {
	WorkspaceID string `json:"workspace_id"`
	// Path is relative to the workspace root, with '/' separators; an
	// absolute path or one with a ".." element is refused.
	Path string `json:"path"`
	// BeforeSeq, when set, lists only the versions captured before this
	// seq: pass the NextBeforeSeq of the previous page. Absent for the
	// first page.
	BeforeSeq *int64 `json:"before_seq,omitempty"`
	Limit     int    `json:"limit"` // 1 to FileHistoryMaxLimit
}

// FileHistoryResult is one page of versions of a path, newest first.
type FileHistoryResult struct {
	// Secret says the path matches a secret pattern (spec 1.4): the view
	// shows its content only after an explicit Reveal (P1-FR-53).
	Secret bool `json:"secret"`
	// NotProtected says why the workspace's current capture scope does not
	// keep the path, so the listed versions are not current protection. It
	// is absent when the scope keeps the path, when another rule excludes
	// it, and when no capture runs for the workspace.
	NotProtected string        `json:"not_protected,omitempty"`
	Versions     []FileVersion `json:"versions"` // empty, not null, when none
	// NextBeforeSeq is the BeforeSeq of the next page, absent on the last
	// page.
	NextBeforeSeq *int64 `json:"next_before_seq,omitempty"`
}

// NotProtectedSecretFile is the FileHistoryResult.NotProtected of a secret
// file that is not opted in (spec 1.4).
const NotProtectedSecretFile = "secret_file"

// Kinds of FileVersion.Kind.
const (
	VersionKindContent   = "content"
	VersionKindSymlink   = "symlink"   // the content is the link target
	VersionKindTombstone = "tombstone" // the path was deleted or renamed away
	VersionKindMissed    = "missed"    // a change that was never read (P1-FR-15)
)

// FileVersion is one version of a path (P1-FR-44).
type FileVersion struct {
	VersionID int64  `json:"version_id"`
	Seq       int64  `json:"seq"`
	Kind      string `json:"kind"` // one of the version kinds above
	// Size, Mode (st_mode as stat gives it) and MtimeMS are what the
	// capture read; 0 for a tombstone and a missed marker.
	Size         int64 `json:"size"`
	Mode         int64 `json:"mode"`
	MtimeMS      int64 `json:"mtime_ms"`
	CapturedAtMS int64 `json:"captured_at_ms"`
	// ActionID is the Timeline action the version belongs to, absent when
	// it is in none (yet).
	ActionID int64 `json:"action_id,omitempty"`
	// ObjectID is the id of the stored content (keyed BLAKE3, 64 hex
	// digits), the hash summary of a binary file (P1-FR-52); absent for a
	// tombstone and a missed marker.
	ObjectID string `json:"object_id,omitempty"`
	// Restorable says a restore of this version (restore.plan of the kind
	// file) can put back what it recorded, by the rule of action.get;
	// Reason says why not (missed_version, corrupt, history_expired).
	Restorable bool   `json:"restorable"`
	Reason     string `json:"reason,omitempty"`
}

// ObjectReadParams asks for a range of the content of one version.
type ObjectReadParams struct {
	WorkspaceID string `json:"workspace_id"`
	VersionID   int64  `json:"version_id"`
	Offset      int64  `json:"offset"` // 0 or more
	Length      int64  `json:"length"` // 1 or more
}

// ObjectReadResult is the range asked, cut at the end of the content:
// inline in DataB64 when it is at most ObjectReadInlineMax bytes, else in
// the file TempPath (mode 0600, in the daemon's runtime directory), which
// the client deletes once read; the daemon deletes it after a while.
type ObjectReadResult struct {
	DataB64  *string `json:"data_b64,omitempty"`
	TempPath string  `json:"temp_path,omitempty"`
	// EOF says the range reaches the end of the content.
	EOF bool `json:"eof"`
	// Size is the length of the whole content.
	Size int64 `json:"size"`
}

// Report and storage (T1.5.9). Kept in a block of its own.

// The report and storage methods (docs/phases/
// phase-1-workspace-protection.md section 6).
const (
	// MethodWorkspaceReport returns the Protection Report of a workspace
	// (P1-FR-92).
	MethodWorkspaceReport = "workspace.report"
	// MethodStorageUsage returns what the history of a workspace uses on
	// disk (P1-FR-74).
	MethodStorageUsage = "storage.usage"
	// MethodStorageGC starts the retention sweep and compaction of a
	// workspace now (P1-FR-74, Free space now) and returns at once.
	MethodStorageGC = "storage.gc"

	// NotifyStorageGCFinished carries a StorageGCFinishedParams when a run
	// that storage.gc started ends.
	NotifyStorageGCFinished = "storage.gc.finished"
)

// CodeGCInProgress: storage.gc while a run of storage.gc for the
// workspace goes on (provisional decision of 2026-12-27). The error data
// is a GCInProgressData.
const CodeGCInProgress = -32008

// GCInProgressData is the error data of CodeGCInProgress.
type GCInProgressData struct {
	WorkspaceID string `json:"workspace_id"`
}

// CodeCaptureNotRunning: storage.gc on a registered workspace whose
// capture does not run, as it failed to start (provisional decision of
// 2026-12-27); workspace.status says why. The error data is a
// CaptureNotRunningData.
const CodeCaptureNotRunning = -32009

// CaptureNotRunningData is the error data of CodeCaptureNotRunning.
type CaptureNotRunningData struct {
	WorkspaceID string `json:"workspace_id"`
}

// Bounds of the lists of the report and of storage.usage.
const (
	// ReportMaxItems bounds the over-size and unwatched lists.
	ReportMaxItems = 20
	// ReportMaxGaps bounds the gap list.
	ReportMaxGaps = 50
	// UsageMaxPaths bounds the top paths.
	UsageMaxPaths = 20
)

// WorkspaceReportParams asks for the report of one workspace.
type WorkspaceReportParams struct {
	WorkspaceID string `json:"workspace_id"`
}

// WorkspaceReportResult is the Protection Report of a workspace.
type WorkspaceReportResult struct {
	// Coverage is absent while no capture of the workspace runs: a
	// workspace unregistered with its history kept, or one whose capture
	// is stopped (its status says why).
	Coverage *ReportCoverage `json:"coverage,omitempty"`
	// LastDurableMS is the capture time of the newest version stored, 0
	// when there is none.
	LastDurableMS int64 `json:"last_durable_ms"`
	// Gaps are the gaps open now or ended in the last 7 days, newest start
	// first, at most ReportMaxGaps of GapsTotal.
	Gaps      []ReportGap `json:"gaps"`
	GapsTotal int64       `json:"gaps_total"`
}

// ReportCoverage is what a walk of the workspace found, as the scope of
// its capture decides.
type ReportCoverage struct {
	// InScope counts the regular files at or below the per-file limit and
	// the symlinks that are in scope (spec 1.1). Git object files, which
	// Git protection links (spec 1.5), are not counted.
	InScope int64 `json:"in_scope"`
	// Protected counts, of those, the files whose content on disk now has
	// a durable version: same stat tuple as the last read the capture
	// committed. Absent while paused, when nothing is read.
	Protected *int64 `json:"protected,omitempty"`
	// Excluded counts what is out of scope, by class and rule, sorted.
	Excluded []ReportExclusion `json:"excluded"`
	// MaxFileBytes is the per-file limit (maxFileSizeMiB).
	MaxFileBytes int64 `json:"max_file_bytes"`
	// Oversize lists the in-scope regular files over MaxFileBytes, largest
	// first, at most ReportMaxItems of OversizeTotal.
	Oversize      []ReportFile `json:"oversize"`
	OversizeTotal int64        `json:"oversize_total"`
	// Unwatched lists the folders without a watch, sorted, at most
	// ReportMaxItems of UnwatchedTotal.
	Unwatched      []string `json:"unwatched"`
	UnwatchedTotal int64    `json:"unwatched_total"`
	// Partial says the walk stopped at its time budget or could not read
	// a folder: every count above is then a lower bound.
	Partial bool `json:"partial"`
}

// ReportExclusion counts what one rule keeps out of scope.
type ReportExclusion struct {
	// Class is excluded_default, excluded_user, excluded_secret or
	// unsupported_subtree.
	Class string `json:"class"`
	// Rule is the default rule, the rewindspace.exclude entry, the secret
	// pattern, rewindspace.protectGitDir, or the filesystem type of an
	// unsupported subtree.
	Rule string `json:"rule"`
	// Folders and Files count the topmost folders and the files the rule
	// decides; nothing below an excluded folder is counted.
	Folders int64 `json:"folders"`
	Files   int64 `json:"files"`
}

// ReportFile is a file and its size in bytes.
type ReportFile struct {
	Path string `json:"path"` // relative to the workspace root
	Size int64  `json:"size"`
}

// ReportGap is one gap record (spec section 7).
type ReportGap struct {
	FromMS int64 `json:"from_ms"`
	ToMS   int64 `json:"to_ms,omitempty"` // absent while open
	// Scope is the folder the gap covers, absent for the whole workspace.
	Scope  string `json:"scope,omitempty"`
	Reason string `json:"reason"`
}

// StorageUsageParams asks for the storage use of one workspace.
type StorageUsageParams struct {
	WorkspaceID string `json:"workspace_id"`
}

// StorageUsageResult is what the history of a workspace uses on disk.
type StorageUsageResult struct {
	// TotalBytes is the size of the workspace store, as store_bytes.
	TotalBytes int64 `json:"total_bytes"`
	// PackBytes is the size of the pack files, which hold the content.
	PackBytes int64 `json:"pack_bytes"`
	// ContentBytes, ChunkBytes and ManifestBytes are the bytes of the
	// pack records of the stored objects: whole contents, chunks of large
	// contents, and the manifests that list those chunks.
	ContentBytes  int64 `json:"content_bytes"`
	ChunkBytes    int64 `json:"chunk_bytes"`
	ManifestBytes int64 `json:"manifest_bytes"`
	// UnreferencedBytes is PackBytes less those records: records no
	// stored object needs and pack headers, which compaction frees.
	UnreferencedBytes int64 `json:"unreferenced_bytes"`
	// MetadataBytes is the size of the database and its journal files.
	MetadataBytes int64 `json:"metadata_bytes"`
	// GitLinkBytes is the size of the Git object links, counted as
	// store_bytes counts them: a link costs nothing while its object is
	// still in the workspace.
	GitLinkBytes int64 `json:"git_link_bytes"`
	// OtherBytes is the rest of TotalBytes.
	OtherBytes int64 `json:"other_bytes"`
	// TopPaths are the paths with the largest history, largest first, at
	// most UsageMaxPaths.
	TopPaths []UsagePath `json:"top_paths"`
}

// UsagePath is the history size of one path.
type UsagePath struct {
	Path string `json:"path"` // relative to the workspace root
	// Bytes are the pack bytes of the objects its versions name, each
	// counted once for the path; an object two paths share counts for
	// both.
	Bytes    int64 `json:"bytes"`
	Versions int64 `json:"versions"` // versions rows of the path
}

// StorageGCParams asks for GC and compaction of one workspace now.
type StorageGCParams struct {
	WorkspaceID string `json:"workspace_id"`
	// Aggressive also compacts the sealed packs that are half live or
	// more. It never shortens retention.
	Aggressive bool `json:"aggressive"`
}

// StorageGCResult is empty: the run goes on after the reply, and
// storage.gc.finished says how it ended.
type StorageGCResult struct{}

// StorageGCFinishedParams says how a run of storage.gc ended.
type StorageGCFinishedParams struct {
	WorkspaceID string `json:"workspace_id"`
	// FreedBytes is how much the pack files shrank over the run; content
	// stored meanwhile counts against it.
	FreedBytes int64 `json:"freed_bytes"`
	// Busy is set when a failed restore held GC back: the versions it may
	// resume from are kept until it is resumed or undone.
	Busy bool `json:"busy"`
	// Error says why the run failed or stopped; what it removed before
	// stays removed.
	Error string `json:"error,omitempty"`
}

// Manual checkpoints (T1.4.7). Kept in a block of its own.

// MethodCheckpointCreate stores a manual checkpoint with a label
// (P1-FR-45) after a barrier.
const MethodCheckpointCreate = "checkpoint.create"

// CheckpointMaxLabelBytes is the longest label of checkpoint.create, in
// bytes of UTF-8 (provisional decision of 2026-12-27).
const CheckpointMaxLabelBytes = 256

// CheckpointCreateParams asks for a manual checkpoint of a workspace.
type CheckpointCreateParams struct {
	WorkspaceID string `json:"workspace_id"`
	// Label names the checkpoint on the Timeline; empty for none. It is
	// trimmed of surrounding white space and must then be at most
	// CheckpointMaxLabelBytes bytes with no control character. JSON
	// decoding has replaced any byte that is not UTF-8 with U+FFFD.
	Label string `json:"label"`
}

// CheckpointCreateResult is the checkpoint stored, with its barrier.
type CheckpointCreateResult struct {
	CheckpointID int64 `json:"checkpoint_id"`
	// Seq is the checkpoint's place in the workspace's history: the
	// started_seq of its manual_checkpoint action on the Timeline.
	Seq int64 `json:"seq"`
	// BarrierOK says every path the barrier covers is durable (L2); Gaps
	// lists what it does not cover, as checkpoint.barrier gives them.
	BarrierOK bool         `json:"barrier_ok"`
	Gaps      []BarrierGap `json:"gaps"` // empty, not null, when BarrierOK
}

// FolderAccessDeniedData is the error data of CodeFolderAccessDenied.
type FolderAccessDeniedData struct {
	Root string `json:"root"`
}
