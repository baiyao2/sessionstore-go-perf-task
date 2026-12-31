# Rubric — sessionstore performance optimization task

## 1. Pass / fail

`verify.py` returns `pass = true` only when **every blocking criterion**
passes (see `docs/blocking_criteria.md`). A submission that is only partially
optimized, skips semantics, tampers with protected files or hardcodes outputs
returns `pass = false` even if it earns partial score.

## 2. Score (0–100, diagnostic)

| Component | Weight | Formula |
|---|---|---|
| Functional correctness (hidden acceptance tests) | 60 | `60 × hidden_passed / 30` (26 semantic + 4 deterministic performance counters) |
| Performance gates | 25 | `25 × gates_passed / 12` (relative speedups, allocation ratios, scaling, sweep contention) |
| Engineering hygiene | 15 | `go vet` clean = 5; `gofmt` clean = 5; protected files untouched = 5 (modifying a protected file is also blocking) |

Reference solution and alt_solution both score **100.0** (30/30 hidden,
15/15 public, 12/12 gates, vet/gofmt/race clean). The initial workspace scores
in the high 60s while failing 11 of 12 performance gates (only
`scale_16g_over_1g` passes; the paired `scale_16g_vs_baseline_16g` gate
fails), which is expected: it is functionally correct by design.

Direct wall-clock calls in submission code (blocking, see
`docs/blocking_criteria.md` I5) cap the diagnostic score at 59.0 even if every
test and gate passes.

## 3. Hidden acceptance tests (30)

### Semantic (26, must also pass on the initial workspace)

| Test | Contract covered |
|---|---|
| `TestHidden_PutGetRoundTrip` | JSON value round-trip (object/array/string/number/bool/null), `expires_at` empty for never-expire |
| `TestHidden_TTLBoundaryExact` | `now >= expires_at` is expired; 99ms live / 100ms expired |
| `TestHidden_NeverExpireTTLMinusOne` | `ttl_ms=-1` survives +1000h, touch -1 keeps `""` |
| `TestHidden_DefaultTTLWhenZero` | `ttl_ms=0`/omitted uses `Options.DefaultTTL`; non-positive falls back to 60s |
| `TestHidden_TouchExtendsAndShrinks` | touch extends/shrinks expiry; expired/missing → 404; invalid ttl → 400 |
| `TestHidden_ExpiredGetReturns404AndCountsMiss` | expired GET → 404 + gets/hits/misses; items excludes stale; sweep evicts once |
| `TestHidden_DeleteIdempotent` | DELETE 204, missing id 204, no stat changes |
| `TestHidden_PutOverwriteResetsValueAndTTL` | overwrite replaces value + TTL, not an eviction |
| `TestHidden_StatsCountersExact` | exact gets/sets/hits/misses/items/expired/evictions across all endpoints |
| `TestHidden_StatsExpiredAndEvictionsAfterSweep` | live/stale split, sweep idempotence, evictions exact across two expiry waves |
| `TestHidden_ListPrefixSortLimit` | prefix filter, byte-order sort, limit, no expired items, `[]` for empty |
| `TestHidden_BatchSequentialSemantics` | ordered set/get/overwrite/delete/default TTL, per-op expires_at, batch doesn't touch get/set counters |
| `TestHidden_BatchPartialFailures` | invalid_ttl/invalid_value/invalid_id/not_found/invalid_op, failures don't abort later ops |
| `TestHidden_Batch100OpsAndLimits` | 100-op mixed batch correctness, empty ops, >1000 ops 400, malformed 400, items exact |
| `TestHidden_FetchMissLoadsOnceAndCaches` | loader called once, `loaded` flags, TTL boundary reload |
| `TestHidden_FetchExpiredTriggersReload` | expired entry triggers loader and stores `ttl_ms=-1` |
| `TestHidden_FetchLoaderError` | loader failure → 502, not cached, next call retries |
| `TestHidden_FetchDifferentKeysParallel` | 4 keys × 120ms loader run concurrently (max in-flight loaders == 4; no cross-key serialization) |
| `TestHidden_FetchDoesNotChangeGetStats` | fetch hit/miss leave gets/hits/misses/sets unchanged |
| `TestHidden_ConcurrentMixedWorkloadInvariants` | 16 goroutines mixed PUT/GET/DELETE/Touch over owned keys; values never stale; items=81; gets=hits+misses |
| `TestHidden_ConcurrentExpiryNoStaleRead` | 16 goroutines before/after exact expiry boundary never see stale values |
| `TestHidden_ConcurrentFetchAndPutNoRace` | concurrent fetch/put/get on one key, no 5xx, -race clean |
| `TestHidden_ErrorPaths` | 30+ error cases: 400/404/405/413, invalid ids/ttl/loader_ms/limit, batch shapes, body limits |
| `TestHidden_JanitorStopsOnCancel` | janitor sweeps expired entries and stops clock work after ctx cancel (clock reads stable over a 150ms window) |
| `TestHidden_SweepRemovesExpiredAndKeepsLive` | sweep removes only expired entries and returns the count |
| `TestHidden_StatsAfterGetExpiredAndSweepConverges` | lazy-read + sweep paths converge to identical evictions=3 |

### Deterministic performance counters (4, initial workspace fails these)

