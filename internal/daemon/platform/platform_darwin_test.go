package platform

import (
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// sinceBoot is the wall clock since kern.boottime. The two may differ by
// what the wall clock was adjusted without the boot time following. The
// clock that stops in sleep (CLOCK_UPTIME_RAW) is never ahead of it.
func sinceBoot(t *testing.T) (time.Duration, time.Duration) {
	t.Helper()
	var awake unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_UPTIME_RAW, &awake); err != nil {
		t.Fatal(err)
	}
	if got := BootClock(); got < time.Duration(awake.Nano()) {
		t.Errorf("boot clock %v is behind the uptime without sleep %v", got, time.Duration(awake.Nano()))
	}
	tv, err := unix.SysctlTimeval("kern.boottime")
	if err != nil {
		t.Fatal(err)
	}
	since := time.Since(time.Unix(tv.Unix()))
	t.Logf("boot clock %v, now - kern.boottime %v, uptime without sleep %v", BootClock(), since, time.Duration(awake.Nano()))
	return since, time.Minute
}

type priority struct{ background, ioPolicy int }

// threadPriority reads the Darwin background state and the disk IO policy of
// the calling thread.
func threadPriority(t *testing.T) priority {
	t.Helper()
	bg, err := unix.Getpriority(prioDarwinThread, 0)
	if err != nil {
		t.Error(err)
	}
	io, err := ioPolicy()
	if err != nil {
		t.Error(err)
	}
	return priority{bg, io}
}

func wantLow(t *testing.T, p priority) {
	t.Helper()
	t.Logf("background thread: %+v", p)
	if p.background == 0 || p.ioPolicy != iopolThrottle {
		t.Errorf("low priority thread has %+v, want the background state and IOPOL_THROTTLE", p)
	}
}

// T1.10.7: setiopolicy_np turns off the materialization of dataless files
// for the process (IOPOL_MATERIALIZE_DATALESS_FILES_OFF, 1), and
// getiopolicy_np reads the value back.
func TestMaterializeOff(t *testing.T) {
	if err := MaterializeOff(); err != nil {
		t.Fatal(err)
	}
	if got, err := materializePolicy(); err != nil || got != 1 {
		t.Errorf("materialization policy = %d, %v, want 1 (off)", got, err)
	}
}
