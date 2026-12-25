package daemon

import (
	"context"
	"log/slog"

	"github.com/henryng15/rewindspace/internal/capture"
	"github.com/henryng15/rewindspace/internal/store"
)

// unconfirmed is a latest version still marked young at the rebuild.
type unconfirmed struct {
	version int64
	object  [32]byte
	stat    capture.Stat
}

// rebuildTable fills table from the latest version of each path.
func rebuildTable(ctx context.Context, meta *store.Meta, table *capture.Table, log *slog.Logger) (map[string]unconfirmed, error) {
	return nil, nil
}
