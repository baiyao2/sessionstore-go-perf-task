# 任务：优化 sessionstore 会话缓存微服务性能

> 类型：性能优化（Go 微服务）· 难度：专家（8 类相互耦合的性能瓶颈，跨 HTTP 层、存储层与缓存核心；仅标准库）
> 环境：Go 1.27+（仅标准库，零第三方依赖，离线可跑）；`-race` 需要本机有 gcc/clang

## 背景

`sessionstore` 是一个用 Go 写的会话缓存微服务，给网关和业务服务提供会话读写、TTL 管理、批量操作、前缀列表、统计和并发 fetch 加载能力。代码在 `workspace/`，当前版本功能正确、公开测试全部通过，但在压测中暴露出一组性能问题。

你的任务是在**不改变 HTTP 契约、导出 API 签名、TTL/淘汰/统计语义与并发正确性**的前提下完成性能优化，达到下面的性能契约，并保证公开测试与未公开的验收测试（含 `-race`）全部通过。

## 运行

```bash
cd workspace
go vet ./...
go test ./...            # 公开回归测试（当前全部通过）
go test -race ./...      # 竞态检测
go run ./cmd/sessionstore -addr :8080 -default-ttl 60s -janitor-interval 1s -seed 100
```

## HTTP 契约（必须保持）

所有 JSON 响应带 `Content-Type: application/json`（可带 `; charset=utf-8` 参数）。会话 id 必须匹配 `^[A-Za-z0-9._:-]{1,64}$`，否则返回 400 `{"error":"invalid_id"}`；路径段 `batch` 保留给批量接口。

会话值 `value` 可以是任意合法 JSON 值（对象、数组、字符串、数字、布尔、null），服务原样保存并以 JSON 返回。

`expires_at` 为 UTC 的 RFC3339Nano 字符串（如 `2026-01-02T03:04:05.1Z`）；永不过期时为 `""`。

TTL 规则（`ttl_ms`）：
- `-1`：永不过期（`expires_at` 为 `""`）；
- `0`：使用服务端默认 TTL（`store.Options.DefaultTTL`，服务启动参数 `-default-ttl`，默认 60s；若 `Options.DefaultTTL <= 0` 则回退到 `store.FallbackTTL`（60s））；
- `> 0`：在 `ttl_ms` 毫秒后过期；
- 合法范围：`-1` 或 `0..315360000000`（10 年）；其余返回 400 `{"error":"invalid_ttl"}`。

过期判定：`now >= expires_at` 即过期（`now` 必须来自注入的 `clock.Clock`）。过期条目对所有读路径都等同于不存在。

请求体上限 65536 字节；超过返回 413 `{"error":"body_too_large"}`。JSON 格式错误或字段类型错误返回 400 `{"error":"invalid_body"}`。

### 端点

