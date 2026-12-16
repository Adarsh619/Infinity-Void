# Phase 1: Rate-limit engine + gateway walking skeleton. Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A Go gateway that proxies routes to upstreams and enforces per-route GCRA limits with a local stage plus a global Valkey stage, runnable with `docker compose up`.

**Architecture:** `internal/limiter` defines `Policy`, `Decision`, `Limiter` and the pure GCRA math. `local` (in-memory) and `valkey` (Lua) both implement `Limiter`. `Tiered` chains them and applies fail-open or fail-closed. `internal/gateway` matches a route, extracts the key, calls the limiter, writes headers or a 429, and proxies with `httputil.ReverseProxy`.

**Tech Stack:** Go 1.26, `github.com/redis/go-redis/v9`, `github.com/alicebob/miniredis/v2` (unit tests only), `gopkg.in/yaml.v3`, Valkey 8, Docker Compose, GitHub Actions.

**Spec:** [`docs/02-architecture.md`](../../02-architecture.md) and [`docs/03-algorithms.md`](../../03-algorithms.md)

## Global Constraints

- Module path: `github.com/Adarsh619/infinity-void`; `go 1.26` in `go.mod`.
- Licence: Apache-2.0; every commit is signed off with `git commit -s`.
- Time in the GCRA math is microseconds held in `int64`.
- Valkey key format: `iv:{<policy>:<key>}`.
- Default store timeout: `5ms`. `fail_open` defaults to `true`.
- A deny returns HTTP `429`, the header `Retry-After: <ceil seconds, min 1>` and the body `{"error":"rate_limited","retry_after_s":N}`, with `Content-Type: application/json`.
- Phase 1 header mode is `legacy` only: `X-RateLimit-Limit`, `X-RateLimit-Remaining`, `X-RateLimit-Reset` (ceiling seconds).
- Never log raw keys. Phase 1 logs no keys at all.

## Review Focus

1. **Spoofed `X-Forwarded-For`.** A client sends a fake XFF to get a fresh bucket. It must be ignored unless the peer IP is in `trusted_proxies`. Test in Task 6.
2. **Valkey down or slow.** A request must not hang. Within about 5 ms, fail-open admits it and fail-closed returns 429. Test in Task 4.
3. **`cost` greater than `burst`.** It can never pass. Deny it with `RetryAfter` equal to the time to refill, never a negative or zero wait. Test in Task 2.
4. **Path prefix boundary.** A route `/api` must match `/api` and `/api/x`, not `/apix`. Test in Task 6.
5. **Idle-key memory growth in the local store.** Keys whose bucket is full again must be evicted by the sweep. Test in Task 3.

---

### Task 1: Repo foundation (module, licence, CI)

**Files:**
- Create: `go.mod`, `LICENSE` (Apache-2.0 full text), `.gitignore` (Go template + `/bin`), `.github/workflows/ci.yml`, `SECURITY.md`, `.github/dependabot.yml`
- Test: `internal/limiter/doc_test.go` (placeholder `TestBuild(t *testing.T){}` so CI has a package)

**Interfaces:** Produces the module path that all later tasks import.

- [ ] **Step 1:** `go mod init github.com/Adarsh619/infinity-void`, then set `go 1.26`.
- [ ] **Step 2:** In `ci.yml`, run jobs on push and pull request with `permissions: contents: read`, actions pinned by SHA, and `actions/setup-go` with `go-version-file: go.mod`. Steps: `gofmt -l . | (! grep .)`, `go vet ./...`, `go test -race -cover ./...`. Add a `golangci/golangci-lint-action` job. Add an `integration` job with a `valkey/valkey:8` service on port 6379 running `go test -race -tags=integration ./...` with `VALKEY_ADDR=localhost:6379`.
- [ ] **Step 3:** `SECURITY.md` says: report through GitHub private vulnerability reporting; only the latest release is supported. `dependabot.yml` covers gomod, github-actions and docker, weekly.
- [ ] **Step 4:** Run `go test ./...`. Expected: `ok`.
- [ ] **Step 5:** Commit: `git commit -s -m "chore: init Go module, Apache-2.0 licence, CI"`

