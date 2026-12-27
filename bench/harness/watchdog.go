package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// watchdog samples the RSS of one process and the machine's MemAvailable.
// Under Floor it calls Kill once: engineering standards section 3 asks a
// benchmark to stop when MemAvailable drops below 400 MiB.
type watchdog struct {
	Proc     string // procfs root: /proc, or a fake one in tests
	PID      int
	Floor    int64 // bytes
	Interval time.Duration
	Kill     func()

	mu  sync.Mutex
	res watchResult
	// winPeak and winLast are the highest and last VmRSS of the window.
	winPeak, winLast int64
}

// watchResult is what the watchdog saw.
type watchResult struct {
	PeakRSS int64 // bytes, the highest VmRSS sampled
	// HWM is the highest VmHWM sampled, in bytes. The kernel updates it
	// lazily, so it can be below PeakRSS.
	HWM     int64
	Samples int
	// Tripped says MemAvailable dropped under Floor; LowMem is the value
	// seen then.
	Tripped bool
	LowMem  int64
}

// sample takes one sample. It fails when the process status or meminfo
// cannot be read, for example once the process has exited.
func (w *watchdog) sample() error {
	status, err := os.ReadFile(filepath.Join(w.Proc, strconv.Itoa(w.PID), "status"))
	if err != nil {
		return err
	}
	meminfo, err := os.ReadFile(filepath.Join(w.Proc, "meminfo"))
	if err != nil {
		return err
	}
	rss, err := kbField(string(status), "VmRSS")
	if err != nil {
		return err
	}
	hwm, err := kbField(string(status), "VmHWM")
	if err != nil {
		return err
	}
	avail, err := kbField(string(meminfo), "MemAvailable")
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.res.Samples++
	w.res.PeakRSS = max(w.res.PeakRSS, rss)
	w.res.HWM = max(w.res.HWM, hwm)
	w.winPeak, w.winLast = max(w.winPeak, rss), rss
	trip := avail < w.Floor && !w.res.Tripped
	if trip {
		w.res.Tripped, w.res.LowMem = true, avail
	}
	w.mu.Unlock()
	if trip {
		w.Kill()
	}
	return nil
}

// start samples every Interval until stop is called or a sample fails,
// and stop returns the result.
func (w *watchdog) start() (stop func() watchResult) {
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		t := time.NewTicker(w.Interval)
		defer t.Stop()
		for w.sample() == nil {
			select {
			case <-done:
				return
			case <-t.C:
			}
		}
	}()
	var once sync.Once
	return func() watchResult {
		once.Do(func() { close(done) })
		<-exited
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.res
	}
}

// kbField returns the value in bytes of a "Key:  123 kB" line of a
// /proc status or meminfo file.
func kbField(text, key string) (int64, error) {
	for line := range strings.Lines(text) {
		k, v, ok := strings.Cut(line, ":")
		if !ok || k != key {
			continue
		}
		f := strings.Fields(v)
		if len(f) != 2 || f[1] != "kB" {
			break
		}
		n, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil {
			break
		}
		return n << 10, nil
	}
	return 0, fmt.Errorf("no %s in kB", key)
}

// window returns the highest and the last VmRSS sampled since the last
// call, in bytes, and starts a new window. Both are 0 when no sample was
// taken in the window.
func (w *watchdog) window() (peak, last int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	peak, last = w.winPeak, w.winLast
	w.winPeak, w.winLast = 0, 0
	return peak, last
}

// userHZ is the unit of the CPU times of /proc/<pid>/stat: USER_HZ,
// 100 on every Linux architecture the daemon is built for.
const userHZ = 100

// cpuTicks returns the CPU time of process pid, user and system, all
// threads, in 1/userHZ s, from proc/<pid>/stat.
func cpuTicks(proc string, pid int) (int64, error) {
	b, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, err
	}
	// The comm, field 2, is in parentheses and may hold any byte; the
	// fields after the last ')' start with field 3, so utime and stime,
	// fields 14 and 15, are the 12th and 13th of them.
	i := strings.LastIndexByte(string(b), ')')
	f := strings.Fields(string(b[i+1:]))
	if i < 0 || len(f) < 13 {
		return 0, fmt.Errorf("%s/%d/stat: %q is not a stat line", proc, pid, b)
	}
	utime, err1 := strconv.ParseInt(f[11], 10, 64)
	stime, err2 := strconv.ParseInt(f[12], 10, 64)
	if err := errors.Join(err1, err2); err != nil {
		return 0, fmt.Errorf("%s/%d/stat: %w", proc, pid, err)
	}
	return utime + stime, nil
}

// cpuPct is the CPU time ticks over the wall time d, in percent of one
// CPU, as top and pidstat show it.
func cpuPct(ticks int64, d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	return float64(ticks) / userHZ / d.Seconds() * 100
}
