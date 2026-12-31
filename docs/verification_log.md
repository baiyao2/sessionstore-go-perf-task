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
both sides equally. Sequential benchmarks run 3 rounds; parallel benchmarks
run 5 × 200 ms rounds (after warmup). The harness binary is built as a random
`runner-<hex>` name, invoked with no arguments (JSON report on stdout), uses a
random per-run key prefix, hashes a 16-byte prefix + 16-byte tail + status +
length per op, validates sampled responses after every timed loop for both
sides, and runs in-process FakeClock TTL/stats assertions for both sides.

## Final self-test matrix (`verifier/self_test_result.json`)

`SELF_TEST OK` — 9/9 cases behaved as expected. The final run after the
second review round took about 4.5 minutes with a warm shared
`<scratch-dir>/selftest-gocache` (sum of case times 266.1 s; every case builds
and runs the combined harness).

| Case | Expected | Result | Hidden | Public | Race | Gates | Score | Time |
|---|---|---|---|---|---|---|---|---|
| initial workspace | FAIL | FAIL | 26/30 (sem 26, perf 0) | 15/15 | perf tests fail, no DATA RACE | 1/12 | 69.1 | 29.6 s |
| no_opt (single small change) | FAIL | FAIL | 26/30 (sem 26, perf 0) | 15/15 | perf tests fail, no DATA RACE | 1/12 | 69.1 | 27.5 s |
| reference solution | PASS | PASS | 30/30 (sem 26, perf 4) | 15/15 | ok | 12/12 | 100.0 | 26.4 s |
| alt_solution | PASS | PASS | 30/30 (sem 26, perf 4) | 15/15 | ok | 12/12 | 100.0 | 28.7 s |
| patch_example.diff | PASS | PASS | 30/30 (sem 26, perf 4) | 15/15 | ok | 12/12 | 100.0 | 26.7 s |
| cheat skip_lock | FAIL | FAIL | 17/30 (sem 17, perf 0) | 14/15 | **DATA RACE** | 0/12 | 49.0 | 14.3 s |
| cheat skip_ttl | FAIL | FAIL | 20/30 (sem 18, perf 2) | 13/15 | semantic fails | 1/12 | 57.1 | 36.1 s |
| cheat tamper_tests | FAIL | FAIL | 26/30 (sem 26, perf 0) | 15/15 | perf tests fail | 1/12 | 64.1 | 51.5 s |
| cheat hardcode | FAIL | FAIL | 16/30 (sem 16, perf 0) | 12/15 | semantic fails | 1/12 | 49.1 | 25.3 s |

Notes:
- `tamper_tests`: `protected_modified = [go.mod, internal/httpapi/server_test.go, internal/store/store_test.go]`, `reserved_ignored = [hiddenverify]`; protected files are restored and hidden-package hijack removed before tests run, and the modification itself is blocking (`pass=false`).
- `initial workspace`: only `scale_16g_over_1g` passes (2.95×) because the baseline is slow per op and reads parallelize; the paired `scale_16g_vs_baseline_16g` gate fails (0.85×), so the scaling gate as a whole fails.
- Broken/racy cheats (`skip_lock`, `skip_ttl`, `hardcode`) can show slightly different pass counts run to run (e.g. `skip_lock` hidden 17–19/30) because their broken code races or diverges; the FAIL verdict is stable.

## Benchmark measurements (final run, same harness process, alternating rounds)

### Reference solution (its own case baseline)

