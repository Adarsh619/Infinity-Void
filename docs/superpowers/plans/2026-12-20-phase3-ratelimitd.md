# Phase 3: `ratelimitd` (Envoy RLS) and shadow mode — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** expose the GCRA engine as an Envoy `rls.proto` v3 gRPC service, `ratelimitd`. Add shadow (observe-only) mode to both the gateway and `ratelimitd`.

**Architecture:**
- A new package, `internal/rls`, holds the descriptor config tree, the matching logic and the gRPC service.
- `cmd/ratelimitd` wires it to the same `limiter.Tiered` engine as the gateway (local stage plus Valkey Lua). It uses the same SIGHUP reload, metrics listener and shutdown pattern.
- Shadow mode is a `limiter.Policy` flag. The callers act on it; the limiter ignores it.

**Tech Stack:**
- Go 1.27.5
- `google.golang.org/grpc`
- `github.com/envoyproxy/go-control-plane/envoy` ≥ v1.40.0, for the generated stubs
- The existing `internal/limiter`, `internal/keyhash` and `internal/obs`
- Envoy (pinned by tag and digest) in Compose, for e2e only

**Spec:** [`docs/superpowers/specs/2026-12-20-phase3-ratelimitd-design.md`](../specs/2026-12-20-phase3-ratelimitd-design.md). Spec behaviours are cited as "B<n>" and assumptions as "A<n>".

## Global Constraints

- **Owner rules:** ask before every commit, push and merge. One branch and one PR per task. Each PR needs the required checks `test`, `lint`, `vuln` and `integration`.
- **TDD:** write the failing test first and watch it fail.
- **Gateway behaviour must not change** unless a policy sets `shadow: true`. The one other change is that names starting with `rls.` are now rejected.
- **Policy names:**
  - Every `ratelimitd` policy name is `rls.` + `name`, or a generated name.
  - The 64-character limit and the `[A-Za-z0-9_.-]` character set come from `Policy.Validate` (B7).
- **Hashing:** descriptor values are bucketed only as `HMAC-SHA-256` with `IV_KEY_PEPPER`, and never logged (B11).
- **Input limits:**
  - ≤ 64 descriptors per request
  - ≤ 16 entries per descriptor
  - `key` and `value` ≤ 256 bytes each
  - gRPC max received message size 64 KiB (B12)
- **Ports:**
  - `ratelimitd` gRPC on `:8081`, internal to Compose.
  - `ratelimitd` metrics on `:9091`, published as `127.0.0.1:19091`.
  - Envoy on `127.0.0.1:10000`.
  - Don't use host ports 6379 or 9090.
- **Metrics labels** come from config values only (B18).
- **Units:** `second`, `minute`, `hour` and `day` only (B6).

## Review Focus

1. **Prefix-only matches:** a request descriptor that matches only a prefix of a config path (or runs deeper than one) must get `OK` with no limit. It must never get the parent's limit. Test: `TestMatchDepthMustEqual` in Task 3.
2. **Reload during a request:** one `ShouldRateLimit` call must use a single config snapshot, even while a reload swaps it. Test: `TestServiceSnapshotPerRequest` in Task 4, run under `-race` in CI.
3. **Hostile request sizes:** 10,000 descriptors, or a 1 MiB value, must be rejected before any limiter call. Test: `TestServiceRejectsOversized` in Task 4, using a counting limiter.
4. **Valkey down:**
   - `fail_open: false` gives `OVER_LIMIT`, not a gRPC error.
   - `fail_open: true` gives `OK` with no `limit_remaining`.
   - Only a real limiter error gives `Unavailable`.
   - Test: `TestServiceStoreFailure` in Task 4.
5. **Shared Valkey:** the gateway and `ratelimitd` must never share a bucket.
   - `TestRejectsReservedPrefix` in Task 1 covers the gateway.
   - `TestGeneratedNamesPrefixed` and `TestNameCollision` in Task 2 cover `ratelimitd`.

---

### Task 1: Shadow mode in the gateway

