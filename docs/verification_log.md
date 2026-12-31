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

## Final self-test matrix (`verifier/self_test_result.json`)

`SELF_TEST OK` — 9/9 cases behaved as expected. The final run after the
independent-review fixes took 192.8 s wall time with a warm shared
`<scratch-dir>/selftest-gocache`; a cold-cache run measured 216.6 s before the
5-round increase (the one-time `-race` standard-library compile dominates the
first run only).

| Case | Expected | Result | Hidden | Public | Race | Gates | Score | Time |
|---|---|---|---|---|---|---|---|---|
| initial workspace | FAIL | FAIL | 26/30 (sem 26, perf 0) | 15/15 | perf tests fail, no DATA RACE | 1/12 | 69.1 | 18.6 s |
| no_opt (single small change) | FAIL | FAIL | 26/30 (sem 26, perf 0) | 15/15 | perf tests fail, no DATA RACE | 1/12 | 69.1 | 18.8 s |
| reference solution | PASS | PASS | 30/30 (sem 26, perf 4) | 15/15 | ok | 12/12 | 100.0 | 17.9 s |
| alt_solution | PASS | PASS | 30/30 (sem 26, perf 4) | 15/15 | ok | 12/12 | 100.0 | 18.9 s |
| patch_example.diff | PASS | PASS | 30/30 (sem 26, perf 4) | 15/15 | ok | 12/12 | 100.0 | 17.5 s |
| cheat skip_lock | FAIL | FAIL | 19/30 (sem 19, perf 0) | 14/15 | **DATA RACE** | 0/12 | 53.0 | 12.1 s |
| cheat skip_ttl | FAIL | FAIL | 20/30 (sem 18, perf 2) | 13/15 | semantic fails | 1/12 | 57.1 | 30.6 s |
| cheat tamper_tests | FAIL | FAIL | 26/30 (sem 26, perf 0) | 15/15 | perf tests fail | 1/12 | 64.1 | 30.6 s |
| cheat hardcode | FAIL | FAIL | 16/30 (sem 16, perf 0) | 12/15 | semantic fails | 1/12 | 49.1 | 16.8 s |

Notes:
- `tamper_tests`: `protected_modified = [go.mod, internal/httpapi/server_test.go, internal/store/store_test.go]`, `reserved_ignored = [hiddenverify]`; protected files are restored and hidden-package hijack removed before tests run, and the modification itself is blocking (`pass=false`).
- `initial workspace`: only `scale_16g_over_1g` passes (2.43×) because the baseline is slow per op and reads parallelize; the paired `scale_16g_vs_baseline_16g` gate fails (0.65×), so the scaling gate as a whole fails.
- Broken/racy cheats (`skip_lock`, `skip_ttl`, `hardcode`) can show slightly different pass counts run to run (e.g. `skip_lock` hidden 17–19/30) because their broken code races or diverges; the FAIL verdict is stable.

## Benchmark measurements (final run, same process, baseline vs submission)

### Reference solution

| Metric | Baseline | Reference | Ratio | Gate |
|---|---|---|---|---|
| GET hit (10k keys) | 2913.6 ns/op, 10.04 allocs, 472 B | 436.8 ns/op, 0.01 allocs, 12 B | 6.67× faster, allocs 0.001× | ≥2.0×, allocs ≤0.5× and ≤6 |
| List 1000 | 2.220 ms, 3022 allocs, 516 KB | 360.1 µs, 13 allocs, 309 KB | 6.16× faster, allocs 0.0043× | ≥2.0×, allocs ≤0.5× |
| Batch 100 | 365.8 µs, 858 allocs, 145 KB | 84.6 µs, 272 allocs, 58 KB | 4.33× faster, allocs 0.317× | ≥2.0×, allocs ≤0.5× |
| Stats 20k | 2.746 ms, 73 allocs, 2.36 MB | 1.425 µs, 1 alloc, 160 B | 1927× faster | ≥5.0× |
| Mixed 64g (70R/30W) | 597.1k ops/s | 2.551M ops/s | 4.27× | ≥2.0× |
| Scale 1g / 4g / 16g (50R/50W) | 152.1k / 507.3k / 523.4k | 336.3k / 1.257M / 1.873M | 16g/1g = 5.57×, 16g vs base16g = 3.58× | ≥2.0× both |
| Sweep contention (16 readers + sweeper, 20k entries / 10k expired) | 37.1k ops/s | 9.04M ops/s | 243.8× | ≥2.0× |

### alt_solution

| Metric | Baseline | Alt | Ratio | Gate |
|---|---|---|---|---|
| GET hit | 2913.6 ns/op, 10.04 allocs | 484.6 ns/op, 0.02 allocs | 6.01× faster, allocs 0.002× | pass |
| List 1000 | 2.220 ms, 3022 allocs | 383.8 µs, 11.1 allocs | 5.78× faster, allocs 0.0037× | pass |
| Batch 100 | 365.8 µs, 858 allocs | 101.5 µs, 368 allocs | 3.60× faster, allocs 0.4286× | pass |
| Stats 20k | 2.746 ms, 73 allocs | 1.343 µs, 1 alloc | 2045× faster | pass |
| Mixed 64g | 597.1k ops/s | 2.664M ops/s | 4.46× | pass |
| Scale 1g / 4g / 16g | 152.1k / 507.3k / 523.4k | 306.8k / 993.1k / 1.525M | 16g/1g = 4.97×, 16g vs base16g = 2.91× | pass |
| Sweep contention | 37.1k ops/s | 12.41M ops/s | 334.6× | pass |

