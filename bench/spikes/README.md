# Spikes

Throwaway measurement programs for spikes S1-S4 (T0.9) and S7 (macOS file watching, which runs on GitHub macOS runners through `.github/workflows/spike-macos-watch.yml`). The reports with numbers and decisions are in [`docs/spikes/`](../../docs/spikes/). No tests: the reports are the proof.

This folder is its own Go module, so `modernc.org/sqlite` stays out of the main module until Phase 1 needs it. Run from this folder, always under a memory cap, with data in a temp folder outside the repo:

```sh
cd bench/spikes
./s1/run.sh                                   # WSL2 only: drvfs vs ext4, Windows vs WSL writers
go build -o /tmp/s3 ./s3 && systemd-run --user --scope -p MemoryMax=1G /tmp/s3 -dir /tmp
go build -o /tmp/s4 ./s4 && systemd-run --user --scope -p MemoryMax=1G /tmp/s4 -dir /tmp
```

S3 takes about 100 s and S4 about 80 s. Both delete their data folder on exit and stop if `MemAvailable` drops below 400 MiB.
