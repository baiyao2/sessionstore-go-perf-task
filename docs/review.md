# Review — sessionstore performance optimization task (order 18973)

Reviewer perspective: buyer acceptance criteria (AC1–AC5), platform
intent-plan checks, and the six expert-tier performance hard gates agreed with
the review thread. Evidence comes from `verify.py --self-test` (see
`docs/verification_log.md` and `verifier/self_test_result.json`).

## 1. Buyer acceptance criteria → evidence

| AC | Requirement | Evidence |
|---|---|---|
| AC1 | Complete "Go microservice · performance optimization" task: statement, initial workspace, reference solution, verifier | `task/TASK.md` (contract + symptoms + measurable performance contract, no solution hints); `workspace/` (runs with `go run ./cmd/sessionstore`, 15 public tests pass, `go vet`/`gofmt`/`-race` clean); `solution/` (reference); `verifier/verify.py` one-command runner; `docs/` (rubric, blocking criteria, verification log, review, source & license). |
| AC2 | Environment starts independently and reproduces reliably | Go 1.27 stdlib only (`go.mod` has no `require`), zero external services/databases/network; Python 3.10+ stdlib-only verifier; Windows + Linux/macOS compatible (gcc/clang only needed for `-race`); fixed `GOMAXPROCS`/`GOGC`, time-bounded sequential rounds (≥40 ms each, chunk size from a clamped 20-op probe), 5-round parallel medians, same-run baseline vs submission. Verified on go1.27.5 + gcc 16.2.0 + Python 3.12.10. |
| AC3 | Verifier independently designed and reviewed; covers functionality, regression, correctness, performance/interaction | Three layers: 30 hidden tests (26 semantic + 4 deterministic counters), 15 public regression tests restored from protected baseline, 12 performance gates with relative speedups + allocation ratios + scaling + sweep contention; `-race` fail-closed; manifest integrity; independent review by the review thread (see §4). |
| AC4 | Incomplete and evasive submissions fail; different correct implementations pass | Reference PASS 100.0, alt_solution PASS 100.0, patch_example.diff PASS 100.0; initial workspace FAIL, no_opt FAIL, skip_lock FAIL (DATA RACE), skip_ttl FAIL (semantics), tamper_tests FAIL (protected restored + reserved dir ignored), hardcode FAIL (random hidden inputs). All in `--self-test` → `SELF_TEST OK`. |
| AC5 | Source and license notes | `docs/source_and_license.md`, `NOTICE`, `LICENSE`: go-cache URL, commit `46f407853014144407b6c2ec7ccc76bf67958d93`, MIT text with original copyright preserved, list of modifications, original work MIT, explicit grant for AI training/evaluation and adaptation, no PII/credentials/data. |

## 2. Expert-tier performance hard gates → where satisfied

| # | Hard gate | Evidence |
|---|---|---|
| 1 | Statement describes symptoms/contract only, no solution names; tested model receives only TASK.md + workspace/ | `task/TASK.md` grep for `singleflight`, `分片`, `惰性`, `原子`, `sync.Map`, `heap`, `shard`, `索引`, `预分配`, `合并`, `锁内`, `格式化`, `编解码`, `全局锁`, `复制`, `遍历`, `单飞`, `过期堆`, `锁` returns 0 hits after the review rewrite; symptoms are stated as observable measurements (e.g. GET allocs/op ≈ 11, injected clock reads via clock.Fake.Calls); anti-cheat boundary stated in README/rubric/review. |
| 2 | Blocking correctness: public + hidden semantic tests all pass; `-race` full pass and fail-closed; concurrency invariants | 26 semantic hidden + 15 public pass on initial, reference, alt; `TestHidden_ConcurrentMixedWorkloadInvariants`, `ConcurrentExpiryNoStaleRead`, `ConcurrentFetchAndPutNoRace`, `FetchCoalescesConcurrentSameKey`; `verify.py` requires a C compiler (error if absent) and no `DATA RACE`; skip_lock cheat caught by `-race`. |
| 3 | Performance verification: deterministic counters first; same-run relative speedup ≥2.0× with ≥25–30% margin; allocs/op or B/op down ≥50%; no absolute ns/op thresholds; per-case timeouts | Counters: loader calls == 1 (50→1), clock reads ≤4 (1000/2000→1), GET allocs ≤6 (11.0→0.01), alloc ratios 0.002–0.428; relative timing gates thresholds 0.2–55% of measured passing values (≥1.81× headroom; tightest G7 alt batch 3.63×/2.0×, G11 4.22–4.34× across ref/alt/patch); no ns/op absolute thresholds; harness/subprocess timeouts (120–240 s) and time-bounded sequential rounds (≥40 ms). |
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
   solutions pass every timing gate with ≥1.81× headroom (tightest: alt G7 batch 3.63×/2.0×; G11 4.22–4.34×) and the baseline fails.
