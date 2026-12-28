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
	Schema int `json:"schema"`
	// Benchmark is "churn" for C-CHURN, "restore" for a run with
	// -restore, else "ingest".
	Benchmark string     `json:"benchmark"`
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
	// the in-scope bytes (P1-NFR-10). Both are left out of a run that
	// restored or churned, whose store holds more than the ingest.
	StoreBytes int64   `json:"store_bytes,omitempty"`
	StoreRatio float64 `json:"store_ratio,omitempty"`
	// IdleS is the idle window after the ingest (the -idle flag), before
	// the barriers. IdleCPUPct is the daemon's CPU time in it, in percent
	// of one CPU (P1-NFR-06); IdleRSSMiB the highest VmRSS sampled in it
	// (P1-NFR-07) and IdleRSSEndMiB the last.
	IdleS         float64  `json:"idle_s,omitempty"`
	IdleCPUPct    *float64 `json:"idle_cpu_pct,omitempty"`
	IdleRSSMiB    float64  `json:"idle_rss_mib,omitempty"`
	IdleRSSEndMiB float64  `json:"idle_rss_end_mib,omitempty"`
	// BarrierLatencyMS is the time of each checkpoint.barrier call on the
	// idle workspace after the ingest (P1-NFR-05).
	BarrierLatencyMS Percentiles `json:"barrier_latency_ms"`
	// The churn workload of C-CHURN, after the barriers. ChurnWrites
	// counts its writes and ChurnRate is the rate they were made at,
	// writes/s. CaptureLatencyMS runs from a write done to the capture
	// time of the first content version of its path at least as new as
	// the write, over every write (P1-NFR-03): for a write written over
	// before it was read, the version of a later write. UnstoredWrites
	// counts the writes with no version of their own. MissedVersions
	// counts the missed markers of the churn files and their temp files
	// (P1-NFR-04). DaemonLagMSP99 is the lag_ms_p99 of workspace.status
	// after the closing barrier, the daemon's own p99 from the last event
	// of a read to its durable commit over the last minute. BusyRSSMiB
	// is the highest VmRSS sampled from the start of the workload to the
	// end of that barrier (P1-NFR-08), BusyCPUPct the CPU time then.
	ChurnWrites      int          `json:"churn_writes,omitempty"`
	ChurnRate        float64      `json:"churn_rate,omitempty"`
	CaptureLatencyMS *Percentiles `json:"capture_latency_ms,omitempty"`
	UnstoredWrites   *int         `json:"unstored_writes,omitempty"`
	MissedVersions   *int         `json:"missed_versions,omitempty"`
	DaemonLagMSP99   *int64       `json:"daemon_lag_ms_p99,omitempty"`
	BusyRSSMiB       float64      `json:"busy_rss_mib,omitempty"`
	BusyCPUPct       float64      `json:"busy_cpu_pct,omitempty"`
	// RestoreTimeS runs from the restore.plan of the undo of an rm -rf of
	// every file of the workspace to the end of its restore (the -restore
	// flag, P1-NFR-09); RestoreFiles and RestoreBytes are the plan's
	// counts.
	RestoreTimeS float64 `json:"restore_time_s,omitempty"`
	RestoreFiles int64   `json:"restore_files,omitempty"`
	RestoreBytes int64   `json:"restore_bytes,omitempty"`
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
	if r.Schema != resultSchema {
		return "", fmt.Errorf("result schema %d, want %d", r.Schema, resultSchema)
	}
	if err := checkNames(r.Machine.Name, r.Git.Commit); err != nil {
		return "", err
	}
	return writeJSON(dir, resultBase(r.Date, r.Machine.Name, r.Git), r)
}

// checkNames refuses a machine name or commit that would not make a
// plain file name.
func checkNames(machine, commit string) error {
	switch {
	case !machinePattern.MatchString(machine):
		return fmt.Errorf("machine name %q: use letters, digits, '.', '_' and '-'", machine)
	case !shaPattern.MatchString(commit):
		return fmt.Errorf("git commit %q is not a hex sha", commit)
	}
	return nil
}

// resultBase is <date>-<machine>-<commit>, the commit cut to 12 digits
// and followed by -dirty for a dirty tree.
func resultBase(date time.Time, machine string, g GitInfo) string {
	base := fmt.Sprintf("%s-%s-%s", date.UTC().Format(time.DateOnly), machine, g.Commit[:12])
	if g.Dirty {
		base += "-dirty"
	}
	return base
}

// writeJSON writes v as dir/<base>.json, with -2, -3 and so on before
// .json when that name is taken, and returns the path.
func writeJSON(dir, base string, v any) (string, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", err
	}
	b = append(b, '\n')
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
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
	return "", fmt.Errorf("99 files named %s already in %s", base, dir)
}

// nfr04Met reports whether a churn run meets P1-NFR-04: no missed marker
// and no write without a version of its own.
func nfr04Met(m Metrics) bool {
	return *m.MissedVersions == 0 && *m.UnstoredWrites == 0
}
