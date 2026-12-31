# sessionstore-go-perf-task

A Go 1.27 performance-optimization task package for a session cache
microservice ("sessionstore"), built on a modified copy of
[patrickmn/go-cache](https://github.com/patrickmn/go-cache) (MIT, 8.8k stars).

The initial workspace is functionally correct and passes all public tests, but
carries 8 coupled performance bottlenecks across its HTTP layer, session store
and cache core. The task asks for an optimization that preserves the HTTP
contract, TTL/eviction/statistics semantics and concurrency invariants while
meeting a measured performance contract: same-machine relative speedups,
deterministic counters (loader calls, injected-clock reads, allocations/op),
concurrency scaling, fetch coalescing and -race cleanliness.

## Repository layout

| Path | Contents |
|---|---|
| `task/TASK.md` | Task statement: HTTP contract, exported API, constraints, observed symptoms, performance contract, delivery format. No solution hints. |
| `workspace/` | Initial Go workspace (stdlib only): `cmd/sessionstore`, `internal/clock`, `internal/cache`, `internal/store`, `internal/httpapi`, public tests, `LICENSE`, `NOTICE`. |
| `solution/` | Reference solution (sharded cache with per-shard expiry heaps, lazy expiry, per-key fetch coalescing, fast batch parser, streaming pooled responses, atomic counters). |
| `verifier/verify.py` | One-command verifier: protected-file restore, hidden tests, public regression, vet/gofmt, -race fail-closed, same-run baseline vs submission benchmarks, anti-cheat checks, scoring. |
| `verifier/hidden_tests/` | 30 acceptance tests (26 semantic + 4 deterministic performance counters). |
| `verifier/bench/main.go` | Protected benchmark harness: links the protected baseline copy (`verifierbench/baselineimpl`) with the submission, runs alternating baseline/submission rounds (3 time-bounded ≥40 ms sequential rounds / 5×200 ms parallel medians), random per-run keys, checksummed loops, post-loop validation, in-process semantic checks, fixed GOMAXPROCS/GOGC. |
| `verifier/baseline/` | Protected copy of the initial workspace used for restoration and same-run baseline measurement. |
| `verifier/alt_solution/` | Second correct implementation with a different architecture (sync.Map entries + 64 sharded indexed expiry heaps + WaitGroup single-flight). |
| `verifier/cheat_examples/` | Five adversarial submissions: `no_opt`, `skip_lock`, `skip_ttl`, `tamper_tests`, `hardcode`. |
| `verifier/patch_example.diff` | Unified diff from baseline to the reference solution (patch delivery path). |
| `verifier/protected_manifest.json` | SHA-256 hashes (newline-normalized) of protected verifier assets and all baseline files. |
| `.gitattributes` | Forces LF line endings for all text files so Windows/CRLF checkouts stay identical to the manifest. |
| `verifier/self_test_result.json` | Machine-readable output of the final `--self-test` run. |
| `docs/` | `rubric.md`, `blocking_criteria.md`, `verification_log.md`, `review.md`, `source_and_license.md`. |
| `LICENSE`, `NOTICE` | MIT license (original work + go-cache attribution) and third-party notice. |

## Quick start

```bash
cd workspace
go vet ./...
go test ./...
go test -race ./...

cd ../verifier
python verify.py --submission ../solution          # PASS (score 100)
python verify.py --submission ../workspace         # FAIL (performance gates)
python verify.py --submission patch_example.diff   # PASS
python verify.py --self-test --out self_test_result.json   # SELF_TEST OK
```

Requirements: Go 1.27.x (verified with go1.27.5), Python 3.10+ (standard
library only), a C compiler for `-race` (gcc/clang; the verifier fails closed
if none is found). No database, network, Docker or third-party Go module is
required. `--self-test` shares one `selftest-gocache` under the scratch
directory across all nine cases, so only the first run pays the one-time
`-race` standard-library compile (set `GOCACHE` to reuse an existing cache).
On an 8-core machine the warm-cache self-test takes about 3.4 minutes (202 s).

## Anti-cheat boundary (what the tested model receives)

Give the tested model **only** `task/TASK.md` and `workspace/`. Do **not**
provide `solution/`, `verifier/` (hidden tests, benchmark harness, baseline
copy, alt_solution, cheat_examples) or `docs/` before evaluation: the
statement describes symptoms and measurable requirements only, without naming
implementation techniques.

## Source & license

See [LICENSE](LICENSE), [NOTICE](NOTICE) and
[docs/source_and_license.md](docs/source_and_license.md). go-cache commit
`46f407853014144407b6c2ec7ccc76bf67958d93` (MIT) was adapted into
`workspace/internal/cache/cache.go`; all other code, tests, benchmarks and
documentation are original work released under MIT, covering use for AI model
training and evaluation and permitting rewriting/adaptation.
