// Package proto holds the IPC types shared by the daemon and its clients.
// The TypeScript side mirrors them by hand in extension/src/protocol.ts;
// golden files in testdata/protocol keep the two in sync.
package proto

// Stub for the red commit of T0.3.
const (
	ProtocolVersion = 0

	MethodHello    = "daemon.hello"
	MethodStatus   = "daemon.status"
	MethodShutdown = "daemon.shutdown"

	CodeParseError       = 0
	CodeInvalidRequest   = 0
	CodeMethodNotFound   = 0
	CodeInvalidParams    = 0
	CodeProtocolMismatch = 0
)

type HelloParams struct{}

type HelloResult struct{}

type StatusParams struct{}

type StatusResult struct{}

type ShutdownParams struct{}

type ShutdownResult struct{}

type ProtocolMismatchData struct{}
