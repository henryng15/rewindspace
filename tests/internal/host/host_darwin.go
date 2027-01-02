package host

import (
	"os/exec"

	"github.com/henryng15/rewindspace/internal/mounts"
)

// Mounts returns the mounted filesystems.
func Mounts() ([]mounts.Mount, error) { return mounts.Table() }

// DieWithParent does nothing: macOS has no parent death signal, so a
// daemon can outlive a test process that is killed.
func DieWithParent(*exec.Cmd) {}