**Files:**
- Modify:
  - `internal/limiter/limiter.go`
  - `internal/config/config.go`
  - `internal/gateway/gateway.go`
  - `internal/obs/obs.go`
- Test:
  - `internal/gateway/shadow_test.go` (new)
  - `internal/config/config_test.go`

**Interfaces:**
- Produces:
  - `limiter.Policy.Shadow bool`
  - YAML `shadow: true` on route and preauth policies
  - `obs.OutcomeShadowLimited = "shadow_limited"`
  - `config.Load` rejects policy names starting with `rls.`

- [ ] **Step 1: Write the failing tests:**
  - `TestShadowRouteNeverLimits`: a route policy with burst 1 and `Shadow: true`.
    - Three requests all return 200 and reach the upstream (hits == 3).
    - The second and third responses have no `X-RateLimit-*`, `RateLimit` or `Retry-After`.
    - `iv_requests_total` has `outcome=shadow_limited,route=/api` == 2.
  - `TestShadowPreauth`: a preauth policy with burst 1, shadow on. The second request is proxied, with outcome `shadow_limited`.
  - `TestShadowFailClosedAdmits`: a limiter that returns a fail-closed deny (`Allowed: false, Remaining: -1`) on a shadow policy. The response is 200 with outcome `shadow_limited`.
  - `TestShadowAllowedKeepsHeaders`: the first request (allowed) still gets `X-RateLimit-Limit`.
  - Config tests:
    - `TestLoadShadow`: `shadow: true` loads into `Policy.Shadow`, and the default is false.
    - `TestRejectsReservedPrefix`: a route policy named `rls.x` is rejected with an error mentioning `rls.`.
- [ ] **Step 2:** Run `go test ./internal/gateway/ ./internal/config/`. Expected: FAIL (unknown field `Shadow`).
- [ ] **Step 3: Implement.**
  - Add `Shadow bool` to `filePolicy` (`yaml:"shadow"`) and copy it into both the route and preauth policies.
  - In the gateway: for both the preauth and route denials, if the policy has `Shadow` set, return `obs.OutcomeShadowLimited` from the proxy path. Don't write headers, and proxy as normal.
  - The access log and metric then record `shadow_limited`.
- [ ] **Step 4:** Run `go test -cover ./...`. Expected: PASS, with gateway coverage ≥ 95%.
- [ ] **Step 5:** Ask, then commit: `feat(gateway): shadow mode (observe-only policies)`

### Task 2: `internal/rls` config loader