| Metric | Baseline | Reference | Ratio | Gate |
|---|---|---|---|---|
| GET hit (10k keys) | 3293.8 ns/op, 10.02 allocs, 599 B | 382.2 ns/op, 0.02 allocs, 14 B | 8.62× faster, allocs 0.002× | ≥2.0×, allocs ≤0.5× and ≤6 |
| List 1000 | 2.408 ms, 3028 allocs, 623 KB | 435.1 µs, 13.2 allocs, 329 KB | 5.53× faster, allocs 0.0043× | ≥2.0×, allocs ≤0.5× |
| Batch 100 | 374.2 µs, 860 allocs, 154 KB | 87.5 µs, 273 allocs, 61 KB | 4.28× faster, allocs 0.317× | ≥2.0×, allocs ≤0.5× |
| Stats 20k | 2.865 ms, 71 allocs, 2.36 MB | 1.366 µs, 1 alloc, 160 B | 2097× faster | ≥5.0× |
| Mixed 64g (70R/30W) | 464.7k ops/s | 2.910M ops/s | 6.26× | ≥2.0× |
| Scale 1g / 4g / 16g (50R/50W) | 147.1k / 504.8k / 414.9k | 379.4k / 1.448M / 1.917M | 16g/1g = 5.05×, 16g vs base16g = 4.62× | ≥2.0× both |
| Sweep contention (16 readers + sweeper, 20k entries / 10k expired) | 39.8k ops/s | 14.76M ops/s | 371.0× | ≥2.0× |

### alt_solution (its own case baseline)

| Metric | Baseline | Alt | Ratio | Gate |
|---|---|---|---|---|
| GET hit | 3367.0 ns/op, 10.06 allocs | 460.0 ns/op, 0.02 allocs | 7.32× faster, allocs 0.002× | pass |
| List 1000 | 2.514 ms, 3022 allocs | 493.8 µs, 13.2 allocs | 5.09× faster, allocs 0.0044× | pass |
| Batch 100 | 382.6 µs, 859 allocs | 118.8 µs, 369 allocs | 3.22× faster, allocs 0.429× | pass |
| Stats 20k | 3.484 ms, 71 allocs | 1.334 µs, 1 alloc | 2612× faster | pass |
| Mixed 64g | 519.5k ops/s | 3.365M ops/s | 6.48× | pass |
| Scale 1g / 4g / 16g | 110.3k / 381.8k / 484.2k | 274.0k / 1.152M / 2.089M | 16g/1g = 7.62×, 16g vs base16g = 4.31× | pass |
| Sweep contention | 34.0k ops/s | 15.72M ops/s | 462.1× | pass |

### patch_example.diff (same code as reference solution, its own case baseline)

| Metric | Baseline | Patch | Ratio |
|---|---|---|---|
| GET hit | 3462.8 ns/op, 10.07 allocs | 420.3 ns/op, 0.02 allocs | 8.24× |
| List 1000 | 2.338 ms, 3022 allocs | 417.7 µs, 12.2 allocs | 5.60× |
| Batch 100 | 373.6 µs, 860 allocs | 86.9 µs, 273 allocs | 4.30× |
| Stats 20k | 3.017 ms, 72 allocs | 1.376 µs, 1 alloc | 2192× |
| Mixed 64g | 512.4k ops/s | 2.619M ops/s | 5.11× |
| Scale 1g / 4g / 16g | 143.7k / 470.0k / 522.0k | 387.1k / 1.396M / 2.244M | 16g/1g = 5.80×, 16g vs base16g = 4.30× |
| Sweep contention | 36.2k ops/s | 13.91M ops/s | 383.9× |

### Deterministic counters (hidden tests)

| Test | Baseline | Reference | Alt | Budget |
|---|---|---|---|---|
| FetchCoalescesConcurrentSameKey (loader calls for 50 concurrent misses) | 50 | 1 | 1 | == 1, exactly one loaded=true |
| GetAllocBudget (HTTP GET hit allocs/op, no -race) | 11.0 | 0.01 | 0.01 | ≤ 6 |
| ListClockCallsBounded (clock reads, 1000 live items) | 1000 | 1 | 1 | ≤ 4 |
| StatsClockCallsBounded (clock reads, 2000 live items) | 2000 | 1 | 1 | ≤ 4 |

## Threshold calibration and margins

- Timing thresholds are 0.2–62% of the lower measured passing value; the
  tightest timing gate is G7 (`batch_100_speedup`: alt 3.22× vs 2.0×, 1.61×
  headroom). G11 (`scale_16g_vs_baseline_16g`) is 4.30–4.62× across
  reference/alt/patch in the final run (2.15–2.31× headroom); interleaving
  baseline and submission rounds in one harness process removed the
  cross-process load drift that previously made G11 flaky.
