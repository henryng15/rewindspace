package daemon

import (
	"os"

	"github.com/henryng15/rewindspace/internal/mounts"
)

// listRootCheck is the check of registry.listRoot, and userCloudDirs gives
// registry.cloudDirs. Linux needs neither.
var listRootCheck func(string) error

func userCloudDirs() []string { return nil }

func readMountTable() ([]mounts.Mount, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return mounts.ParseInfo(f)
}
