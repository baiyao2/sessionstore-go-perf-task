# Review — sessionstore performance optimization task (order 18973)

Reviewer perspective: buyer acceptance criteria (AC1–AC5), platform
intent-plan checks, and the six expert-tier performance hard gates agreed with
the review thread. Evidence comes from `verify.py --self-test` (see
`docs/verification_log.md` and `verifier/self_test_result.json`).

## 1. Buyer acceptance criteria → evidence

| AC | Requirement | Evidence |
|---|---|---|
| AC1 | Complete "Go microservice · performance optimization" task: statement, initial workspace, reference solution, verifier | `task/TASK.md` (contract + symptoms + measurable performance contract, no solution hints); `workspace/` (runs with `go run ./cmd/sessionstore`, 15 public tests pass, `go vet`/`gofmt`/`-race` clean); `solution/` (reference); `verifier/verify.py` one-command runner; `docs/` (rubric, blocking criteria, verification log, review, source & license). |
| AC2 | Environment starts independently and reproduces reliably | Go 1.27 stdlib only (`go.mod` has no `require`), zero external services/databases/network; Python 3.10+ stdlib-only verifier; Windows + Linux/macOS compatible (gcc/clang only needed for `-race`); fixed `GOMAXPROCS`/`GOGC`, adaptive iteration counts, 3-round medians, same-run baseline vs submission. Verified on go1.27.5 + gcc 16.2.0 + Python 3.12.10. |
| AC3 | Verifier independently designed and reviewed; covers functionality, regression, correctness, performance/interaction | Three layers: 30 hidden tests (26 semantic + 4 deterministic counters), 15 public regression tests restored from protected baseline, 12 performance gates with relative speedups + allocation ratios + scaling + sweep contention; `-race` fail-closed; manifest integrity; independent review by the review thread (see §4). |
| AC4 | Incomplete and evasive submissions fail; different correct implementations pass | Reference PASS 100.0, alt_solution PASS 100.0, patch_example.diff PASS 100.0; initial workspace FAIL, no_opt FAIL, skip_lock FAIL (DATA RACE), skip_ttl FAIL (semantics), tamper_tests FAIL (protected restored + reserved dir ignored), hardcode FAIL (random hidden inputs). All in `--self-test` → `SELF_TEST OK`. |
| AC5 | Source and license notes | `docs/source_and_license.md`, `NOTICE`, `LICENSE`: go-cache URL, commit `46f407853014144407b6c2ec7ccc76bf67958d93`, MIT text with original copyright preserved, list of modifications, original work MIT, explicit grant for AI training/evaluation and adaptation, no PII/credentials/data. |

## 2. Expert-tier performance hard gates → where satisfied

| # | Hard gate | Evidence |
|---|---|---|
| 1 | Statement describes symptoms/contract only, no solution names; tested model receives only TASK.md + workspace/ | `task/TASK.md` grep for `singleflight`, `分片`, `惰性`, `原子计数`, `sync.Map`, `heap`, `shard`, `索引`, `预分配`, `合并` returns nothing; symptoms are observable behaviour; anti-cheat boundary stated in README/rubric/review. |
| 2 | Blocking correctness: public + hidden semantic tests all pass; `-race` full pass and fail-closed; concurrency invariants | 26 semantic hidden + 15 public pass on initial, reference, alt; `TestHidden_ConcurrentMixedWorkloadInvariants`, `ConcurrentExpiryNoStaleRead`, `ConcurrentFetchAndPutNoRace`, `FetchCoalescesConcurrentSameKey`; `verify.py` requires a C compiler (error if absent) and no `DATA RACE`; skip_lock cheat caught by `-race`. |
| 3 | Performance verification: deterministic counters first; same-run relative speedup ≥2.0× with ≥25–30% margin; allocs/op or B/op down ≥50%; no absolute ns/op thresholds; per-case timeouts | Counters: loader calls == 1 (50→1), clock reads ≤4 (1000/2000→1), GET allocs ≤6 (11.0→0.01), alloc ratios 0.0009–0.428; relative timing gates thresholds 26–51% of measured solution values (≥1.9× headroom); no ns/op absolute thresholds; harness/subprocess timeouts (120–240 s) and fixed loop sizes. |
| 4 | Benchmark anti-cheat: checksum/sink in loops; protected harness; randomized/multi-key hidden workloads; bench separate from -race | `bench/main.go` records FNV-style signature of status/body prefix/length into checksum every op, validates JSON responses outside the timed loop, exits 2 if any checksum fails; harness + baseline injected from protected copies after overlay; 10k keys / 20k entries / seeded xorshift key choice in parallel loops; benchmarks run without `-race`; hidden tests use unique ids and random-ish values not present in public tests. |
| 5 | Two correct implementations + adversarial examples (no-opt, skip-lock, skip-TTL, tamper tests, hardcode) | `solution/` (32 shards + per-shard expiry heaps + channel single-flight + fast batch parser + pooled streaming) and `verifier/alt_solution/` (sync.Map entries + 64 sharded indexed heaps + WaitGroup single-flight) both PASS; 5 cheats all FAIL as designed. |
| 6 | Environment and reproducibility: Go 1.27, fixed GOMAXPROCS/GOGC; same-run comparison; measured table; go-cache license preserved with source commit | `verify.py` sets `GOMAXPROCS=min(NumCPU,16)`, `GOGC=100`, `GOTOOLCHAIN=local`; measured tables in `docs/verification_log.md`; `LICENSE`/`NOTICE` preserve go-cache copyright and commit; source_and_license lists every modification. |

## 3. Self-review findings and fixes made during construction