| 方法与路径 | 请求体 | 成功响应 | 说明 |
|---|---|---|---|
| `PUT /v1/sessions/{id}` | `{"value":<json>,"ttl_ms":<int>}`（`ttl_ms` 可省略，按 0 处理） | 200 `{"id":id,"expires_at":"..."}` | 写入或覆盖（覆盖重置值与 TTL）；缺少 `value` 字段 → 400 `invalid_value`；成功一次 `sets+1` |
| `GET /v1/sessions/{id}` | 无 | 200 `{"id":id,"value":<json>,"expires_at":"..."}` | 不存在或已过期 → 404 `not_found`；每次合法请求 `gets+1`，命中 `hits+1`，未命中 `misses+1` |
| `DELETE /v1/sessions/{id}` | 无 | 204，无响应体 | 删除不存在的 id 也返回 204；不计入统计 |
| `POST /v1/sessions/{id}/touch` | `{"ttl_ms":<int>}`（空 body 等价 `{}`，按 0 处理） | 200 `{"id":id,"expires_at":"..."}` | 不存在或已过期 → 404 `not_found`；按新 TTL 重算过期时间；不改 `gets/hits/misses/sets` |
| `POST /v1/sessions/{id}/fetch` | `{"ttl_ms":<int>,"loader_ms":<int>}`（空 body 等价 `{}`） | 200 `{"value":<json>,"loaded":<bool>,"expires_at":"..."}` | 命中返回缓存值且 `loaded=false`；未命中调用注入的 `Loader`，成功后按 `ttl_ms` 写入并返回 `loaded=true`；`loader_ms` 合法范围 0..5000，否则 400 `invalid_loader_ms`；loader 失败 → 502 `loader_failed`（失败结果不缓存）；**同 key 并发未命中只允许触发一次 loader，其余并发请求等待并拿到同一结果，其中恰好一个响应 `loaded=true`**；不同 key 的加载不得相互串行；fetch 不计入 `gets/hits/misses/sets` |
| `POST /v1/sessions/batch` | `{"ops":[{"op":"get"|"set"|"delete","id":...,"value":...,"ttl_ms":...}]}` | 200 `{"results":[...]}` | 按数组顺序执行，结果与 ops 一一对应；单项失败不中断后续项；`ops` 缺失或为 `null` → 400 `invalid_body`；`ops` 为空数组 → 200 `{"results":[]}`；`ops` 超过 1000 项 → 400 `too_many_ops`；批量操作不计入 `gets/hits/misses/sets` |
| `GET /v1/sessions?prefix=&limit=` | 无 | 200 `{"items":[{"id","value","expires_at"},...]}` | 只返回未过期条目；按 id 升序（字节序）；`prefix` 过滤（空前缀=全部）；`limit` 省略/空/0 返回全部，`>0` 截取前 limit 项；`limit` 非整数、<0 或 >10000 → 400 `invalid_limit`；无匹配返回 `{"items":[]}` |
| `GET /v1/stats` | 无 | 200 `{"items":int,"expired":int,"evictions":int64,"gets":int64,"sets":int64,"hits":int64,"misses":int64}` | 口径见下 |
| `GET /healthz` | 无 | 200 `{"status":"ok"}` | |

其他情况：未知路径 → 404 `{"error":"not_found"}`；已知路径但方法不对 → 405 `{"error":"method_not_allowed"}`（例如 `POST /v1/sessions/{id}`、`GET /v1/sessions/batch`、`PUT /v1/sessions/{id}/touch`、`PUT /v1/sessions/batch`、`DELETE /v1/sessions`、`POST /v1/sessions/`）；`GET /v1/sessions/` 视为空 id，返回 400 `invalid_id`。

### batch 结果格式

- `get` 成功：`{"op":"get","id":id,"ok":true,"value":<json>,"expires_at":"..."}`；失败：`{"op":"get","id":id,"ok":false,"error":"not_found"|"invalid_id"}`
- `set` 成功：`{"op":"set","id":id,"ok":true,"expires_at":"..."}`；失败 error 为 `invalid_id` / `invalid_value` / `invalid_ttl`（校验顺序：id → value → ttl）
- `delete` 成功：`{"op":"delete","id":id,"ok":true}`；失败 error 为 `invalid_id`
- 未知 `op`：`{"op":op,"id":id,"ok":false,"error":"invalid_op"}`
- 同一批量内对同一 id 的多次操作按顺序生效（例如先 set 再 set 再 get，get 返回第二次的值）。

### stats 口径（精确值，验收测试逐项断言）

- `gets`：`GET /v1/sessions/{id}` 合法请求次数（含命中与未命中）。
- `hits`：其中返回 200 的次数。
- `misses`：其中返回 404 的次数（不存在或已过期）。
- `sets`：`PUT /v1/sessions/{id}` 成功（200）次数。
- `items`：当前未过期（live）的会话数。
- `expired`：当前已过期但尚未被清除的会话数。过期条目一旦被清除（后台清理或读路径清除均可），就从 `expired` 移出并计入 `evictions`。
- `evictions`：累计因过期被清除的会话数（每条最多计一次；覆盖写入、主动删除不计入）。
- `Stats()` 调用本身不得改变任何计数，也不得把过期条目算进 `items`。
- 后台清理（`Sweep` / janitor）完成后，所有实现必须得到一致的结果：`expired == 0`，`evictions` 等于累计被清除的过期条目数，重复清理不重复计数。

### 导出 API（必须保持签名与语义，公开测试与验收测试直接调用）

