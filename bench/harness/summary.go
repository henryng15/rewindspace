package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// summarySchema is the version of the summary JSON.
const summarySchema = 1

// Summary is the median and spread of the runs of one call (engineering
// standards section 3.4), written next to the result of each run.
type Summary struct {
	Schema    int        `json:"schema"`
	Benchmark string     `json:"benchmark"`
	Date      time.Time  `json:"date"`
	Git       GitInfo    `json:"git"`
	Machine   Machine    `json:"machine"` // of the first run
	Corpus    CorpusInfo `json:"corpus"`
	// Runs names the result file of each run.
	Runs []string `json:"runs"`
	// Metrics holds every number of the runs' metrics, by its JSON path,
	// such as "barrier_latency_ms.p99".
	Metrics map[string]Stat `json:"metrics"`
}

// Stat is the median and spread of one metric over the runs that have it.
type Stat struct {
	N      int     `json:"n"`
	Median float64 `json:"median"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
}

// summarize sums up runs, whose result files are files.
func summarize(runs []Result, files []string) (Summary, error) {
	if len(runs) == 0 {
		return Summary{}, errors.New("no runs to sum up")
	}
	first := runs[0]
	s := Summary{Schema: summarySchema, Benchmark: first.Benchmark, Date: first.Date, Git: first.Git,
		Machine: first.Machine, Corpus: first.Corpus, Runs: files, Metrics: map[string]Stat{}}
	values := map[string][]float64{}
	for _, r := range runs {
		if r.Corpus.ID != first.Corpus.ID || r.Benchmark != first.Benchmark || r.Git != first.Git {
			return Summary{}, fmt.Errorf("runs of %s %s at %s and of %s %s at %s", first.Benchmark, first.Corpus.ID, first.Git.Commit, r.Benchmark, r.Corpus.ID, r.Git.Commit)
		}
		b, err := json.Marshal(r.Metrics)
		if err != nil {
			return Summary{}, err
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			return Summary{}, err
		}
		numbers("", m, values)
	}
	for k, v := range values {
		s.Metrics[k] = Stat{N: len(v), Median: median(v), Min: slices.Min(v), Max: slices.Max(v)}
	}
	return s, nil
}

// numbers adds every number under m to values, by its path from prefix.
func numbers(prefix string, m map[string]any, values map[string][]float64) {
	for k, v := range m {
		switch v := v.(type) {
		case float64:
			values[prefix+k] = append(values[prefix+k], v)
		case map[string]any:
			numbers(prefix+k+".", v, values)
		}
	}
}

// median of v, the mean of the two middle values when len(v) is even; v
// is not changed.
func median(v []float64) float64 {
	v = slices.Clone(v)
	slices.Sort(v)
	n := len(v)
	if n%2 == 1 {
		return v[n/2]
	}
	return (v[n/2-1] + v[n/2]) / 2
}

// writeSummary writes s as
// dir/<date>-<machine>-<commit>-<corpus>-<benchmark>-summary.json
// and returns the path.
func writeSummary(dir string, s Summary) (string, error) {
	if err := checkNames(s.Machine.Name, s.Git.Commit); err != nil {
		return "", err
	}
	if !idPattern.MatchString(s.Corpus.ID) || !idPattern.MatchString(s.Benchmark) {
		return "", fmt.Errorf("corpus id %q or benchmark %q is not a plain name", s.Corpus.ID, s.Benchmark)
	}
	return writeJSON(dir, resultBase(s.Date, s.Machine.Name, s.Git)+"-"+s.Corpus.ID+"-"+s.Benchmark+"-summary", s)
}
