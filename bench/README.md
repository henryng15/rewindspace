# Benchmarks

`bench/harness` fetches the corpora of `bench/corpora.toml` and runs the real daemon on them (T1.8.0, T1.8.3; method in [engineering standards section 3](../docs/03-engineering-standards.md#3-benchmark-methodology)). Corpora and results go under `$XDG_CACHE_HOME/rewindspace-bench` unless `-out` names another folder. Each run starts a fresh daemon with a temp `HOME` on a temp copy of the corpus; the watchdog stops it when `MemAvailable` drops below 400 MiB.

```sh
go run ./bench/harness fetch <corpus>       # git corpora are fetched, C-BINARY and C-CHURN generated
go run ./bench/harness run [flags] <corpus>
```

Flags of `run`: `-machine` (name in the result, such as `REF-WSL`), `-runs N` (N runs and a summary with the median and spread), `-idle D` (idle window after the ingest), `-barriers N` (barriers on the idle workspace, 20 by default), `-restore` (time the undo of an `rm -rf` of every file), `-out` (results folder), `-timeout` (longest ingest, 30 min by default). A run of C-CHURN runs the churn workload after the barriers.

## P1-NFR commands

Run them one at a time on an idle REF-WSL, nothing else running. Each writes one JSON per run and a `-summary.json` with the median, lowest and highest of every metric. The durations are rough: the build takes about 30 s per command, and the ingest times of T1.8.3 on REF-WSL are in `bench/results/T1.8.3-report.md`.

| P1-NFR | Command | Metrics | Rough duration |
|---|---|---|---|
| 01, 10 | `go run ./bench/harness run -machine REF-WSL -runs 5 -out bench/results C-MEDIUM` | `ingest_time_s`, `store_ratio` | 1 to 2 min a run, 5 to 10 min |
| 02, 05, 06, 07 | `go run ./bench/harness run -machine REF-WSL -runs 5 -idle 10m -barriers 100 -out bench/results C-LARGE` | `ingest_time_s`; `barrier_latency_ms` p95 and p99 (after the idle window); `idle_cpu_pct`; `idle_rss_mib` | 12 to 27 min a run (a copy of 1.6 GB, the ingest, at most 15 min by the target, and 10 min idle), 1 to 2.5 h |
| 03, 04, 08 | `go run ./bench/harness run -machine REF-WSL -runs 5 -out bench/results C-CHURN` | `capture_latency_ms` p99 (and `daemon_lag_ms_p99`); `missed_versions` and `unstored_writes`; `busy_rss_mib` | about 1.5 min a run (50 s of churn), 8 min; each run writes about 2.5 GB in its temp folder and removes it |
| 09 | `go run ./bench/harness run -machine REF-WSL -runs 5 -restore -out bench/results C-MEDIUM` | `restore_time_s` | 1.5 to 3 min a run, 8 to 15 min |
| 11 | `go test -run '^$' -bench 'BenchmarkTimeline(List)?100k$' -count 5 ./internal/store ./internal/daemon` | first page of the Timeline of 100k actions, ms | 2 to 5 min |
| 12 | in `extension/`, 5 times: `xvfb-run -a npm run test:e2e -- activationTime` (needs `npm ci` and `go` on `PATH`; writes no JSON) | `activate_ms` on the `P1-NFR-12` output line: `ext.activate()` with the daemon running, 10 s after VS Code opened; the test fails at 200 ms | under 1 min a run |

C-BINARY (4.3 GiB, generated on its first fetch) is used by no P1-NFR. About a quarter of its files, holding about two thirds of its bytes, are over the default `maxFileSizeMiB` of 32 and out of scope, so a run captures only the others.

What each metric measures, and why, is in the T1.8.3 row of [phase 1](../docs/phases/phase-1-workspace-protection.md). The results kept as evidence and their report go in `bench/results/`.
