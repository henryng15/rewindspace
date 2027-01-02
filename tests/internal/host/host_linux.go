package host

import (
	"os"
	"os/exec"
	"syscall"

	"github.com/henryng15/rewindspace/internal/mounts"
)

// Mounts returns the mounted filesystems.
func Mounts() ([]mounts.Mount, error) {
	f, err := os.Open("/proc/self/mounts")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return mounts.Parse(f)
}

// DieWithParent makes cmd die with the test process, also when that is
// killed.
func DieWithParent(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
