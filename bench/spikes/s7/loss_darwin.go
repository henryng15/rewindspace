//go:build darwin

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// burstFlags are the create flags of the next burst.
var burstFlags uint32 = defaultFlags

// lossGroup answers question 3.
func lossGroup() {
	table("load", "callback", "stream latency", "files", "writing took (s)", "last event after writing (s)", "paths never reported", "of them not under a MustScanSubDirs path", "events", "deliveries", "MustScanSubDirs", "of them on the watched root", "UserDropped", "KernelDropped", "IdsWrapped")
	type stall struct {
		name       string
		each, once time.Duration
	}
	fast := stall{"fast", 0, 0}
	for _, latency := range []float64{0, 0.05} {
		burst("burst, 10,000 files in 200 new folders", latency, 10000, 200, true, fast)
		burst("burst, 10,000 files in 200 old folders", latency, 10000, 200, false, fast)
	}
	for _, latency := range []float64{0.5, 1} {
		burst("burst, 10,000 files in 200 old folders", latency, 10000, 200, false, fast)
		burst("burst, 100,000 files in 500 old folders", latency, 100000, 500, false, fast)
	}
	for range 2 {
		burstFlags = noDefer | watchRoot | fileEvents
		burst("burst, 10,000 files in 200 old folders, raw paths (no extended data)", 0.05, 10000, 200, false, fast)
		burstFlags = defaultFlags
		burst("burst, 10,000 files in 200 old folders", 0.05, 10000, 200, false, fast)
	}
	for _, st := range []stall{{"100 ms per delivery", 100 * time.Millisecond, 0}, {"1 s per delivery", time.Second, 0}, {"blocked 15 s once", 0, 15 * time.Second}} {
		burst("burst, 10,000 files in 200 old folders", 0.05, 10000, 200, false, st)
		burst("burst, 10,000 files in 200 old folders", 0, 10000, 200, false, st)
	}
	burst("burst, 100,000 files in 500 old folders", 0.05, 100000, 500, false, fast)
	burst("burst, 100,000 files in 500 old folders", 0.05, 100000, 500, false, stall{"blocked 60 s once", 0, time.Minute})
	burst("burst, 100,000 files in 500 old folders", 0, 100000, 500, false, stall{"20 ms per delivery", 20 * time.Millisecond, 0})
	sustained(0.05, fast)
}

func burst(name string, latency float64, files, dirs int, newDirs bool, st struct {
	name       string
	each, once time.Duration
}) {
	root := tempDir("burst")
	defer os.RemoveAll(root)
	dir := func(i int) string { return filepath.Join(root, fmt.Sprintf("d%03d", i%dirs)) }
	if !newDirs {
		for i := range dirs {
			mkdir(dir(i))
		}
	}
	s := Open(root, Options{Latency: latency, Flags: burstFlags})
	defer s.Close()
	mark := s.Settle()
	s.SetStall(st.each, st.once)
	paths := make([]string, files)
	start := time.Now()
	var wg sync.WaitGroup
	const workers = 8
	for w := range workers {
		wg.Go(func() {
			for i := w; i < files; i += workers {
				d := dir(i)
				if newDirs {
					mkdir(d)
				}
				paths[i] = filepath.Join(d, fmt.Sprintf("f%06d", i))
				write(paths[i], "x")
			}
		})
	}
	wg.Wait()
	wrote := time.Now()
	report(root, name, st.name, latency, s, mark, paths, start, wrote)
}

func report(root, name, callback string, latency float64, s *Stream, mark int, paths []string, start, wrote time.Time) {
	// A blocked or slow callback may be silent for a while; wait it out.
	s.Quiet(5*time.Second, 3*time.Minute)
	s.SetStall(0, 0)
	s.Flush()
	s.Quiet(2*time.Second, time.Minute)
	evs := s.From(mark)
	var scan []string
	var onRoot, must, user, kernel, wrapped, batches int
	last, lastBatch := wrote, -1
	for _, e := range evs {
		if e.Flags&fMustScan != 0 {
			must++
			scan = append(scan, e.Path)
			if e.Path == root {
				onRoot++
			}
		}
		if e.Flags&fUserDrop != 0 {
			user++
		}
		if e.Flags&fKernelDrop != 0 {
			kernel++
		}
		if e.Flags&fIDsWrapped != 0 {
			wrapped++
		}
		if e.Batch != lastBatch {
			batches, lastBatch = batches+1, e.Batch
		}
		if e.At.After(last) {
			last = e.At
		}
	}
	missing, uncovered := 0, 0
	for _, p := range paths {
		if _, _, ok := s.Find(p, mark, 0); ok {
			continue
		}
		missing++
		if !covered(p, scan) {
			uncovered++
		}
	}
	row(name, callback, latency, len(paths), fmt.Sprintf("%.1f", wrote.Sub(start).Seconds()), fmt.Sprintf("%.2f", last.Sub(wrote).Seconds()), missing, uncovered, len(evs), batches, must, onRoot, user, kernel, wrapped)
}

func sustained(latency float64, st struct {
	name       string
	each, once time.Duration
}) {
	root := tempDir("sus")
	defer os.RemoveAll(root)
	s := Open(root, Options{Latency: latency})
	defer s.Close()
	mark := s.Settle()
	const n = 3000
	paths := make([]string, n)
	start := time.Now()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for i := range paths {
		<-tick.C
		paths[i] = filepath.Join(root, fmt.Sprintf("f%05d", i))
		write(paths[i], "x")
	}
	report(root, "sustained, 100 new files/s for 30 s", st.name, latency, s, mark, paths, start, time.Now())
}

// covered says whether path is at or below one of the folders to scan again.
func covered(path string, scan []string) bool {
	for _, d := range scan {
		if path == d || strings.HasPrefix(path, d+"/") {
			return true
		}
	}
	return false
}