```go
package store

type Loader func(ctx context.Context, id string, loaderMS int) (json.RawMessage, error)

type Options struct {
    DefaultTTL time.Duration
    Loader     Loader
}

type Session struct {
    ID        string
    Value     json.RawMessage
    ExpiresAt time.Time
}

type Stats struct {
    Items     int   `json:"items"`
    Expired   int   `json:"expired"`
    Evictions int64 `json:"evictions"`
    Gets      int64 `json:"gets"`
    Sets      int64 `json:"sets"`
    Hits      int64 `json:"hits"`
    Misses    int64 `json:"misses"`
}

type BatchOp struct { Op string; ID string; Value json.RawMessage; TTLMS int }
type BatchResult struct { Op string; ID string; OK bool; Error string; Value json.RawMessage; ExpiresAt string }

var ErrNotFound, ErrInvalidID, ErrInvalidTTL, ErrInvalidValue, ErrInvalidLoaderMS, ErrLoaderFailed error
const MaxTTLMS, MaxLoaderMS, MaxListLimit, MaxBatchOps, FallbackTTL

func New(clk clock.Clock, opts Options) *Store
func ValidID(id string) bool
func ValidTTL(ttlMS int) bool
func (s *Store) Put(id string, value json.RawMessage, ttlMS int) (time.Time, error)
func (s *Store) Get(id string) (Session, error)
func (s *Store) Delete(id string) error
func (s *Store) Touch(id string, ttlMS int) (time.Time, error)
func (s *Store) Fetch(ctx context.Context, id string, ttlMS, loaderMS int) (Session, bool, error)
func (s *Store) List(prefix string, limit int) []Session
func (s *Store) Stats() Stats
func (s *Store) Sweep() int
func (s *Store) StartJanitor(ctx context.Context, interval time.Duration)
func (s *Store) ApplyBatch(ops []BatchOp) []BatchResult
```

```go
package httpapi

const MaxBodyBytes = 64 * 1024
func New(st *store.Store) http.Handler
```

```go
package clock

type Clock interface{ Now() time.Time }
type Real struct{}
func (Real) Now() time.Time
type Fake struct{ ... }
func NewFake(t time.Time) *Fake
func (f *Fake) Now() time.Time
func (f *Fake) Advance(d time.Duration)
func (f *Fake) Set(t time.Time)
func (f *Fake) Calls() int64
func (f *Fake) ResetCalls()
```

## 约束

- **不得修改**（验收时会被还原为初始版本，且任何修改都会直接判不通过）：`go.mod`、`LICENSE`、`NOTICE`、`cmd/sessionstore/main.go`、`internal/clock/clock.go`、`internal/store/store_test.go`、`internal/httpapi/server_test.go`。
- **允许修改**：`internal/cache/`、`internal/store/`、`internal/httpapi/` 的非测试代码，以及新增内部包/文件/测试；可重构内部实现，只要导出 API 与 HTTP 行为不变。
- **不得引入第三方依赖**（只用标准库；`go.mod` 不得新增 `require`）。
- **业务时间只走注入时钟**：非测试代码中不得直接调用 `time.Now()`（也不得用 `time.Since`/`time.Until` 做业务判断）；注释和字符串字面量里出现这些名字不算违规，直接引用（含函数值）算违规并直接判不通过。
- 代码须通过 `gofmt`、`go vet ./...`、`go test ./...`、`go test -race ./...`（无 `DATA RACE`，不得 panic）。
- 并发不变量：任何并发组合下不得返回过期值、不得 panic、不得出现 `DATA RACE`；`GET` 返回的 `value` 必须是某次已成功写入的完整值；`gets == hits + misses`。
- 不得修改验收器、隐藏测试或基准 harness（它们不在 `workspace/` 中，验收时会注入受保护副本）。

## 压测中观察到的现象

