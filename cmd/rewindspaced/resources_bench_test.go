//go:build bench

package main

// The benchmark of T1.5.4 (P1-FR-72, P1-FR-73, P1-NFR-08), recorded in
// bench/results/T1.5.4-resources.md. It runs the real daemon, without
// -race, on content it writes in a temp directory and removes after each
// run; no corpus is kept. Run it alone:
//
//	go test -tags bench -run TestBenchResources -timeout 60m -v ./cmd/rewindspaced
//
// RWS_BENCH_RUNS sets the runs of each case (default 3) and RWS_BENCH_OUT a
// file for the tables. TMPDIR must be on ext4, btrfs or xfs.

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/henryng15/rewindspace/internal/proto"
	"github.com/henryng15/rewindspace/internal/store"
)

const (
	benchMiB = 1 << 20
	// benchCeiling is P1-NFR-08's busy RSS limit, used as the RSS ceiling
	// (P1-FR-73) in check (1) of T1.5.4.
	benchCeiling = 256 * benchMiB
	// benchMemFloor is the MemAvailable under which a run stops
	// (engineering standards section 3, REF-WSL memory rule).
	benchMemFloor = 400 * benchMiB
)

func TestBenchResources(t *testing.T) {
	if raceEnabled {
		t.Skip("the benchmark runs without -race")
	}
	runs := 3
	if v := os.Getenv("RWS_BENCH_RUNS"); v != "" {
		var err error
		if runs, err = strconv.Atoi(v); err != nil {
			t.Fatal(err)
		}
	}
	bin1 := filepath.Join(t.TempDir(), "rewindspaced-codec1")
	if out, err := exec.Command("go", "build", "-tags", "rws_codec1", "-o", bin1, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build -tags rws_codec1: %v\n%s", err, out)
	}

	var out strings.Builder
	fmt.Fprintf(&out, "Machine: %s, %d CPUs, %d MiB RAM\n", cpuModel(), runtime.NumCPU(), memInfo("MemTotal")/benchMiB)
	fmt.Fprintf(&out, "Kernel: %s\n", strings.TrimSpace(readText("/proc/sys/kernel/osrelease")))
	fmt.Fprintf(&out, "Go: %s, GOMAXPROCS %d (the daemon's default, GOMAXPROCS unset: %v)\n",
		runtime.Version(), runtime.GOMAXPROCS(0), os.Getenv("GOMAXPROCS") == "")
	fmt.Fprintf(&out, "Date: %s\n\n", time.Now().Format(time.RFC3339))

	codecs := []struct{ name, bin string }{{"concurrency 2", bin}, {"concurrency 1", bin1}}
	scenarios := []struct {
		name  string
		sizes []int // MiB
		check bool  // check (1): VmHWM under the ceiling
	}{
		{"1 x 100 MiB", []int{100}, false},
		{"4 x 100 MiB", []int{100, 100, 100, 100}, false},
		{"1 x 400 MiB + 4 x 100 MiB", []int{400, 100, 100, 100, 100}, true},
	}
	// The codecs take turns in each run, so a change of the machine's
	// load falls on both.
	type row struct {
		codec, scenario, run int
		r                    liveResult
		rate                 float64
	}
	var rows []row
	for i := range runs {
		for si, sc := range scenarios {
			for ci, codec := range codecs {
				t.Run(fmt.Sprintf("%s/%s/%d", codec.name, sc.name, i+1), func(t *testing.T) {
					r := liveRun(t, codec.bin, sc.sizes)
					var total int
					for _, s := range sc.sizes {
						total += s
					}
					rows = append(rows, row{ci, si, i, r, float64(total) / r.dur.Seconds()})
					if sc.check && r.hwm >= benchCeiling {
						t.Errorf("peak RSS %.1f MiB, want under the ceiling of %d MiB", float64(r.hwm)/benchMiB, benchCeiling/benchMiB)
					}
				})
			}
		}
	}
	sort.SliceStable(rows, func(a, b int) bool {
		x, y := rows[a], rows[b]
		if x.codec != y.codec {
			return x.codec < y.codec
		}
		return x.scenario < y.scenario
	})
	fmt.Fprintf(&out, "Summary of %d runs each: median, with the lowest and highest in brackets.\n\n", runs)
	fmt.Fprintln(&out, "| Codec | Files at once | Peak RSS (VmHWM), MiB | Capture throughput, MiB/s |")
	fmt.Fprintln(&out, "|---|---|---|---|")
	for ci, codec := range codecs {
		for si, sc := range scenarios {
			var hwm, rate []float64
			for _, r := range rows {
				if r.codec == ci && r.scenario == si {
					hwm = append(hwm, float64(r.r.hwm)/benchMiB)
					rate = append(rate, r.rate)
				}
			}
			fmt.Fprintf(&out, "| %s | %s | %s | %s |\n", codec.name, sc.name, spread(hwm), spread(rate))
		}
	}
	fmt.Fprint(&out, "\nEvery run:\n\n")
	fmt.Fprintln(&out, "| Codec | Files at once | Run | Peak RSS (VmHWM), MiB | Seconds | MiB/s | Load average before / after |")
	fmt.Fprintln(&out, "|---|---|---|---|---|---|---|")
	for _, r := range rows {
		fmt.Fprintf(&out, "| %s | %s | %d | %.1f | %.2f | %.1f | %s / %s |\n", codecs[r.codec].name, scenarios[r.scenario].name,
			r.run+1, float64(r.r.hwm)/benchMiB, r.r.dur.Seconds(), r.rate, r.r.loadBefore, r.r.loadAfter)
	}
	fmt.Fprintln(&out)
	t.Run("ingest", func(t *testing.T) { ingestRun(t, &out) })

	t.Log("\n" + out.String())
	if p := os.Getenv("RWS_BENCH_OUT"); p != "" {
		if err := os.WriteFile(p, []byte(out.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// spread is the median of v with its lowest and highest value.
func spread(v []float64) string {
	if len(v) == 0 {
		return "-"
	}
	v = slices.Clone(v)
	slices.Sort(v)
	return fmt.Sprintf("%.1f (%.1f to %.1f)", v[len(v)/2], v[0], v[len(v)-1])
}

type liveResult struct {
	hwm                   int64
	dur                   time.Duration
	loadBefore, loadAfter string
}

// benchDaemon starts the daemon binary bin and registers a new empty
// workspace, or ws when it is not empty.
func benchDaemon(t *testing.T, bin, ws string) (*proc, env, *client, string, string) {
	t.Helper()
	e := newEnv(t)
	cmd := e.command()
	cmd.Path, cmd.Args[0] = bin, bin
	p := startCmd(t, e, cmd)
	c := dial(t, e)
	if ws == "" {
		ws = workspace(t)
	}
	id := registerID(t, c, ws, false)
	return p, e, c, ws, id
}

// liveRun writes files of sizes MiB in a staging folder next to the
// workspace, moves them all into it at once once the workspace is
// protected, and waits until each has a version. The time runs from the
// first move to the last version.
func liveRun(t *testing.T, bin string, sizes []int) liveResult {
	p, e, c, ws, id := benchDaemon(t, bin, "")
	// The files are larger than the default per-file limit of 32 MiB
	// (T1.2.23).
	mustCall(t, c, proto.MethodSettingsSet, proto.SettingsSetParams{WorkspaceID: id, Key: "maxFileSizeMiB", Value: json.RawMessage("1024")})
	waitProtected(t, c, id)
	stage, err := os.MkdirTemp(filepath.Dir(ws), "rwsstage")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(stage) })
	want := map[string]int64{}
	for i, size := range sizes {
		name := fmt.Sprintf("f%d.bin", i)
		writeRandom(t, filepath.Join(stage, name), int64(size)*benchMiB, uint64(i+1))
		want[name] = int64(size) * benchMiB
	}
	stop := watchdog(t, p)
	defer stop()
	r := liveResult{loadBefore: loadAvg()}
	start := time.Now()
	for name := range want {
		if err := os.Rename(filepath.Join(stage, name), filepath.Join(ws, name)); err != nil {
			t.Fatal(err)
		}
	}
	waitVersions(t, e, id, want)
	r.dur = time.Since(start)
	r.loadAfter = loadAvg()
	r.hwm = procStatus(t, p.cmd.Process.Pid, "VmHWM")
	return r
}

// ingestRun measures the initial ingest of 16 files of 25 MiB, under the
// default per-file limit (P1-FR-72):
// its rate, and the threads that read at nice 10 and the idle IO class.
func ingestRun(t *testing.T, out *strings.Builder) {
	ws := workspace(t)
	want := map[string]int64{}
	for i := range 16 {
		name := fmt.Sprintf("f%d.bin", i)
		writeRandom(t, filepath.Join(ws, name), 25*benchMiB, uint64(100+i))
		want[name] = 25 * benchMiB
	}
	// Older than the young-file age (2 s), so no second read is asked for.
	time.Sleep(3 * time.Second)
	loadBefore := loadAvg()
	start := time.Now()
	p, e, _, _, id := benchDaemon(t, bin, ws)
	pid := p.cmd.Process.Pid
	stop := watchdog(t, p)
	defer stop()
	ps := exec.Command("pidstat", "-t", "-u", "-h", "-p", strconv.Itoa(pid), "1")
	ps.Env = append(os.Environ(), "LC_ALL=C")
	var psOut bytes.Buffer
	ps.Stdout = &psOut
	if err := ps.Start(); err != nil {
		t.Logf("pidstat not run: %v", err)
		ps = nil
	}
	threads := map[int]*threadSample{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		waitVersions(t, e, id, want)
	}()
	for wait := true; wait; {
		sampleThreads(pid, threads)
		select {
		case <-done:
			wait = false
		case <-time.After(100 * time.Millisecond):
		}
	}
	dur := time.Since(start)
	sampleThreads(pid, threads)
	if ps != nil {
		ps.Process.Signal(syscall.SIGINT)
		ps.Wait()
	}
	cpu := pidstatCPU(psOut.String())

	fmt.Fprintf(out, "Initial ingest of 16 x 25 MiB (random content, page cache warm), one run: %.2f s from registration to the last version, %.1f MiB/s (limit %d MiB/s). Load average before / after: %s / %s.\n\n",
		dur.Seconds(), 400/dur.Seconds(), 50, loadBefore, loadAvg())
	fmt.Fprintln(out, "| Threads | Count | Bytes read (rchar), MiB | Mean %CPU per thread (pidstat, while active) |")
	fmt.Fprintln(out, "|---|---|---|---|")
	type group struct {
		n     int
		rchar int64
		cpu   []float64
	}
	groups := map[string]*group{}
	var keys []string
	for tid, s := range threads {
		k := fmt.Sprintf("nice %d, IO class %d", s.nice, s.ioClass)
		g := groups[k]
		if g == nil {
			g = &group{}
			groups[k] = g
			keys = append(keys, k)
		}
		g.n++
		g.rchar += s.rchar
		if c, ok := cpu[tid]; ok {
			g.cpu = append(g.cpu, c)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		g := groups[k]
		var mean float64
		for _, c := range g.cpu {
			mean += c
		}
		if len(g.cpu) > 0 {
			mean /= float64(len(g.cpu))
		}
		fmt.Fprintf(out, "| %s | %d | %.1f | %.1f |\n", k, g.n, float64(g.rchar)/benchMiB, mean)
	}
	fmt.Fprintln(out, "\nIO class 0 is none (the default, best effort from the nice value), 3 is idle.")
	// No faster than the limit, with the 100 ms burst (5 MiB) allowed.
	if least := time.Duration(float64(400-5) / 50 * float64(time.Second)); dur < least {
		t.Errorf("the ingest of 400 MiB took %v, want at least %v at 50 MiB/s", dur, least)
	}
	var low int64
	for _, s := range threads {
		if s.nice == 10 && s.ioClass == 3 {
			low += s.rchar
		}
	}
	if low < 400*benchMiB {
		t.Errorf("threads at nice 10 and idle IO read %d bytes, want the 400 MiB of the ingest", low)
	}
}

type threadSample struct {
	nice, ioClass int
	rchar         int64
}

// sampleThreads takes the nice value, IO class and bytes read of each
// thread of pid.
func sampleThreads(pid int, threads map[int]*threadSample) {
	dir := fmt.Sprintf("/proc/%d/task", pid)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, d := range entries {
		tid, err := strconv.Atoi(d.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile(filepath.Join(dir, d.Name(), "stat"))
		if err != nil {
			continue
		}
		f := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+2:]))
		nice, _ := strconv.Atoi(f[19-3])
		v, _, errno := unix.Syscall(unix.SYS_IOPRIO_GET, 1, uintptr(tid), 0)
		if errno != 0 {
			continue
		}
		var rchar int64
		if text, err := os.ReadFile(filepath.Join(dir, d.Name(), "io")); err == nil {
			for _, l := range strings.Split(string(text), "\n") {
				if v, ok := strings.CutPrefix(l, "rchar: "); ok {
					rchar, _ = strconv.ParseInt(v, 10, 64)
				}
			}
		}
		s := threads[tid]
		if s == nil {
			s = &threadSample{}
			threads[tid] = s
		}
		s.nice, s.ioClass, s.rchar = nice, int(v>>13), max(s.rchar, rchar)
	}
}

// pidstatCPU returns the mean %CPU of each thread in the output of
// pidstat -t -u -h, over the samples where it was above 0.
func pidstatCPU(text string) map[int]float64 {
	sum, n := map[int]float64{}, map[int]int{}
	for _, l := range strings.Split(text, "\n") {
		f := strings.Fields(l)
		if len(f) < 11 || f[2] != "-" {
			continue
		}
		tid, err1 := strconv.Atoi(f[3])
		c, err2 := strconv.ParseFloat(f[8], 64)
		if err1 != nil || err2 != nil || c == 0 {
			continue
		}
		sum[tid] += c
		n[tid]++
	}
	out := map[int]float64{}
	for tid, s := range sum {
		out[tid] = s / float64(n[tid])
	}
	return out
}

// waitProtected waits until the workspace is Protected.
func waitProtected(t *testing.T, c *client, id string) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		r := mustCall(t, c, proto.MethodWorkspaceStatus, proto.WorkspaceStatusParams{WorkspaceID: id})
		var res proto.WorkspaceStatusResult
		if err := json.Unmarshal(r.Result, &res); err != nil {
			t.Fatal(err)
		}
		if res.State == proto.StateProtected {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("not protected after a minute: %+v", res)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitVersions waits until each file of want has a content version of
// its size.
func waitVersions(t *testing.T, e env, id string, want map[string]int64) {
	db, err := sql.Open("sqlite", filepath.Join(e.dataDir(), "workspaces", id, store.MetaFileName))
	if err != nil {
		t.Error(err)
		return
	}
	defer db.Close()
	deadline := time.Now().Add(10 * time.Minute)
	for {
		rows, err := db.Query(`SELECT p.rel_path, v.size FROM versions v JOIN paths p ON p.id = v.path_id WHERE v.kind = 0`)
		if err != nil {
			t.Error(err)
			return
		}
		got := 0
		for rows.Next() {
			var p string
			var size int64
			if err := rows.Scan(&p, &size); err == nil && want[p] == size {
				got++
			}
		}
		rows.Close()
		if got >= len(want) {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("%d of %d files captured after 10 min", got, len(want))
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// writeRandom writes size bytes of incompressible content to path.
func writeRandom(t *testing.T, path string, size int64, seed uint64) {
	t.Helper()
	if avail := memInfo("MemAvailable"); avail < benchMemFloor {
		t.Fatalf("MemAvailable %d MiB, under %d MiB: not starting", avail/benchMiB, benchMemFloor/benchMiB)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := bufio.NewWriterSize(f, 4*benchMiB)
	if _, err := io.CopyN(w, rand.NewChaCha8([32]byte{byte(seed), byte(seed >> 8)}), size); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// watchdog kills the daemon and fails the test when MemAvailable drops
// under benchMemFloor.
func watchdog(t *testing.T, p *proc) (stop func()) {
	ch := make(chan struct{})
	go func() {
		for {
			select {
			case <-ch:
				return
			case <-time.After(200 * time.Millisecond):
			}
			if avail := memInfo("MemAvailable"); avail < benchMemFloor {
				p.cmd.Process.Kill()
				t.Errorf("MemAvailable %d MiB, under %d MiB: daemon stopped", avail/benchMiB, benchMemFloor/benchMiB)
				return
			}
		}
	}()
	return func() { close(ch) }
}

// procStatus returns a field of /proc/pid/status in bytes.
func procStatus(t *testing.T, pid int, key string) int64 {
	t.Helper()
	v, ok := kbField(readText(fmt.Sprintf("/proc/%d/status", pid)), key)
	if !ok {
		t.Fatalf("no %s in /proc/%d/status", key, pid)
	}
	return v
}

func memInfo(key string) int64 {
	v, _ := kbField(readText("/proc/meminfo"), key)
	return v
}

// kbField returns the value of "key: N kB" in text, in bytes.
func kbField(text, key string) (int64, bool) {
	for _, l := range strings.Split(text, "\n") {
		if v, ok := strings.CutPrefix(l, key+":"); ok {
			n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
			return n << 10, err == nil
		}
	}
	return 0, false
}

func loadAvg() string {
	f := strings.Fields(readText("/proc/loadavg"))
	if len(f) < 3 {
		return "?"
	}
	return strings.Join(f[:3], " ")
}

func cpuModel() string {
	for _, l := range strings.Split(readText("/proc/cpuinfo"), "\n") {
		if v, ok := strings.CutPrefix(l, "model name"); ok {
			return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(v), ":"))
		}
	}
	return "?"
}

func readText(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}
