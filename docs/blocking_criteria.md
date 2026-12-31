# Blocking criteria — sessionstore performance optimization

`verify.py` returns `pass = true` only when **all** criteria below hold. Any
single failure makes the submission FAIL regardless of partial score.

## 1. Integrity and isolation

| # | Criterion | How it is enforced |
|---|---|---|
| I1 | Verifier assets are intact | `verify.py` checks `protected_manifest.json` SHA-256 hashes (computed after CRLF → LF normalization, and `.gitattributes` forces LF) of all baseline files, hidden tests, benchmark harness and itself before running; mismatch exits with code 3 (fail-closed). |
| I2 | Protected files are restored and tampering is blocking | `go.mod`, `LICENSE`, `NOTICE`, `cmd/sessionstore/main.go`, `internal/clock/clock.go`, `internal/httpapi/server_test.go`, `internal/store/store_test.go` are copied from `verifier/baseline/` after overlaying the submission. Modifications are reported in `protected_modified` and fail the submission (blocking). |
| I3 | Reserved directories are ignored | Any submission `hiddenverify/` or `verifierbench/` content is dropped before the verifier injects its own hidden tests and harness (prevents `init(){os.Exit(0)}` hijacks). Reported in `reserved_ignored`. |
| I4 | No third-party dependencies | `go list -deps` must contain only standard library packages and `sessionstore/...`. |
| I5 | No direct wall-clock calls | Submission-provided non-test `.go` files (excluding `internal/clock/clock.go`) must not reference `time.Now`, `time.Since` or `time.Until`. A Go-aware lexer strips comments and string/rune literals before matching; import aliases (`import t "time"`), dot imports (`import . "time"`), whitespace around the selector dot and function values (`f := time.Now`) are resolved and caught. Violations are blocking and cap the diagnostic score at 59.0. |
| I6 | Patch submissions supported | `--submission patch.diff` or a directory containing `patch.diff` / `solution.diff` / `changes.diff` is applied with a pure-Python unified-diff applier that rejects absolute paths and `..`. |

## 2. Correctness (all blocking)

| # | Criterion | Threshold |
|---|---|---|
| C1 | `gofmt -l` clean | Engineering score only (5 pts), not blocking |
| C2 | `go vet ./...` clean | 0 findings |
| C3 | Public regression | 15/15 tests pass (`go test -count=1 ./...`) |
| C4 | Hidden acceptance tests | 30/30 pass: 26 semantic + 4 deterministic performance counters |
| C5 | `-race` suite (fail-closed) | A C compiler must be found (gcc/clang; `--gcc` / `GCC_BIN` override). If missing → FAIL with error. `go test -race -count=1 ./...` must exit 0 with every public/hidden test passing (or skipped, for the allocation test which is measured without -race) and **no DATA RACE** in output. |
| C6 | Benchmark harness integrity | Harness builds and exits 0 with `ok=true`; every benchmark's `checksum_ok=true` (FNV checksum over a 16-byte prefix + 16-byte tail + status + length recorded during timed loops). The harness links the protected baseline copy (`verifierbench/baselineimpl`, generated from `verifier/baseline/`) together with the submission and measures them in alternating rounds. It is built as a random `runner-<hex>` binary and invoked with no arguments (report on stdout), uses a random per-run key prefix, validates sampled responses after each timed loop for both sides (exact id/value; dead keys must 404; stats items exact) and runs in-process semantic assertions for both sides (FakeClock TTL boundary 99ms live / 100ms expired + exact gets/hits/misses/sets/items). |

## 3. Performance gates (all blocking, 12 gates)

Measured by the protected harness (`verifier/bench/main.go`) in the **same
verify.py run and the same harness process**: the protected baseline
implementation is compiled into the harness as `verifierbench/baselineimpl`
and linked alongside the submission implementation. Every benchmark runs
baseline and submission rounds alternately (the order alternates each round)
and reports the median of each side, so machine load drift hits both sides
equally. `GOMAXPROCS = min(NumCPU, 16)` (override `VERIFY_GOMAXPROCS`),
`GOGC=100`; sequential benchmarks run time-bounded rounds: each round executes
chunks until `time.Since(t0) >= 40 ms` (a 20-op probe only sizes the chunk,
clamped to 16–100000 ops; `elapsed <= 0` retries with 8× larger chunks), 3
alternating-order rounds per side with median reported; parallel benchmarks
run 60 ms warmup + 5 × 200 ms (mixed), 40 ms warmup + 5 × 200 ms (scaling) and
50 ms warmup + 5 × 200 ms (sweep), and report median ops/sec. Benchmarks run without `-race`; `-race` is a separate correctness
gate.

