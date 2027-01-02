package daemon

import (
	"os"

	"github.com/henryng15/rewindspace/internal/mounts"
)

// listRootCheck and cloudRootCheck are the checks of registry.listRoot and
// registry.cloudRoot, which Linux does not need.
var (
	listRootCheck  func(string) error
	cloudRootCheck func(string) bool
)

func readMountTable() ([]mounts.Mount, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return mounts.ParseInfo(f)
}