### Task 2: GCRA core types and math

**Files:**
- Create: `internal/limiter/limiter.go`, `internal/limiter/gcra.go`
- Test: `internal/limiter/gcra_test.go`

**Interfaces:**
- Produces:
  ```go
  type Policy struct { Name string; Rate int64; Period time.Duration; Burst int64; FailOpen bool }
  func (p Policy) Validate() error // Rate>0, Period>0, Burst>=1, Name non-empty
  type Decision struct { Allowed bool; Limit int64; Remaining int64; RetryAfter, ResetAfter time.Duration }
  type Limiter interface { Allow(ctx context.Context, key string, p Policy, cost int64) (Decision, error) }
  // GCRA computes a decision; tat and now are µs. Returns the decision and the TAT to store (unchanged when denied).
  func GCRA(tat, now int64, p Policy, cost int64) (Decision, int64)
  ```

- [ ] **Step 1: Write failing tests**, table-driven, with `p := Policy{Name:"t", Rate:10, Period:time.Second, Burst:10}` (T=100_000µs, τ=1_000_000µs):
  - `TestGCRABurstThenDeny`: starting with `tat=0, now=1_000_000_000`, 10 calls with cost 1 are allowed. Remaining goes 9,8,…,0 (feed the returned TAT back in). The 11th is denied with `RetryAfter == 100ms`.
  - `TestGCRARefill`: after the 11th is denied, call again at `now+100_000`; it is allowed.
  - `TestGCRACostAboveBurst`: `cost=11` on a fresh key is denied with `RetryAfter == 100ms` (11T−τ). It must never be `<= 0`.
  - `TestGCRAResetAfter`: after one allowed request on a fresh key, `ResetAfter == 100ms`.
  - `TestPolicyValidate`: zero rate, zero period, burst 0 and empty name each return an error.
- [ ] **Step 2:** Run `go test ./internal/limiter/ -run GCRA -v`. Expected: FAIL (undefined: GCRA).
- [ ] **Step 3: Implement.** Use the formula from `docs/03-algorithms.md` exactly:
  ```go
  T := p.Period.Microseconds() / p.Rate; tau := T * p.Burst
  if tat < now { tat = now }
  newTAT := tat + T*cost; allowAt := newTAT - tau
  if allowAt > now { deny: RetryAfter = allowAt-now, Remaining 0, ResetAfter = tat-now, return old tat }
  allow: Remaining = (now-allowAt)/T, ResetAfter = newTAT-now, return newTAT
  ```
  `Limit = p.Burst`. A `cost <= 0` is treated as 1.
- [ ] **Step 4:** Run `go test ./internal/limiter/ -v`. Expected: PASS.
- [ ] **Step 5:** Commit: `feat(limiter): GCRA core types and math`

### Task 3: Local in-memory limiter

**Files:**
- Create: `internal/limiter/local/local.go`
- Test: `internal/limiter/local/local_test.go`

**Interfaces:**
- Consumes: `limiter.GCRA`, `limiter.Policy`, `limiter.Decision`
- Produces: `func New(now func() time.Time) *Local` (pass `nil` for `time.Now`); `(*Local).Allow` implements `limiter.Limiter`; `func (l *Local) Sweep() int` removes keys whose `tat <= now` and returns how many it removed; `func (l *Local) Len() int`.

- [ ] **Step 1: Write failing tests** using a fake clock:
  - `TestLocalBurst`: same as GCRA burst (10 allowed, 11th denied).
  - `TestLocalKeysIndependent`: key "a" exhausted, key "b" still allowed.
  - `TestLocalConcurrent`: 100 goroutines × 1 call on one key with burst 50 produce exactly 50 allowed (`-race`).
  - `TestLocalSweep`: 1000 keys each charged once, clock advanced 1 s, then `Sweep()==1000` and `Len()==0`.
