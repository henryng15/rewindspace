package store

// fullSyncPragmas are set on every connection. On darwin a plain fsync does
// not flush the drive cache, so SQLite needs F_FULLFSYNC for commits and
// checkpoints (docs/spikes/S8.md section 4).
var fullSyncPragmas = []string{"fullfsync(1)", "checkpoint_fullfsync(1)"}
