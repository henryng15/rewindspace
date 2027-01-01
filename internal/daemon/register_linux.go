//go:build !darwin

package daemon

import (
	"os"

	"github.com/henryng15/rewindspace/internal/mounts"
)

func readMountTable() ([]mounts.Mount, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return mounts.ParseInfo(f)
}
