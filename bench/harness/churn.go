package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/henryng15/rewindspace/internal/proto"
)

// churnOp is one write of the churn workload, At after its start.
type churnOp struct {
	At     time.Duration
	File   int
	Size   int64
	Atomic bool
}

// churnPath is the workspace-relative path of churn file i; an atomic
// save writes churnPath(i)+".tmp" first.
func churnPath(i int) string { return fmt.Sprintf("churn/f%03d.bin", i) }

// plan returns the writes of s, one every 1/Rate s, each to a file
// drawn among those not written in the last MinGap.
func (s churnSpec) plan() ([]churnOp, error) {
	every := time.Second / time.Duration(s.Rate)
	// The files written in the last MinGap are busy: at most
	// ceil(MinGap/every) - 1 of them, so one more is always free.
	if busy := int((s.MinGap+every-1)/every) - 1; s.Files <= busy || s.MinSize < 1 || s.MaxSize < s.MinSize {
		return nil, fmt.Errorf("churn spec %+v: %d files cannot take %d writes/s %v apart, or the sizes are wrong", s, s.Files, s.Rate, s.MinGap)
	}
	x := rng(s.Seed)
	last := make([]time.Duration, s.Files)
	for i := range last {
		last[i] = -s.MinGap
	}
	n := int(s.Duration * time.Duration(s.Rate) / time.Second)
	ops := make([]churnOp, 0, n)
	for k := range n {
		at := time.Duration(k) * every
		f := int(x.next() % uint64(s.Files))
		for at-last[f] < s.MinGap {
			f = (f + 1) % s.Files
		}
		last[f] = at
		ops = append(ops, churnOp{At: at, File: f, Size: s.size(&x), Atomic: f%2 == 1})
	}
	return ops, nil
}

// churnWrite is one write the workload made: the path, the size and
// mtime the file had once written, and the wall time it was done.
type churnWrite struct {
	Path    string
	Size    int64
	MtimeMS int64
	DoneMS  int64
}

// runChurn makes the writes of ops in the workspace ws, each at its time
// after the start or at once when late, but never sooner than MinGap
// after the last write of its file was done: a catch-up after a stall
// keeps the gap of P1-NFR-04.
func runChurn(ctx context.Context, ws string, s churnSpec, ops []churnOp) ([]churnWrite, error) {
	buf := make([]byte, s.MaxSize)
	writes := make([]churnWrite, 0, len(ops))
	lastDone := map[int]time.Time{}
	start := time.Now()
	for k, op := range ops {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		due := start.Add(op.At)
		if t, ok := lastDone[op.File]; ok && t.Add(s.MinGap).After(due) {
			due = t.Add(s.MinGap)
		}
		if err := sleepCtx(ctx, time.Until(due)); err != nil {
			return nil, err
		}
		// Each write's bytes depend on its seed and index only.
		x := rng(s.Seed ^ uint64(k+1)*0x9e3779b97f4a7c15)
		b := buf[:op.Size]
		fill(b, &x, false)
		rel := churnPath(op.File)
		path := filepath.Join(ws, rel)
		if op.Atomic {
			if err := os.WriteFile(path+".tmp", b, 0o644); err != nil {
				return nil, err
			}
			if err := os.Rename(path+".tmp", path); err != nil {
				return nil, err
			}
		} else if err := os.WriteFile(path, b, 0o644); err != nil {
			return nil, err
		}
		done := time.Now()
		lastDone[op.File] = done
		info, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		writes = append(writes, churnWrite{Path: rel, Size: info.Size(), MtimeMS: info.ModTime().UnixNano() / 1e6, DoneMS: done.UnixMilli()})
	}
	return writes, nil
}

// churnRate is the writes per second from startMS, the start of the
// workload, to the last write done; 0 when no time passed.
func churnRate(writes []churnWrite, startMS int64) float64 {
	if len(writes) == 0 {
		return 0
	}
	ms := writes[len(writes)-1].DoneMS - startMS
	if ms <= 0 {
		return 0
	}
	return float64(len(writes)) / (float64(ms) / 1000)
}

// churnMatch is what the history says of the workload's writes.
type churnMatch struct {
	// Latencies holds, for each write a version covers, the time from
	// the write done to the capture of the first content version of its
	// path at least as new as the write (its mtime not older), in ms: its
	// own version, or for a write written over before it was read, the
	// version of a later write.
	Latencies []float64
	// Unstored counts the writes with no version of their own.
	Unstored int
	// Missed counts the missed markers of the paths.
	Missed int
	// Uncovered counts the writes with no content version of their path
	// as new as they are.
	Uncovered int
}

// check fails a match that cannot stand for the workload: a write no
// version covers (the closing barrier stores the last write of every
// file), or no latency at all.
func (m churnMatch) check() error {
	switch {
	case m.Uncovered > 0:
		return fmt.Errorf("%d writes have no version as new as they are, after the closing barrier", m.Uncovered)
	case len(m.Latencies) == 0:
		return fmt.Errorf("no write has a version (%d unstored)", m.Unstored)
	}
	return nil
}

// matchVersions finds each write in hist, the versions of each path. A
// write is stored when a content version of its path has the size and
// mtime it left (the daemon gives the mtime in ms). Writes to one file
// are 500 ms or more apart, so a later mtime means newer content.
func matchVersions(writes []churnWrite, hist map[string][]proto.FileVersion) churnMatch {
	type key struct {
		path        string
		size, mtime int64
	}
	stored := map[key]bool{}
	content := map[string][]proto.FileVersion{}
	var m churnMatch
	for path, versions := range hist {
		for _, v := range versions {
			switch v.Kind {
			case proto.VersionKindMissed:
				m.Missed++
			case proto.VersionKindContent:
				stored[key{path, v.Size, v.MtimeMS}] = true
				content[path] = append(content[path], v)
			}
		}
	}
	for _, w := range writes {
		if !stored[key{w.Path, w.Size, w.MtimeMS}] {
			m.Unstored++
		}
		covered, at := false, int64(0)
		for _, v := range content[w.Path] {
			if v.MtimeMS >= w.MtimeMS && (!covered || v.CapturedAtMS < at) {
				covered, at = true, v.CapturedAtMS
			}
		}
		if !covered {
			m.Uncovered++
			continue
		}
		m.Latencies = append(m.Latencies, float64(at-w.DoneMS))
	}
	return m
}