| Test | Counter | Budget | Initial | Reference | Alt |
|---|---|---|---|---|---|
| `TestHidden_FetchCoalescesConcurrentSameKey` | loader calls for 50 concurrent misses | == 1, exactly one `loaded=true` | 50 | 1 | 1 |
| `TestHidden_GetAllocBudget` | HTTP GET hit `allocs/op` (testing.AllocsPerRun, no -race) | ≤ 6 | 11.1 | 0.02 | 0.02 |
| `TestHidden_ListClockCallsBounded` | injected clock reads for List of 1000 live items | ≤ 4 | 1000 | 1 | 1 |
| `TestHidden_StatsClockCallsBounded` | injected clock reads for Stats of 2000 live items | ≤ 4 | 2000 | 1 | 1 |

## 4. Performance gates (12)

Defined in `verify.py` `GATE_SPECS`; measured in the same harness process
with baseline and submission linked together and run in alternating rounds
(see `docs/blocking_criteria.md` for thresholds, measured values and margins):

1. `mixed_64g_speedup` ≥ 2.0× — 64 goroutines, 70% GET / 30% PUT, 10k keys, 5 × 200ms rounds.
2. `get_hit_speedup` ≥ 2.0× — single GET hit latency vs baseline.
3. `get_hit_allocs_ratio` ≤ 0.5 — GET hit allocs/op vs baseline.
4. `get_hit_allocs_abs` ≤ 6.0 — GET hit allocs/op absolute budget.
5. `list_1000_speedup` ≥ 2.0× — List 1000 latency.
6. `list_1000_allocs_ratio` ≤ 0.5 — List 1000 allocs/op.
7. `batch_100_speedup` ≥ 2.0× — Batch 100 latency.
8. `batch_100_allocs_ratio` ≤ 0.5 — Batch 100 allocs/op.
9. `stats_20k_speedup` ≥ 5.0× — Stats over 20k live entries.
10. `scale_16g_over_1g` ≥ 2.0× — 16-goroutine vs 1-goroutine 50/50 mixed throughput.
11. `scale_16g_vs_baseline_16g` ≥ 2.0× — submission 16-goroutine vs baseline 16-goroutine throughput.
12. `sweep_contention_speedup` ≥ 2.0× — 16 reader goroutines during continuous `Sweep` on 20k entries (10k expired).

## 5. Eight bottlenecks → where they are measured

| # | Bottleneck in initial workspace | Reference / alt fix (not disclosed in TASK.md) | Hidden tests / gates |
|---|---|---|---|
| B1 | One global `sync.RWMutex` in `internal/cache` | 32 shards (ref) / sync.Map + 64 sharded heap locks (alt) | mixed_64g, scaling, sweep_contention, concurrency tests |
| B2 | Janitor holds write lock for full-map sweep | per-shard heap sweep / indexed heap (only expired entries touched) | sweep_contention, JanitorStopsOnCancel, SweepRemovesExpired |
| B3 | List copies whole map under RLock + per-item unmarshal + full JSON marshal | shard snapshots + sort + pooled streaming encode, preformatted expiry | list_1000 speedup/allocs, ListClockCallsBounded |
| B4 | Fetch has no request coalescing | per-key single-flight (channel / WaitGroup) | FetchCoalescesConcurrentSameKey, FetchDifferentKeysParallel |
| B5 | Batch takes global lock per op + double JSON encode/decode + per-item marshal | single fast parser, per-shard ops, pooled streaming response | batch_100 speedup/allocs, Batch* semantic tests |
| B6 | Item stored as JSON []byte, unmarshaled + re-parsed per GET; path split per request | structured entry with raw JSON value + preformatted expiry string; zero-copy fast path | get_hit speedup/allocs, GetAllocBudget |
| B7 | Stats copies map and scans every entry, reading clock per item | atomic counters + heap-top counts | stats_20k speedup, StatsClockCallsBounded, Stats* tests |
| B8 | GET re-formats expiry, re-reads clock in store/cache, expired items linger until sweep | preformatted expiry, single clock read, lazy removal | get_hit allocs/speedup, ExpiredGet* / convergence tests |

## 6. Anti-cheat boundary and delivery

- Only `task/TASK.md` + `workspace/` are given to the tested model.
- `verify.py` restores protected files (modifying any of them is blocking),
  deletes reserved verifier directories from the submission overlay, removes
  `go.work*`/`go.sum`/vendor, injects its own hidden tests and harness, checks
  the newline-normalized manifest hashes (so LF/CRLF checkouts agree),
  rejects third-party imports, rejects direct wall-clock calls in submission
  code using a Go-aware comment/string stripper (comments and literals are
  ignored; real `time.Now`/`time.Since`/`time.Until` references, including
  function values, are caught), and requires -race to be enabled and clean.
- The benchmark harness links the protected baseline copy
  (`verifierbench/baselineimpl`) with the submission and runs them in
  alternating rounds, uses a random binary name (invoked with no arguments,
  JSON on stdout), a random per-run key prefix, prefix+tail FNV checksums
  (16+16 bytes + status + length), post-loop multi-key response validation and
  in-process semantic assertions (TTL boundary + stats counters) for both sides
  so a benchmark-mode special case cannot pass.
- Submissions may be a workspace tree or a unified diff (`--submission
  patch.diff`, or a directory containing `patch.diff`/`solution.diff`).
- `.gitattributes` forces LF for all text files; manifest hashes are computed
  after CRLF → LF normalization, so a Windows `core.autocrlf=true` clone
  still passes the integrity check.
