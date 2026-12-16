# Phase 2b: Hot reload and observability. Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Also load `andrej-karpathy-skills:karpathy-guidelines`. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Operators can change routes, policies and API keys on SIGHUP without a restart. Every request is counted in Prometheus metrics and written to a privacy-safe access log, and traces are available on opt-in.

**Architecture:**
- **New package `obs`:** owns the metric instruments and IP truncation.
- **Gateway:** records one outcome per request through `obs.Metrics`, and writes an access line through a `*slog.Logger`.
- **New package `app`:** builds the handler from config files and swaps it atomically on `Reload()`. Limiter state is shared across reloads.
- **`cmd/gateway`:** adds the metrics listener, the SIGHUP loop and the opt-in OTLP tracing.

**Tech Stack:**
- Go 1.27 with `sync/atomic`.
- OpenTelemetry: `go.opentelemetry.io/otel`, `otel/sdk/metric`, `otel/exporters/prometheus` with `github.com/prometheus/client_golang`, and `otel/sdk/trace` with `otel/exporters/otlp/otlptrace/otlptracehttp`.
- `go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp` for tracing.
- Pin every module at its latest release and record the versions in `go.mod`.

**Spec:** [`docs/superpowers/specs/2026-12-16-phase2-design.md`](../specs/2026-12-16-phase2-design.md) (the "2b behaviour" section, assumptions 7–13, the metrics table and the access log fields).

## Global Constraints

- **Metric names and labels:** exactly as in the spec table.
  - `outcome` ∈ {`allowed`, `rate_limited`, `preauth_limited`, `unauthorized`, `bad_request`, `no_route`, `limiter_error`}.
  - `route` is the matched path prefix, or `none`. Never the request path.
- **Access log:** never contains an API key, a hash, a query string or a full IP. Client IPs are truncated to /24 (IPv4) or /48 (IPv6).
- **Metrics listener:** metrics are served **only** on `metrics_listen`, never on `listen`. `metrics_listen: ""` (the default) means metrics are off. The Compose stack publishes it on `127.0.0.1` only.
- **Reload:** reload is all-or-nothing and keeps limiter state. `listen`, `valkey_addr`, `store_timeout` and `metrics_listen` need a restart.
- **Tracing:** on only when `OTEL_EXPORTER_OTLP_ENDPOINT` is set.
- **Git:**
  - One branch per task, with commits made using `-s` and the `Co-Authored-By` trailer.
  - **Ask the owner before every commit, push and merge.**
  - Before merging, re-check every check. If any is failing or the state is not `CLEAN`, stop and report.

## Review Focus

1. **A reload during in-flight requests.** No request may see a half-applied config. Task 3, `TestHandlerSwapRace`: concurrent `ServeHTTP` and `Reload` under `-race`.
2. **A broken `keys.yaml` on reload.** The old keys keep working, and the failure is counted. Task 3, `TestReloadBadKeysKeepsOld`.
3. **Path spraying versus metric cardinality.** Unmatched paths must record `route="none"`, never the raw path. Task 2, `TestMetricsUnmatchedRouteIsNone`.
4. **A burst of SIGHUPs.** Concurrent `Reload` calls are serialized and the last one wins, with no panic. Task 3, `TestConcurrentReloads`.
5. **Secrets in logs.** The access log must not contain the `X-API-Key` value or the full client IP. Task 2, `TestAccessLogRedaction`.

---

### Task 1: `obs`: metric instruments and IP truncation

**Files:**
- Create: `internal/obs/obs.go`
- Test: `internal/obs/obs_test.go`

**Interfaces:**
- Produces:
  ```go
  type Metrics struct{ /* OTel instruments */ }
  func NewMetrics(mp metric.MeterProvider) (*Metrics, error)
  func (m *Metrics) Request(ctx context.Context, route, outcome string)
  func (m *Metrics) LimiterDuration(ctx context.Context, route string, d time.Duration)
  func (m *Metrics) StoreError(ctx context.Context)
  func (m *Metrics) FailOpen(ctx context.Context, route string)
  func (m *Metrics) Reload(ctx context.Context, ok bool)
  func TruncateIP(ip string) string
  ```
  - A nil `*Metrics` is valid, and all its methods are no-ops. Tests and optional wiring rely on this.
  - Outcome constants: `OutcomeAllowed`, `OutcomeRateLimited`, `OutcomePreauthLimited`, `OutcomeUnauthorized`, `OutcomeBadRequest`, `OutcomeNoRoute`, `OutcomeLimiterError`, with exactly the spec's strings.