5. **Stats/List clock-read tests originally used never-expire items**, so the
   baseline skipped `clock.Now` and passed; switched to finite-TTL items so
   the baseline reads the clock 1000/2000 times (reference/alt: 1).
6. **Test helper bug**: HTTP targets containing a space panicked in
   `httptest.NewRequest`; invalid-id cases now use `bad@id`.
7. **Tamper vector**: a submission `hiddenverify/evil_test.go` with
   `init(){os.Exit(0)}` would have made the hidden package exit 0; the
   verifier now deletes reserved directories before injecting its own files
   and reports `reserved_ignored`.

## 4. Independent review (2026-12-31 14:38 UTC) and fixes

The review thread (jam_01MB5XTR4C577SAQES5X9W4KFA, buyer-perspective reviewer)
independently re-ran `verify.py --self-test` on its own machine: `SELF_TEST OK`,
9/9 cases matched (628 s without a warm GOCACHE), reference/alt/patch 30/30,
15/15, 12/12, race ok, score 100; all six failing cases failed as designed. It
then reported 2 high-severity defects, 6 medium issues and several low items.
All were fixed and re-verified before delivery:

| ID | Finding | Fix |
|---|---|---|
| H1 | Windows `core.autocrlf=true` clone broke the manifest check (exit 3) because hashes were computed on raw bytes | Added `.gitattributes` (`* text=auto eol=lf` plus per-type rules); `sha256()` in `verify.py` and `make_manifest.py` now normalizes CRLF → LF for text files; baseline/submission copies are normalized to LF in the work tree; manifest regenerated (all baseline `.go` files included) |
| H2 | Wall-clock scan matched `time.Now()` inside comments/strings and missed function values (`f := time.Now`); violation left score at 100 | Added a Go-aware comment/string/rune stripper (`strip_go_comments_and_strings`) before matching `\btime\.(Now\|Since\|Until)\b`; violations remain blocking and now cap the diagnostic score at 59.0; TASK.md states comments/literals are allowed and direct references are not |
| M1 | Hidden tests and public `TestPublicPutGetDelete` required exact `Content-Type: application/json`; `application/json; charset=utf-8` failed | Hidden `decodeInto` and the public test accept `application/json` or any `application/json; ...` parameter; TASK.md documents the optional charset parameter |
| M2 | TASK.md symptoms 6 and 8 described internal causes (repeated encode/decode, formatting, lock-held clock reads) | Rewrote both as observable measurements (GET allocs/op ≈ 11 vs P2 budget ≤ 6; injected clock reads on GET observable via `clock.Fake.Calls()`); leak-term grep expanded (see §2 row 1) and all terms return 0 |
| M3 | TASK.md omitted `Options.DefaultTTL <= 0` → `FallbackTTL` while a hidden test asserted it | TASK.md TTL rule for `ttl_ms=0` now states the fallback explicitly |
| M4 | Trailing-slash/empty-id routing asserted by hidden tests was not in TASK.md | TASK.md now lists `PUT /v1/sessions/batch`, `DELETE /v1/sessions`, `POST /v1/sessions/` as 405 and `GET /v1/sessions/` as 400 `invalid_id` |
| M5 | Empty list/batch asserted via compact JSON substring (`"items":[]`) | Hidden tests decode JSON and assert `len(items) == 0` / `len(results) == 0` |
| M6 | Benchmark harness could be detected and special-cased (fixed binary name, fixed key prefixes, 32-byte body signature, no in-harness semantic checks) | Random harness binary name `runner-<hex>` invoked with no arguments (JSON on stdout); random per-run key prefix for every benchmark; FNV checksum over 16-byte prefix + 16-byte tail + status + length; post-loop multi-key id/value validation (dead keys must 404, stats items exact); in-process FakeClock semantic check (99ms live / 100ms expired + exact counters); parallel rounds increased to 5 × 200 ms |
| R2-1 (high) | Round-2 review: `patch_example.diff` (byte-identical to reference) failed G11 at 1.7167× in the reviewer's self-test; baseline and submission were measured in separate harness processes so machine load drifted between them (alt G11 2.4044× only 20% margin) | Linked the protected baseline copy into the same harness binary (`verifierbench/baselineimpl`) and run alternating baseline/submission rounds (order flips each round), median per side; G11 now 4.22–4.34× across reference/alt/patch (final run) |
| R2-2 (low) | Round-2 review: alias imports (`import t "time"; t.Now()`) or whitespace (`time . Now()`) could bypass the wall-clock scan | Wall-clock scan resolves `time` import aliases, dot imports and selector whitespace; unit cases cover default/alias/grouped/dot/spaces/function-value/method/comment/string |
| R3-1 (high) | Round-3 review: under 8 spinning Python worker processes `verify.py --submission patch_example.diff` failed about 1/5 runs at G2 with `get_hit_speedup = 0.0`; probe-based fixed iteration counts shrank to 200/800 under load and a ~90 µs round measured `elapsed = 0` on Windows Go's ~0.5 ms monotonic clock granularity (same risk for list/batch/stats) | Sequential benchmarks now run time-bounded rounds (`runTimedRound` loops chunks until `time.Since(t0) >= 40 ms`; the 20-op probe only sizes chunks, clamped to 16–100000 ops; `elapsed <= 0` retries with 8× larger chunks); also made `TestHidden_FetchDifferentKeysParallel` barrier-based so `-race` cannot flake when one goroutine is scheduled >120 ms late; re-verified with self-test 9/9 and 5/5 consecutive 8-worker CPU-load runs of patch all PASS 12/12 (G11 3.02–3.56×) |
| M7 | `--self-test` recompiled the `-race` stdlib per case (628 s on a cold cache) | `--self-test` shares `<scratch-dir>/selftest-gocache` across all cases (unless `GOCACHE` is set); cold-cache first run pays the compile once, warm runs ~2 min; documented in README/verification_log |
| L1 | rubric.md said initial fails every gate (actually 1/12 passes) | Corrected to "11 of 12 gates fail (only `scale_16g_over_1g` passes; paired `scale_16g_vs_baseline_16g` fails)" |
| L2 | blocking_criteria.md claimed ≥1.9× headroom while tightest gate (alt G11 3.59×/2.0×) is 1.80× | Re-measured after fixes and replaced with measured values; after the round-3 time-bounded harness the tightest timing gate is G7 alt 3.63×/2.0× (1.81× headroom), G11 is 4.22–4.34× across ref/alt/patch, thresholds 0.2–55% of the lower measured passing value |
| L3 | verification_log.md listed `GOFLAGS=-mod=mod` in benchmark env while bench_env strips GOFLAGS | Corrected env row and noted the strip |
| L4 | `find_gcc` did not look for `clang` although docs mention gcc/clang | Added `shutil.which("clang")` |
| L5 | Manifest omitted baseline implementation files (`internal/{cache,store,httpapi}/*.go`) | Manifest now covers every baseline `.go` file plus go.mod/LICENSE/NOTICE/README |
| L6 | Submission `go.work`/`go.sum` not removed | `prepare()` deletes `go.work`, `go.work.sum`, `go.sum` alongside `vendor/` |
| L10 | CRLF clone: injected hidden/bench files stayed CRLF and failed gofmt (found by CRLF simulation) | Injected hidden tests, bench and baseline files are newline-normalized to LF when written into the work tree; verified by running the verifier from an all-CRLF copy |
| L11 | Public `TestPublicPutGetDelete` still rejected charset parameter (found by charset simulation) | Public test relaxed together with hidden tests; verified by the charset+comment CRLF scenario passing 100.0 |
| L7 | Protected-file modification only cost 5 points and could still PASS at 95 | Protected modifications are now blocking (`pass=false`); TASK.md, blocking_criteria.md and rubric.md updated |
| L8 | Potential flakes: `FetchDifferentKeysParallel` timing margin (<350ms vs 480ms serial) and janitor post-cancel 40ms snapshot | Parallel test now asserts max in-flight loaders == 4 (deterministic) instead of a wall-clock threshold; janitor test waits for the clock-call count to stay stable over a 150ms window |
| L9 | cheat_examples files were CRLF (gofmt hygiene noise) | All text files normalized to LF and enforced by `.gitattributes` |

