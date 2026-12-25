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

## Reading

- **No growth with file size:** with a warm codec at the default GC, the growth levels off from about 100 MiB on, near 52 to 56 MiB for put and 42 to 45 MiB for get.
- **What the default-GC figure counts:** mostly the pacer's headroom. The collector lets garbage grow to about the size of the live heap, and the codec is most of that heap. That is why it is above 32 MiB, cold or warm, with either codec setting.
- **The 8 MiB trend threshold from 32 MiB to 400 MiB is tight for GetWriter:** 6.5 to 7.7 MiB in five runs. The 32 MiB file is still below the plateau. From 100 MiB to 400 MiB the largest difference was 4.5 MiB.