- [ ] **Step 1: Write failing tests.** Use `sdkmetric.NewManualReader()` behind a `sdkmetric.NewMeterProvider` and read results with `reader.Collect`:
  - `TestRequestCounter`: two `Request(ctx,"/api","allowed")` calls and one `Request(ctx,"none","no_route")`. `iv_requests_total` must have the data points `{route=/api,outcome=allowed}=2` and `{route=none,outcome=no_route}=1`.
  - `TestOtherInstruments`: one call each to `LimiterDuration`, `StoreError`, `FailOpen` and `Reload(true)`. The metrics `iv_limiter_duration_seconds` (a histogram with count 1), `iv_store_errors_total=1`, `iv_fail_open_total{route}=1` and `iv_config_reloads_total{result=success}=1` must all exist.
  - `TestNilMetricsIsNoop`: calling every method on `(*Metrics)(nil)` must not panic.
  - `TestTruncateIP`: a table of inputs and expected outputs:
    - `203.0.113.9` → `203.0.113.0/24`
    - `2001:db8:abcd:12::1` → `2001:db8:abcd::/48`
    - `::ffff:203.0.113.9` → `203.0.113.0/24`
    - `not-an-ip` → `unknown`
- [ ] **Step 2:** Run `go test ./internal/obs/`. Expected: FAIL (undefined).
- [ ] **Step 3: Implement.** Seconds must be a float64 histogram with unit `s`. Build `TruncateIP` with `netip.ParseAddr`, then `Unmap`, then `Prefix(24|48)`.
- [ ] **Step 4:** Run `go test -cover ./internal/obs/`. Expected: PASS, coverage ≥ 95%.
- [ ] **Step 5:** Ask the owner, then commit: `feat(obs): request/limiter/reload metrics and IP truncation`

### Task 2: Gateway: per-request outcome, metrics and access log

**Files:**
- Modify: `internal/gateway/gateway.go`
- Create: `internal/gateway/observe_test.go`

**Interfaces:**
- Consumes: `obs.Metrics`, `obs.TruncateIP` and the outcome constants (Task 1).
- Produces: two new `Options` fields, both nil-safe:
  - `Metrics *obs.Metrics`
  - `AccessLog *slog.Logger` (nil means no access log)

- [ ] **Step 1: Write failing tests**, using a ManualReader for metrics and an `slog.NewJSONHandler` writing to a `bytes.Buffer` for the log:
  - `TestMetricsOutcomes`: a table of request → `outcome`:
    - 200 → `allowed`
    - 429 → `rate_limited`
    - pre-auth 429 → `preauth_limited`
    - 401 → `unauthorized`
    - `bad_path` 400 → `bad_request`
    - `/nope` → `no_route`
    - limiter error 503 → `limiter_error`

    Each row checks the matching `iv_requests_total{outcome}` data point.
  - `TestMetricsUnmatchedRouteIsNone`: 50 distinct random unmatched paths must produce exactly one series, `route="none"`.
  - `TestFailOpenCounted`: a `Tiered` whose global stage fails, with `FailOpen: true`. One request must give `iv_fail_open_total{route="/api"}=1` and a 200.
  - `TestAccessLogLine`: a 200 on an `api_key` route writes one JSON line. Its fields are `method=GET`, `path=/api` (with any `?x=1` stripped), `route=/api`, `status=200`, `outcome=allowed`, `client=203.0.113.0/24`, `key_id=k-a`, and `duration_ms >= 0`.
  - `TestAccessLogRedaction`: the output must not contain the plaintext key, `203.0.113.9`, `testHasher.Sum(keyA)`, or the query string value.
  - `TestNoObservabilityByDefault`: with nil `Metrics` and nil `AccessLog`, existing behaviour is unchanged. The existing tests already cover this; add one smoke request.
