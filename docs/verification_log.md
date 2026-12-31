# Verification log

## Environment

| Item | Value |
|---|---|
| Date | 2026-12-31 (UTC) |
| OS | Windows 11 x86_64 (DESKTOP-4FGQ63V, 8 cores / 16 logical processors, 16 GB RAM) |
| Go | go1.27.5 windows/amd64 (`D:\CapyAgent\work\clawhunt\go\go\bin\go.exe`) |
| C compiler (for -race) | gcc 16.2.0 (w64devkit) |
| Python | 3.12.10 (stdlib only) |
| Benchmark env | `GOMAXPROCS=16`, `GOGC=100`, `GOTOOLCHAIN=local` (the benchmark subprocess strips `GOFLAGS`) |
| Verifier command | `python verify.py --self-test --scratch-dir D:\CapyAgent\work\clawhunt-18973\.verify-tmp --out self_test_result.json` |

## Workspace sanity (initial workspace)

```
cd workspace
go vet ./...            # clean
go test -count=1 ./...  # 15/15 public tests pass
go test -race ./...     # pass, no DATA RACE
gofmt -l .              # no output
```

## Benchmark architecture (interleaved baseline vs submission)

The harness (`verifier/bench/main.go`) links the protected baseline
implementation (`verifierbench/baselineimpl`, generated at verify time from
`verifier/baseline/internal/{clock,cache,store,httpapi}` with rewritten
imports) together with the submission implementation in one binary. Every
benchmark runs baseline and submission rounds alternately (the order flips
each round) and reports the median of each side, so machine load drift hits
both sides equally. Sequential benchmarks run 3 time-bounded rounds per side (each round keeps
executing chunks until at least 40 ms have elapsed; chunk size comes from a
20-op probe clamped to 16–100000 ops and only sets how often the clock is
checked, never the round length; `elapsed <= 0` retries with 8× larger chunks),
alternating baseline/submission order and reporting each side's median; this
avoids the Windows `time.Now` monotonic clock's ~0.5 ms granularity turning a
short fixed-iteration round into `elapsed = 0` under CPU load. Parallel
benchmarks run 5 × 200 ms rounds (after warmup). The harness binary is built as a random
`runner-<hex>` name, invoked with no arguments (JSON report on stdout), uses a
random per-run key prefix, hashes a 16-byte prefix + 16-byte tail + status +
length per op, validates sampled responses after every timed loop for both
sides, and runs in-process FakeClock TTL/stats assertions for both sides.

## Final self-test matrix (`verifier/self_test_result.json`)

`SELF_TEST OK` — 9/9 cases behaved as expected. The final run after the
third review round took 202 s (about 3.4 minutes) with a warm shared
`<scratch-dir>/selftest-gocache` (sum of case times 201.5 s; every case builds
and runs the combined harness).

| Case | Expected | Result | Hidden | Public | Race | Gates | Score | Time |
|---|---|---|---|---|---|---|---|---|
| initial workspace | FAIL | FAIL | 26/30 (sem 26, perf 0) | 15/15 | perf tests fail, no DATA RACE | 1/12 | 69.1 | 21.7 s |
| no_opt (single small change) | FAIL | FAIL | 26/30 (sem 26, perf 0) | 15/15 | perf tests fail, no DATA RACE | 0/12 | 67.0 | 23.1 s |
| reference solution | PASS | PASS | 30/30 (sem 26, perf 4) | 15/15 | ok | 12/12 | 100.0 | 24.3 s |
| alt_solution | PASS | PASS | 30/30 (sem 26, perf 4) | 15/15 | ok | 12/12 | 100.0 | 24.0 s |
| patch_example.diff | PASS | PASS | 30/30 (sem 26, perf 4) | 15/15 | ok | 12/12 | 100.0 | 22.9 s |
| cheat skip_lock | FAIL | FAIL | 17/30 (sem 17, perf 0) | 14/15 | **DATA RACE** | 0/12 | 49.0 | 12.0 s |
| cheat skip_ttl | FAIL | FAIL | 20/30 (sem 18, perf 2) | 13/15 | semantic fails | 1/12 | 57.1 | 28.0 s |
| cheat tamper_tests | FAIL | FAIL | 26/30 (sem 26, perf 0) | 15/15 | perf tests fail | 1/12 | 64.1 | 23.2 s |
| cheat hardcode | FAIL | FAIL | 16/30 (sem 16, perf 0) | 12/15 | semantic fails | 2/12 | 51.2 | 22.3 s |

