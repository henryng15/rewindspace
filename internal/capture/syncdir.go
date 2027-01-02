// Where the watcher of macOS keeps its sync folder, and the daemon looks
// for the ones a crash left.

package capture

import "path/filepath"

// SyncDirPrefix starts the name of every sync folder, also in $TMPDIR,
// which other programs share.
const SyncDirPrefix = "rewindspace-sync-"

// StateDir is the folder of the daemon's lock, socket and sync folders, as
// the environment getenv gives it, "" when it gives none.
func StateDir(getenv func(string) string) string {
	if d := getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(d) {
		return filepath.Join(d, "rewindspace")
	}
	if home := getenv("HOME"); filepath.IsAbs(home) {
		return filepath.Join(home, ".local", "state", "rewindspace", "run")
	}
	return ""
}
