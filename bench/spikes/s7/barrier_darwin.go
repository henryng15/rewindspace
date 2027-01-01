//go:build darwin

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// A barrier round does some file operations, places the barrier and checks
// that every one of them was delivered.
type barrier struct {
	kind    string // "flush" or "cookie"
	latency float64
	rounds  int
	files   int    // operations per round
	op      string // create, overwrite, rename, delete, mkdir-create, child
	load    int    // background writers inside the root
	outside int    // background writers outside the root
	stall   time.Duration
}

// barrierGroup answers question 5.
func barrierGroup() {
	fmt.Println("\nA miss is an operation that returned before the barrier started and whose event was not delivered when the barrier returned. For `cookie+flush` FlushSync is called until the cookie is there. For `cookie` the barrier is a new file in the root; it returns when the delivery that carries it ends. `behind cookie` counts events delivered after the cookie's event in delivery order. `late` is how long after the barrier the missed events arrived.")
	fmt.Println("`flagged` are rounds in which a MustScanSubDirs event had arrived when the barrier returned; `unflagged misses` are misses in the other rounds. `cookie lost` are rounds whose cookie did not arrive within 5 s.")
	table("barrier", "latency", "operation", "rounds x ops", "load in / outside", "callback stall", "misses", "unflagged misses", "never arrived", "flagged rounds", "cookie lost", "behind cookie", "late p50", "late p95", "late p99", "late max (ms)", "barrier p50", "barrier p95", "barrier p99", "barrier max (ms)")
	var bs []barrier
	for _, kind := range []string{"flush", "cookie"} {
		for _, latency := range []float64{0, 0.05} {
			bs = append(bs, barrier{kind: kind, latency: latency, rounds: 1000, files: 1, op: "create"})
		}
		for _, op := range []string{"overwrite", "rename", "delete", "mkdir-create"} {
			bs = append(bs, barrier{kind: kind, latency: 0.05, rounds: 500, files: 1, op: op})
		}
		bs = append(bs,
			barrier{kind: kind, latency: 0.5, rounds: 300, files: 1, op: "create"},
			barrier{kind: kind, latency: 0.05, rounds: 500, files: 1, op: "child"},
			barrier{kind: kind, latency: 0.05, rounds: 100, files: 200, op: "create"},
			barrier{kind: kind, latency: 0, rounds: 100, files: 200, op: "create"},
			barrier{kind: kind, latency: 0.05, rounds: 20, files: 5000, op: "create"},
			barrier{kind: kind, latency: 0.05, rounds: 500, files: 10, op: "create", load: 4},
			barrier{kind: kind, latency: 0, rounds: 500, files: 10, op: "create", load: 4},
			barrier{kind: kind, latency: 0.05, rounds: 500, files: 10, op: "create", outside: 4},
			barrier{kind: kind, latency: 0.05, rounds: 500, files: 80, op: "parallel"},
			barrier{kind: kind, latency: 0, rounds: 500, files: 80, op: "parallel", load: 4},
			barrier{kind: kind, latency: 0.05, rounds: 200, files: 10, op: "create", load: 4, stall: 20 * time.Millisecond},
			barrier{kind: kind, latency: 0.05, rounds: 30, files: 2000, op: "create", stall: 200 * time.Millisecond},
		)
	}
	bs = append(bs,
		barrier{kind: "cookie+flush", latency: 0.05, rounds: 1000, files: 1, op: "create"},
		barrier{kind: "cookie+flush", latency: 0.5, rounds: 1000, files: 1, op: "create"},
		barrier{kind: "cookie+flush", latency: 0.05, rounds: 500, files: 80, op: "parallel", load: 4},
		barrier{kind: "cookie+flush", latency: 0.05, rounds: 100, files: 200, op: "create"},
	)
	for _, b := range bs {
		b.run()
	}
}