- [ ] **Step 2:** Run. Expected: FAIL.
- [ ] **Step 3: Implement** with 64 shards of `sync.Mutex` plus `map[string]int64`, sharded by FNV-1a of the key. The internal map key is `policy.Name + "\x00" + key`. `New` does not start a goroutine; the caller runs `Sweep` on a ticker (wired in Task 7).
- [ ] **Step 4:** Run `go test -race ./internal/limiter/local/ -v`. Expected: PASS.
- [ ] **Step 5:** Commit: `feat(limiter): sharded in-memory GCRA limiter`

### Task 4: Valkey GCRA store + Tiered limiter

**Files:**
- Create: `internal/limiter/valkey/valkey.go`, `internal/limiter/valkey/gcra.lua` (`//go:embed`), `internal/limiter/tiered.go`
- Test: `internal/limiter/valkey/valkey_test.go` (miniredis), `internal/limiter/valkey/integration_test.go` (`//go:build integration`, real Valkey from `VALKEY_ADDR`), `internal/limiter/tiered_test.go`

**Interfaces:**
- Consumes: `limiter.Policy`, `limiter.Decision`, `limiter.Limiter`
- Produces:
  - `func New(c redis.UniversalClient, timeout time.Duration) *Store` implements `limiter.Limiter`. It returns an error on timeout or store failure and never panics.
  - `type Tiered struct { Local, Global limiter.Limiter }` with `func (t *Tiered) Allow(...)`. Behaviour: a local deny returns that decision without calling Global. On a Global error, if `p.FailOpen` it returns `Decision{Allowed:true, Limit:p.Burst, Remaining:-1}` with a nil error, otherwise `Decision{Allowed:false, RetryAfter:time.Second}` with a nil error. The error is reported through `OnStoreError func(error)` (an optional field).

- [ ] **Step 1: Write the Lua script.** It must match the Task 2 math, using server time:
  ```lua
  -- KEYS[1]=key ARGV: T_us, tau_us, cost
  local t = redis.call('TIME'); local now = t[1]*1000000 + t[2]
  local T, tau, cost = tonumber(ARGV[1]), tonumber(ARGV[2]), tonumber(ARGV[3])
  local tat = tonumber(redis.call('GET', KEYS[1]) or now); if tat < now then tat = now end
  local new = tat + T*cost; local allowAt = new - tau
  if allowAt > now then return {0, 0, allowAt-now, tat-now} end
  redis.call('SET', KEYS[1], new, 'PX', math.ceil((new-now)/1000))
  return {1, math.floor((now-allowAt)/T), 0, new-now}
  ```
  Use `redis.NewScript` (EVALSHA with fallback to EVAL). Build the key with `fmt.Sprintf("iv:{%s:%s}", p.Name, key)`. Wrap every call in `context.WithTimeout(ctx, timeout)`.
- [ ] **Step 2: Write failing tests:**
  - miniredis `TestValkeyBurst`: 10 allowed, then denied with `RetryAfter > 0`.
  - miniredis `TestValkeyKeyFormatAndTTL`: after one call, key `iv:{p:k}` exists with TTL > 0.
  - `TestValkeyStoreDown`: client pointed at a closed port, `Allow` returns an error within 50 ms.
  - Integration `TestValkeyRealBurst`: the same as burst, against `VALKEY_ADDR`.
  - Tiered tests with fake limiters:
    - `TestTieredLocalDenyShortCircuits`: Global call count is 0.
    - `TestTieredFailOpen` / `TestTieredFailClosed`: Global returns an error.
    - `TestTieredGlobalDeny`: Global denies.