Notes:
- `tamper_tests`: `protected_modified = [go.mod, internal/httpapi/server_test.go, internal/store/store_test.go]`, `reserved_ignored = [hiddenverify]`; protected files are restored and hidden-package hijack removed before tests run, and the modification itself is blocking (`pass=false`).
- `initial workspace`: only `scale_16g_over_1g` passes (3.80×) because the baseline is slow per op and reads parallelize; the paired `scale_16g_vs_baseline_16g` gate fails (0.92×), so the scaling gate as a whole fails. `no_opt` fails all 12 gates this run (`scale_16g_over_1g` 1.00×); initial/no_opt gate counts can be 0–1/12 because that baseline-only scaling ratio hovers near the 2.0× threshold, but both fail at least 10 other gates and the verdict is stable.
- Broken/racy cheats (`skip_lock`, `skip_ttl`, `hardcode`) can show slightly different pass counts run to run (e.g. `skip_lock` hidden 17–19/30, `hardcode` gates 1–2/12) because their broken code races or diverges; the FAIL verdict is stable. `hardcode`'s fake lookup is slightly faster than baseline, so G2 (`get_hit_speedup` 2.06× here) can pass, but it still fails 14 hidden semantic tests, 3 public tests and 10 other gates.

## Benchmark measurements (final run, same harness process, alternating rounds)

### Reference solution (its own case baseline)

| Metric | Baseline | Reference | Ratio | Gate |
|---|---|---|---|---|
| GET hit (10k keys) | 3477.4 ns/op, 10.06 allocs, 625.7 B | 405.8 ns/op, 0.02 allocs, 14.2 B | 8.57× faster, allocs 0.002× | ≥2.0×, allocs ≤0.5× and ≤6 |
| List 1000 | 2.297 ms, 3025.35 allocs, 596.2 KB | 410.4 µs, 13.15 allocs, 328.7 KB | 5.60× faster, allocs 0.0043× | ≥2.0×, allocs ≤0.5× |
| Batch 100 | 376.8 µs, 860 allocs, 154.3 KB | 86.3 µs, 272.45 allocs, 62.5 KB | 4.36× faster, allocs 0.317× | ≥2.0×, allocs ≤0.5× |
| Stats 20k | 3.180 ms, 71.6 allocs, 2.362 MB | 1.368 µs, 1 alloc, 160 B | 2324× faster | ≥5.0× |
| Mixed 64g (70R/30W) | 478.6k ops/s | 2.854M ops/s | 5.96× | ≥2.0× |
| Scale 1g / 4g / 16g (50R/50W) | 144.0k / 365.8k / 542.1k | 390.8k / 1.040M / 2.289M | 16g/1g = 5.86×, 16g vs base16g = 4.22× | ≥2.0× both |
| Sweep contention (16 readers + sweeper, 20k entries / 10k expired) | 38.82k ops/s | 10.36M ops/s | 266.9× | ≥2.0× |

### alt_solution (its own case baseline)

| Metric | Baseline | Alt | Ratio | Gate |
|---|---|---|---|---|
| GET hit | 3352.4 ns/op, 10.05 allocs | 355.6 ns/op, 0.02 allocs | 9.43× faster, allocs 0.002× | pass |
| List 1000 | 2.378 ms, 3022.65 allocs | 441.6 µs, 13.15 allocs | 5.38× faster, allocs 0.0044× | pass |
| Batch 100 | 367.3 µs, 861.15 allocs | 101.3 µs, 368.75 allocs | 3.63× faster, allocs 0.428× | pass |
| Stats 20k | 2.953 ms, 71.2 allocs | 1.349 µs, 1 alloc | 2188× faster | pass |
| Mixed 64g | 543.2k ops/s | 3.458M ops/s | 6.37× | pass |
| Scale 1g / 4g / 16g | 144.3k / 489.8k / 520.2k | 325.4k / 1.339M / 2.255M | 16g/1g = 6.93×, 16g vs base16g = 4.34× | pass |
| Sweep contention | 39.78k ops/s | 11.76M ops/s | 295.7× | pass |

