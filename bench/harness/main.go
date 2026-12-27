// Command harness fetches the benchmark corpora of bench/corpora.toml and
// runs benchmarks against the real daemon (T1.8.0, engineering standards
// section 3). Run it from the repository:
//
//	go run ./bench/harness fetch C-SMALL
//	go run ./bench/harness run [-machine REF-WSL] C-SMALL
//
// Corpora and results go under $XDG_CACHE_HOME/rewindspace-bench
// (~/.cache/rewindspace-bench when unset), never into the repository.
// The run command fetches the corpus when needed, builds cmd/rewindspaced
// without -race, measures the initial ingest and the idle barriers while a
// watchdog samples the daemon's RSS, and writes
// <date>-<machine>-<commit>.json. Linux only: it reads /proc.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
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
	fs.Parse(os.Args[2:])
	if fs.NArg() != 1 || *cache == "" {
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
	r, err := runIngest(ctx, c, dir, runOptions{repo: repo, machine: *machineName, barriers: *barriers, timeout: *timeout})
	stop()
	if err != nil {
		log.Fatal(err)
	}
	if *out == "" {
		*out = filepath.Join(*cache, "results")
	}
	path, err := writeResult(*out, r)
	if err != nil {
		log.Fatal(err)
	}
	m := r.Metrics
	fmt.Printf("in scope: %d files, %d bytes (ingest_files %d); %.0f files/s\n", r.Scope.Files, r.Scope.Bytes, m.IngestFiles, float64(r.Scope.Files)/m.IngestTimeS)
	fmt.Printf("ingest_time_s %.2f, ingest_mib_s %.1f, store_ratio %.2f, barrier_latency_ms p50 %.1f p95 %.1f p99 %.1f, peak_rss_mib %.1f (VmHWM %.1f)\n",
		m.IngestTimeS, m.IngestMiBS, m.StoreRatio, m.BarrierLatencyMS.P50, m.BarrierLatencyMS.P95, m.BarrierLatencyMS.P99, m.PeakRSSMiB, m.VmHWMMiB)
	fmt.Println("result:", path)
}
