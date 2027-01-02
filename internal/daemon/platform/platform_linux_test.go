package platform

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// sinceBoot is the uptime of /proc, which counts suspend too.
func sinceBoot(t *testing.T) (time.Duration, time.Duration) {
	t.Helper()
	b, err := os.ReadFile("/proc/uptime")
	if err != nil {
		t.Fatal(err)
	}
	s, err := strconv.ParseFloat(strings.Fields(string(b))[0], 64)
	if err != nil {
		t.Fatal(err)
	}
	return time.Duration(s * float64(time.Second)), time.Second
}

type priority struct{ nice, ioClass int }

func threadPriority(t *testing.T) priority {
	t.Helper()
	tid := unix.Gettid()
	// getpriority(2) returns 20 - nice.
	prio, err := unix.Getpriority(unix.PRIO_PROCESS, tid)
	if err != nil {
		t.Error(err)
	}
	io, _, errno := unix.Syscall(unix.SYS_IOPRIO_GET, 1, uintptr(tid), 0)
	if errno != 0 {
		t.Error(errno)
	}
	return priority{20 - prio, int(io >> 13)}
}

func wantLow(t *testing.T, p priority) {
	t.Helper()
	if p.nice < 10 || p.ioClass != 3 {
		t.Errorf("low priority thread has %+v, want nice 10 and the idle class", p)
	}
}
