package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"
)

// resultSchema is the version of the result JSON. Change it with any
// change of a field's name or meaning.
const resultSchema = 1

// Result is one benchmark run, written as JSON (engineering standards
// section 3.4).
type Result struct {
	Schema    int        `json:"schema"`
	Benchmark string     `json:"benchmark"` // "ingest"
	Date      time.Time  `json:"date"`
	Git       GitInfo    `json:"git"`
	Machine   Machine    `json:"machine"`
	Corpus    CorpusInfo `json:"corpus"`
	Scope     ScopeInfo  `json:"scope"`
	Metrics   Metrics    `json:"metrics"`
}

// GitInfo is the commit the daemon was built from.
type GitInfo struct {
	Commit string `json:"commit"`
	// Dirty says a tracked file differed from the commit, or an untracked
	// .go file was there.
	Dirty bool `json:"dirty"`
}

// Machine describes where the run took place.
type Machine struct {
	Name        string `json:"name"` // the -machine flag, such as REF-WSL
	CPU         string `json:"cpu"`
	CPUs        int    `json:"cpus"`
	MemTotalMiB int64  `json:"mem_total_mib"`
	Kernel      string `json:"kernel"`
	Go          string `json:"go"`
	GOMAXPROCS  int    `json:"gomaxprocs"`
	LoadBefore  string `json:"load_avg_before"`
	LoadAfter   string `json:"load_avg_after"`
}

// CorpusInfo is the corpus as measured at the run.
type CorpusInfo struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Files  int64  `json:"files"`
	Bytes  int64  `json:"bytes"`
}

// ScopeInfo is what the daemon's default scope keeps of the workspace,
// secret files excluded, as workspace.probe counts it before the
// register: the in-scope files and bytes of engineering standards
// section 3.3.
type ScopeInfo struct {
	Files int64 `json:"files"`
	Bytes int64 `json:"bytes"`
}

// Metrics are named as in engineering standards section 3.3.
type Metrics struct {
	// IngestTimeS runs from the register call until the status is
	// Protected (P1-NFR-01, P1-NFR-02).
	IngestTimeS float64 `json:"ingest_time_s"`
	// IngestMiBS is the in-scope bytes (Result.Scope) over IngestTimeS.
	IngestMiBS float64 `json:"ingest_mib_s"`
	// IngestFiles is the last files_total of workspace.status during the
	// ingest: the in-scope files and links the ingest found, 0 when the
	// ingest ended before the first status call.
	IngestFiles int64 `json:"ingest_files"`
	// StoreBytes is the size of the files of the daemon's data folder
	// once it has stopped after the barriers; StoreRatio is StoreBytes over
	// the in-scope bytes (P1-NFR-10).
	StoreBytes int64   `json:"store_bytes"`
	StoreRatio float64 `json:"store_ratio"`
	// BarrierLatencyMS is the time of each checkpoint.barrier call on the
	// idle workspace after the ingest (P1-NFR-05).
	BarrierLatencyMS Percentiles `json:"barrier_latency_ms"`
	// PeakRSSMiB is the highest VmRSS the watchdog sampled and VmHWMMiB
	// the highest VmHWM, the kernel's peak since the start, which it
	// updates lazily.
	PeakRSSMiB float64 `json:"peak_rss_mib"`
	VmHWMMiB   float64 `json:"vm_hwm_mib"`
	RSSSamples int     `json:"rss_samples"`
}

// Percentiles of a set of samples, by the nearest rank.
type Percentiles struct {
	N   int     `json:"n"`
	P50 float64 `json:"p50"`
	P95 float64 `json:"p95"`
	P99 float64 `json:"p99"`
	Max float64 `json:"max"`
}

// setRates sets IngestMiBS and StoreRatio from IngestTimeS, StoreBytes
// and the in-scope bytes.
func (m *Metrics) setRates(scopeBytes int64) {
	m.IngestMiBS = float64(scopeBytes) / mib / m.IngestTimeS
	m.StoreRatio = float64(m.StoreBytes) / float64(scopeBytes)
}

// percentiles of v; v is not changed.
func percentiles(v []float64) Percentiles {
	if len(v) == 0 {
		return Percentiles{}
	}
	v = slices.Clone(v)
	slices.Sort(v)
	rank := func(p float64) float64 { return v[int(math.Ceil(p*float64(len(v))))-1] }
	return Percentiles{N: len(v), P50: rank(0.50), P95: rank(0.95), P99: rank(0.99), Max: v[len(v)-1]}
}

var (
	machinePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	shaPattern     = regexp.MustCompile(`^[0-9a-f]{12,}$`)
)

// writeResult writes r as dir/<date>-<machine>-<commit>.json, with -2,
// -3 and so on before .json when that name is taken, and returns the path.
func writeResult(dir string, r Result) (string, error) {
	switch {
	case r.Schema != resultSchema:
		return "", fmt.Errorf("result schema %d, want %d", r.Schema, resultSchema)
	case !machinePattern.MatchString(r.Machine.Name):
		return "", fmt.Errorf("machine name %q: use letters, digits, '.', '_' and '-'", r.Machine.Name)
	case !shaPattern.MatchString(r.Git.Commit):
		return "", fmt.Errorf("git commit %q is not a hex sha", r.Git.Commit)
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return "", err
	}
	b = append(b, '\n')
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	base := fmt.Sprintf("%s-%s-%s", r.Date.UTC().Format(time.DateOnly), r.Machine.Name, r.Git.Commit[:12])
	if r.Git.Dirty {
		base += "-dirty"
	}
	for i := 1; i < 100; i++ {
		name := base + ".json"
		if i > 1 {
			name = fmt.Sprintf("%s-%d.json", base, i)
		}
		path := filepath.Join(dir, name)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if _, err := f.Write(b); err != nil {
			f.Close()
			os.Remove(path)
			return "", err
		}
		if err := f.Close(); err != nil {
			os.Remove(path)
			return "", err
		}
		return path, nil
	}
	return "", fmt.Errorf("99 results named %s already in %s", base, dir)
}
