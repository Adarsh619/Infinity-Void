# 02 · Architecture & Design

Previous: [01 · Overview](01-overview.md) · [Index](README.md) · Next: [03 · Algorithms](03-algorithms.md)

> Status: **Draft for review**. This document is the spec that the Phase 1 plan implements.

## 1. Rate limiter vs API gateway: how they relate

| | API gateway | Rate limiter |
|---|---|---|
| Question it answers | *Where does this request go, and is the caller allowed?* | *Is this caller allowed **now**, given how much they have used?* |
| State | Mostly stateless: config, routes, keys | Stateful: counters per key, shared across nodes |
| Responsibilities | TLS, routing, authN/Z, transforms, retries, timeouts, load balancing, observability | Algorithms, quotas, burst control, fairness, load shedding |
| Failure impact | Gateway down means the API is down | Limiter down means fail open (overload risk) or fail closed (outage) |
| Where it lives | Edge / data plane | (a) a filter inside the gateway, (b) a sidecar, or (c) an external service called over gRPC |

**Infinity Void uses two of those placements:** the engine is a **library embedded in the gateway** (a), and the same engine is a **standalone gRPC service** (c) for Envoy users. One engine and one set of semantics serve both.

## 2. System diagram

```mermaid
flowchart LR
  C[Clients] -->|HTTPS| LB[L4 LB]
  LB --> G1[Gateway node 1]
  LB --> G2[Gateway node 2]
  LB --> G3[Gateway node N]
  subgraph DataPlane[Data plane - Go]
    G1 & G2 & G3 -->|local bucket miss / check| V[(Valkey cluster<br/>GCRA state)]
  end
  E[Envoy / Envoy Gateway] -->|gRPC rls.proto v3| R[ratelimitd]
  R --> V
  CP[Control plane<br/>admin API] -->|long polling: versioned configs| G1 & G2 & G3 & R
  CP --> PG[(Postgres<br/>configs, key hashes, audit log)]
  G1 & G2 & G3 & R -->|OTLP| O[OTel Collector] --> P[Prometheus/Grafana + Tempo]
  G1 & G2 & G3 -->|HTTP/2 preferred| U[Upstream services]
```

## 3. Request pipeline (gateway)

The order matters. A cheap per-IP limit runs before auth, so a flood of bad API keys can't burn CPU on auth checks. The precise per-tenant limit runs after auth, so it can key on the authenticated identity. This follows Kong (key-auth priority 1250 runs before rate-limiting at 910) and Envoy's two-stage practice.

```mermaid
sequenceDiagram
  participant Cl as Client
  participant GW as Gateway
  participant L as Local bucket
  participant V as Valkey
  participant Up as Upstream
  Cl->>GW: request
  GW->>GW: 1. request ID, size limits, header normalisation
  GW->>L: 2. coarse per-IP limit (local only)
  GW->>GW: 3. authenticate (API key -> HMAC lookup)
  GW->>GW: 4. route match -> policy
  GW->>L: 5a. local pre-check (absorbs bursts, caches "blocked")
  GW->>V: 5b. global GCRA (Lua, atomic, server TIME, 5 ms timeout)
  alt denied
    GW-->>Cl: 429 + Retry-After + RateLimit headers
  else allowed / store error + fail_open
    GW->>Up: 6. proxy
    Up-->>GW: response
    GW-->>Cl: response + RateLimit headers
  end
```

## 4. Rate-limit engine design

- **Interface (Go):** `Limiter.Allow(ctx, key string, p Policy, cost int64) (Decision, error)`. `cost` defaults to 1. Weighted cost covers GraphQL complexity and LLM tokens.
- **Local stage:** an in-memory GCRA per key, sharded mutex map, with an idle-key sweep. A local deny is final. A local allow goes on to the global check.
- **Global stage:** GCRA in one Valkey Lua script. It reads one key, uses the server's `TIME` (so gateway clocks can't skew it), and writes the key with a TTL of the time until the bucket is full again. That's 1 key and 1 round trip per decision.
- **Tiered limiter:** local, then global. A store error or timeout applies the policy's `fail_open` setting. A short-lived local cache of "blocked" decisions stops a flood of denied traffic from reaching Valkey.
- **Shadow mode** (Phase 3): the decision is computed and recorded, but always allowed.
- **Reserve and settle** (Phase 5): at admission the gateway takes an estimated cost. When the response or stream ends, it charges or refunds the difference. A stream cut off by a disconnect is still charged.

Algorithm details: [03 · Algorithms](03-algorithms.md).

## 5. Data model

**Valkey** (hot state):

| Key | Value | TTL |
|---|---|---|
| `iv:{<policy>:<keyhash>}` | GCRA theoretical arrival time (TAT), in µs | the time until the bucket is full again, rounded up |

The `{…}` hash tag keeps each key on one cluster slot. Single-key scripts are always slot-safe.

