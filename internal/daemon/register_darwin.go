package daemon

import (
	"os"
	"path/filepath"

	"github.com/henryng15/rewindspace/internal/mounts"
)

var (
	listRootCheck  = listDir
	cloudRootCheck = func(root string) bool {
		home, err := os.UserHomeDir()
		if err != nil {
			return false
		}
		if real, err := filepath.EvalSymlinks(home); err == nil {
			home = real
		}
		return mounts.CloudFolder(root, home)
	}
)

func readMountTable() ([]mounts.Mount, error) { return mounts.Table() }
