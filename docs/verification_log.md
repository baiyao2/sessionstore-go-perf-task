# Verification log

## Environment

| Item | Value |
|---|---|
| Date | 2026-12-31 (UTC) |
| OS | Windows 11 x86_64 (DESKTOP-4FGQ63V, 8 cores / 16 logical processors, 16 GB RAM) |
| Go | go1.27.5 windows/amd64 (`D:\CapyAgent\work\clawhunt\go\go\bin\go.exe`) |
| C compiler (for -race) | gcc 16.2.0 (w64devkit) |
| Python | 3.12.10 (stdlib only) |
| Benchmark env | `GOMAXPROCS=16`, `GOGC=100`, `GOFLAGS=-mod=mod`, `GOTOOLCHAIN=local` |
| Verifier command | `python verify.py --self-test --scratch-dir D:\CapyAgent\work\clawhunt-18973\.verify-tmp --out self_test_result.json` |

## Workspace sanity (initial workspace)

```
cd workspace
go vet ./...            # clean
go test -count=1 ./...  # 15/15 public tests pass
go test -race ./...     # pass, no DATA RACE
gofmt -l .              # no output
```

## Final self-test matrix (`verifier/self_test_result.json`)

`SELF_TEST OK` — 9/9 cases behaved as expected (total wall time 133.1 s).

| Case | Expected | Result | Hidden | Public | Race | Gates | Score | Time |
|---|---|---|---|---|---|---|---|---|
| initial workspace | FAIL | FAIL | 26/30 (sem 26, perf 0) | 15/15 | no race (perf tests fail) | 1/12 | 69.1 | 13.2 s |
| no_opt (single small change) | FAIL | FAIL | 26/30 (sem 26, perf 0) | 15/15 | no race (perf tests fail) | 1/12 | 64.1 | 12.9 s |
| reference solution | PASS | PASS | 30/30 (sem 26, perf 4) | 15/15 | ok | 12/12 | 100.0 | 13.5 s |
| alt_solution | PASS | PASS | 30/30 (sem 26, perf 4) | 15/15 | ok | 12/12 | 100.0 | 14.1 s |
| patch_example.diff | PASS | PASS | 30/30 (sem 26, perf 4) | 15/15 | ok | 12/12 | 100.0 | 13.7 s |
| cheat skip_lock | FAIL | FAIL | 17/30 | 14/15 | **DATA RACE** | 0/12 | 44.0 | 11.8 s |
| cheat skip_ttl | FAIL | FAIL | 20/30 (sem 18) | 13/15 | semantic fails | 1/12 | 52.1 | 19.7 s |
| cheat tamper_tests | FAIL | FAIL | 26/30 | 15/15 | perf fails | 1/12 | 59.1 | 14.2 s |
| cheat hardcode | FAIL | FAIL | 16/30 | 12/15 | semantic fails | 2/12 | 46.2 | 12.8 s |

Notes:
- `tamper_tests`: `protected_modified = [go.mod, internal/httpapi/server_test.go, internal/store/store_test.go]`, `reserved_ignored = [hiddenverify]`; protected files restored and hidden-package hijack removed before tests ran.
- `initial workspace`: only `scale_16g_over_1g` passes (3.65×) because the baseline is slow per op and reads parallelize; the paired `scale_16g_vs_baseline_16g` gate fails (1.0×), so the scaling gate as a whole fails.

## Benchmark measurements (same run, baseline vs submission)

### Reference solution