- [ ] **Step 3:** Run `go test ./internal/limiter/... -v`. Expected: FAIL.
- [ ] **Step 4:** Implement `Store.Allow` and `Tiered.Allow` per the Interfaces above.
- [ ] **Step 5:** Run `go test -race ./internal/limiter/...` (and `-tags=integration` with `docker run -p 6379:6379 valkey/valkey:8`). Expected: PASS.
- [ ] **Step 6:** Commit: `feat(limiter): Valkey Lua GCRA store and tiered limiter with fail modes`

### Task 5: Config loading and response headers

**Files:**
- Create: `internal/config/config.go`, `internal/headers/headers.go`
- Test: `internal/config/config_test.go`, `internal/headers/headers_test.go`, `deploy/compose/gateway.yaml` (sample, also used as a test fixture)

**Interfaces:**
- Produces:
  ```go
  type Config struct { Listen string `yaml:"listen"`; ValkeyAddr string `yaml:"valkey_addr"`; StoreTimeout time.Duration `yaml:"store_timeout"`; TrustedProxies []string `yaml:"trusted_proxies"`; Routes []Route `yaml:"routes"` }
  type Route struct { PathPrefix string `yaml:"path_prefix"`; Upstream string `yaml:"upstream"`; Key string `yaml:"key"` /* "ip" | "header:<Name>" */; Policy limiter.Policy `yaml:"policy"` }
  func Load(path string) (*Config, error) // applies defaults, then validates
  func WriteLegacy(h http.Header, d limiter.Decision)
  func WriteTooMany(w http.ResponseWriter, d limiter.Decision)
  ```
  `Policy` needs yaml tags (`name, rate, period, burst, fail_open`). Add them in this task. `fail_open` is a `*bool` in YAML so a missing value can default to true, then copies into `Policy.FailOpen`.
- [ ] **Step 1: Write failing tests:**
  - `TestLoadSample`: the sample file gives 2 routes, `StoreTimeout==5ms` (default), `FailOpen==true` (default).
  - `TestLoadRejects`: no routes, a bad upstream URL, `key: "cookie"`, `trusted_proxies: ["nope"]` (not a CIDR), and a duplicate path_prefix each return an error.
  - `TestWriteLegacy`: a Decision{Limit 10, Remaining 3, ResetAfter 1500ms} gives headers `10`, `3`, `2`.
  - `TestWriteTooMany`: status 429, `Retry-After: 1` when RetryAfter is 100ms, the JSON body is as in Global Constraints, and Content-Type is JSON.
- [ ] **Step 2:** Run. Expected: FAIL.
- [ ] **Step 3:** Implement. Defaults: `listen: ":8080"`, `store_timeout: 5ms`.
- [ ] **Step 4:** Run. Expected: PASS.
- [ ] **Step 5:** Commit: `feat: YAML config with validation and rate-limit response headers`

### Task 6: Gateway handler (routing, key extraction, limiting, proxy)

**Files:**
- Create: `internal/gateway/gateway.go`, `internal/gateway/clientip.go`
- Test: `internal/gateway/gateway_test.go`, `internal/gateway/clientip_test.go`

**Interfaces:**
- Consumes: `config.Config`, `limiter.Limiter`, `headers.WriteLegacy`, `headers.WriteTooMany`
- Produces: `func New(cfg *config.Config, l limiter.Limiter) (http.Handler, error)`; `func ClientIP(r *http.Request, trusted []netip.Prefix) string`