- [ ] **Step 2:** Run. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - Wrap the `ResponseWriter` to capture the status.
  - Decide the outcome once, at each existing return point.
  - Emit the metric and the access log line from a single `defer`.
  - Time only the route limiter call with `LimiterDuration`.
  - Count fail-open when `d.Allowed && d.Remaining < 0`.
- [ ] **Step 4:** Run `go test -cover ./internal/gateway/`. Expected: PASS, coverage ≥ 94%.
- [ ] **Step 5:** Ask, then commit: `feat(gateway): per-request outcome metrics and redacted access log`

### Task 3: `app`: build from files, atomic reload

**Files:**
- Create: `internal/app/app.go`
- Test: `internal/app/app_test.go`
- Modify: `internal/config/config.go`, `internal/config/config_test.go`. Add `AccessLog bool` (YAML `access_log`, a `*bool` in the file so it can default to **true**).

**Interfaces:**
- Consumes: `config.Load`, `keystore.Load`, `gateway.New`/`Options`, `obs.Metrics`.
- Produces:
  ```go
  type Deps struct {
      Limiter limiter.Limiter  // shared across reloads (keeps bucket state)
      Preauth limiter.Limiter  // shared across reloads; used only if config has preauth
      Hasher  *keyhash.Hasher
      Metrics *obs.Metrics
      Log     *slog.Logger     // app/reload log; access log = Log when cfg.AccessLog
  }
  type App struct{ /* mu, cfgPath, deps, atomic.Pointer[http.Handler], cur *config.Config */ }
  func New(cfgPath string, d Deps) (*App, error)       // initial build; error = startup failure
  func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) // loads the current handler
  func (a *App) Config() *config.Config
  func (a *App) Reload() (restartRequired []string, err error)
  ```

- [ ] **Step 1: Write failing tests.** Use temp config and key files, an `httptest` upstream, and `local.New(nil)` limiters:
  - `TestReloadSwapsRoutes`: start with `/a` only. Rewrite the file to add `/b`, then call `Reload()`. `/b` must go from 404 to 200, and `iv_config_reloads_total{result=success}` must be 1.
  - `TestReloadBadConfigKeepsOld`: write invalid YAML, then call `Reload()`. It must return an error, `/a` must still return 200, and `result=failure` must be 1.
  - `TestReloadBadKeysKeepsOld`: corrupt `keys.yaml` (an uppercase hash), then call `Reload()`. It must return an error, and the old key must still return 200.
  - `TestReloadNewKey`: append a key entry, then call `Reload()`. The new key must go from 401 to 200.
  - `TestReloadKeepsBucketState`: a burst-1 route returns 200, then 429. After `Reload()` with an identical config, the next request must still return 429.
  - `TestReloadRestartRequired`: change `listen` and `valkey_addr`, then call `Reload()`. The error must be nil, `restartRequired` must equal `["listen","valkey_addr"]`, and the routes change in the same file must still apply.
  - `TestHandlerSwapRace`: 8 goroutines call `ServeHTTP` for 200 ms while another goroutine calls `Reload()` in a loop. There must be no panic and no status other than 200 or 404. CI runs this under `-race`.
  - `TestConcurrentReloads`: 10 goroutines call `Reload()` at once. All must return nil, and `Config()` must equal the file on disk.
  - Config: `TestLoadSample` must show `AccessLog == true` by default, and `access_log: false` must load as false.
- [ ] **Step 2:** Run. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - `Reload` holds a mutex. It loads the config, then the keys (if `api_keys_file` is set), then builds `gateway.New`. Only after **all** of those succeed does it `Store` the new handler and set `cur`.
  - Fields that need a restart are found by comparing `listen`, `valkey_addr`, `store_timeout` and `metrics_listen` (`metrics_listen` arrives in Task 4; compare it from Task 4 onwards).
  - On a restart-required change, the new values for those fields are **not** applied to the running process. Log `restart required for: …`.
  - Every `Reload` call records `Metrics.Reload(ok)`.
