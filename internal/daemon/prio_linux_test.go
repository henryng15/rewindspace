package daemon

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// threadPrio returns the priority of the calling thread. The caller keeps
// its goroutine on the thread while it asks.
func threadPrio(t *testing.T) prio {
	b, err := os.ReadFile("/proc/thread-self/stat")
	if err != nil {
		t.Error(err)
		return prio{}
	}
	// The fields after the command name, which ends with the last ')':
	// state is field 3, nice field 19.
	f := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+2:]))
	nice, err := strconv.Atoi(f[19-3])
	if err != nil {
		t.Error(err)
	}
	// ioprio_get(IOPRIO_WHO_PROCESS, 0): the calling thread.
	v, _, errno := unix.Syscall(unix.SYS_IOPRIO_GET, 1, 0, 0)
	if errno != 0 {
		t.Error(errno)
	}
	return prio{nice: nice, ioClass: int(v >> 13)}
}