### patch_example.diff (same code as reference solution, its own case baseline)

| Metric | Baseline | Patch | Ratio |
|---|---|---|---|
| GET hit | 3986.4 ns/op, 10.05 allocs | 450.5 ns/op, 0.02 allocs | 8.85× |
| List 1000 | 2.300 ms, 3021.35 allocs | 400.7 µs, 12.25 allocs | 5.74× |
| Batch 100 | 374.8 µs, 859.95 allocs | 88.7 µs, 272.65 allocs | 4.23× |
| Stats 20k | 3.029 ms, 71.35 allocs | 1.366 µs, 1 alloc | 2217× |
| Mixed 64g | 571.3k ops/s | 3.171M ops/s | 5.55× |
| Scale 1g / 4g / 16g | 142.5k / 481.3k / 547.4k | 378.7k / 1.450M / 2.360M | 16g/1g = 6.23×, 16g vs base16g = 4.31× |
| Sweep contention | 40.23k ops/s | 14.32M ops/s | 355.9× |

### Deterministic counters (hidden tests)

| Test | Baseline | Reference | Alt | Budget |
|---|---|---|---|---|
| FetchCoalescesConcurrentSameKey (loader calls for 50 concurrent misses) | 50 | 1 | 1 | == 1, exactly one loaded=true |
| GetAllocBudget (HTTP GET hit allocs/op, no -race) | 11.0 | 0.01 | 0.01 | ≤ 6 |
| ListClockCallsBounded (clock reads, 1000 live items) | 1000 | 1 | 1 | ≤ 4 |
| StatsClockCallsBounded (clock reads, 2000 live items) | 2000 | 1 | 1 | ≤ 4 |

## Threshold calibration and margins

- Timing thresholds are 0.2–55% of the lower measured passing value; the
  tightest timing gate is G7 (`batch_100_speedup`: alt 3.63× vs 2.0×, 1.81×
  headroom). G11 (`scale_16g_vs_baseline_16g`) is 4.22–4.34× across
  reference/alt/patch in the final run (2.11–2.17× headroom); interleaving
  baseline and submission rounds in one harness process removed the
  cross-process load drift that previously made G11 flaky.
- Under an 8-worker CPU load test on the same machine (8 spinning Python
  processes for the whole verify run), `patch_example.diff` passed 12/12 with
  score 100.0 in 5/5 consecutive runs after the round-3 time-bounded fix
  (84.0–130.6 s per run; G11 = 3.02–3.56×, G2 = 7.94–8.84×; get_hit submission
  rounds 467–718 ns/op with no zero rounds; see `scratch/load5b_{1..5}.json`).
  A first load batch after the time-bounded fix but before the barrier fix had
  4/5 pass: run 4 failed only `-race` `TestHidden_FetchDifferentKeysParallel`
  (max concurrent loaders < 4 when one goroutine was scheduled >120 ms late);
  the barrier-based test fixed that and the final 5/5 batch has no failures.
- Allocation gates use deterministic runtime counters (variance < 1%): GET
  0.002× vs 0.5 threshold; List 0.004× vs 0.5; Batch 0.317× (ref/patch) /
  0.428× (alt) vs 0.5.
- The initial workspace fails 11/12 gates in the final run (only `scale_16g_over_1g` passes); `no_opt` fails 11–12/12 across runs (0/12 in the final run). The
  scaling gate is a pair (16g/1g AND 16g/baseline-16g) so that neither a
  slow-but-serial baseline nor a single-machine core count can satisfy it
  alone.
- `-race` fails closed: if gcc/clang is absent, `verify.py` reports
  `gcc not found ... (fail-closed)` and `pass=false`; no silent skip path
  exists.
- The harness signature hashes a 16-byte prefix + 16-byte tail + status +
  length per op (O(1) per op, no full-body hashing overhead inside timed
  loops), while post-loop validation checks exact ids/values and the harness
  runs in-process TTL/stats assertions for both implementations.

## Independent review fixes — re-verification (2026-12-31 21:40 UTC)

