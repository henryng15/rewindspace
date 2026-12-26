package daemon

// This file rebuilds the Path State Table from the workspace store at
// daemon start (T1.2.8, architecture section 3.1), so that the start's
// reconcile scan compares the disk with what was stored.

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

// rebuildTable fills table from the latest version of each path, as
// clean entries. A path whose latest version is a tombstone gets none. An
// entry without the full stat tuple never matches a file, so the start
// scan has its file read once, and gives it a tombstone if it is gone:
// after a row from before migration 4 or of a rename, a missed marker, a
// damaged row, and a young version, which is also returned, by path, so
// that the read can confirm it instead of adding a row (issue #74).
func rebuildTable(ctx context.Context, meta *store.Meta, table *capture.Table, log *slog.Logger) (map[string]unconfirmed, error) {
	young := map[string]unconfirmed{}
	damaged, invalid := 0, 0
	err := meta.LatestVersions(ctx, func(v store.LatestVersion) {
		e := capture.Entry{Version: v.ID, State: capture.PathClean}
		switch {
		case v.Damaged:
			damaged++
		case v.Kind == store.VersionTombstone:
			return
		case v.Kind == store.VersionMissed:
			if v.LastObject != 0 {
				e.Version = v.LastObject
			}
		default:
			e.Stat = capture.Stat{Mode: uint32(v.Mode.Int64), Size: v.Size.Int64, MtimeNs: v.MtimeNS.Int64}
			if v.CtimeNS.Valid && v.Inode.Valid {
				st := e.Stat
				st.CtimeNs, st.Inode = v.CtimeNS.Int64, uint64(v.Inode.Int64)
				if v.Young {
					young[v.Path] = unconfirmed{version: v.ID, object: v.Object, stat: st}
				} else {
					e.Stat = st
				}
			}
		}
		if table.Upsert(v.Path, func(x *capture.Entry) { *x = e }) != nil {
			invalid++
		}
	})
	if err != nil {
		return nil, err
	}
	if damaged > 0 || invalid > 0 {
		log.Warn("versions rows that cannot be used: their files are read again", "damaged", damaged, "invalid_path", invalid)
	}
	return young, nil
}