1. **并发混合读写吞吐低**：goroutine 越多吞吐越差；写操作会明显拖慢同时进行的读操作。
2. **周期性清理造成延迟尖刺**：清理触发时其他会话的读写请求被阻塞，条目越多阻塞越久。
3. **List 随条目数线性变慢且阻塞其他请求**：1000+ 会话时 List 延迟高，执行期间其他请求明显变慢。
4. **fetch 缓存击穿**：同一个 key 100 并发未命中时，loader 被调用 100 次，后端被打爆。
5. **batch 退化为逐项执行**：100 项批量耗时约等于单项 × 100，分配数很高。
6. **每次 GET 分配高**：单次 GET 命中路径的 `allocs/op` 约为 11（初始版实测），GC 压力大；性能契约 P2 要求 `allocs/op ≤ 6` 且不超过初始版 50%。
7. **Stats 拖慢主路径**：高频调用 Stats 时，其耗时与单次调用读取注入时钟的次数都随会话总数线性增长，并阻塞其他请求。
8. **过期会话回收滞后**：过期会话在被清理前一直占用内存（统计中表现为 `expired`）；单次 GET 命中路径会多次读取注入时钟（可用 `clock.Fake.Calls()` 观测），P2 对 GET 的耗时与分配有明确预算。

## 性能契约（验收器测量）

验收器会在**同一台机器、同一次运行内**把初始 `workspace`（baseline）与你的提交版编译进同一个受保护的基准 harness，每个基准交替运行 baseline 与提交版轮次（轮次顺序也交替），取各自中位数，机器负载波动对两边影响一致（每次运行随机 key 前缀、固定 `GOMAXPROCS` 与 `GOGC`，顺序基准预热后跑 3 轮、并行基准跑 5 轮取中位数；基准循环校验响应状态与内容校验和，循环后抽样校验响应并做 TTL/统计语义断言；基准不带 `-race`）。所有阈值都是相对初始版本的比值，不写死绝对 ns/op：

| # | 指标 | 要求 |
|---|---|---|
| P1 | 混合读写吞吐（64 goroutine，70% GET / 30% PUT，10k keys，200ms × 5 轮） | 提交版 ÷ 初始版 ≥ 2.0× |
| P2 | GET 命中（10k keys 轮询，单请求 `allocs/op` 与耗时） | `allocs/op` ≤ 初始版 50%，且 `allocs/op ≤ 6`；耗时加速 ≥ 2.0× |
| P3 | List 1000 项（`GET /v1/sessions`） | 耗时加速 ≥ 2.0×；`allocs/op` ≤ 初始版 50% |
| P4 | Batch 100 项（40 get + 50 set + 10 get 缺失） | 耗时加速 ≥ 2.0×；`allocs/op` ≤ 初始版 50% |
| P5 | Stats（20k 未过期条目，单次 `GET /v1/stats`） | 耗时加速 ≥ 5.0×；`Store.Stats()` 的注入时钟读取次数 ≤ 4 |
| P6 | 并发扩展性（50% GET / 50% PUT 混合负载，1 / 4 / 16 goroutine） | 提交版 16 goroutine ÷ 1 goroutine 吞吐 ≥ 2.0×，且提交版 16 goroutine 吞吐 ÷ 初始版 16 goroutine 吞吐 ≥ 2.0× |
| P7 | 清理期间读吞吐（20k 条目含 10k 过期；16 个读 goroutine + 1 个持续调用 `Sweep` 的 goroutine） | 提交版读吞吐 ÷ 初始版 ≥ 2.0× |
| P8 | Fetch 同 key 并发未命中（50 并发，loader 注入计数） | loader 调用次数 == 1；恰好 1 个 `loaded=true`；所有响应值一致；不同 key 并发不串行 |
| P9 | 隐藏语义测试（TTL 边界、统计口径、List/Batch/错误码、并发不变量等） | 全部通过 |
| P10 | 公开回归 + `go vet` + `go test -race` | 全部通过且无 `DATA RACE` |

提示：确定性计数器（loader 调用次数、注入时钟读取次数、`allocs/op`）与相对加速比双轨判定；性能门槛只按上表数值判定，未列出的微优化不影响通过与否。

## 交付

- 修改后的 `workspace/` 文件（覆盖到初始工作区），或一个 unified diff（`patch.diff`，路径相对 `workspace/` 根目录，例如 `internal/store/store.go`）；两者任选其一。
- 验收：`python verifier/verify.py --submission <目录或 patch.diff>` 一键运行公开回归、隐藏语义测试、`-race`、基准对比与反作弊检查；全部 Blocking 门槛通过才算完成。部分优化、跳过语义、修改受保护文件、直接调用墙钟、硬编码响应均不通过。