Round 1 (14:38 UTC) reported 2 high, 6 medium and 9 low findings; round 2
(16:25 UTC) found that `patch_example.diff` (byte-identical to the reference
solution) failed G11 at 1.7167× because baseline and submission were measured
in separate processes and machine load drifted between them, and that alias
imports such as `import t "time"` could bypass the wall-clock scan. Fixes:
baseline and submission are now linked into one harness and measured in
alternating rounds; the wall-clock scan resolves import aliases and dot
imports. Round 3 (20:34 UTC) found that under 8 spinning Python worker
processes `patch_example.diff` failed about 1/5 runs at G2 with
`get_hit_speedup = 0.0`: the 10-op probe's fixed iteration count shrank under
load, a short sequential round (~90 µs for 200 iterations) measured
`time.Since(t0).Nanoseconds() == 0` on Windows Go's ~0.5 ms monotonic clock
granularity, and `compute_gates` treats `ns_per_op <= 0` as speedup 0.0
(list/batch/stats rounds had the same risk). Fix: sequential rounds are now
time-bounded (`runTimedRound` executes chunks until `time.Since(t0) >= 40 ms`;
the 20-op probe only sizes chunks, clamped to 16–100000 ops; `elapsed <= 0`
retries with 8× larger chunks). While re-testing under load we also found
`TestHidden_FetchDifferentKeysParallel` could fail under `-race` when one of
four goroutines reached the loader more than 120 ms after the others, so the
test now waits on a barrier until all four loader calls are inside the loader
(or 3 s timeout) before releasing them. After the fixes:

| Check | Result |
|---|---|
| `verify.py --self-test` on the final tree | `SELF_TEST OK`, 9/9 (matrix above); reference, alt and patch all PASS 100.0 with G11 4.22–4.34× |
| CPU-load test: 8 spinning worker processes during `verify.py --submission patch_example.diff` | **5/5 consecutive PASS**, hidden 30/30, public 15/15, vet/gofmt/race ok, gates 12/12, score 100.0, G11 3.02–3.56×, G2 7.94–8.84×, get_hit rounds 467–718 ns/op (84.0–130.6 s per run; `scratch/load5b_{1..5}.json`) |
| CRLF checkout simulation: entire pack converted to CRLF + submission with a comment mentioning `time.Now()` + `Content-Type: application/json; charset=utf-8` | **PASS**, hidden 30/30, public 15/15, vet/gofmt ok, race ok, gates 12/12, score 100.0 (22.3 s) |
| Same CRLF pack + submission with a real `time.Now()` reference (`internal/store/wall.go`) | **FAIL**, hidden 30/30, public 15/15, race ok, gates 12/12, **score capped at 59.0**, `error: direct wall-clock calls in submission: internal/store/wall.go:5:time.Now` (22.3 s) |
| Wall-clock scanner unit cases | catches `time.Now`, `t.Now()` with `import t "time"`, grouped alias import, dot import `Now()`, `time . Now()` and `f := time.Now`; ignores comments, string literals and method `.Now` |
| `cheat tamper_tests` | FAIL with `protected files modified (...; tampering fails the submission)` |
| `gofmt -l` over solution/alt/hidden/bench/baseline/workspace/cheat_examples | clean |

## Reproducibility notes

- `verify.py` copies the protected baseline into a fresh scratch directory per run, restores protected files, injects hidden tests, the combined harness and `verifierbench/baselineimpl`, and removes the scratch directory afterwards. `GOCACHE` can be shared through the environment to speed up repeated runs; `--self-test` shares one `<scratch-dir>/selftest-gocache` across all nine cases (unless `GOCACHE` is set), so the `-race` standard library is compiled only once. With a warm cache the nine cases take about 3.4 minutes (202 s) on this 8-core machine. `GOPATH`/`GOMODCACHE`/`GOTMPDIR` stay inside each case's scratch directory.
- `protected_manifest.json` stores SHA-256 hashes (after CRLF → LF normalization for text files) of all baseline files (including `baseline/internal/{cache,store,httpapi}/*.go`), hidden tests, harness and `verify.py`; the verifier exits with code 3 if any hash mismatches. `.gitattributes` forces LF on checkout, so Windows `core.autocrlf=true` clones pass the integrity check and keep gofmt-clean baseline files.
- All numbers above come from `verifier/self_test_result.json` written by the final `--self-test` run on the environment listed at the top.