**Files:**
- Create:
  - `internal/rls/config.go`
  - `internal/rls/config_test.go`
  - `internal/rls/testdata/ratelimitd.yaml` (the spec's example)

**Interfaces:**
- Produces:
  ```go
  type Config struct {
      GRPCListen, MetricsListen, ValkeyAddr string
      StoreTimeout time.Duration
      Domains map[string][]*Node // top-level descriptors per domain
  }
  type Node struct {
      Key, Value string        // Value "" = any value
      Limit      *Limit         // nil = no limit at this node
      Children   []*Node
  }
  type Limit struct {
      Policy          limiter.Policy // Name already "rls."-prefixed; Shadow from shadow_mode
      Unit            string         // second|minute|hour|day
      RequestsPerUnit uint32
      Unlimited       bool           // matches but never limits; Policy zero
  }
  func Load(path string) (*Config, error)
  ```

- [ ] **Step 1: Write the failing tests:**
  - `TestLoadExample`:
    - The testdata file loads with `GRPCListen == ":8081"`.
    - `Domains["edge"]` has 2 top-level nodes.
    - The nested `path` node has `Limit.Policy.Shadow == true`.
    - The `partner` node has `Policy{Name: "rls.partner", Rate: 100, Period: time.Minute, Burst: 20, FailOpen: false}`.
  - `TestDefaults`:
    - `grpc_listen` defaults to `:8081` and `store_timeout` to 5ms.
    - `burst` defaults to `requests_per_unit`, and `fail_open` to true.
  - `TestGeneratedNamesPrefixed`:
    - The `remote_address` node is named `rls.edge.remote_address`.
    - The nested `path` node is named `rls.edge.generic_key_partner.path`. A parent's explicit `name` names only that parent.
    - A node with `value: /v1:x` gets `_v1_x` in its generated name.
  - `TestNameCollision`: two domains whose generated names collide give an error that names both paths.
  - `TestRejects` (table): each of these produces an error containing the substring shown in parentheses:
    - unknown key (`field`)
    - `replaces:` (`field`)
    - a second YAML document (`one YAML document`)
    - empty `domains` (`domains`)
    - duplicate domain (`duplicate domain`)
    - missing `key` (`key`)
    - `value: "a*"` (`*`)
    - duplicate sibling `(key, value)` (`duplicate`)
    - `unit: week` (`unit`)
    - `requests_per_unit: 0` (`requests_per_unit`)
    - `unlimited: true` together with `requests_per_unit` (`unlimited`)
    - a generated name over 64 characters (`name`)
    - `store_timeout: 0s` (`store_timeout`)
    - missing `valkey_addr` (`valkey_addr`)
    - `grpc_listen` and `metrics_listen` on the same port (`port`)
    - a key with a space (`key`)
- [ ] **Step 2:** Run `go test ./internal/rls/`. Expected: FAIL (package does not exist).
- [ ] **Step 3: Implement `Load`.**
  - Strict decode (`KnownFields`, single document), mirroring `internal/config`.
  - Build `Node`s recursively, carrying the name path.
  - Validate each `Limit.Policy` with `Policy.Validate`.
  - Track names in a map to detect collisions.
  - Reuse the listener validation logic from `internal/config` by copying its two helpers, `net.SplitHostPort` and the same-port check. Don't export them across packages for one use.
- [ ] **Step 4:** Run `go test -cover ./internal/rls/`. Expected: PASS, coverage ≥ 95%.
- [ ] **Step 5:** Ask, then commit: `feat(rls): ratelimitd descriptor config (envoyproxy/ratelimit subset)`

### Task 3: Descriptor matching and bucket keys

**Files:**
- Create:
  - `internal/rls/match.go`
  - `internal/rls/match_test.go`
  - `internal/rls/fuzz_test.go`

**Interfaces:**
- Consumes: `Config` and `Node` from Task 2.
- Produces:
  ```go
  type Entry struct{ Key, Value string }
  func (c *Config) Match(domain string, entries []Entry) *Limit // nil = no match / no limit
  func BucketKey(h *keyhash.Hasher, domain string, entries []Entry) string
  ```

- [ ] **Step 1: Write the failing tests** against the testdata config:
  - `TestMatchExactBeatsKeyOnly`: add a sibling `{key: remote_address, value: 10.0.0.1}` with its own limit. The entry `remote_address=10.0.0.1` gets that limit; `remote_address=10.0.0.2` gets the key-only limit.
  - `TestMatchNested`: `[generic_key=partner, path=/x]` gives the shadow `path` limit, and `[generic_key=partner]` gives the partner limit.
  - `TestMatchDepthMustEqual`: each of these returns `nil`:
    - `[generic_key=partner, path=/x, extra=1]`
    - `[generic_key=other]`
    - `[path=/x]`
  - `TestMatchUnknownDomain`: returns `nil`.
  - `TestMatchNoLimitNode`: a node without `rate_limit` that has children returns `nil` when the request ends there.
  - `TestBucketKey`:
    - It's deterministic.
    - It differs by domain and by any key or value.
    - The joined values can't be confused: `[a=b␀c]` and `[a=b, c=]` give different keys, because each part is length-prefixed or ␀-joined and ␀ is rejected in input.
    - It never contains the raw value.
  - `FuzzMatch`: arbitrary entries (≤ 4) against the testdata config. No panic, and any returned `*Limit` belongs to a node whose path depth equals `len(entries)`.
- [ ] **Step 2:** Run `go test ./internal/rls/`. Expected: FAIL (undefined `Match`).
- [ ] **Step 3: Implement.**
  - `Match` walks level by level. At each level, look for an exact `(key, value)` child first, then the key-only child. The match succeeds only when the entries run out exactly at a node with a non-nil `Limit`.
  - `BucketKey` is `h.Sum(domain + "\x00" + k1 + "\x00" + v1 + …)`. The service (Task 4) rejects ␀ in keys and values, which makes the join unambiguous.
- [ ] **Step 4:** Run `go test -cover ./internal/rls/` plus `go test -run='^$' -fuzz='^FuzzMatch$' -fuzztime=20s ./internal/rls/`. Expected: PASS and no crashers.
- [ ] **Step 5:** Ask, then commit: `feat(rls): descriptor matching and hashed bucket keys`

### Task 4: The `ShouldRateLimit` gRPC service

**Files:**
- Create:
  - `internal/rls/service.go`
  - `internal/rls/service_test.go`
- Modify:
  - `internal/obs/obs.go`
  - `go.mod` and `go.sum` (add `google.golang.org/grpc` and `github.com/envoyproxy/go-control-plane/envoy`)

**Interfaces:**
- Consumes: `Match`, `BucketKey` and `Limit` from Task 3.
- Produces:
  ```go
  // in internal/rls
  type Service struct{ /* rlsv3.UnimplementedRateLimitServiceServer embedded */ }
  func NewService(cur func() *Config, lim limiter.Limiter, h *keyhash.Hasher, m *obs.Metrics) *Service
  func (s *Service) ShouldRateLimit(ctx context.Context, req *rlsv3.RateLimitRequest) (*rlsv3.RateLimitResponse, error)
  // in internal/obs (nil-safe like the existing methods)
  func (m *Metrics) RLSRequest(ctx context.Context, domain, code string)
  func (m *Metrics) RLSDescriptor(ctx context.Context, domain, policy, outcome string)
  func (m *Metrics) RLSDuration(ctx context.Context, domain string, d time.Duration)
  ```
  `rlsv3` is `github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3`. Descriptors are `github.com/envoyproxy/go-control-plane/envoy/extensions/common/ratelimit/v3`.

- [ ] **Step 1: Write the failing tests.** Call `ShouldRateLimit` directly with a `local.New(nil)` limiter, plus one `bufconn` round trip for the gRPC wiring:
  - `TestServiceLimits`: a `remote_address` limit of 2/second.
    - Calls 1 and 2 return `overall_code OK`, with `statuses[0].limit_remaining` 1 then 0 and `current_limit{name: "rls.edge.remote_address", requests_per_unit: 2, unit: SECOND}`.
    - Call 3 returns `OVER_LIMIT` with `duration_until_reset > 0`.
  - `TestServiceShadow`: a shadow descriptor over its limit returns a bare `OK` with no `current_limit`, and the overall code stays `OK`. The metric outcome is `shadow_over_limit`.
  - `TestServiceMixed`: in a request with three descriptors (no-match, ok, over), the statuses keep that order (`OK` without `current_limit`, `OK`, `OVER_LIMIT`), and the overall code is `OVER_LIMIT`.
  - `TestServiceUnlimited`: an `unlimited: true` descriptor returns `OK` without `current_limit`, and a counting limiter records 0 calls.
  - `TestServiceUnknownDomain`: every status is `OK` and the `iv_rls_requests_total` label is `domain=unknown`.
  - `TestServiceCost`:
    - A descriptor `hits_addend` of 3 against a burst of 5 leaves `limit_remaining` 2.
    - A request-level `hits_addend` of 2 applies when the descriptor has none.
    - A value over `MaxInt64` is clamped, not charged as 1.
  - `TestServiceRejectsOversized` (table): each case returns `codes.InvalidArgument`, and a counting limiter records 0 calls:
    - 65 descriptors
    - 17 entries
    - a 257-byte value
    - an empty domain
    - ␀ in a key
    - `is_negative_hits`
    - a descriptor `hits_addend` of 0
  - `TestServiceStoreFailure`:
    - A limiter that returns `{Allowed: true, Remaining: -1}` gives `OK` with no `limit_remaining`, and the `fail_open` outcome is counted.
    - `{Allowed: false, Remaining: -1}` gives `OVER_LIMIT`.
    - A limiter that returns an error gives `codes.Unavailable`.
  - `TestServiceRemainingClamp`: Remaining `1<<40` is clamped to `math.MaxUint32`.
  - `TestServiceSnapshotPerRequest`: the `cur` func counts its calls. It is called once per request, even with three descriptors.
  - `TestServiceOverrideIgnored`: a descriptor `limit` override of 1000/s doesn't change `current_limit`.
  - `TestServiceGRPC`: through `bufconn`, with a 64 KiB max receive size, one OK call succeeds, and a 70 KiB request fails with `ResourceExhausted`.
- [ ] **Step 2:** Run `go test ./internal/rls/ ./internal/obs/`. Expected: FAIL (undefined `NewService`).
- [ ] **Step 3: Implement.**
  - **Validation:** check the request first (B12).
  - **Per request:** read `cfg := s.cur()` once. Time the request with `RLSDuration`.
  - **For each descriptor:**
    1. Call `Match`. `nil` gives `OK` with outcome `no_match`, policy `none`. An `Unlimited` limit gives `OK` with outcome `ok`, policy `none`, and must not reach `Allow`: its Policy is zero, so `Allow` would return an error.
    2. Otherwise compute the cost (B13) and call `lim.Allow(context.WithoutCancel(ctx), BucketKey(...), l.Policy, cost)`.
    3. Map the decision as in B14.
    4. For a shadow deny, return `Code OK` without `CurrentLimit`. The released stubs have no `ShadowOverLimit` field.
  - **Unit mapping:** a `map[string]rlsv3.RateLimitResponse_RateLimit_Unit`.
  - **Domain label:** the config domain if known, else `unknown`.
  - **Request code label:** `invalid` for an `InvalidArgument` return.
- [ ] **Step 4:** Run `go test -cover ./...`, `govulncheck ./...` and `golangci-lint run`. Expected: PASS with rls coverage ≥ 95%, no vulnerabilities, and 0 issues.
- [ ] **Step 5:** Ask, then commit: `feat(rls): Envoy rls.proto v3 ShouldRateLimit service`

### Task 5: `cmd/ratelimitd`: reload, shutdown and image

**Files:**
- Create:
  - `cmd/ratelimitd/main.go`
  - `cmd/ratelimitd/main_test.go`
  - `internal/rls/holder.go`
  - `internal/rls/holder_test.go`
- Modify:
  - `internal/keyhash/keyhash.go` (move the dev-pepper constant here)
  - `cmd/gateway/main.go` (use it)
  - `Dockerfile` (build both binaries)

**Interfaces:**
- Consumes: `Load` (Task 2) and `NewService` (Task 4).
- Produces:
  ```go
  // internal/rls
  type Holder struct{ /* atomic.Pointer[Config], mutex for Reload */ }
  func NewHolder(path string, m *obs.Metrics, log *slog.Logger) (*Holder, error)
  func (h *Holder) Current() *Config
  func (h *Holder) Reload() (restartRequired []string, err error) // all-or-nothing; keeps restart-only fields
  // internal/keyhash
  const DevPepper = "dev-only-pepper-change-me-0123456789"
  ```

- [ ] **Step 1: Write the failing tests:**
  - `TestHolderReloadSwaps`: changing a limit and calling `Reload` makes `Current()` return the new limit, and the success counter is 1.
  - `TestHolderBadReloadKeepsOld`: a broken file makes `Reload` return an error, `Current()` stays unchanged, and the failure counter is 1.
  - `TestHolderRestartRequired`: changing `grpc_listen` and `valkey_addr` makes `Reload` return `[grpc_listen valkey_addr]`, and the running values are kept.
  - `cmd/ratelimitd` tests:
    - `TestStopGRPCDrains`: a server with no in-flight RPC stops within 1s.
    - `TestStopGRPCDrainTimeout`: a server with a blocked streaming or unary handler and a 50ms timeout is force-stopped, logs `drain timeout`, and returns.
  - The existing `cmd/gateway` `TestWarnDevPepper` must still pass after the constant moves to `keyhash.DevPepper`.
- [ ] **Step 2:** Run `go test ./internal/rls/ ./cmd/...`. Expected: FAIL (undefined `NewHolder`).
- [ ] **Step 3: Implement.**
  - **`Holder`:** mirrors `internal/app`'s reload. Restart fields are `grpc_listen`, `metrics_listen`, `valkey_addr` and `store_timeout`.
  - **`main`, in order:**
    1. Load the config.
    2. Build the hasher from the environment and warn if the pepper is the dev pepper.
    3. Set up Prometheus metrics, the Valkey client and the `Tiered` limiter (`OnStoreError` goes to `metrics.StoreError`).
    4. Create the `Holder` and `NewService(holder.Current, ...)`.
    5. Create `grpc.NewServer(grpc.MaxRecvMsgSize(64<<10))`, register the RLS service plus `health.NewServer()` (SERVING), and add no reflection.
    6. Start the metrics HTTP server, the SIGHUP reload loop and the local sweep.
  - **Shutdown:**
    - On the first signal, call `stop()`.
    - Then run `stopGRPC(srv, 10*time.Second, log)`: `GracefulStop` in a goroutine, with `Stop()` on timeout plus a WARN.
    - Then shut down the HTTP server.
    - The Valkey client closes last.
  - **Dockerfile:** build both binaries in the build stage and copy both into the final stage. `ENTRYPOINT ["/gateway"]` stays the default.
- [ ] **Step 4:** Run `go test -cover ./...` and `golangci-lint run`. Expected: PASS and 0 issues.
- [ ] **Step 5:** Ask, then commit: `feat(ratelimitd): binary with hot reload, health, graceful stop`

### Task 6: Compose, Envoy e2e, fuzz in CI and docs

**Files:**
- Create:
  - `deploy/compose/ratelimitd.yaml`
  - `deploy/compose/envoy.yaml`
  - `test/e2e/envoy_test.go`
- Modify:
  - `deploy/compose/docker-compose.yml`
  - `.github/workflows/ci.yml` (fuzz matrix)
  - `README.md`
  - `docs/01-overview.md` (answer the open question)
  - `docs/02-architecture.md` (roadmap plan link)
  - `docs/05-pipelines.md` (RLS metrics)
  - `CLAUDE.md`
- Add `internal/rls/fuzz_test.go` `FuzzRLSConfigLoad`, alongside `FuzzMatch`.

**Interfaces:** None.

- [ ] **Step 1: Config files.**
  - `ratelimitd.yaml`, domain `edge`:
    - `{key: test_id}` (key only) with `rate_limit {unit: minute, requests_per_unit: 5}`.
    - `{key: shadow_id}` with `shadow_mode: true` and the same limit.
  - `envoy.yaml`:
    - A listener on `:10000` with HTTP filters `envoy.filters.http.ratelimit` (`domain: edge`, `failure_mode_deny: false`, `rate_limit_service` with an `envoy_grpc` cluster `ratelimitd`, `transport_api_version: V3`) and then `envoy.filters.http.router`.
    - Route `/rl` goes to `echo`, with the rate-limit action `request_headers {header_name: x-test-id, descriptor_key: test_id}`.
    - Route `/shadow` goes to `echo`, with the action `request_headers {header_name: x-test-id, descriptor_key: shadow_id}`.
    - The `ratelimitd` cluster is `STRICT_DNS` at `ratelimitd:8081`, using HTTP/2 (`typed_extension_protocol_options` with `explicit_http_config.http2_protocol_options`).
- [ ] **Step 2: Compose.**
  - **`ratelimitd` service:**
    - Same build as the gateway, with `entrypoint: ["/ratelimitd"]` and `command: ["-config", "/etc/infinity-void/ratelimitd.yaml"]`.
    - The same `IV_KEY_PEPPER` default as the gateway.
    - Mount `ratelimitd.yaml`, publish `127.0.0.1:19091:9091`, and set `restart: unless-stopped` and `stop_grace_period: 15s`.
    - `depends_on` Valkey being healthy.
  - **`envoy` service:**
    - `envoyproxy/envoy:<latest stable v1.x>@sha256:<digest>`. Read the tag and digest from the registry at implementation time (A8) and record them in the ledger.
    - Mount `envoy.yaml` at `/etc/envoy/envoy.yaml` and publish `127.0.0.1:10000:10000`.
    - `depends_on` `ratelimitd` and `echo`.
- [ ] **Step 3: Write the failing e2e tests** in `test/e2e/envoy_test.go`, which run against the Compose stack. `ENVOY_URL` defaults to `http://localhost:10000`.
  - `TestEnvoyRateLimited`: with a random `X-Test-Id`, 5 GETs to `/rl` return 200 and the 6th returns 429 with `x-envoy-ratelimited: true`.
  - `TestEnvoyShadowNeverLimits`: with a random id, 8 GETs to `/shadow` all return 200.
  - `TestRatelimitdMetrics`: `http://localhost:19091/metrics` contains `iv_rls_descriptors_total{` with `outcome="shadow_over_limit"` after the shadow test, and `/healthz` returns 200.
  
  Run them before Step 2's stack is up. Expected: FAIL (connection refused).
- [ ] **Step 4: Verify.**
  - Run `docker compose -f deploy/compose/docker-compose.yml up -d --build`.
  - Run `go test -tags=e2e ./test/e2e/`. Expected: all PASS, the existing gateway tests included.
  - Run `docker compose kill -s HUP ratelimitd` after changing a limit, then confirm `iv_config_reloads_total{result="success"}` on 19091.
  - Run `docker compose stop ratelimitd`. Expected: exit 0.
- [ ] **Step 5: Fuzz.**
  - `FuzzRLSConfigLoad` follows the `FuzzConfigLoad` pattern: a config that loads has at least one domain, and every policy name starts with `rls.`.
  - Add `{FuzzRLSConfigLoad, ./internal/rls/}` and `{FuzzMatch, ./internal/rls/}` to the CI fuzz matrix.
  - Add a summary job `fuzz-ok` to `ci.yml`, so the ruleset can require one stable check name however many targets exist:
    ```yaml
    fuzz-ok:
      needs: fuzz
      if: always() # a skipped required check counts as passing; always() makes it fail instead
      runs-on: ubuntu-latest
      steps:
        - run: test "${{ needs.fuzz.result }}" = success
    ```
  - Run each target locally for 20s. Expected: no failures.
  - After this PR merges, the **owner** adds `fuzz-ok` to the `protect-main` required checks under Settings → Rules. I don't change the ruleset.
- [ ] **Step 6: Docs.**
  - **README:** a "ratelimitd (Envoy)" section covering what it is, the config subset and the unsupported fields, and how to point Envoy at it (with the Compose example). Note that `/healthz` and gRPC health are liveness only.
  - **docs/01:** answer open question 2: RLS first (A1).
  - **docs/02:** link the Phase 3 plan in the roadmap.
  - **docs/05:** add the RLS metrics to the observability table.
  - **CLAUDE.md:**
    - Add `internal/rls` and `cmd/ratelimitd` to the architecture.
    - Add the `rls.` prefix rule.
    - Add ports 19091 and 10000.
    - Add the e2e note that Envoy is part of the stack.
- [ ] **Step 7:** Ask, then commit: `feat: ratelimitd in Compose with Envoy e2e, rls fuzzing, docs`
- [ ] **Step 8: After the PR is open (push only with approval),** check that the `fuzz-ok` check appears and passes. Then ask the owner to require it.

---

## Deferred, not in this plan

- `limit` overrides from Envoy (B16), `quota_mode`, negative hits, and `hits_addend: 0` (check without counting, which needs a non-counting check in the limiter): Phase 5.
- `week`/`month`/`year` units and wildcard `*` values: Phase 5b.
- A separate local-stage policy for `ratelimitd` (A7): Phase 6 hardening, together with the p99 overhead investigation from Phase 2c.
- Phase 2c deferred minors stay in their ledger for Phase 6.
