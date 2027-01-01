//go:build darwin

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// latencyGroup measures close() return to callback (question 1).
func latencyGroup() {
	fmt.Println("\nMilliseconds from the return of close() to the callback that carries the path. `early` counts events delivered before close() returned (counted as negative).")
	table("stream latency", "flags", "pattern", "n", "p50", "p95", "p99", "max", "early", "lost")
	for _, c := range []struct {
		latency float64
		flags   uint32
		name    string
	}{
		{0, defaultFlags, "NoDefer"},
		{0.01, defaultFlags, "NoDefer"},
		{0.05, defaultFlags, "NoDefer"},
		{0.1, defaultFlags, "NoDefer"},
		{0.05, defaultFlags &^ noDefer, "no NoDefer"},
	} {
		for _, p := range []struct {
			name   string
			n      int
			lo, hi time.Duration
		}{
			{"sparse (150-300 ms apart)", 150, 150 * time.Millisecond, 300 * time.Millisecond},
			{"steady (5-15 ms apart)", 600, 5 * time.Millisecond, 15 * time.Millisecond},
		} {
			for _, op := range []string{"new file", "overwrite"} {
				measureLatency(c.latency, c.flags, c.name, p.name+", "+op, p.n/2, p.lo, p.hi, op == "overwrite")
			}
		}
	}
}

func measureLatency(latency float64, flags uint32, flagName, pattern string, n int, lo, hi time.Duration, overwrite bool) {
	root := tempDir("lat")
	defer os.RemoveAll(root)
	paths := make([]string, n)
	for i := range paths {
		paths[i] = filepath.Join(root, fmt.Sprintf("f%04d", i))
		if overwrite {
			write(paths[i], "0")
		}
	}
	s := Open(root, Options{Latency: latency, Flags: flags})
	defer s.Close()
	mark := s.Settle()
	closed := make([]time.Time, n)
	for i, p := range paths {
		write(p, "content")
		closed[i] = time.Now()
		jitter(lo, hi)
	}
	s.Quiet(time.Second, 10*time.Second)
	want := uint32(fCreated)
	if overwrite {
		want = fModified
	}
	var ds []time.Duration
	early, lost := 0, 0
	for i, p := range paths {
		e, _, ok := s.Find(p, mark, want)
		if !ok {
			lost++
			continue
		}
		d := e.At.Sub(closed[i])
		if d < 0 {
			early++
		}
		ds = append(ds, d)
	}
	row(latency, flagName, pattern, n, pct(ds), early, lost)
}
