# 01 · Overview (PRD)

[Index](README.md) · Next: [02 · Architecture](02-architecture.md)

> Status: **Draft for review** (16 Dec 2026). Built from the research report [`reports/Distributed rate limiter gateway design.md`](../reports/Distributed%20rate%20limiter%20gateway%20design.md).

## Problem

APIs need two things in front of them:

- **Routing:** an API gateway that terminates client traffic, authenticates callers and routes requests to upstream services.
- **Limiting:** a rate limiter that stops any one caller, tenant or route from using up shared capacity. This is OWASP API4:2023, "Unrestricted Resource Consumption".

Existing products force a trade-off:

- **Per-node counters** (NGINX `limit_req`, Envoy local, Kong `local`) are fast. Each node counts on its own, so N nodes let through about N times the limit.
- **Every request asks Redis** (Kong `redis`, Traefik `redis`). This is accurate, but adds latency and makes Redis a single point of failure.
- **LLM traffic** is priced in tokens, and the cost is only known after the response ends. Request-count limits don't fit it.

## What Infinity Void is

An original, open-source, distributed rate limiter and API gateway, written in Go:

1. **Rate-limit engine.** A Go library with a local GCRA/token bucket and a global GCRA stored atomically in Valkey. These form a two-stage limiter, and each policy chooses fail-open or fail-closed.
2. **Gateway (data plane).** A reverse proxy that runs limiting inside its request pipeline: IP limit, auth, route, policy limit, proxy.
3. **`ratelimitd`.** The same engine exposed as a gRPC service that speaks Envoy's `rls.proto` v3. Envoy, Envoy Gateway and Istio can then use it as their global limiter.
4. **Control plane.** Versioned policies in Postgres, an admin API and a live push to the gateways.
5. **AI traffic.** Weighted-cost limits that reserve at admission and settle at the end, for LLM token budgets and per-tenant dollar budgets.

## Users

- **Platform or backend engineers** protecting their APIs.
- **SaaS teams** that need per-tenant quotas.
- **Teams already running Envoy** that want a drop-in global rate-limit service.

## Goals (measurable)

| Goal | Target |
|---|---|
| Limiter overhead on the hot path | p99 ≤ 2 ms added. Kong's published cost of rate limiting is about 2 ms p99. |
| Gateway throughput, 1 node, 4 vCPU | ≥ 30k RPS with limiting on, in our own open-loop k6 benchmark |
| Global accuracy | Over-admission ≤ 1% at 3 gateway nodes, measured |
| Store outage behaviour | The policy's fail mode applies within the store timeout (default 5 ms); no request hangs |
| Correct 429 semantics | `Retry-After`, plus IETF `RateLimit` / `RateLimit-Policy` headers (draft -12) |

## Non-goals (v1)

- A developer portal, monetisation or billing.
- Full Kubernetes Gateway API conformance. Phase 6 adds Gateway API-style config, not conformance.
- L4/eBPF DDoS protection. That belongs below the gateway.
- Rewriting Envoy. We interoperate with it instead.

## Constraints

- Free or open-source tooling only. The licence is Apache-2.0.
- Must run on one laptop through Docker Compose, and on Kubernetes through Helm.
- Never log raw API keys or full IPs. See [06 · Security & compliance](06-security-compliance.md).

## Open questions

1. ~~GCRA or sliding-window-counter as the default *global* algorithm?~~ **Decided (22 Dec 2026):** GCRA: one key, one timestamp, exact. Sliding window is kept as an option.
2. ~~Should `ratelimitd` (Envoy compatibility) come before the control plane?~~ **Decided (20 Dec 2026):** yes. It shipped in Phase 3; the control plane is Phase 4.
3. ~~Do you plan to monetise this?~~ **Decided (22 Dec 2026):** no. If that changes, the EU Cyber Resilience Act starts to apply. See doc 06.
