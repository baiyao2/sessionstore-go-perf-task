# Source and license

## Third-party source: patrickmn/go-cache

| Field | Value |
|---|---|
| Project | `github.com/patrickmn/go-cache` |
| URL | https://github.com/patrickmn/go-cache |
| License | MIT (Copyright (c) 2012-2019 Patrick Mylund Nielsen and the go-cache contributors) |
| Commit used | `46f407853014144407b6c2ec7ccc76bf67958d93` (2019-10-04, "Fix incorrect key in concurrent benchmarks") |
| Files consulted | `cache.go`, `LICENSE`, `CONTRIBUTORS` (cloned at task build time) |
| Files adapted | `workspace/internal/cache/cache.go` (initial workspace) and, in the reference/alt solutions, the same path rewritten with new internals |

`sharded.go` and `cache_test.go` from go-cache were **not** copied into this
repository; `sharded.go` was only read as background on why a single global
lock hurts concurrency.

### What was adapted from go-cache

The initial workspace `internal/cache/cache.go` keeps go-cache's original
copyright header and its core shape (a `sync.RWMutex`-guarded `map[string]Item`
with optional expiration and a background sweeper), with these modifications:

1. Item payloads are `[]byte` (JSON-encoded session records) instead of
   `interface{}`.
2. All time decisions go through the injected `clock.Clock` interface instead
   of calling `time.Now` directly.
3. The API is trimmed to `Set`, `Get`, `TouchExpire`, `Delete`, `Items`,
   `DeleteExpired`; unused go-cache helpers (`Add`, `Replace`, `Increment`,
   `Flush`, `SaveFile`, sharding, callbacks) were removed.
4. The janitor lives in `internal/store` (`StartJanitor`) and calls `Sweep`.

The reference solution (`solution/internal/cache/cache.go`) and the
alternative solution (`verifier/alt_solution/internal/cache/cache.go`) are
rewrites of this cache with new data structures (sharded maps + per-shard
expiry heaps; sync.Map + sharded indexed heaps). They retain the go-cache
attribution comment in the file header; the rest of their code is original.

### Original work

All other files in this repository — the sessionstore HTTP service, session
store layer, injectable clock, public tests, hidden tests, benchmark harness,
verifier script, reference solution, alt_solution, adversarial examples,
documentation and task statement — are original work created for this task
package and released under the MIT License (see `LICENSE`).

## License coverage

The MIT License in `LICENSE` (which includes both the go-cache copyright
notice and the 2026 sessionstore-go-perf-task copyright notice) permits use,
copying, modification, distribution, sublicensing and sale, including use of
the materials for AI model training and evaluation, and permits rewriting and
adaptation. `NOTICE` repeats the attribution and modification summary for
redistribution.

## Data, privacy and credentials

- No real user data, production logs, cookies, session tokens, API keys,
  passwords or personal information are included. All session ids and values
  are synthetic (`seed-000001`, `{"n":1}`, etc.).
- The service uses no external services, databases or network calls; Go
  dependencies are standard library only (`go.mod` has no `require`).
- `verify.py` uses only the Python 3 standard library.
- The reference loader in `cmd/sessionstore/main.go` is a deterministic
  in-process stub; no real backend is contacted.
