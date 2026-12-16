# API Gateway Architecture and Rate Limiter Placement (late 2026)

## Core gateway responsibilities, internals, and the data plane / control plane split

### Takeaway
Modern gateways are a fast data plane (proxy and filter/plugin chain) plus a config source that hot-pushes routes and policies. The config source can be etcd, Postgres, declarative files, xDS, or Kubernetes providers. The main design choice is how config reaches the data plane without restarts.

### Cited Findings
- Apache APISIX is Lua on NGINX/OpenResty (LuaJIT). It stores config in etcd (traditional/decoupled modes); standalone mode (3.19.0) uses file- or API-driven snapshots without etcd. Route and plugin changes propagate via etcd watches. Not every startup setting reloads without a restart. — [APISIX OSS gateway comparison](https://apisix.apache.org/learning-center/open-source-api-gateway-comparison/)
- Kong Gateway OSS (3.9.4 in that comparison) is Lua on NGINX/OpenResty. It runs PostgreSQL-backed, DB-less declarative, or in hybrid mode (separate control-plane and data-plane roles). In DB-less mode a declarative config replaces the whole active snapshot. — [APISIX comparison](https://apisix.apache.org/learning-center/open-source-api-gateway-comparison/)
- Envoy (1.40.0) is C++ with no database. It uses a static bootstrap or xDS resources from files or a management server. Dynamic updates arrive via xDS discovery APIs. The admin interface is for ops and diagnostics, not route editing. Envoy is a pure data plane, usually paired with a separate control plane. — [APISIX comparison](https://apisix.apache.org/learning-center/open-source-api-gateway-comparison/)
- Traefik Proxy (3.7.15) is Go with no built-in config store. Dynamic config comes from providers (Docker, Kubernetes, Consul) that watch or poll and update routing live. — [APISIX comparison](https://apisix.apache.org/learning-center/open-source-api-gateway-comparison/)
- The comparison says implementation language alone does not predict end-to-end performance. The factors that matter are active filters, config distribution on the request path, plugin chains, and connection handling. — [APISIX comparison](https://apisix.apache.org/learning-center/open-source-api-gateway-comparison/)
- Kong's request lifecycle phases are: certificate (TLS handshake) -> rewrite (before Service/Consumer are known, global plugins only) -> access (before proxying upstream) -> response (after the full upstream response; enables buffered mode) -> log (after the last byte). — [Kong plugin entity docs](https://developer.konghq.com/gateway/entities/plugin/)
- Kong plugin config precedence (highest first): Consumer+Route+Service, Consumer group+Service+Route, Consumer+Route, Consumer+Service, Consumer group+Route, Consumer group+Service, Route+Service, Consumer, Consumer group, Route, Service, Global. One instance runs per request, using the highest-precedence config. — [Kong plugin entity docs](https://developer.konghq.com/gateway/entities/plugin/)

### Inferences
- The generic gateway pipeline maps to Kong's phases. TLS termination happens in the certificate phase. Routing and match happen in rewrite. AuthN/Z, rate limiting, and request transformation happen in access. Proxying, load balancing, retries, timeouts, and circuit breaking happen in the balancer/upstream step. Response transformation and caching happen in response. Metrics, logs, and traces happen in log. Envoy and APISIX use the same shape: an ordered HTTP filter chain, or plugins with priorities.
- For an original project, the cleanest split is a stateless data plane (proxy plus filter chain) that subscribes to a control plane over a streaming API (xDS-like gRPC or watch). Config is versioned and swapped atomically, as Kong does with DB-less snapshots. This avoids a DB read on the hot path.
- The precedence table shows real gateways need policy resolution by scope (consumer, consumer-group, route, service, global). A multi-tenant limiter needs the same resolution logic.

### Gaps
- This pass did not fetch per-gateway docs on caching, retries, circuit breaking, or mTLS/OAuth2 specifics. These are standard features in all major gateways, but no source here confirms details such as Envoy outlier detection parameters.
- Tyk and KrakenD architecture (config store, control plane) was not covered by the comparison source. Tyk's implementation language was not stated on the page fetched.

## Rate limiter vs gateway: embedded filter, sidecar, or external service; gateway vs mesh vs load balancer

### Takeaway
Rate limiting appears in three placements, often combined:
- In-process local counters: NGINX, Traefik default, KrakenD, Kong `local`, Envoy local filter, APISIX `local`.
- In-process plugin with a shared store: Kong `redis`/`cluster`, APISIX `redis*`, Traefik `redis`, Tyk Redis limiter.
- External decision service: Envoy's gRPC ratelimit service and RLQS.

Each placement trades accuracy for latency and availability. Envoy's documented best practice is two-stage: local first, then global.

### Cited Findings
**Envoy (external service model)**
- Envoy global rate limiting calls an external service. At the network level it is called per new connection. At the HTTP level it is called per request when the route config asks. Any service implementing the RPC/IDL works. The reference implementation is Go with a Redis backend. — [Envoy global rate limiting](https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/other_features/global_rate_limiting)
- Envoy recommends a two-stage design: a local token bucket absorbs large bursts first, then a fine-grained global limit applies. — [Envoy global rate limiting](https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/other_features/global_rate_limiting)
- Quota-based rate limiting (RLQS) is HTTP-only. Envoy buckets requests locally and periodically requests quota assignments from a quota service, with load reports, so quota is shared fairly across many Envoys. The OSS reference RLQS server is "currently unavailable". It works with Google Cloud Rate Limit Service. — [Envoy global rate limiting](https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/other_features/global_rate_limiting)
- Envoy HTTP ratelimit filter behavior:
  - Each route `rate_limits` action adds a descriptor entry, in order.
  - Any descriptor OVER_LIMIT returns 429, configurable via `rate_limited_status`.
  - With `failure_mode_deny: true`, a ratelimit-service error returns 500. Otherwise the filter fails open.
  - It sets `x-envoy-ratelimited` unless disabled.
  - `Retry-After` is opt-in via `enable_retry_after_header`.
  - Source: [Envoy rate limit filter](https://www.envoyproxy.io/docs/envoy/latest/configuration/http/http_filters/rate_limit_filter)
- Envoy local rate limit filter behavior:
  - Token bucket. It returns 429 by default, configurable.
  - `local_rate_limit_per_downstream_connection=false` shares the bucket across worker threads (per process). `true` gives a bucket per connection.
  - Descriptor-matched buckets apply, with a default bucket as fallback.
  - `filter_enabled` and `filter_enforced` runtime fractions (both default 0) allow shadow, then enforce, rollout.
  - Source: [Envoy local rate limit filter](https://www.envoyproxy.io/docs/envoy/latest/configuration/http/http_filters/local_rate_limit_filter)
- envoyproxy/ratelimit service details:
  - Go, gRPC, plus HTTP/1.1 on :8080 with a `/json` endpoint.
  - Redis backend (single, Sentinel, Cluster). Experimental Memcache since v1.5.
  - Fixed windows. YAML config of domains with nested descriptors. Units second through year.
  - Per-rule and global shadow mode.
  - Optional freecache local cache of over-limit keys, which skips Redis for already-blocked keys.
  - Optional Redis pipelining window. Optional separate Redis for per-second limits.
  - Config hot-reloads via goruntime file watch, or loads from an xDS management server (`CONFIG_TYPE=GRPC_XDS_SOTW`).
  - Source: [envoyproxy/ratelimit](https://github.com/envoyproxy/ratelimit)

**Kong (embedded plugin with a pluggable counter store)**
- Kong `rate-limiting` policies:
  - `local`: in-memory per node. Fast, but inaccurate as nodes scale unless a consistent-hash LB is in front.
  - `cluster`: counters in the Kong DB. Accurate, but an extra read and write per request, the highest cost. Not supported in hybrid mode or Konnect.
  - `redis`: shared Redis. Accurate, with less overhead than `cluster`.
  - Accuracy is guaranteed only with `sync_rate=0` (synchronous).
  - Source: [Kong rate-limiting plugin](https://developer.konghq.com/plugins/rate-limiting/)
- Kong keys limits by consumer (with auth), client IP (`X-Real-IP` with `trusted_ips`), credential, Principal (3.16+), or `custom_key`. Limits and keys can be dynamic via CEL expressions. — [Kong rate-limiting plugin](https://developer.konghq.com/plugins/rate-limiting/)
- Kong Rate Limiting Advanced adds multiple limits, sliding or fixed windows, and Redis Sentinel/Cluster. — [Kong rate-limiting plugin](https://developer.konghq.com/plugins/rate-limiting/)

**APISIX**
- APISIX `limit-count` policies:
  - `local` is the default. The aggregate quota is roughly the limit times the instance count.
  - `redis`, `redis-cluster`, and `redis-sentinel` (3.18.0+) share counters.
  - `window_type` is `fixed` (default) or `sliding`. Sliding weights the previous window and needs 3.18.0+.
  - `group` shares one counter across routes.
  - `rejected_code` defaults to 503.
  - `allow_degradation` (default false) fails open on backend errors. Otherwise errors return 500.
  - Source: [APISIX limit-count](https://apisix.apache.org/docs/apisix/plugins/limit-count/)

**NGINX**
- NGINX `limit_req`:
  - Leaky bucket, per key, stored in a shared-memory zone (about 128 B per state on 64-bit; LRU eviction when full).
  - `burst` queues excess requests. `nodelay` serves the burst immediately. `delay=N` gives two-stage throttling (1.15.7+).
  - Rejections return 503 by default; set `limit_req_status 429`.
  - `limit_req_dry_run` (1.17.1+) counts without enforcing.
  - Zone `sync` across instances is a commercial-subscription feature, so OSS limits are per instance.
  - Source: [nginx limit_req](https://nginx.org/en/docs/http/ngx_http_limit_req_module.html)

**Traefik**
- Traefik RateLimit middleware:
  - Token bucket with `average`/`period` as the refill rate and `burst` as the bucket size (default 1).
  - `sourceCriterion` keys by `requestHost`, `requestHeaderName`, or `ipStrategy` (depth, excludedIPs, ipv6Subnet). Without a criterion, the remote address is used.
  - The `redis` option makes limits distributed across instances. The page did not state which version introduced it.
  - Source: [Traefik RateLimit](https://doc.traefik.io/traefik/reference/routing-configuration/http/middlewares/ratelimit/)

**Tyk**
- Tyk limiters:
  - The default DRL (Distributed Rate Limiter) is a token bucket without Redis. It divides the limit by the number of gateways (100/min with 2 gateways gives 50/min each). It is approximate and unreliable at low rates or with skewed traffic.
  - The Redis Rate Limiter is a sliding-window log with cluster-wide accuracy and "spike arrest" (it records blocked requests too). It is resource-heavy.
  - The Fixed Window limiter uses one Redis counter.
  - A sentinel-key variant lowers client latency.
  - `drl_threshold` switches between DRL and Redis based on volume.
  - Rate limit exceeded returns 429. Quota exceeded (longer period) returns 403. API-level limits take precedence over key-level limits.
  - Source: [Tyk rate limiting](https://tyk.io/docs/api-management/rate-limit/)

**KrakenD**
- KrakenD:
  - Token bucket. Endpoint `max_rate` uses one shared counter for all clients and returns 503 when exceeded.
  - Per-client `client_max_rate` keys by IP, header, or param and returns 429 when exceeded.
  - Counters are in memory per node: "each machine sees and counts only its passing traffic."
  - A Redis-backed persistent limit exists in Enterprise only.
  - Source: [KrakenD rate limit](https://www.krakend.io/docs/endpoints/rate-limit/)

**AWS API Gateway**
- AWS API Gateway:
  - Token bucket (rate = refill, burst = bucket capacity).
  - Throttles and quotas are "best-effort… targets rather than guaranteed request ceilings".
  - Limits apply in this order: usage-plan per-client/per-method -> per-method stage limits -> account-level per Region -> AWS Regional throttling.
  - Usage plans key clients by API key.
  - Rejections return 429.
  - Source: [AWS API Gateway throttling](https://docs.aws.amazon.com/apigateway/latest/developerguide/api-gateway-request-throttling.html)

**Cloudflare**
- Cloudflare rate limiting rules:
  - Counters are per data center, not global.
  - Limits are approximate: counters can lag a few seconds, and the feature is "not designed to allow a precise number of requests."
  - Characteristics range from IP (Free) up to headers, cookie, ASN, JA3/JA4, body fields, and expressions (Enterprise).
  - Periods run from 10 s to 1 day. The mitigation timeout keeps the action applied even after the rate drops.
  - Source: [Cloudflare rate limiting rules](https://developers.cloudflare.com/waf/rate-limiting-rules/)

**Gateway vs mesh**
- Kubernetes Gateway API covers both north-south (ingress) and east-west (mesh) traffic with shared config. GAMMA (mesh support) has been in the Standard Channel since v1.1.0 and is considered GA. Mesh routes attach to a Service as parentRef (GEP-1324). — [Gateway API for Service Mesh](https://gateway-api.sigs.k8s.io/docs/mesh/); [GAMMA](https://gateway-api.sigs.k8s.io/docs/mesh/gamma/)

### Inferences
Placement trade-offs:

| Placement | Examples | Pros | Cons |
|---|---|---|---|
| Embedded, local memory | NGINX, Envoy local, Kong local, KrakenD, Traefik default, APISIX local | Sub-microsecond decision, no network hop, survives store outage | Limit is per node, so the effective limit is N times the configured limit; skews with LB imbalance and autoscaling |
| Embedded with shared store | Kong redis, APISIX redis, Traefik redis, Tyk Redis | Accurate cluster-wide; simple to deploy | One store round-trip per request; store is a SPOF, so you need fail-open vs fail-closed (`allow_degradation`, Kong `sync_rate`); limiter logic is coupled to each gateway language |
| External decision service (gRPC) | Envoy ratelimit, RLQS | Language-neutral, reusable by gateway and mesh sidecars, independently scalable, central policy and hot reload | Extra network hop plus store hop; needs timeouts, failure_mode, and local pre-filter |
| Quota-lease (RLQS, Tyk DRL style) | Envoy RLQS, Tyk DRL | Near-local latency with global fairness | Approximate; complex rebalancing |

- Industry practice converges on hybrid designs: a local token bucket for burst and DoS protection, then a global check (Envoy two-stage). Cached over-limit keys cut store load (envoyproxy/ratelimit freecache). Async or batched sync is an option (Kong `sync_rate`, RLQS reports).
- Contrast of roles:
  - A rate limiter is a decision function: (key, cost) -> allow/deny plus remaining and reset.
  - A gateway is the enforcement point that builds the key (identity, route, IP) and turns the decision into an HTTP response.
  - A mesh enforces the same policies east-west through sidecars or ambient proxies.
  - An L4/L7 load balancer distributes traffic but usually lacks identity-aware policy.
- Recommendation for an original project: build the limiter as a standalone gRPC service compatible with Envoy's `rls.proto`. Also embed it as a library inside your own gateway, with local token buckets plus a Redis Lua atomic script. The standalone service lets Envoy or Istio users adopt the limiter alone.
- Cross-gateway rejection-code defaults are inconsistent: NGINX 503, APISIX 503, KrakenD endpoint 503 / client 429, Kong/Envoy/AWS/Tyk 429. Defaulting to 429 matches the IETF draft guidance.

### Gaps
- Envoy's default `failure_mode_deny` value and the ratelimit filter timeout default were not shown on the fetched page. Inferred fail-open by default; verify in the proto docs.
- No source here gives the exact Traefik version that added the Redis-backed rate limit.
- No 2024–2026 primary source quantified network overhead of an external ratelimit call (for example, added p99 per Redis or gRPC hop).

## Request pipeline ordering and response semantics (429, Retry-After, IETF RateLimit headers)

### Takeaway
Authentication usually runs before rate limiting so limits can key on consumer or credential (Kong: key-auth priority 1250 > rate-limiting 910). Cheap IP-based limiting can run before auth to protect the auth path itself. The IETF draft is at -12 (Nov 2026). It defines `RateLimit-Policy`, `RateLimit`, and `RateLimit-Partition` as Structured Field Lists. This differs from the older `RateLimit-Limit/Remaining/Reset` triplet that Kong still emits.

### Cited Findings
- Kong static priorities put key-auth at 1250 and rate-limiting at 910; higher priority runs first, so auth precedes limiting by default. Dynamic ordering can flip this (for example, rate-limiting before key-auth). It only affects the access phase and adds per-request sorting latency. — [Kong plugin ordering reference](https://docs.konghq.com/konnect/reference/plugins); [Kong dynamic plugin ordering](https://developer.konghq.com/gateway/plugins/plugin-ordering/)
- In Kong's rewrite phase, the Service and Consumer are not identified yet, so only global plugins run there. Consumer-keyed limits must run in access after auth. — [Kong plugin entity docs](https://developer.konghq.com/gateway/entities/plugin/)
- Kong identifies clients by IP without an auth layer and by Consumer when an auth plugin is configured. — [Kong rate-limiting plugin](https://developer.konghq.com/plugins/rate-limiting/)
- Tyk checks limits from API-level per-endpoint down to key-level global. AWS applies per-client usage plan -> per-method -> account -> Region. — [Tyk](https://tyk.io/docs/api-management/rate-limit/); [AWS](https://docs.aws.amazon.com/apigateway/latest/developerguide/api-gateway-request-throttling.html)
- IETF draft-ietf-httpapi-ratelimit-headers-12 (20 Nov 2026, expires 24 May 2027, WG document, Standards Track intended; the HTTPDIR early review of -10 said "Not ready"):
  - `RateLimit-Policy` parameters: `q` (quota, required), `qu` (quota unit, default "requests"), `w` (window seconds), `pk` (partition key).
  - `RateLimit` parameters: `a` (available quota, required), `w`, `pk`, `c` (request cost).
  - `RateLimit-Partition` is a new field declaring partition dimensions.
  - Older `r`/`t` and limit/remaining/reset terms are not in this version.
  - Fields may appear on any response, not only throttled ones.
  - The suggested 429 problem type is "quota-exceeded" (Section 8.1).
  - When both appear, `Retry-After` takes precedence over the window.
  - Retry-After should not be earlier than the end of the effective window.
  - Source: [IETF datatracker draft](https://datatracker.ietf.org/doc/draft-ietf-httpapi-ratelimit-headers/)
- Kong emits the old-style draft headers (`RateLimit-Limit`, `RateLimit-Remaining`, `RateLimit-Reset`), plus `X-RateLimit-Limit-<period>`/`-Remaining-<period>`. It sends `Retry-After` on 429 and returns a JSON 429 body. `hide_client_headers` suppresses the headers. — [Kong rate-limiting plugin](https://developer.konghq.com/plugins/rate-limiting/)
- APISIX emits `X-RateLimit-Limit/Remaining/Reset`, with per-rule prefixes in rules mode. — [APISIX limit-count](https://apisix.apache.org/docs/apisix/plugins/limit-count/)

### Inferences
- Recommended order for the project's filter chain:
  1. TLS / connection limits
  2. Coarse IP or global local token bucket (DoS shield, cheap, before auth)
  3. AuthN (API key, JWT, mTLS)
  4. AuthZ
  5. Fine-grained per-tenant/consumer/route distributed limit and quota
  6. Request transform
  7. Cache lookup
  8. Upstream with LB, retries, timeouts, and circuit breaker
  9. Response transform and headers
  10. Log and metrics
- Running auth first prevents unauthenticated callers from burning a tenant's quota. Running a coarse limit first protects expensive auth (JWT verification, OAuth introspection).
- Emit draft-12 `RateLimit-Policy`/`RateLimit` (plus `Retry-After` on 429, and an RFC 9457 problem+json body with type quota-exceeded). Optionally emit legacy `X-RateLimit-*` for compatibility. The draft is still churning (-10 judged "Not ready"), so keep header formatting behind a version switch.
- Retried requests (gateway retries to the upstream) should not consume client quota twice. Charge at ingress only.

### Gaps
- Numeric plugin priorities for APISIX (limit-count vs key-auth/jwt-auth) were not retrieved.
- The Kong priority values come from the Konnect reference and may differ per Gateway version.

## Config hot reload, dynamic config via xDS, multi-tenant management APIs, developer portal

### Takeaway
Every leading gateway reloads route and policy config without a restart. The mechanism varies: etcd watch (APISIX), declarative snapshot swap or hybrid CP/DP (Kong), xDS streaming (Envoy, and also the envoyproxy/ratelimit service), or provider watch (Traefik). Limit rules themselves are often runtime-tunable (CEL in Kong, goruntime/xDS in envoy ratelimit).

### Cited Findings
- APISIX uses etcd watch, or standalone file/API snapshots (3.19.0). Kong uses DB-less snapshot replacement, and hybrid mode splits CP/DP. Envoy uses xDS discovery APIs from a management server, and admin is diagnostics-only. Traefik providers watch or poll Docker/K8s/Consul. — [APISIX comparison](https://apisix.apache.org/learning-center/open-source-api-gateway-comparison/)
- envoyproxy/ratelimit reloads YAML via goruntime watch, or pulls config from an xDS server (`GRPC_XDS_SOTW`). — [envoyproxy/ratelimit](https://github.com/envoyproxy/ratelimit)
- Kong can compute `custom_key` and period limits dynamically with CEL expressions, with static fallbacks. Kong `cluster` policy is not supported in hybrid mode or Konnect. — [Kong rate-limiting plugin](https://developer.konghq.com/plugins/rate-limiting/)
- Since 5.3.0, Tyk's `rate_limit_pattern` lets multiple keys share one limit, for example per-developer per-plan. — [Tyk](https://tyk.io/docs/api-management/rate-limit/)
- AWS models multi-tenancy as usage plans plus API keys, with per-client throttle and quota (a monetization/plan tier construct). — [AWS](https://docs.aws.amazon.com/apigateway/latest/developerguide/api-gateway-request-throttling.html)
- Envoy local limiter `filter_enabled`/`filter_enforced`, envoy ratelimit `shadow_mode`, NGINX `limit_req_dry_run`, and Kong's `hide_client_headers` all show that "observe before enforce" is a standard rollout pattern. — [Envoy local](https://www.envoyproxy.io/docs/envoy/latest/configuration/http/http_filters/local_rate_limit_filter); [envoyproxy/ratelimit](https://github.com/envoyproxy/ratelimit); [nginx](https://nginx.org/en/docs/http/ngx_http_limit_req_module.html)

### Inferences
- Project control plane:
  - REST/gRPC admin API for tenants, consumers, plans, routes, and limit policies.
  - Postgres as source of truth.
  - Streaming push (gRPC watch or xDS-style SotW/delta) to data-plane nodes with versioned snapshots and ACK/NACK.
  - Data planes keep serving the last good snapshot if the CP is down (Kong hybrid / Envoy model).
- Include a shadow/dry-run mode per policy from day one. Every mature implementation has one.
- Model plans like AWS usage plans and Tyk policies: plan -> rate (token bucket) plus quota (long-period counter). Quota exhaustion is distinct from a rate limit (Tyk uses 403 for quota; the IETF draft allows 429 with the quota-exceeded problem type).

### Gaps
- Developer-portal features (self-service key issuance, docs, analytics) were not researched against primary sources in this pass.
- Delta-xDS vs SotW trade-offs and Envoy xDS ACK/NACK semantics were not fetched.

## Performance numbers and implementation languages

### Takeaway
Kong 3.16 publishes about 144k RPS with no plugins and about 120k RPS with rate limiting on a c5.4xlarge, so rate limiting costs about 17% of throughput and about 2 ms of p99. Credible independent cross-gateway benchmarks from 2025–2026 are scarce. Most published comparisons are vendor-sponsored or unverified blogs.

### Cited Findings
- Kong Gateway 3.16 official benchmark setup: single AWS c5.4xlarge, 16 workers, HTTPS, k6, five 15-minute runs averaged. — [Kong benchmarks](https://developer.konghq.com/gateway/performance/benchmarks/)

| Scenario (routes/consumers) | RPS | p95 (ms) | p99 (ms) |
|---|---|---|---|
| Proxy, no plugins (1/0) | 144,273.5 | 2.89 | 4.5 |
| Proxy, no plugins (100/0) | 139,640.9 | 3.04 | 4.59 |
| Rate limit (1/0) | 120,012.0 | 3.55 | 6.54 |
| Rate limit (100/0) | 116,350.0 | 3.72 | 6.63 |
| Rate limit + key-auth (1/1) | 102,088.8 | 4.41 | 8.45 |
| Rate limit + key-auth (100/100) | 97,290.2 | 4.69 | 8.65 |
| Rate limit + basic-auth (100/100) | 94,543.1 | 4.82 | 9.26 |

- F5/NGINX vendor study: NGINX sustained 30,000 RPS vs Kong Enterprise 20,000 RPS under a 30 ms latency cutoff. It is old and vendor-sponsored. — [F5 blog](https://www.f5.com/company/blog/nginx/benchmarking-api-management-solutions-nginx-kong-amazon-real-time-apis)
- A 2026 blog lists approximate K8s gateway figures: APISIX about 40k+, Kong about 25k+, Traefik about 20k+ RPS. The methodology is not verifiable, and the post says results vary with plugins, TLS, and backend latency. Low reliability. — [lucaberton.com](https://lucaberton.com/blog/kong-vs-envoy-vs-traefik-api-gateway-2026/)
- Languages:
  - APISIX and Kong: Lua on OpenResty/LuaJIT.
  - Envoy: C++.
  - Traefik: Go.
  - envoyproxy/ratelimit: Go.
  - Sources: [APISIX comparison](https://apisix.apache.org/learning-center/open-source-api-gateway-comparison/); [envoyproxy/ratelimit](https://github.com/envoyproxy/ratelimit)
- The APISIX comparison (Oct 2026: APISIX 3.19.0, Kong 3.9.4, Envoy 1.40.0) deliberately publishes no benchmark numbers and advises workload-specific testing. — [APISIX comparison](https://apisix.apache.org/learning-center/open-source-api-gateway-comparison/)

### Inferences
- Kong 3.16 deltas:
  - Adding rate limiting costs about 24k RPS (-17%) and +2.0 ms p99.
  - Adding key-auth on top costs another about 18k RPS (-15%) and +1.9 ms p99.
  - That makes auth plus limiting about 30% of raw proxy throughput. This is a realistic budget target: an in-process limiter should add at most about 1–2 ms p99 at about 100k RPS per 16-vCPU node.
- Language rationale:
  - C++ (Envoy) gives predictable latency and no GC, at the cost of extension complexity (mitigated with Wasm or Lua filters).
  - OpenResty/LuaJIT (Kong, APISIX) gives NGINX's event loop plus scriptable plugins.
  - Go (Traefik, Tyk, KrakenD, envoy ratelimit) gives developer speed and a good concurrency model, with GC pauses as the trade-off.
  - Rust is the emerging option for new proxies (memory safety without GC). No primary benchmark source was gathered on Rust gateways in this pass.
- For a portfolio or original project, a Go or Rust data plane with a Go limiter service is defensible. Benchmark it with k6 or wrk2 using Kong's methodology (fixed instance, HTTPS, multiple long runs, report p95/p99) so the numbers are comparable to Kong's published table.

### Gaps
- No official 2024–2026 published RPS/latency numbers were retrieved for Envoy, APISIX, Traefik, Tyk, or KrakenD. APISIX and KrakenD have benchmark pages not fetched here.
- No primary source on Rust-based gateways (Pingora-based proxies and similar) was collected. Cloudflare's Pingora is widely reported as Rust, but no source was fetched here.
- The Tyk gateway's implementation language is not confirmed by the fetched page (it is widely known as Go, but not cited here).
