// Package daemon runs the Rewindspace daemon: one instance per OS user,
// serving newline-delimited JSON-RPC 2.0 on an owner-only Unix socket
// (docs/phases/phase-0-foundation.md section 4.1).
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
)

// File names inside the state and log directories.
const (
	SocketName = "daemon.sock"
	LockName   = "daemon.lock"
	LogName    = "daemon.log"
)

// Paths are the directories the daemon uses (docs/02-architecture.md
// section 2.2).
type Paths struct {
	StateDir string // lock and socket
	LogDir   string // daemon.log
}

// DefaultPaths resolves Paths from the environment.
func DefaultPaths(getenv func(string) string) (Paths, error) {
	return Paths{}, nil
}

// AlreadyRunningError is returned by Run when another daemon holds the lock.
type AlreadyRunningError struct {
	PID int // 0 if the running daemon has not written its pid yet
}

func (e *AlreadyRunningError) Error() string {
	return fmt.Sprintf("already running (pid %d)", e.PID)
}

// Run starts the daemon and serves until ctx is done or a client sends
// daemon.shutdown.
func Run(ctx context.Context, p Paths, version string) error {
	return errors.New("not implemented")
}

type server struct {
	shutdownReq chan string
}

func newServer(version string, log *slog.Logger) *server {
	return &server{shutdownReq: make(chan string, 1)}
}

// handle answers one request line. It returns nil for a notification.
func (s *server) handle(line []byte) []byte {
	return nil
}