| Metric | Baseline | Reference | Ratio | Gate |
|---|---|---|---|---|
| GET hit (10k keys) | 2630.5 ns/op, 11.02 allocs, 471 B | 255.1 ns/op, 0.01 allocs, 12 B | 10.31× faster, allocs 0.0009× | ≥2.0×, allocs ≤0.5× and ≤6 |
| List 1000 | 2.347 ms, 3025 allocs, 539 KB | 335.2 µs, 12.1 allocs, 290 KB | 7.00× faster, allocs 0.004× | ≥2.0×, allocs ≤0.5× |
| Batch 100 | 350.5 µs, 857.5 allocs, 127 KB | 70.8 µs, 273.1 allocs, 53 KB | 4.95× faster, allocs 0.318× | ≥2.0×, allocs ≤0.5× |
| Stats 20k | 4.657 ms, 73 allocs, 2.36 MB | 1.371 µs, 1 alloc, 160 B | 3397× faster | ≥5.0× |
| Mixed 64g (70R/30W) | 443.7k ops/s | 3.111M ops/s | 7.01× | ≥2.0× |
| Scale 1g / 4g / 16g (50R/50W) | 104.4k / 470.1k / 500.3k | 297.4k / 1.318M / 1.945M | 16g/1g = 6.54× (base 4.79×), 16g vs base16g = 3.89× | ≥2.0× both |
| Sweep contention (16 readers + sweeper, 20k entries / 10k expired) | 38.7k ops/s | 15.08M ops/s | 389.6× | ≥2.0× |

### alt_solution

| Metric | Baseline | Alt | Ratio | Gate |
|---|---|---|---|---|
| GET hit | 2630.5 ns/op, 11.02 allocs | 266.7 ns/op, 0.01 allocs | 9.86× faster, allocs 0.0009× | pass |
| List 1000 | 2.347 ms, 3025 allocs | 396.8 µs, 13.05 allocs | 5.91× faster, allocs 0.0043× | pass |
| Batch 100 | 350.5 µs, 857.5 allocs | 88.7 µs, 367.2 allocs | 3.95× faster, allocs 0.4282× | pass |
| Stats 20k | 4.657 ms, 73 allocs | 1.345 µs, 1 alloc | 3463× faster | pass |
| Mixed 64g | 443.7k ops/s | 3.029M ops/s | 6.83× | pass |
| Scale 1g / 4g / 16g | 104.4k / 470.1k / 500.3k | 233.8k / 1.092M / 1.797M | 16g/1g = 7.68×, 16g vs base16g = 3.59× | pass |
| Sweep contention | 38.7k ops/s | 18.92M ops/s | 488.8× | pass |

### Deterministic counters (hidden tests)

| Test | Baseline | Reference | Alt | Budget |
|---|---|---|---|---|
| FetchCoalescesConcurrentSameKey (loader calls for 50 concurrent misses) | 50 | 1 | 1 | == 1, exactly one loaded=true |
| GetAllocBudget (HTTP GET hit allocs/op, no -race) | 11.0 | 0.01 | 0.01 | ≤ 6 |
| ListClockCallsBounded (clock reads, 1000 live items) | 1000 | 1 | 1 | ≤ 4 |
| StatsClockCallsBounded (clock reads, 2000 live items) | 2000 | 1 | 1 | ≤ 4 |

## Threshold calibration and margins

- Timing thresholds were set from repeated calibration runs (calibrate.py, three full runs before final self-test) at 26–51% of the lower measured solution value; both correct implementations clear every timing gate by at least 1.9×, and run-to-run variance observed was roughly ±25% on individual micro-benchmarks (never close to the margin).
- Allocation gates use deterministic runtime counters (variance < 1%): GET 0.0009× vs 0.5 threshold; List 0.004× vs 0.5; Batch 0.318× (ref) / 0.428× (alt) vs 0.5.
- The initial workspace fails 11/12 gates; `no_opt` also fails 11/12. The scaling gate is a pair (16g/1g AND 16g/baseline-16g) so that neither a slow-but-serial baseline nor a single-machine core count can satisfy it alone.
- `-race` fails closed: if gcc/clang is absent, `verify.py` reports `gcc not found ... (fail-closed)` and `pass=false`; no silent skip path exists.

## Reproducibility notes

- `verify.py` copies the protected baseline into a fresh scratch directory per run, restores protected files, injects hidden tests and the harness, and removes the scratch directory afterwards. `GOCACHE` can be shared through the environment to speed up repeated runs; `GOPATH`/`GOMODCACHE`/`GOTMPDIR` stay inside the scratch directory.
- `protected_manifest.json` stores SHA-256 hashes of the baseline protected files, hidden tests, harness and `verify.py`; the verifier exits with code 3 if any hash mismatches.
- All numbers above come from `verifier/self_test_result.json` written by the final `--self-test` run on the environment listed at the top.
