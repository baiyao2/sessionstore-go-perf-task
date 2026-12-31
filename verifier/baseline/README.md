# sessionstore workspace

Go 1.27 session cache microservice (stdlib only), built on an in-memory TTL
cache adapted from [patrickmn/go-cache](https://github.com/patrickmn/go-cache)
(MIT, see `LICENSE` and `NOTICE`).

## Commands

```bash
go vet ./...
go test ./...
go test -race ./...
go run ./cmd/sessionstore -addr :8080 -default-ttl 60s -janitor-interval 1s -seed 100
```

## Layout

| Path | Role |
|---|---|
| `cmd/sessionstore/main.go` | HTTP server entry point and flags |
| `internal/clock/clock.go` | Injectable clock (`Real`, `Fake`) used for all TTL decisions |
| `internal/cache/cache.go` | In-memory TTL cache adapted from go-cache (MIT) |
| `internal/store/store.go` | Session storage layer and exported API |
| `internal/httpapi/server.go` | HTTP routing and handlers |
| `internal/store/store_test.go`, `internal/httpapi/server_test.go` | Public regression tests |

## HTTP contract (summary; full contract in `../task/TASK.md`)

- `PUT /v1/sessions/{id}` `{"value":<json>,"ttl_ms":<int>}` → 200 `{"id","expires_at"}`
- `GET /v1/sessions/{id}` → 200 `{"id","value","expires_at"}` or 404 `{"error":"not_found"}`
- `DELETE /v1/sessions/{id}` → 204
- `POST /v1/sessions/{id}/touch` `{"ttl_ms":<int>}` → 200 `{"id","expires_at"}`
- `POST /v1/sessions/{id}/fetch` `{"ttl_ms":<int>,"loader_ms":<int>}` → 200 `{"value","loaded","expires_at"}`
- `POST /v1/sessions/batch` `{"ops":[...]}` → 200 `{"results":[...]}`
- `GET /v1/sessions?prefix=&limit=` → 200 `{"items":[...]}`
- `GET /v1/stats` → 200 `{"items","expired","evictions","gets","sets","hits","misses"}`
- `GET /healthz` → 200 `{"status":"ok"}`

Session ids match `^[A-Za-z0-9._:-]{1,64}$` (`batch` is reserved by the batch
route). `expires_at` is RFC3339Nano UTC, or `""` for sessions that never
expire. An entry is expired when `now >= expires_at` using the injected clock.

## Do not modify

`go.mod`, `LICENSE`, `NOTICE`, `cmd/sessionstore/main.go`,
`internal/clock/clock.go`, `internal/store/store_test.go`,
`internal/httpapi/server_test.go`. The verifier restores these files before
running.