- [ ] **Step 4:** Run `go test -cover ./internal/app/ ./internal/config/`. Expected: PASS. App coverage ≥ 90%, config stays at 100%.
- [ ] **Step 5:** Ask, then commit: `feat(app): build gateway from files with atomic, all-or-nothing reload`

### Task 4: Wire it up: metrics listener, SIGHUP, tracing, Compose, docs

**Files:**
- Modify:
  - Config and tests: `internal/config/config.go`, `internal/config/config_test.go`
  - Binary: `cmd/gateway/main.go`
  - Compose stack: `deploy/compose/gateway.yaml`, `deploy/compose/docker-compose.yml`
  - Tests: `test/e2e/smoke_test.go`
  - Docs: `README.md`, `docs/05-pipelines.md` (an Observability section)
- Modify: `internal/app/app.go`, to add `metrics_listen` to the restart-required comparison

**Interfaces:**
- Consumes: `app.New`/`Reload`/`ServeHTTP` (Task 3), `obs.NewMetrics` (Task 1).
- Produces: config `MetricsListen string` (YAML `metrics_listen`, default `""`, which means off).

- [ ] **Step 1: Write failing tests:**
  - Config: `TestLoadSample` must show `MetricsListen == ":9090"`. A `metrics_listen` equal to `listen` must be rejected.
  - e2e `TestMetricsExposed`: after the smoke traffic, `GET http://localhost:9090/metrics` must contain `iv_requests_total` and `outcome="allowed"`, and `GET http://localhost:9090/healthz` must return 200.
  - e2e `TestMetricsNotOnPublicPort`: `GET http://localhost:8080/metrics` must return 404 (`no_route`).
- [ ] **Step 2:** Run. Expected: FAIL.
- [ ] **Step 3: Implement in `main`.**
  - **Metrics:**
    - Use `prometheus.New()` as the exporter and `sdkmetric.NewMeterProvider(sdkmetric.WithReader(exporter))` as the provider.
    - Pass `obs.NewMetrics(mp)` into `app.Deps`.
    - Set `limiter.Tiered.OnStoreError` to `metrics.StoreError`.
    - If `MetricsListen != ""`, run a second `http.Server` with `/metrics` (`promhttp.Handler()`) and `/healthz` (200 `ok`), using the same timeouts as the main server. Shut it down with the main one.
  - **SIGHUP:** use a `signal.Notify` channel for `syscall.SIGHUP` that loops on `app.Reload()`. Log success, failure, and any `restart required` list.
  - **Tracing:** only when `os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != ""`:
    - Use `otlptracehttp.New(ctx)` as the exporter and `sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp))`.
    - Call `otel.SetTracerProvider`, then wrap the handler with `otelhttp.NewHandler(app, "gateway")`.
    - Flush the tracer on shutdown.
  - **Compose:**
    - Set `metrics_listen: ":9090"` in the sample config.
    - Publish the port as `"127.0.0.1:9090:9090"`.
- [ ] **Step 4: Verify end to end.**
  1. Run `docker compose -f deploy/compose/docker-compose.yml up -d --build`.
  2. Run `go test -tags=e2e ./test/e2e/ -v`. Expected: all PASS.
  3. **Manual reload check:**
     - Edit `deploy/compose/gateway.yaml` to change the echo burst from 10 to 5.
     - Run `docker compose -f deploy/compose/docker-compose.yml kill -s HUP gateway`.
     - The logs should show a reload success, and `iv_config_reloads_total{result="success"} 1` should appear.
     - A burst of 15 requests should get 5 × 200 (after the bucket refills).
  4. Restore the file and run `docker compose down`.
- [ ] **Step 5: Docs.**
  - README: a short "Metrics, logs & reload" section listing the endpoints, the SIGHUP command and the `OTEL_EXPORTER_OTLP_ENDPOINT` opt-in.
  - `docs/05-pipelines.md`: the metric table, linked to the spec.
- [ ] **Step 6:** Run `go test ./...`, `golangci-lint run` and `govulncheck ./...`. Expected: clean.
- [ ] **Step 7:** Ask, then commit: `feat: metrics listener, SIGHUP reload and opt-in tracing in the gateway binary`