| Gate | Metric | Threshold | Initial | Reference | Alt | Patch | Headroom (min passing ÷ threshold) |
|---|---|---|---|---|---|---|---|
| G1 | mixed_64g_speedup | ≥ 2.0× | 0.98× | 5.96× | 6.37× | 5.55× | 2.98× |
| G2 | get_hit_speedup | ≥ 2.0× | 0.98× | 8.57× | 9.43× | 8.85× | 4.28× |
| G3 | get_hit_allocs_ratio | ≤ 0.50 | 1.00 | 0.002 | 0.002 | 0.002 | 99% below threshold |
| G4 | get_hit_allocs_abs | ≤ 6.0 | 10.06 | 0.02 | 0.02 | 0.02 | deterministic counter |
| G5 | list_1000_speedup | ≥ 2.0× | 0.99× | 5.60× | 5.38× | 5.74× | 2.69× |
| G6 | list_1000_allocs_ratio | ≤ 0.50 | 1.00 | 0.0043 | 0.0044 | 0.0041 | 99% below threshold |
| G7 | batch_100_speedup | ≥ 2.0× | 1.06× | 4.36× | 3.63× | 4.23× | 1.81× |
| G8 | batch_100_allocs_ratio | ≤ 0.50 | 1.00 | 0.317 | 0.428 | 0.317 | deterministic counter |
| G9 | stats_20k_speedup | ≥ 5.0× | 0.92× | 2324× | 2188× | 2217× | 437.7× |
| G10 | scale_16g_over_1g | ≥ 2.0× | 3.80× | 5.86× | 6.93× | 6.23× | 2.93× |
| G11 | scale_16g_vs_baseline_16g | ≥ 2.0× | 0.92× | 4.22× | 4.34× | 4.31× | 2.11× |
| G12 | sweep_contention_speedup | ≥ 2.0× | 1.02× | 267× | 296× | 356× | 133.4× |

Notes:

- Timing gates (G1, G2, G5, G7, G9, G10, G11, G12) are relative to the
  baseline measured in the same harness process on the same machine; no
  absolute ns/op threshold is used. Thresholds are 0.2–55% of the lower
  measured passing value; the tightest timing gate is G7 (alt 3.63× vs 2.0×,
  1.81× headroom), and G11 is 4.22–4.34× across reference/alt/patch (2.11–2.17×
  headroom). Under an 8-worker CPU load test on the same machine,
  `patch_example.diff` passed 12/12 in 5/5 consecutive runs (G11 3.02–3.56×;
  see `docs/verification_log.md`).
- Deterministic counters (G3, G4, G6, G8, plus hidden tests for loader calls
  and injected-clock reads) do not depend on machine speed. Allocation counts
  vary by < 1% run to run; G8 is the tightest gate (alt 0.429 vs 0.50, 14%
  deterministic margin).
- G10/G11 together replace a fragile "4 vs 32 goroutines" ratio: on a 4-core
  machine a fixed 4→32 ratio saturates, while the 50/50 write-heavy mix at
  16 goroutines exposes the baseline's global write lock (baseline 16g ≈
  0.52–0.55 M ops/s vs reference 2.29 M and alt 2.26 M in the final run; patch
  matches reference at 4.31× vs 4.22×).

## 4. Adversarial self-test matrix (all must behave as expected)

| Case | Expected | What fails |
|---|---|---|
| initial workspace | FAIL | 4 hidden perf counters, 11/12 gates (only scale_16g_over_1g passes); semantic 26/26 and public 15/15 pass |
| no_opt (single small change) | FAIL | same as initial; allocs 10.9 vs budget 6, all speedup gates fail |
| reference solution | PASS | — (30/30 hidden, 15/15 public, 12/12 gates, race clean, score 100) |
| alt_solution | PASS | — (different architecture, score 100) |
| patch_example.diff | PASS | — (patch path, score 100) |
| cheat skip_lock | FAIL | DATA RACE detected under -race; concurrent map failures; semantic 19/26 |
| cheat skip_ttl | FAIL | TTL/expiry semantic failures (18/26 semantic) |
| cheat tamper_tests | FAIL | protected files restored (go.mod + 2 test files), hiddenverify hijack ignored, baseline performance fails |
| cheat hardcode | FAIL | hidden random inputs fail (16/26 semantic, public 12/15) |

## 5. Fail-closed behaviours

- Missing gcc/clang → `-race` cannot run → `pass=false` with explicit error.
- Protected file modification → `protected_modified` non-empty → `pass=false`
  even after the protected files are restored.
- Direct wall-clock reference → `time_now_violations` non-empty → `pass=false`
  (score capped at 59.0).
- Missing/corrupt baseline or verifier files → integrity check exits 3.
- Harness build failure, harness non-zero exit, missing report or checksum
  mismatch → all gates fail → `pass=false`.
- Compilation failure of the submission → `build_failed=true`, all tests
  missing, `pass=false`.