- [ ] **Step 1: Write failing tests** with `httptest` upstreams and `local.New` as the limiter:
  - `TestRoutesToUpstream`: `/api/users` reaches upstream A with the path preserved; `/other` → 404.
  - `TestPrefixBoundary`: route `/api`; `/apix` → 404; `/api` and `/api/` → upstream.
  - `TestLongestPrefixWins`: `/api` and `/api/admin` both match `/api/admin/x`, which goes to the admin upstream.
  - `TestRateLimited`: burst 2, 3rd request → 429 with Retry-After. The upstream gets exactly 2 hits.
  - `TestHeaderKey`: `key: header:X-API-Key`; different keys get separate buckets. A missing header → 401 `{"error":"missing_api_key"}`.
  - `TestClientIPIgnoresSpoofedXFF`: peer `203.0.113.9:1234`, XFF `1.2.3.4`, no trusted proxies → `203.0.113.9`.
  - `TestClientIPTrustedXFF`: peer `10.0.0.2`, trusted `10.0.0.0/8`, XFF `1.2.3.4, 10.0.0.5` → `1.2.3.4` (the rightmost untrusted entry).
  - `TestLimiterErrorFailsOpenViaTiered`: the limiter fakes a Global error with FailOpen → 200.
- [ ] **Step 2:** Run. Expected: FAIL.
- [ ] **Step 3:** Implement. Sort routes by prefix length, descending. A route matches if `path == prefix || strings.HasPrefix(path, strings.TrimSuffix(prefix,"/")+"/")`. Use one `httputil.ReverseProxy` per route, with `Rewrite` calling `SetURL` and `SetXForwarded`. An error from `l.Allow` (not swallowed by Tiered) → 503 `{"error":"limiter_unavailable"}`. Call `WriteLegacy` on allowed responses before proxying.
- [ ] **Step 4:** Run `go test -race ./internal/gateway/ -v`. Expected: PASS.
- [ ] **Step 5:** Commit: `feat(gateway): prefix routing, client key extraction, limiting and reverse proxy`

### Task 7: Binary, Compose stack, smoke test, docs

**Files:**
- Create: `cmd/gateway/main.go`, `Dockerfile` (multi-stage, `gcr.io/distroless/static:nonroot`), `deploy/compose/docker-compose.yml`, `test/e2e/smoke_test.go` (`//go:build e2e`), `test/load/basic.js` (k6)
- Modify: `README.md` (pitch, quick start, docs index link), `docs/README.md`

**Interfaces:** Consumes everything above. `main` flags: `-config path` (default `/etc/infinity-void/gateway.yaml`).

- [ ] **Step 1: Write the failing e2e test** `TestSmoke`, against `GATEWAY_URL` (default `http://localhost:8080`): 20 rapid `GET /api/echo` with burst 10 give `200` 10 times and `429` at least once, and a 429 carries `Retry-After`.
- [ ] **Step 2: Implement `main`.**
  - Load the config, then build `redis.NewClient` and `valkey.New(client, cfg.StoreTimeout)`.
  - Wrap it as `Tiered{Local: local.New(nil), Global: store}`; run a `Sweep` ticker every 30 s.
  - Set server timeouts: `ReadHeaderTimeout 5s`, `ReadTimeout 30s`, `WriteTimeout 60s`, `IdleTimeout 120s`, `MaxHeaderBytes 1<<20`.
  - Shut down gracefully on SIGINT/SIGTERM, with a 10 s drain.
  - Log with `slog` as JSON, startup info only.
  - Shortcut: the local stage uses the same policy as the global one, so local denies only fire once a key has already used its whole global burst on that node. Revisit with a separate local policy in Phase 2.
- [ ] **Step 3: Compose file:** services `valkey` (`valkey/valkey:8`), `echo` (`hashicorp/http-echo -text=ok`), and `gateway` (build ., mounts `gateway.yaml`, port 8080, depends_on valkey).
- [ ] **Step 4:** Run `docker compose -f deploy/compose/docker-compose.yml up -d --build`, then `go test -tags=e2e ./test/e2e/ -v`. Expected: PASS.
- [ ] **Step 5:** k6 `basic.js`: `constant-arrival-rate`, 500 req/s for 30 s; thresholds `http_req_duration{expected_response:true}: p(99)<50`. Run `k6 run test/load/basic.js` and record p50/p99 in `docs/05-pipelines.md` under "Results".
- [ ] **Step 6:** Commit: `feat: gateway binary, compose stack, e2e smoke and k6 baseline`