**Postgres** (control plane, Phase 4): `configs(kind, version, body, …)`, `active(kind, version)`, `api_keys(id, tenant, hash, …, revoked_at)`, `audit_log(id, at, actor, action, target)` and `state(seq)`.

A config is stored as one whole, versioned YAML document, not as `routes` and `policies` tables (decided 22 Dec 2026). The control plane checks it with the gateway's own loader, and a rollback activates an older version. The cost is that single routes can't be edited through the API. Details are in the [Phase 4 spec](superpowers/specs/2026-12-22-phase4-control-plane-design.md).

API keys are stored as **HMAC-SHA-256 with a secret pepper**, never in plain text. Valkey keys use the same HMAC, so a dump of Valkey contains no raw keys or raw IPs.

## 6. Failure modes and defaults

| Failure | Behaviour |
|---|---|
| Valkey slow or down | 5 ms timeout. The policy's `fail_open` applies (default **true** for standard APIs, as at Stripe, Uber and Envoy). A circuit breaker stops calls for 1 s after repeated errors. |
| Clock skew between gateways | Avoided: the global script uses Valkey `TIME` |
| Concurrent updates to one key | Avoided: one atomic Lua script per decision |
| Hot key or flood of denied traffic | Local cache of "blocked" decisions until `RetryAfter` |
| Spoofed `X-Forwarded-For` | Only trusted when the direct peer is in `trusted_proxies`; otherwise key on `RemoteAddr` |
| Control plane or Postgres down (Phase 4b) | Nodes keep running. With `-state-dir` they also restart from their last good config. Changes and key revocations wait until the control plane answers. |
| The same, for a new Kubernetes pod (Phase 4c) | It can't start: it has no saved config yet. Running pods, and containers that restart inside their pod, are unaffected. |
| A config that a node can't use (Phase 4b) | The node keeps the old one and reports the error to the control plane. |
| Request smuggling | Go `net/http` strict parsing; prefer HTTP/2 to upstreams; drop hop-by-hop headers (ReverseProxy) |

## 7. Response semantics

- A deny returns **`429 Too Many Requests`**, a JSON body `{"error":"rate_limited","retry_after_s":N}` and `Retry-After: <seconds>`.
- Every response carries rate-limit headers. The header writer is one function behind a config switch (`headers: legacy | ietf | off`).
  - **Phase 1 default, `legacy`:** `X-RateLimit-Limit`, `X-RateLimit-Remaining` and `X-RateLimit-Reset` (seconds).
  - **`ietf`** follows draft-ietf-httpapi-ratelimit-headers -12 (20 Nov 2026): `RateLimit-Policy` with params `q`, `qu`, `w`, `pk`, and `RateLimit` with params `a`, `w`, `pk`, `c`. The older `r`/`t` params were dropped.
- ⚠️ Add `ietf` in Phase 2, after checking the parameter meanings against the live draft. The research flagged them, and the draft is still changing.

## 8. Roadmap (phases)

| Phase | Deliverable | Plan |
|---|---|---|
| 0 | Repo, licence, CI, docs skeleton | folded into Phase 1 Task 1 |
| **1** | **Engine (local + Valkey GCRA + tiered) + gateway walking skeleton + Compose** | [plan](superpowers/plans/2026-12-16-phase1-engine-and-gateway.md) |
| 2 | API-key auth (HMAC), multi-dimension keys (IP / key / tenant / route), config hot reload, OpenTelemetry metrics and traces | [2a](superpowers/plans/2026-12-16-phase2a-auth-and-keys.md), [2b](superpowers/plans/2026-12-17-phase2b-reload-and-observability.md), [2c](superpowers/plans/2026-12-20-phase2c-hardening-and-headers.md) |
| 3 | `ratelimitd`: Envoy `rls.proto` v3 gRPC service, descriptors, shadow mode | [plan](superpowers/plans/2026-12-20-phase3-ratelimitd.md) |
| 4 | Control plane: Postgres, admin API, policy versions, gateways that follow it, Helm chart ([guide](08-kubernetes.md)) | [design](superpowers/specs/2026-12-22-phase4-control-plane-design.md), [4a plan](superpowers/plans/2026-12-22-phase4a-control-plane-store-and-api.md), [4b plan](superpowers/plans/2026-12-22-phase4b-nodes-follow-control-plane.md), [4c plan](superpowers/plans/2026-12-23-phase4c-kubernetes.md) |
| 5 | AI gateway: token cost reserve and settle, per-tenant dollar budgets, streaming settle, MCP route with per-tool limits | [design](superpowers/specs/2026-12-24-phase5-ai-gateway-design.md), [5a plan](superpowers/plans/2026-12-24-phase5a-token-limits.md) |
| 5d | Calendar quotas (fixed windows for monthly limits), a sliding-window-counter policy type, Gradient2 concurrency limiter per upstream (load shedding returns 503, client limits 429) | later plan |
| 6 | Hardening: k6 open-loop benchmarks, toxiproxy chaos, fuzzing, SLSA L3 signed releases, Gateway API-style config | later plan |