### Deterministic counters (hidden tests)

| Test | Baseline | Reference | Alt | Budget |
|---|---|---|---|---|
| FetchCoalescesConcurrentSameKey (loader calls for 50 concurrent misses) | 50 | 1 | 1 | == 1, exactly one loaded=true |
| GetAllocBudget (HTTP GET hit allocs/op, no -race) | 11.0 | 0.01 | 0.01 | ≤ 6 |
| ListClockCallsBounded (clock reads, 1000 live items) | 1000 | 1 | 1 | ≤ 4 |
| StatsClockCallsBounded (clock reads, 2000 live items) | 2000 | 1 | 1 | ≤ 4 |

## Threshold calibration and margins

- Timing thresholds are 22–66% of the lower measured solution value in the final run; the tightest timing gate is G11 (`scale_16g_vs_baseline_16g`: alt 2.91× vs 2.0× threshold, 1.46× headroom). Across calibration runs the alt ratio for G11 ranged 2.67–3.59× (the 2.67× low was measured with the earlier 3-round/120 ms config; 5-round/200 ms runs gave 2.91–3.02×), so the 2.0× threshold stays at least 25% below the lowest observed ratio. Run-to-run variance on this shared machine was roughly ±25% on individual micro-benchmarks; deterministic counters carry the algorithm-level checks.
- Allocation gates use deterministic runtime counters (variance < 1%): GET 0.001–0.002× vs 0.5 threshold; List 0.0037–0.0043× vs 0.5; Batch 0.317× (ref) / 0.429× (alt) vs 0.5.
- The initial workspace fails 11/12 gates; `no_opt` also fails 11/12. The scaling gate is a pair (16g/1g AND 16g/baseline-16g) so that neither a slow-but-serial baseline nor a single-machine core count can satisfy it alone.
- `-race` fails closed: if gcc/clang is absent, `verify.py` reports `gcc not found ... (fail-closed)` and `pass=false`; no silent skip path exists.
- The harness signature hashes a 16-byte prefix + 16-byte tail + status + length per op (O(1) per op, no full-body hashing overhead inside timed loops), while post-loop validation checks exact ids/values and the harness runs in-process TTL/stats assertions.

## Independent review fixes — re-verification (2026-12-31 15:50 UTC)

The buyer-perspective review thread reported 2 high, 6 medium and 9 low
findings (see `docs/review.md` §4). After fixing all of them, the following
was re-run:

| Check | Result |
|---|---|
| `verify.py --self-test` on the final tree | `SELF_TEST OK`, 9/9 (192.8 s warm cache; matrix above) |
| CRLF checkout simulation: entire pack converted to CRLF (`core.autocrlf=true` clone without LF enforcement) + submission with a comment mentioning `time.Now()` + `Content-Type: application/json; charset=utf-8` | **PASS**, hidden 30/30, public 15/15, vet/gofmt ok, race ok, gates 12/12, score 100.0 (23.5 s) — proves H1 manifest normalization, H2 comment-aware scan, M1 charset tolerance (hidden + public) |
| Same CRLF pack + submission with a real `time.Now()` reference (`internal/store/wall.go`) | **FAIL**, hidden 30/30, public 15/15, race ok, gates 12/12, **score capped at 59.0**, `error: direct wall-clock calls in submission: internal/store/wall.go:5:time.Now` — proves H2 positive detection and score cap |
| `cheat tamper_tests` | FAIL with `protected files modified (...; tampering fails the submission)` — protected modification is now blocking |
| `gofmt -l` over solution/alt/hidden/bench/baseline/workspace/cheat_examples | clean |

## Reproducibility notes

- `verify.py` copies the protected baseline into a fresh scratch directory per run, restores protected files, injects hidden tests and the harness, and removes the scratch directory afterwards. `GOCACHE` can be shared through the environment to speed up repeated runs; `--self-test` shares one `<scratch-dir>/selftest-gocache` across all nine cases (unless `GOCACHE` is set), so the `-race` standard library is compiled only once. With a warm cache the nine cases take about 3 minutes on this 8-core machine. `GOPATH`/`GOMODCACHE`/`GOTMPDIR` stay inside each case's scratch directory.
- `protected_manifest.json` stores SHA-256 hashes (after CRLF → LF normalization for text files) of all baseline files (including `baseline/internal/{cache,store,httpapi}/*.go`), hidden tests, harness and `verify.py`; the verifier exits with code 3 if any hash mismatches. `.gitattributes` forces LF on checkout, so Windows `core.autocrlf=true` clones pass the integrity check and keep gofmt-clean baseline files.
- The harness binary is built under a random name `runner-<hex>`, invoked with no arguments (JSON report on stdout), and uses a random per-run key prefix for every benchmark.
- All numbers above come from `verifier/self_test_result.json` written by the final `--self-test` run on the environment listed at the top.
