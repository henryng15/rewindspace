package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// fakeProc writes a procfs with one process pid.
func fakeProc(t *testing.T, root string, pid int, rssKiB, hwmKiB, availKiB int64) {
	t.Helper()
	status := fmt.Sprintf("Name:\trewindspaced\nVmPeak:\t  900000 kB\nVmHWM:\t%8d kB\nVmRSS:\t%8d kB\nThreads:\t9\n", hwmKiB, rssKiB)
	writeFile(t, filepath.Join(root, fmt.Sprint(pid), "status"), status)
	meminfo := fmt.Sprintf("MemTotal:       20481024 kB\nMemFree:         1000000 kB\nMemAvailable:   %8d kB\n", availKiB)
	writeFile(t, filepath.Join(root, "meminfo"), meminfo)
}

func TestWatchdogSample(t *testing.T) {
	root := t.TempDir()
	kills := 0
	w := &watchdog{Proc: root, PID: 42, Floor: 400 << 20, Interval: time.Hour, Kill: func() { kills++ }}

	for _, s := range []struct{ rss, hwm int64 }{{1000, 1000}, {3000, 3000}, {2000, 3500}} {
		fakeProc(t, root, 42, s.rss, s.hwm, 8<<20)
		if err := w.sample(); err != nil {
			t.Fatal(err)
		}
	}
	if w.res.PeakRSS != 3000<<10 || w.res.HWM != 3500<<10 || w.res.Samples != 3 || w.res.Tripped || kills != 0 {
		t.Fatalf("after three samples: %+v, kills %d", w.res, kills)
	}

	// MemAvailable under the floor kills once and is recorded.
	fakeProc(t, root, 42, 2000, 3500, 300<<10)
	if err := w.sample(); err != nil {
		t.Fatal(err)
	}
	fakeProc(t, root, 42, 2000, 3500, 200<<10)
	if err := w.sample(); err != nil {
		t.Fatal(err)
	}
	if !w.res.Tripped || w.res.LowMem != 300<<20 || kills != 1 {
		t.Errorf("under the floor: %+v, kills %d; want tripped at 300 MiB and one kill", w.res, kills)
	}

	// A process that is gone fails the sample and keeps the peak.
	if err := os.RemoveAll(filepath.Join(root, "42")); err != nil {
		t.Fatal(err)
	}
	if err := w.sample(); err == nil {
		t.Error("sample of a gone process: no error")
	}
	if w.res.PeakRSS != 3000<<10 {
		t.Errorf("peak %d after a failed sample", w.res.PeakRSS)
	}
}

// The watchdog samples a real process from /proc until stopped.
func TestWatchdogStart(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	w := &watchdog{Proc: "/proc", PID: cmd.Process.Pid, Floor: 1, Interval: 5 * time.Millisecond, Kill: func() { t.Error("killed") }}
	stop := w.start()
	time.Sleep(100 * time.Millisecond)
	res := stop()
	if res.Samples < 2 || res.PeakRSS <= 0 || res.HWM < res.PeakRSS || res.Tripped {
		t.Errorf("watchdog of sleep: %+v", res)
	}
	// Stopping twice is harmless and the result no longer changes.
	if again := stop(); again != res {
		t.Errorf("second stop %+v, want %+v", again, res)
	}
}

// window gives the peak and last VmRSS since the previous call.
func TestWatchdogWindow(t *testing.T) {
	root := t.TempDir()
	w := &watchdog{Proc: root, PID: 42, Floor: 1, Interval: time.Hour, Kill: func() {}}
	for _, rss := range []int64{5000, 1000} {
		fakeProc(t, root, 42, rss, 5000, 8<<20)
		if err := w.sample(); err != nil {
			t.Fatal(err)
		}
	}
	if peak, last := w.window(); peak != 5000<<10 || last != 1000<<10 {
		t.Errorf("first window: peak %d, last %d", peak, last)
	}
	if peak, last := w.window(); peak != 0 || last != 0 {
		t.Errorf("empty window: peak %d, last %d", peak, last)
	}
	for _, rss := range []int64{2000, 3000, 2500} {
		fakeProc(t, root, 42, rss, 5000, 8<<20)
		if err := w.sample(); err != nil {
			t.Fatal(err)
		}
	}
	if peak, last := w.window(); peak != 3000<<10 || last != 2500<<10 {
		t.Errorf("third window: peak %d, last %d", peak, last)
	}
	if w.res.PeakRSS != 5000<<10 {
		t.Errorf("the run's peak is %d after the windows, want 5000 KiB", w.res.PeakRSS)
	}
}

// cpuTicks adds utime and stime of /proc/<pid>/stat, whose comm may hold
// spaces and parentheses.
func TestCPUTicks(t *testing.T) {
	root := t.TempDir()
	// Fields 14 and 15 (utime, stime) are 1234 and 66.
	writeFile(t, filepath.Join(root, "42", "stat"), "42 (rws (x) d) S 1 42 42 0 -1 4194560 100 0 0 0 1234 66 0 0 20 0 9 0 100 1000 200\n")
	n, err := cpuTicks(root, 42)
	if err != nil || n != 1300 {
		t.Errorf("cpuTicks = %d, %v; want 1300", n, err)
	}
	writeFile(t, filepath.Join(root, "43", "stat"), "43 (short) S 1\n")
	if _, err := cpuTicks(root, 43); err == nil {
		t.Error("a short stat line: no error")
	}
	if _, err := cpuTicks(root, 44); err == nil {
		t.Error("no process: no error")
	}
	// The real file of this process parses.
	if _, err := cpuTicks("/proc", os.Getpid()); err != nil {
		t.Error(err)
	}
}

func TestCPUPct(t *testing.T) {
	// 6 s of CPU time in 600 s: 1% of one CPU.
	if p := cpuPct(600, 600*time.Second); p != 1 {
		t.Errorf("cpuPct = %v, want 1", p)
	}
	if p := cpuPct(250, time.Second); p != 250 {
		t.Errorf("cpuPct = %v, want 250 (two and a half CPUs)", p)
	}
	if p := cpuPct(5, 0); p != 0 {
		t.Errorf("cpuPct over no time = %v, want 0", p)
	}
}
