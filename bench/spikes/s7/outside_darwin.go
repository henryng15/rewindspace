//go:build darwin

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// outsideGroup asks whether the barrier's sync file can live outside the
// workspace: is every operation made before it also delivered before it?
func outsideGroup() {
	fmt.Println("\nEach round creates a file, rewrites one, renames one, deletes one and makes two nested folders with a file, then creates the sync file and waits for its event (5 s at most). `behind` are rounds with an operation delivered after the sync file in delivery order, `not there` rounds with one not delivered when the delivery of the sync file ended, `never` rounds with one never delivered; all three count only rounds with no MustScanSubDirs event by then. `flagged` are rounds that had such an event.")
	table("workspace volume", "sync file", "latency", "load", "rounds", "behind", "not there", "never", "flagged", "sync file lost", "wait p50", "wait p95", "wait p99", "wait max (ms)")
	base := tempDir("out")
	defer os.RemoveAll(base)
	img := filepath.Join(base, "img.dmg")
	vol := mkdir(base, "vol")
	run("hdiutil", "create", "-size", "200m", "-fs", "APFS", "-volname", "s7ws", img)
	run("hdiutil", "attach", "-nobrowse", "-mountpoint", vol, img)
	defer run("hdiutil", "detach", "-force", vol)
	n := 0
	for _, place := range []struct{ name, dir string }{{"data volume", base}, {"APFS disk image", vol}} {
		for _, kind := range []string{"inside the root", "private folder in $TMPDIR, same stream", "folder next to the root, same stream", "private folder in $TMPDIR, second stream on the same queue"} {
			for _, latency := range []float64{0.01, 0.05} {
				// The longer latency is the slower one; one variant of it is enough per volume.
				if latency == 0.05 && kind != "private folder in $TMPDIR, same stream" {
					continue
				}
				for _, load := range []int{0, 4} {
					n++
					outside(place.name, mkdir(place.dir, fmt.Sprintf("v%d", n)), kind, latency, load)
				}
			}
		}
	}
}

func outside(volume, base, kind string, latency float64, load int) {
	defer os.RemoveAll(base)
	const rounds = 1000
	root := mkdir(base, "root")
	work, noise := mkdir(root, "work"), mkdir(root, "noise")
	name := func(prefix string, r int) string { return filepath.Join(work, fmt.Sprintf("%s%04d", prefix, r)) }
	for r := range rounds {
		write(name("w", r), "0")
		write(name("m", r), "0")
		write(name("d", r), "0")
	}
	o := Options{Latency: latency}
	var syncDir string
	private := func() string {
		d, err := os.MkdirTemp("", "s7-sync-")
		check(err)
		d, err = filepath.EvalSymlinks(d)
		check(err)
		return d
	}
	switch kind {
	case "inside the root":
		syncDir = root
	case "private folder in $TMPDIR, same stream":
		syncDir = private()
		o.Also = []string{syncDir}
	case "folder next to the root, same stream":
		syncDir = mkdir(base, "sync")
		o.Also = []string{syncDir}
	default:
		syncDir = private()
		o.Second = syncDir
	}
	if syncDir != root {
		defer os.RemoveAll(syncDir)
	}
	time.Sleep(time.Second)
	s := Open(root, o)
	defer s.Close()
	s.Settle()
	var stop atomic.Bool
	var wg sync.WaitGroup
	for w := range load {
		wg.Go(func() {
			for i := 0; !stop.Load(); i++ {
				write(filepath.Join(noise, fmt.Sprintf("%d-%d", w, i%200)), "n")
			}
		})
	}
	defer func() { stop.Store(true); wg.Wait() }()
	type want struct {
		path string
		mask uint32
	}
	type miss struct {
		want
		from, round int
	}
	var misses []miss
	var waits []time.Duration
	var behind, notThere, flagged, lost, done int
	deadline := time.Now().Add(45 * time.Second)
	for r := 0; r < rounds && time.Now().Before(deadline); r++ {
		done++
		mark := s.Len()
		nested := name("n", r)
		write(name("c", r), "x")
		write(name("w", r), "content")
		check(os.Rename(name("m", r), name("r", r)))
		check(os.Remove(name("d", r)))
		inner := mkdir(nested, "deep")
		write(filepath.Join(inner, "f"), "x")
		wants := []want{
			{name("c", r), fCreated}, {name("w", r), fModified}, {name("m", r), fRenamed}, {name("r", r), fRenamed},
			{name("d", r), fRemoved}, {nested, fCreated}, {inner, fCreated}, {filepath.Join(inner, "f"), fCreated},
		}
		sync := filepath.Join(syncDir, fmt.Sprintf(".sync-%d", r))
		start := time.Now()
		write(sync, "")
		_, at, ok := s.Wait(sync, mark, 0, 5*time.Second)
		waits = append(waits, time.Since(start))
		flag := false
		for _, e := range s.From(mark) {
			flag = flag || e.Flags&fMustScan != 0
		}
		if flag {
			flagged++
		}
		if !ok {
			lost++
		}
		late, absent := false, false
		for _, w := range wants {
			_, i, found := s.Find(w.path, mark, w.mask)
			switch {
			case !found:
				absent = true
				misses = append(misses, miss{w, mark, r})
			case ok && i > at:
				late = true
			}
		}
		if !flag && late {
			behind++
		}
		if !flag && absent {
			notThere++
		}
		check(os.Remove(sync))
	}
	never := map[int]bool{}
	if len(misses) > 0 {
		s.Flush()
		s.Quiet(2*time.Second, 20*time.Second)
		flag := false
		for _, e := range s.From(0) {
			flag = flag || e.Flags&fMustScan != 0
		}
		for _, m := range misses {
			if _, _, ok := s.Find(m.path, m.from, m.mask); !ok && !flag {
				never[m.round] = true
			}
		}
	}
	row(volume, kind, latency, load, done, behind, notThere, len(never), flagged, lost, pct(waits))
}
