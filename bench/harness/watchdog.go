package main

import (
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