1. **Per-request regexp compilation dominated the baseline** (871 allocs/op,
   64 µs GET): this would have made a single trivial fix pass several gates.
   Moved the id regexp to package scope; the intended eight bottlenecks now
   each contribute measurably (baseline GET 11 allocs / 2.6 µs, mixed
   0.44 M ops/s, stats 2.6–4.7 ms).
2. **Reference batch allocations were 59% of baseline** (stdlib decode + heap
   boxing): replaced `container/heap` interface boxing with typed heap methods,
   added a zero-copy-free fast parser for the common batch shape with stdlib
   fallback, and preallocated per-shard heaps; batch now 4.95× faster and
   0.318× allocations.
3. **Alt solution initially failed throughput/scaling** (global expiry-heap
   mutex + heap garbage compaction): redesigned alt to sync.Map entries with
   64 independently locked indexed expiry heaps; alt now 6.83× mixed speedup
   and 7.68× 16g/1g scaling, matching reference without sharing its internals.
4. **Scaling gate was machine-dependent** (fixed 4→32 ratio saturates on
   small machines): replaced with a paired gate (16g/1g ≥ 2.0× AND
   submission-16g / baseline-16g ≥ 2.0× under a 50/50 write mix) that both
   solutions pass with ≥1.9× headroom and the baseline fails.
5. **Stats/List clock-read tests originally used never-expire items**, so the
   baseline skipped `clock.Now` and passed; switched to finite-TTL items so
   the baseline reads the clock 1000/2000 times (reference/alt: 1).
6. **Test helper bug**: HTTP targets containing a space panicked in
   `httptest.NewRequest`; invalid-id cases now use `bad@id`.
7. **Tamper vector**: a submission `hiddenverify/evil_test.go` with
   `init(){os.Exit(0)}` would have made the hidden package exit 0; the
   verifier now deletes reserved directories before injecting its own files
   and reports `reserved_ignored`.

## 4. Independent review

- The task package was sent to the review thread
  (jam_01MB5XTR4C577SAQES5X9W4KFA, stockhold reviewer) for a buyer-perspective
  read-through of `task/TASK.md`, `verify.py` and the self-test matrix before
  delivery; findings, if any, will be recorded here and addressed in the
  delivery round (1 round of acceptance revision included in the bid).
- Peer-review checklist used: does the statement leak the fix? (no); does
  the initial workspace pass its own public tests and fail only performance
  gates? (yes); do two independent correct implementations pass? (yes); do all
  five cheat classes fail for the right reason? (yes); is -race fail-closed?
  (yes); are thresholds stable with documented margins? (yes, see
  verification_log).

## 5. Gap analysis vs reference task formats

| Reference | What it has | Our package | Status |
|---|---|---|---|
| Harbor task format | instruction + environment + tests + solution, reward file | TASK.md + workspace + verifier (verify.py returns pass/score) + solution + alt_solution | Covered; no Dockerfile (B5 does not require it; Go 1.27 + stdlib starts locally) |
| Terminal-Bench | task.yaml + run-tests.sh + solution.sh + tests/ | verify.py single entry + hidden_tests + bench + solution + patch_example.diff | Covered; no task.yaml metadata (rubric/blocking docs substitute) |
| SWE-bench Verified | FAIL_TO_PASS + PASS_TO_PASS hidden tests, anti-overfit screening | 30 hidden tests (4 perf counters fail on baseline) + 15 public regression tests (PASS_TO_PASS), baseline-vs-submission benchmark | Matches; we additionally include alt_solution and 5 adversarial examples (SWE-bench has neither) |
| Defects4J / BugSwarm | real reproducible failures | synthetic sessionstore built on MIT go-cache (allowed by AC1/AC5 "senior engineer built") | Accepted trade-off; go-cache provenance documented |
| ClawHunt B5 winners | task + workspace + solution + verifier + license | Same plus dual-track deterministic counters + relative speedups + fail-closed race + manifest integrity | Stronger verifier than typical B5 packages |

## 6. Residual risks and mitigations

| Risk | Mitigation |
|---|---|
| Timing noise on loaded CI machines | Relative same-run ratios, 3-round medians, thresholds ≤51% of measured solution values (≥1.9× headroom); deterministic counters carry the algorithm-level checks; run-to-run variance observed ±25% max on micro-benchmarks, far below headroom. |
| Machine with few cores | G10 uses 16g/1g ≥ 2.0× (passes on ≥4 cores with ≥1.9× headroom); G11 compares against baseline 16g on the same machine, so core count cannot make a slow baseline pass. |
| Different Go version | `go.mod` pins `go 1.27`; `GOTOOLCHAIN=local` avoids network toolchain downloads; docs state go1.27.x is required and verified with 1.27.5. |
| Missing gcc on buyer machine | Fail-closed with explicit install hint (`--gcc` / `GCC_BIN` override documented in verify.py and verification_log). |
| Submission tries to hijack hidden tests / weaken public tests / hardcode | Protected files restored from baseline; reserved dirs dropped; hidden tests use fresh ids/values and injected Loader/FakeClock; hardcode cheat fails 14/30 hidden tests; manifest detects verifier tampering. |
| Over-optimized statement leaks | Statement lists only observable symptoms, contract and thresholds; grep-checked for solution terms. |
| Alt solution allocation margin on Batch (0.428 vs 0.5) | Deterministic counter (variation <1%), 14% deterministic margin, and B/op ratio is 0.382; reference is 0.318. Documented in blocking_criteria. |

## 7. Deliverable summary

- Repository: `https://github.com/baiyao2/sessionstore-go-perf-task` (public, MIT).
- Self-test: `SELF_TEST OK` (9/9 expected outcomes, 133 s wall time on this machine).
- Reference and alt solution both score 100.0; initial workspace fails 11/12 gates; all five adversarial examples fail for their intended reasons.