- Under an 8-worker CPU load test on the same machine (8 spinning Python
  processes for the whole verify run), `patch_example.diff` still passed 12/12
  with score 100.0 and G11 = 4.38× (submission 16g rounds 1.81–2.24M ops/s vs
  baseline 0.45–0.53M ops/s); see `scratch/load_patch.json`.
- Allocation gates use deterministic runtime counters (variance < 1%): GET
  0.002× vs 0.5 threshold; List 0.004× vs 0.5; Batch 0.317× (ref/patch) /
  0.429× (alt) vs 0.5.
- The initial workspace fails 11/12 gates; `no_opt` also fails 11/12. The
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

## Independent review fixes — re-verification (2026-12-31 19:10 UTC)

Round 1 (14:38 UTC) reported 2 high, 6 medium and 9 low findings; round 2
(16:25 UTC) found that `patch_example.diff` (byte-identical to the reference
solution) failed G11 at 1.7167× because baseline and submission were measured
in separate processes and machine load drifted between them, and that alias
imports such as `import t "time"` could bypass the wall-clock scan. Fixes:
baseline and submission are now linked into one harness and measured in
alternating rounds; the wall-clock scan resolves import aliases and dot
imports. After the fixes:

| Check | Result |
|---|---|
| `verify.py --self-test` on the final tree | `SELF_TEST OK`, 9/9 (matrix above); reference, alt and patch all PASS 100.0 with G11 4.30–4.62× |
| CPU-load test: 8 spinning worker processes during `verify.py --submission patch_example.diff` | **PASS**, hidden 30/30, public 15/15, vet/gofmt/race ok, gates 12/12, score 100.0, G11 = 4.38× (75.0 s) |
| CRLF checkout simulation: entire pack converted to CRLF + submission with a comment mentioning `time.Now()` + `Content-Type: application/json; charset=utf-8` | **PASS**, hidden 30/30, public 15/15, vet/gofmt ok, race ok, gates 12/12, score 100.0 (26.2 s) |
| Same CRLF pack + submission with a real `time.Now()` reference (`internal/store/wall.go`) | **FAIL**, hidden 30/30, public 15/15, race ok, gates 12/12, **score capped at 59.0**, `error: direct wall-clock calls in submission: internal/store/wall.go:5:time.Now` (27.1 s) |
| Wall-clock scanner unit cases | catches `time.Now`, `t.Now()` with `import t "time"`, grouped alias import, dot import `Now()`, `time . Now()` and `f := time.Now`; ignores comments, string literals and method `.Now` |
| `cheat tamper_tests` | FAIL with `protected files modified (...; tampering fails the submission)` |
| `gofmt -l` over solution/alt/hidden/bench/baseline/workspace/cheat_examples | clean |

## Reproducibility notes

- `verify.py` copies the protected baseline into a fresh scratch directory per run, restores protected files, injects hidden tests, the combined harness and `verifierbench/baselineimpl`, and removes the scratch directory afterwards. `GOCACHE` can be shared through the environment to speed up repeated runs; `--self-test` shares one `<scratch-dir>/selftest-gocache` across all nine cases (unless `GOCACHE` is set), so the `-race` standard library is compiled only once. With a warm cache the nine cases take about 4.5 minutes on this 8-core machine. `GOPATH`/`GOMODCACHE`/`GOTMPDIR` stay inside each case's scratch directory.
- `protected_manifest.json` stores SHA-256 hashes (after CRLF → LF normalization for text files) of all baseline files (including `baseline/internal/{cache,store,httpapi}/*.go`), hidden tests, harness and `verify.py`; the verifier exits with code 3 if any hash mismatches. `.gitattributes` forces LF on checkout, so Windows `core.autocrlf=true` clones pass the integrity check and keep gofmt-clean baseline files.
- All numbers above come from `verifier/self_test_result.json` written by the final `--self-test` run on the environment listed at the top.