func (b barrier) run() {
	base := tempDir("bar")
	defer os.RemoveAll(base)
	root := mkdir(base, "root")
	var dirs []string
	for i := range 20 {
		dirs = append(dirs, mkdir(root, fmt.Sprintf("d%02d", i)))
	}
	total := b.rounds * b.files
	src := make([]string, total)
	for i := range src {
		src[i] = filepath.Join(dirs[i%len(dirs)], fmt.Sprintf("f%06d", i))
		if b.op == "overwrite" || b.op == "rename" || b.op == "delete" {
			write(src[i], "0")
		}
	}
	noiseIn, noiseOut := mkdir(root, "noise"), mkdir(base, "noise")
	s := Open(root, Options{Latency: b.latency})
	defer s.Close()
	s.Settle()
	var stop atomic.Bool
	var wg sync.WaitGroup
	for _, l := range []struct {
		n   int
		dir string
	}{{b.load, noiseIn}, {b.outside, noiseOut}} {
		for w := range l.n {
			wg.Go(func() {
				for i := 0; !stop.Load(); i++ {
					write(filepath.Join(l.dir, fmt.Sprintf("%d-%d", w, i%200)), "n")
				}
			})
		}
	}
	defer func() { stop.Store(true); wg.Wait() }()
	s.SetStall(b.stall, 0)
	var waits []time.Duration
	type miss struct {
		path string
		from int
		at   time.Time
		mask uint32
	}
	var misses []miss
	behind := 0
	deadline := time.Now().Add(25 * time.Second)
	unflagged, flagged, cookieLost := 0, 0, 0
	rounds := 0
	for r := 0; r < b.rounds && time.Now().Before(deadline); r++ {
		rounds++
		mark := s.Len()
		type want struct {
			path string
			mask uint32
		}
		var wants []want
		if b.op == "parallel" {
			var writers sync.WaitGroup
			for w := range 8 {
				writers.Go(func() {
					for k := w; k < b.files; k += 8 {
						write(src[r*b.files+k], "x")
					}
				})
			}
			writers.Wait()
		}
		for k := range b.files {
			p := src[r*b.files+k]
			switch b.op {
			case "parallel":
				wants = append(wants, want{p, fCreated})
			case "create":
				write(p, "x")
				wants = append(wants, want{p, fCreated})
			case "overwrite":
				write(p, "content")
				wants = append(wants, want{p, fModified})
			case "rename":
				check(os.Rename(p, p+".r"))
				wants = append(wants, want{p, fRenamed}, want{p + ".r", fRenamed})
			case "delete":
				check(os.Remove(p))
				wants = append(wants, want{p, fRemoved})
			case "mkdir-create":
				d := p + ".dir"
				mkdir(d)
				write(filepath.Join(d, "x"), "x")
				wants = append(wants, want{d, fCreated}, want{filepath.Join(d, "x"), fCreated})
			case "child":
				check(exec.Command("/bin/sh", "-c", `printf x > "$1"`, "sh", p).Run())
				wants = append(wants, want{p, fCreated})
			}
		}
		start := time.Now()
		cookieAt := -1
		if b.kind == "flush" {
			s.Flush()
		} else {
			cookie := filepath.Join(root, fmt.Sprintf(".cookie-%d", r))
			write(cookie, "")
			if b.kind == "cookie+flush" {
				// Flushing until the cookie is there skips the rest of
				// the stream latency.
				for _, _, ok := s.Find(cookie, mark, 0); !ok && time.Since(start) < 5*time.Second; _, _, ok = s.Find(cookie, mark, 0) {
					s.Flush()
					time.Sleep(500 * time.Microsecond)
				}
			}
			if _, i, ok := s.Wait(cookie, mark, 0, 5*time.Second); ok {
				cookieAt = i
			} else {
				cookieLost++
			}
		}
		end := time.Now()
		waits = append(waits, end.Sub(start))
		var rescan []string
		for _, e := range s.From(mark) {
			if e.Flags&fMustScan != 0 {
				rescan = append(rescan, e.Path)
			}
		}
		if len(rescan) > 0 {
			flagged++
		}
		for _, w := range wants {
			_, i, ok := s.Find(w.path, mark, w.mask)
			if !ok {
				misses = append(misses, miss{w.path, mark, end, w.mask})
				if !covered(w.path, rescan) {
					unflagged++
				}
			} else if cookieAt >= 0 && i > cookieAt {
				behind++
			}
		}
		if b.kind != "flush" {
			check(os.Remove(filepath.Join(root, fmt.Sprintf(".cookie-%d", r))))
		}
	}
	s.SetStall(0, 0)
	var late []time.Duration
	never := 0
	if len(misses) > 0 {
		s.Flush()
		s.Quiet(2*time.Second, 30*time.Second)
		for _, m := range misses {
			if e, _, ok := s.Find(m.path, m.from, m.mask); ok {
				late = append(late, e.At.Sub(m.at))
			} else {
				never++
			}
		}
	}
	behindText := "-"
	if b.kind != "flush" {
		behindText = fmt.Sprint(behind)
	}
	row(b.kind, b.latency, b.op, fmt.Sprintf("%d x %d", rounds, b.files), fmt.Sprintf("%d / %d", b.load, b.outside), b.stall, len(misses), unflagged, never, flagged, cookieLost, behindText, pct(late), pct(waits))
}