Re-verification after round-1 fixes: `verify.py --self-test` → `SELF_TEST OK`
(9/9); reference/alt/patch PASS 100.0; all cheats FAIL as designed; CRLF clone,
comment-with-`time.Now()` solution and `application/json; charset=utf-8`
solution all PASS. After the round-2 findings, the interleaved combined
harness and alias-aware scan were re-verified: `SELF_TEST OK` 9/9 with
reference/alt/patch PASS 100.0; CRLF/comment/charset scenario PASS 100.0;
real `time.Now` scenario FAIL with score capped at 59.0. After the round-3
findings, the time-bounded harness and barrier-based parallel-fetch test were
re-verified: `SELF_TEST OK` 9/9 with reference/alt/patch PASS 100.0 and G11
4.22–4.34×; 5/5 consecutive 8-worker CPU-load runs of patch PASS 12/12
(G11 3.02–3.56×); CRLF/comment/charset and real `time.Now` scenarios
re-checked (see `docs/verification_log.md`).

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
| Timing noise on loaded CI machines | Baseline and submission are linked into one harness and measured in alternating rounds (order flips each round), so load drift hits both sides equally; sequential rounds are time-bounded (≥40 ms, so Windows' ~0.5 ms clock granularity cannot produce a zero-length round); 5 × 200 ms medians for parallel benchmarks; thresholds 0.2–55% of measured passing values (tightest G7 alt 3.63×/2.0×, 1.81× headroom; G11 4.22–4.34×); 5/5 consecutive 8-worker CPU load runs passed (G11 3.02–3.56×); deterministic counters carry the algorithm-level checks. |
| Machine with few cores | G10 uses 16g/1g ≥ 2.0× (final 5.86× ref / 6.93× alt / 6.23× patch); G11 compares against baseline 16g in the same harness process, so core count cannot make a slow baseline pass; all timing gates clear by ≥1.81× headroom. |
| Different Go version | `go.mod` pins `go 1.27`; `GOTOOLCHAIN=local` avoids network toolchain downloads; docs state go1.27.x is required and verified with 1.27.5. |
| Missing gcc/clang on buyer machine | Fail-closed with explicit install hint (`--gcc` / `GCC_BIN` override documented in verify.py and verification_log; find_gcc probes gcc, cc and clang). |
| Submission tries to hijack hidden tests / weaken public tests / hardcode | Protected files restored from baseline; reserved dirs dropped; hidden tests use fresh ids/values and injected Loader/FakeClock; hardcode cheat fails 14/30 hidden tests; manifest detects verifier tampering. |
| Over-optimized statement leaks | Statement lists only observable symptoms, contract and thresholds; grep-checked for solution terms (singleflight/分片/惰性/原子/sync.Map/heap/shard/索引/预分配/合并/锁内/格式化/编解码/全局锁/复制/遍历/单飞/过期堆/锁 all 0 hits). |
| Alt solution allocation margin on Batch (0.428 vs 0.5) | Deterministic counter (variation <1%), 14% deterministic margin, and B/op ratio is 0.382; reference is 0.318. Documented in blocking_criteria. |
| Windows CRLF checkout breaks manifest | `.gitattributes` forces LF; manifest hashes and restore copies normalize CRLF → LF; verified by running verify.py from a CRLF-converted copy. |
| Benchmark-mode special-casing by submission | Harness links the protected baseline copy alongside the submission, random binary name (no arguments), random key prefix, prefix+tail checksum, post-loop multi-key validation, and in-process TTL/stats semantic assertions for both sides. |

## 7. Deliverable summary

- Repository: `https://github.com/baiyao2/sessionstore-go-perf-task` (public, MIT).
- Self-test: `SELF_TEST OK` (9/9 expected outcomes; 202 s / about 3.4 minutes with a warm shared `selftest-gocache` on this machine; each case builds and runs the combined interleaved harness).
- Independent review rounds: 17 round-1 findings fixed and re-verified; round-2 finding (G11 flaky for patch_example.diff under load drift) fixed by linking baseline + submission into one interleaved harness, plus alias/dot-import wall-clock scan; round-3 finding (Windows clock granularity → 0 ns/op under load) fixed by time-bounded sequential rounds plus a barrier-based parallel-fetch hidden test; re-verified with self-test 9/9, 5/5 8-worker CPU-load runs of patch PASS 12/12 (G11 3.02–3.56×), CRLF/comment/charset PASS and real `time.Now` FAIL-at-59.0 scenarios (see `docs/verification_log.md`).
- Reference and alt solution both score 100.0; initial workspace fails 11/12 gates; all five adversarial examples fail for their intended reasons.
