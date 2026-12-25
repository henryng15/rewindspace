# Stream memory: PutReader and GetWriter (T1.2.7)

Measured on 2026-12-25 for PR #72, after the owner asked for the default-GC results, cold and warm, several file sizes, and heap kept apart from RSS.

## Conditions

- **Machine:** REF-WSL, 16 CPUs, kernel 6.18.58.1-microsoft-standard-WSL2, Go 1.26, default `GOMAXPROCS`.
- **Run:** one process per case, with a temporary test that is not committed. It stores one file through `PutReader`, restores it through `GetWriter`, and checks that the bytes match.
- **Heap:** the peak of `/memory/classes/heap/objects:bytes`, sampled every 1 ms and on every Read or Write. The figure is that peak minus the live heap after two GCs just before the call.
- **RSS:** `VmHWM` of the whole test process, reset through `/proc/self/clear_refs` before each call. It includes the Go runtime, the test binary and SQLite. It is not the daemon's RSS, and nothing here says that the daemon meets its RSS ceiling: that is T1.5.4.
- **Content:** `rand` is incompressible; `text` is code-like text that zstd compresses.
- **Codec:** cold means the zstd encoder and decoder are first made inside the measured calls. Warm means they were made before. The default codec has one encoder per CPU and is 36.7 MiB of live heap on 16 CPUs.

## Results, default codec

Heap growth, PutReader / GetWriter, in MiB. "d" is the default GC (`GOGC=100`). These are the figures before the `Get` preallocation fix of the PR #72 review, which does not touch these paths.

| Size | rand, cold, d | rand, warm, d | rand, warm, GC 10 | Peak process RSS, warm, d |
|---|---|---|---|---|
| 8 MiB | 73.6 / 16.1 | 36.9 / 16.1 | 10.7 / 6.9 | 66.6 / 64.9 |
| 32 MiB | 86.8 / 36.8 | 51.5 / 36.7 | 11.8 / 8.0 | 79.6 / 71.2 |
| 100 MiB | 86.8 / 42.8 | 52.9 / 42.8 | 14.1 / 7.8 | 81.8 / 75.4 |
| 400 MiB | 89.2 / 43.9 | 53.6 / 42.9 | 14.3 / 8.6 | 85.1 / 77.4 |

- **text, 100 MiB:** cold, d is 88.6 / 41.6. Warm, d is 52.0 / 41.4. Warm, GC 10 is 21.2 / 6.2.
- **Process RSS:** about 16 MiB at the start. The warm peak at GC 10 is 37 to 50 MiB.

## Results, codec concurrency 1 (measured only, not used)

`WithEncoderConcurrency(1)` and `WithDecoderConcurrency(1)` make the codec 17.8 MiB.

| Size | rand, cold, d | rand, warm, d | Peak RSS, warm, d |
|---|---|---|---|
| 8 MiB | 46.0 / 16.1 | 29.7 / 16.1 | 51.2 / 49.9 |
| 100 MiB | 50.3 / 24.3 | 31.3 / 24.1 | 54.3 / 48.5 |
| 400 MiB | 62.2 / 34.4 | 35.6 / 27.4 | 60.0 / 56.1 |

- **text, 100 MiB,** warm, d: 50.3 / 23.6.

## Trend with file size, after the Get fix

Warm, default GC, incompressible content. Each pair is one process per size, repeated.

| Runs | PutReader growth, 400 MiB minus 32 MiB | GetWriter growth, 400 MiB minus 32 MiB |
|---|---|---|
| 5 runs, rand | 0.5, 5.9, 4.5, 3.2, 3.3 | 7.7, 7.6, 7.1, 6.5, 7.0 |
| 1 run, text | 6.1 | 5.1 |

| Runs | PutReader growth, 400 MiB minus 100 MiB | GetWriter growth, 400 MiB minus 100 MiB |
|---|---|---|
| 6 runs, rand | 2.0, 0.1, 4.5, 2.6, 3.2, 1.4 | 1.3, 1.1, 2.1, 0.4, 2.8, 1.9 |

## The check chosen for T1.2.7

The owner approved checking the trend with the file size (option A) and then left the sizes and the threshold to these measurements, on the condition that no growth with the file size is hidden.

**First version, 32 MiB against 400 MiB, limit 8 MiB.** It was not stable. In the trend runs above, the `GetWriter` rise was 6.5 to 7.7 MiB. In the test itself, one of three runs failed with 8.9 MiB. A 32 MiB run is too short for the default GC to reach the level it settles at, so the baseline moves.

**Chosen check, 100 MiB against 400 MiB, limit 16 MiB.**
- **Repeats:** each size runs twice in the same process, and the lower figure counts.
- **Why the minimum:** the noise is garbage the collector has not reclaimed yet, and that only ever adds. Growth with the file size shows in every run. So the minimum removes noise and hides no growth.
- **Why 16 MiB:** memory that grew with the file would rise by about 300 MiB over this span. 16 MiB catches any retention of 5.3% of the file or more.

Ten runs of the test, warm codec, default GC. Each figure is the lower of two, PutReader / GetWriter, in MiB.

| Run | 100 MiB | 400 MiB | Rise |
|---|---|---|---|
| 1 | 53.0 / 42.5 | 53.4 / 43.7 | 0.4 / 1.2 |
| 2 | 52.6 / 40.0 | 53.2 / 45.2 | 0.7 / 5.3 |
| 3 | 52.0 / 42.1 | 53.5 / 44.4 | 1.4 / 2.3 |
| 4 | 51.0 / 42.5 | 52.9 / 43.7 | 1.9 / 1.3 |
| 5 | 50.0 / 40.8 | 53.2 / 43.3 | 3.2 / 2.5 |
| 6 | 52.7 / 37.7 | 53.5 / 43.0 | 0.8 / 5.3 |
| 7 | 51.0 / 41.0 | 52.7 / 43.7 | 1.7 / 2.8 |
| 8 | 53.8 / 40.2 | 53.5 / 44.5 | -0.3 / 4.4 |
| 9 | 51.1 / 40.9 | 52.6 / 44.0 | 1.5 / 3.0 |
| 10 | 55.1 / 38.6 | 52.7 / 44.9 | -2.4 / 6.3 |
| race 1 | 48.5 / 40.9 | 50.9 / 42.7 | 2.4 / 1.7 |
| race 2 | 48.5 / 40.9 | 51.1 / 43.7 | 2.6 / 2.8 |

- **Largest rise:** 6.3 MiB, so the 16 MiB limit is 2.5 times it. 8 MiB would have left only 1.7 MiB of margin.
- **The test can fail:** with `PutReader` changed on purpose to keep a tenth of every chunk, it fails. PutReader rose by 77.0 MiB and GetWriter by 46.9 MiB.
- **Run time:** under `-race` the test takes about 41 s on REF-WSL.

## Reading

- **No growth with file size:** with a warm codec at the default GC, the growth levels off from about 100 MiB on, near 52 to 56 MiB for put and 42 to 45 MiB for get.
- **What the default-GC figure counts:** mostly the pacer's headroom. The collector lets garbage grow to about the size of the live heap, and the codec is most of that heap. That is why it is above 32 MiB, cold or warm, with either codec setting.
- **The rise from 100 MiB to 400 MiB is noise:** 6.3 MiB at most, against about 300 MiB for memory that grew with the file. The section above gives the numbers.
