// Package proto holds the IPC types shared by the daemon and its clients:
// the params and result of each JSON-RPC method and the error codes.
//
// The TypeScript side mirrors these types by hand in extension/src/protocol.ts.
// Golden files in testdata/protocol keep the two in sync (docs/phases/
// phase-0-foundation.md section 4.2): change a type, its golden file and the
// TypeScript type together.
package proto

// ProtocolVersion is the protocol major version. Client and daemon must
// agree on it; daemon.hello fails with CodeProtocolMismatch otherwise.
const ProtocolVersion = 1

// Method names.
const (
	MethodHello    = "daemon.hello"
	MethodStatus   = "daemon.status"
	MethodShutdown = "daemon.shutdown"
)

// Error codes. The JSON-RPC 2.0 standard codes are listed only where the
// daemon returns them; codes defined by Rewindspace stay in -32000..-32099.
// The numbers are part of the protocol and never change.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602

	// CodeProtocolMismatch: the client's protocol major version differs
	// from the daemon's. The error data is a ProtocolMismatchData.
	CodeProtocolMismatch = -32001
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
