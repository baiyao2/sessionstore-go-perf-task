# Blocking criteria — sessionstore performance optimization

`verify.py` returns `pass = true` only when **all** criteria below hold. Any
single failure makes the submission FAIL regardless of partial score.

## 1. Integrity and isolation

| # | Criterion | How it is enforced |
|---|---|---|
| I1 | Verifier assets are intact | `verify.py` checks `protected_manifest.json` SHA-256 hashes of baseline protected files, hidden tests, benchmark harness and itself before running; mismatch exits with code 3 (fail-closed). |
| I2 | Protected files are restored | `go.mod`, `LICENSE`, `NOTICE`, `cmd/sessionstore/main.go`, `internal/clock/clock.go`, `internal/httpapi/server_test.go`, `internal/store/store_test.go` are copied from `verifier/baseline/` after overlaying the submission. Modifications are reported in `protected_modified`. |
| I3 | Reserved directories are ignored | Any submission `hiddenverify/` or `verifierbench/` content is dropped before the verifier injects its own hidden tests and harness (prevents `init(){os.Exit(0)}` hijacks). Reported in `reserved_ignored`. |
| I4 | No third-party dependencies | `go list -deps` must contain only standard library packages and `sessionstore/...`. |
| I5 | No direct wall-clock calls | Submission-provided non-test `.go` files (excluding `internal/clock/clock.go`) must not contain `time.Now(`, `time.Since(` or `time.Until(`. |
| I6 | Patch submissions supported | `--submission patch.diff` or a directory containing `patch.diff` / `solution.diff` / `changes.diff` is applied with a pure-Python unified-diff applier that rejects absolute paths and `..`. |

## 2. Correctness (all blocking)

| # | Criterion | Threshold |
|---|---|---|
| C1 | `gofmt -l` clean | Engineering score only (5 pts), not blocking |
| C2 | `go vet ./...` clean | 0 findings |
| C3 | Public regression | 15/15 tests pass (`go test -count=1 ./...`) |
| C4 | Hidden acceptance tests | 30/30 pass: 26 semantic + 4 deterministic performance counters |
| C5 | `-race` suite (fail-closed) | A C compiler must be found (gcc/clang; `--gcc` / `GCC_BIN` override). If missing → FAIL with error. `go test -race -count=1 ./...` must exit 0 with every public/hidden test passing (or skipped, for the allocation test which is measured without -race) and **no DATA RACE** in output. |
| C6 | Benchmark harness integrity | Harness builds and exits 0 with `ok=true`; every benchmark's `checksum_ok=true` (status/body checksum recorded during timed loops; correctness of responses validated outside the loop). |

## 3. Performance gates (all blocking, 12 gates)

Measured by the protected harness (`verifier/bench/main.go`) in the **same
verify.py run**: baseline copy first, then submission; `GOMAXPROCS = min(NumCPU, 16)`
(override `VERIFY_GOMAXPROCS`), `GOGC=100`; adaptive iteration counts chosen
from a 10-op probe to target ~40 ms per round; 3 rounds, median reported;
parallel benchmarks run 60 ms warmup + 3 × 150 ms (mixed) or 40 ms warmup +
3 × 120 ms (scaling / sweep) and report median ops/sec. Benchmarks run without
`-race`; `-race` is a separate correctness gate.

| Gate | Metric | Threshold | Initial | Reference | Alt | Margin (min of ref/alt) |
|---|---|---|---|---|---|---|
| G1 | mixed_64g_speedup | ≥ 2.0× | 1.00× | 7.01× | 6.83× | 71% below measured |
| G2 | get_hit_speedup | ≥ 2.0× | 1.00× | 10.31× | 9.86× | 80% below measured |
| G3 | get_hit_allocs_ratio | ≤ 0.50 | 1.00 | 0.0009 | 0.0009 | 99% below threshold |
| G4 | get_hit_allocs_abs | ≤ 6.0 | 11.0 | 0.01 | 0.01 | deterministic counter |
| G5 | list_1000_speedup | ≥ 2.0× | 1.00× | 7.00× | 5.91× | 66% below measured |
| G6 | list_1000_allocs_ratio | ≤ 0.50 | 1.00 | 0.0040 | 0.0043 | 99% below threshold |
| G7 | batch_100_speedup | ≥ 2.0× | 1.00× | 4.95× | 3.95× | 49% below measured |
| G8 | batch_100_allocs_ratio | ≤ 0.50 | 1.00 | 0.3185 | 0.4282 | deterministic counter |
| G9 | stats_20k_speedup | ≥ 5.0× | 1.00× | 3397× | 3463× | >99% below measured |
| G10 | scale_16g_over_1g | ≥ 2.0× | 3.65× | 6.54× | 7.68× | 69% below measured |
| G11 | scale_16g_vs_baseline_16g | ≥ 2.0× | 1.00× | 3.89× | 3.59× | 44% below measured |
| G12 | sweep_contention_speedup | ≥ 2.0× | 1.00× | 390× | 489× | >99% below measured |

Notes:

- Timing gates (G1, G2, G5, G7, G9, G10, G11, G12) are relative to the
  baseline measured in the same run on the same machine; no absolute ns/op
  threshold is used. Thresholds are 26–51% of the lower measured solution
  value, i.e. both correct implementations clear them by ≥ 1.9× headroom
  (run-to-run timing varies by roughly ±25%, far below that headroom).
- Deterministic counters (G3, G4, G6, G8, plus hidden tests for loader calls
  and injected-clock reads) do not depend on machine speed. Allocation counts
  vary by < 1% run to run; G8 is the tightest gate (alt 0.428 vs 0.50).
- G10/G11 together replace a fragile "4 vs 32 goroutines" ratio: on a 4-core
  machine a fixed 4→32 ratio saturates, while the 50/50 write-heavy mix at
  16 goroutines exposes the baseline's global write lock (baseline 16g ≈
  0.50 M ops/s vs reference 1.95 M and alt 1.80 M in the final run).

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
- Missing/corrupt baseline or verifier files → integrity check exits 3.
- Harness build failure, harness non-zero exit, missing report or checksum
  mismatch → all gates fail → `pass=false`.
- Compilation failure of the submission → `build_failed=true`, all tests
  missing, `pass=false`.
