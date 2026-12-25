package daemon

import (
	"context"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/henryng15/rewindspace/internal/mounts"
	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

// probeBudget bounds the walk of workspace.probe. A var so tests can cut
// the walk short.
var probeBudget = 2 * time.Second

// registry registers workspaces in the store at dataDir (T1.2.13,
// docs/02-architecture.md section 4 "Identifiers and initialisation").
type registry struct {
	dataDir string // $DATA_DIR; empty when it cannot be found
	kc      store.Keychain
	log     *slog.Logger

	// Seams for tests: the mount table, the root of /proc for the watch
	// count, and the uid and pid whose watches count.
	readMounts func() ([]mounts.Mount, error)
	procFS     fs.FS
	uid, pid   int

	mu sync.Mutex // registrations run one at a time
}

func newRegistry(dataDir string, kc store.Keychain, log *slog.Logger) *registry {
	return &registry{
		dataDir:    dataDir,
		kc:         kc,
		log:        log,
		readMounts: func() ([]mounts.Mount, error) { return nil, nil },
		procFS:     os.DirFS("/"),
		uid:        os.Geteuid(),
		pid:        os.Getpid(),
	}
}

// start runs at daemon start, before the socket listens.
func (r *registry) start(ctx context.Context) {}

func (r *registry) register(ctx context.Context, p proto.WorkspaceRegisterParams) (proto.WorkspaceRegisterResult, *rpcError) {
	return proto.WorkspaceRegisterResult{}, &rpcError{Code: proto.CodeInternalError, Message: "not implemented"}
}

func (r *registry) probe(ctx context.Context, p proto.WorkspaceProbeParams) (proto.WorkspaceProbeResult, *rpcError) {
	return proto.WorkspaceProbeResult{}, &rpcError{Code: proto.CodeInternalError, Message: "not implemented"}
}
