// Command harness fetches the benchmark corpora of bench/corpora.toml and
// runs benchmarks against the real daemon (T1.8.0, T1.8.3, engineering
// standards section 3). Run it from the repository:
//
//	go run ./bench/harness fetch C-SMALL
//	go run ./bench/harness run [-machine REF-WSL] [-runs 5] [-idle 10m] [-restore] C-SMALL
//
// Corpora and results go under $XDG_CACHE_HOME/rewindspace-bench
// (~/.cache/rewindspace-bench when unset), never into the repository,
// unless -out names another folder. The fetch of a generator corpus
// (C-BINARY, C-CHURN) generates it there. The run command fetches the
// corpus when needed, builds cmd/rewindspaced without -race, and for each
// run measures the initial ingest, the idle window (-idle), the barriers
// on the idle workspace, the undo of an rm -rf of every file (-restore)
// and, for C-CHURN, the churn workload, while a watchdog samples the
// daemon's RSS. It writes <date>-<machine>-<commit>.json per run and,
// after them, the median and spread of the runs in
// <date>-<machine>-<commit>-<corpus>-<benchmark>-summary.json.
// bench/README.md lists the command of each P1-NFR. Linux only: it reads
// /proc.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("harness: ")
	if len(os.Args) < 2 || (os.Args[1] != "fetch" && os.Args[1] != "run") {
		fmt.Fprintln(os.Stderr, "usage: harness fetch [flags] <corpus id>\n       harness run [flags] <corpus id>")
		os.Exit(2)
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	cacheDefault := ""
	if dir, err := os.UserCacheDir(); err == nil {
		cacheDefault = filepath.Join(dir, "rewindspace-bench")
	}
	cache := fs.String("cache", cacheDefault, "folder for the corpora and results, outside the repository")
	corpora := fs.String("corpora", "", "corpora file (default bench/corpora.toml of the repository)")
	out := fs.String("out", "", "results folder (default <cache>/results)")
	machineName := fs.String("machine", "local", "machine name in the result, such as REF-WSL")
	barriers := fs.Int("barriers", 20, "barriers on the idle workspace after the ingest")
	timeout := fs.Duration("timeout", 30*time.Minute, "longest wait for the ingest")
	runs := fs.Int("runs", 1, "runs, each with a fresh daemon and workspace; engineering standards section 3.4 asks for 5 or more")
	idle := fs.Duration("idle", 0, "idle window after the ingest, before the barriers (P1-NFR-06 and P1-NFR-07: 10m)")
	restore := fs.Bool("restore", false, "after the barriers, time the undo of an rm -rf of every file (P1-NFR-09)")
	fs.Parse(os.Args[2:])
	if fs.NArg() != 1 || *cache == "" || *runs < 1 || *barriers < 0 || *idle < 0 {
		fs.Usage()
		os.Exit(2)
	}

	top, err := git(".", "rev-parse", "--show-toplevel")
	if err != nil {
		log.Fatal(err)
	}
	repo := strings.TrimSpace(top)
	if *corpora == "" {
		*corpora = filepath.Join(repo, "bench", "corpora.toml")
	}
	f, err := os.Open(*corpora)
	if err != nil {
		log.Fatal(err)
	}
	list, err := parseCorpora(f)
	f.Close()
	if err != nil {
		log.Fatal(err)
	}
	c, err := findCorpus(list, fs.Arg(0))
	if err != nil {
		log.Fatal(err)
	}
	dir, err := fetch(c, *cache)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s: %d files, %d bytes in %s\n", c.ID, c.Files, c.Bytes, dir)
	if cmd == "fetch" {
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	binDir, err := os.MkdirTemp("", "rwsb-bin")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(binDir)
	// fail cleans up, which log.Fatal alone would skip, and exits.
	fail := func(format string, a ...any) {
		os.RemoveAll(binDir)
		log.Fatalf(format, a...)
	}
	bin, err := buildDaemon(ctx, repo, binDir)
	if err != nil {
		fail("%v", err)
	}
	opts := runOptions{repo: repo, bin: bin, machine: *machineName, barriers: *barriers, timeout: *timeout, idle: *idle, restore: *restore}
	if c.Generator == "churn" {
		spec := cChurn
		opts.churn = &spec
	}
	if *out == "" {
		*out = filepath.Join(*cache, "results")
	}
	var results []Result
	var paths []string
	for i := range *runs {
		r, err := runIngest(ctx, c, dir, opts)
		if err != nil {
			fail("run %d of %d: %v", i+1, *runs, err)
		}
		path, err := writeResult(*out, r)
		if err != nil {
			fail("%v", err)
		}
		results, paths = append(results, r), append(paths, filepath.Base(path))
		printRun(i+1, r)
		fmt.Println("result:", path)
	}
	if *runs > 1 {
		s, err := summarize(results, paths)
		if err != nil {
			fail("%v", err)
		}
		path, err := writeSummary(*out, s)
		if err != nil {
			fail("%v", err)
		}
		printSummary(s)
		fmt.Println("summary:", path)
	}
}

// printRun prints the metrics of run n.
func printRun(n int, r Result) {
	m := r.Metrics
	fmt.Printf("run %d: in scope: %d files, %d bytes (ingest_files %d); %.0f files/s\n", n, r.Scope.Files, r.Scope.Bytes, m.IngestFiles, float64(r.Scope.Files)/m.IngestTimeS)
	fmt.Printf("ingest_time_s %.2f, ingest_mib_s %.1f, barrier_latency_ms p50 %.1f p95 %.1f p99 %.1f, peak_rss_mib %.1f (VmHWM %.1f)\n",
		m.IngestTimeS, m.IngestMiBS, m.BarrierLatencyMS.P50, m.BarrierLatencyMS.P95, m.BarrierLatencyMS.P99, m.PeakRSSMiB, m.VmHWMMiB)
	if m.StoreRatio > 0 {
		fmt.Printf("store_ratio %.3f\n", m.StoreRatio)
	}
	if m.IdleS > 0 {
		fmt.Printf("idle %.0f s: idle_cpu_pct %.3f, idle_rss_mib %.1f (end %.1f)\n", m.IdleS, *m.IdleCPUPct, m.IdleRSSMiB, m.IdleRSSEndMiB)
	}
	if m.RestoreFiles > 0 {
		fmt.Printf("restore_time_s %.2f for %d files, %d bytes\n", m.RestoreTimeS, m.RestoreFiles, m.RestoreBytes)
	}
	if m.CaptureLatencyMS != nil {
		l := m.CaptureLatencyMS
		fmt.Printf("churn: %d writes at %.1f/s; capture_latency_ms p50 %.0f p95 %.0f p99 %.0f max %.0f (n %d); unstored_writes %d, missed_versions %d, daemon_lag_ms_p99 %d; busy_rss_mib %.1f, busy_cpu_pct %.1f\n",
			m.ChurnWrites, m.ChurnRate, l.P50, l.P95, l.P99, l.Max, l.N, *m.UnstoredWrites, *m.MissedVersions, *m.DaemonLagMSP99, m.BusyRSSMiB, m.BusyCPUPct)
		fmt.Println("P1-NFR-04 (missed_versions and unstored_writes both 0) met:", nfr04Met(m))
	}
}

// printSummary prints the median and spread of each metric of s.
func printSummary(s Summary) {
	fmt.Printf("%s %s, median [min, max] of %d runs:\n", s.Benchmark, s.Corpus.ID, len(s.Runs))
	for _, k := range slices.Sorted(maps.Keys(s.Metrics)) {
		st := s.Metrics[k]
		fmt.Printf("  %s %g [%g, %g] (n %d)\n", k, st.Median, st.Min, st.Max, st.N)
	}
}
