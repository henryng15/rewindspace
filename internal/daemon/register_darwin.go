package daemon

import (
	"os"
	"path/filepath"

	"github.com/henryng15/rewindspace/internal/mounts"
)

var listRootCheck = listDir

func userCloudDirs() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	return mounts.CloudDirs(home)
}

func readMountTable() ([]mounts.Mount, error) { return mounts.Table() }
