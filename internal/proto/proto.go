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

	MethodSettingsSet = "settings.set"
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
	// CodeUnsupportedFilesystem: workspace.register on a path the mount
	// classifier refuses (P1-FR-02). The error data is an
	// UnsupportedFilesystemData.
	CodeUnsupportedFilesystem = -32004
	// CodeStoreDamaged: workspace.register when store.toml is missing
	// while the store holds data, or is not valid. The error data is a
	// StoreDamagedData.
	CodeStoreDamaged = -32005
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
