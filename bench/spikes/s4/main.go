// Command s4 is the Phase 0 spike S4: time to restore 10k small files into an
// empty tree (the `rm -rf` case) with per-file fsync versus syncfs.
// See docs/spikes/S4.md.
package main

import (
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

type file struct {
	dir, name string
	data      []byte
}

func main() {
	parent := flag.String("dir", os.TempDir(), "parent of the temp data directory")
	runs := flag.Int("runs", 5, "runs per strategy")
	n := flag.Int("files", 10000, "number of files")
	flag.Parse()

	tmp, err := os.MkdirTemp(*parent, "rws-s4-")
	check(err)
	defer os.RemoveAll(tmp)
	go watchdog(tmp)

	// 100 files per directory, sizes 1-16 KiB from a fixed seed, all sliced
	// from one random buffer so memory stays small.
	rng := rand.New(rand.NewPCG(1, 2))
	pool := make([]byte, 64*1024)
	for i := range pool {
		pool[i] = byte(rng.Uint32())
	}
	files := make([]file, *n)
	total := 0
	for i := range files {
		size := 1024 + rng.IntN(15*1024+1)
		off := rng.IntN(len(pool) - size)
		files[i] = file{dir: fmt.Sprintf("d%03d", i/100), name: fmt.Sprintf("f%05d.txt", i), data: pool[off : off+size]}
		total += size
	}

	strategies := []struct {
		name string
		fn   func(root string, fs []file)
	}{
		{"fsync-each", func(r string, fs []file) { fsyncEach(r, fs, 1) }},
		{"fsync-each-4", func(r string, fs []file) { fsyncEach(r, fs, 4) }},
		{"syncfs-end", syncfsEnd},
		{"two-phase", func(r string, fs []file) { twoPhase(r, fs, len(fs)) }},
		{"two-phase-1000", func(r string, fs []file) { twoPhase(r, fs, 1000) }},
	}
	times := map[string][]float64{}
	for r := 0; r < *runs; r++ { // interleave runs so drift spreads over all strategies
		for _, s := range strategies {
			root := filepath.Join(tmp, fmt.Sprintf("run-%d-%s", r, s.name))
			check(os.Mkdir(root, 0o755))
			unix.Sync() // start each run with no dirty data of ours
			t0 := time.Now()
			mkdirs(root, files)
			s.fn(root, files)
			times[s.name] = append(times[s.name], time.Since(t0).Seconds())
			verify(root, files)
			check(os.RemoveAll(root))
		}
	}

	fmt.Printf("dir=%s fs=%s files=%d bytes=%d runs=%d\n", tmp, fsType(tmp), len(files), total, *runs)
	fmt.Println("| strategy | median s | min-max s | per file us (median) |")
	fmt.Println("|---|---|---|---|")
	for _, s := range strategies {
		v := times[s.name]
		sort.Float64s(v)
		m := median(v)
		fmt.Printf("| %s | %.3f | %.3f-%.3f | %.0f |\n", s.name, m, v[0], v[len(v)-1], m*1e6/float64(len(files)))
	}
	fmt.Printf("VmHWM=%s\n", procStatus("VmHWM"))
}

func mkdirs(root string, fs []file) {
	seen := map[string]bool{}
	for _, f := range fs {
		if !seen[f.dir] {
			check(os.Mkdir(filepath.Join(root, f.dir), 0o755))
			seen[f.dir] = true
		}
	}
}

// writeTemp writes the restore temp file next to the target, as phase-1
// section 5.7.4 names it, and optionally fsyncs it.
func writeTemp(root string, f file, doSync bool) string {
	p := filepath.Join(root, f.dir, "."+f.name+".rws-tmp-1")
	h, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	check(err)
	_, err = h.Write(f.data)
	check(err)
	if doSync {
		check(h.Sync())
	}
	check(h.Close())
	return p
}

func target(root string, f file) string { return filepath.Join(root, f.dir, f.name) }

// fsyncEach: temp, fsync, rename per file, then fsync every touched directory
// so the renames are durable too.
func fsyncEach(root string, fs []file, workers int) {
	var wg sync.WaitGroup
	ch := make(chan file)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range ch {
				check(os.Rename(writeTemp(root, f, true), target(root, f)))
			}
		}()
	}
	for _, f := range fs {
		ch <- f
	}
	close(ch)
	wg.Wait()
	dirs := map[string]bool{root: true}
	for _, f := range fs {
		dirs[filepath.Join(root, f.dir)] = true
	}
	for d := range dirs {
		h, err := os.Open(d)
		check(err)
		check(h.Sync())
		check(h.Close())
	}
}

// syncfsEnd: temp and rename per file without fsync, one syncfs at the end.
// A crash before syncfs can leave a renamed target with missing data.
func syncfsEnd(root string, fs []file) {
	for _, f := range fs {
		check(os.Rename(writeTemp(root, f, false), target(root, f)))
	}
	doSyncfs(root)
}

// twoPhase: per batch, write every temp file, syncfs, rename every file,
// syncfs. A crash leaves each target either absent/old or complete, never torn.
func twoPhase(root string, fs []file, batch int) {
	for len(fs) > 0 {
		b := fs[:min(batch, len(fs))]
		fs = fs[len(b):]
		tmps := make([]string, len(b))
		for i, f := range b {
			tmps[i] = writeTemp(root, f, false)
		}
		doSyncfs(root)
		for i, f := range b {
			check(os.Rename(tmps[i], target(root, f)))
		}
		doSyncfs(root)
	}
}

func doSyncfs(root string) {
	h, err := os.Open(root)
	check(err)
	defer h.Close()
	check(unix.Syncfs(int(h.Fd())))
}

func verify(root string, fs []file) {
	for _, f := range fs {
		b, err := os.ReadFile(target(root, f))
		check(err)
		if string(b) != string(f.data) {
			panic("content mismatch: " + target(root, f))
		}
	}
}

func median(v []float64) float64 {
	if len(v)%2 == 1 {
		return v[len(v)/2]
	}
	return (v[len(v)/2-1] + v[len(v)/2]) / 2
}

func fsType(p string) string {
	var st unix.Statfs_t
	if err := unix.Statfs(p, &st); err != nil {
		return "?"
	}
	if st.Type == unix.EXT4_SUPER_MAGIC {
		return "ext4"
	}
	return fmt.Sprintf("0x%x", st.Type)
}

func procStatus(field string) string {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return "?"
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, field+":") {
			return strings.Join(strings.Fields(l)[1:], " ")
		}
	}
	return "?"
}

// watchdog stops the run when MemAvailable drops below 400 MiB
// (docs/03-engineering-standards.md section 3.1).
func watchdog(tmp string) {
	for range time.Tick(200 * time.Millisecond) {
		b, err := os.ReadFile("/proc/meminfo")
		if err != nil {
			continue
		}
		for _, l := range strings.Split(string(b), "\n") {
			if f := strings.Fields(l); len(f) >= 2 && f[0] == "MemAvailable:" {
				if kb, _ := strconv.Atoi(f[1]); kb < 400*1024 {
					fmt.Fprintln(os.Stderr, "watchdog: MemAvailable below 400 MiB, stopping")
					os.RemoveAll(tmp)
					os.Exit(3)
				}
			}
		}
	}
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}
