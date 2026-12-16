# Rate-Limiting Algorithms and Distributed Rate-Limit State (research as of Dec 2026)

Source-date legend: [2015–2017] = older foundational writeup, still widely referenced; [2021–2023] = mid; [2025–2026] = current.

## 1. How each algorithm works: math, state per key, precision, bursts

### Takeaway
Token bucket and GCRA (which is mathematically the same family, stored as one timestamp) give O(1) state with controlled bursts. The sliding window counter gives about 0.003% wrong decisions for 2 integers per key. Fixed window is cheapest but lets up to about 2x the limit through at window edges. Sliding window log is exact but costs memory per request. For a gateway default, choose GCRA or token bucket for burst-shaped limits and sliding window counter for "N per window" quotas.

### Cited Findings
- **Fixed window:** one counter per key per window. A burst at the end of one window plus the start of the next can let through about 2x the allowed requests. It is simple and atomic in Redis (INCR + EXPIRE). — [Figma, 2017 (older)](https://www.figma.com/blog/an-alternative-approach-to-rate-limiting/)
- **Sliding window log:** stores one timestamp per request, so it is exact but memory-heavy. Figma estimated about 20 MB for one example limit. — [Figma, 2017 (older)](https://www.figma.com/blog/an-alternative-approach-to-rate-limiting/)
- A 2026 survey models the rolling window log at 8L bytes per user, which is about 800 MB for 1M users at L=100. It models token bucket and fixed window at about 16 MB. Its Redis implementation is a sorted set using ZREMRANGEBYSCORE + ZCARD + ZADD, each O(log N), wrapped in Lua for atomicity. The paper is analytic only and reports no benchmarks. — [Guan, arXiv:2602.11741, Feb 2026](https://arxiv.org/html/2602.11741)
- **Sliding window counter (Cloudflare variant):** estimate = prev_count × (overlap fraction of the previous window) + curr_count. Worked example: limit 50/min, prev = 42, curr = 18, 15 s into the current minute, so 42 × 0.75 + 18 = 49.5. State is 2 numbers per key. — [Cloudflare, 2017 (older)](https://blog.cloudflare.com/counting-things-a-lot-of-different-things/)
- **Cloudflare accuracy measurement:** across 400M requests from 270K sources, 0.003% of requests were wrongly allowed or limited. The average difference from the true rate was 6%. 3 sources were falsely allowed, each less than 15% over the threshold. 0 sources were falsely limited. — [Cloudflare, 2017 (older)](https://blog.cloudflare.com/counting-things-a-lot-of-different-things/)
- **Sliding window counter (Figma variant):** the window is split into sub-buckets of 1/60 of the window, for example minute counters for an hourly limit, stored in a per-user Redis hash. The sum is taken over the buckets in the window. This needed about 2.4 MB versus about 20 MB for the log in their example. Figma errs strict by including one extra sub-bucket. — [Figma, 2017 (older)](https://www.figma.com/blog/an-alternative-approach-to-rate-limiting/)
- Figma rejected token bucket because a read-then-write in Redis is non-atomic and races without Lua or locks. — [Figma, 2017 (older)](https://www.figma.com/blog/an-alternative-approach-to-rate-limiting/)
- **Token bucket:** each user has a bucket, each request consumes a token, tokens refill over time, and the request is rejected when the bucket is empty. It allows brief bursts. Stripe implemented it in Redis. — [Stripe, 2017 (older)](https://stripe.com/blog/rate-limiters)
- **GCRA:** emission interval T = period / rate. Burst tolerance τ is the burst capacity. State is a single timestamp, TAT (theoretical arrival time). For a first request, TAT = now + cost×T. Otherwise, allow_at = TAT − (τ + T); allow if allow_at ≤ now, else deny. On allow, TAT advances by T (× cost). Use the store's clock (Redis `TIME`) to avoid drift between app nodes. — [Brandur, 2015 (older)](https://brandur.org/rate-limiting)
- GCRA is "a leaky bucket-type scheduling algorithm providing a rolling time window and doesn't depend on a background drip process". It is O(1). Dragonfly ships `CL.THROTTLE <key> <max_burst> <count per period> <period> [<quantity>]` natively. Redis needs the redis-cell module. Limits are passed on every call, so they can be reconfigured on the fly. The reply includes limited?, limit, remaining, retry-after and reset. — [Dragonfly docs](https://www.dragonflydb.io/docs/command-reference/strings/cl.throttle); [redis-cell](https://github.com/brandur/redis-cell)
- **Leaky bucket as a meter (Shopify):** Shopify's GraphQL Admin API uses a leaky bucket over a *calculated query cost*. The requested cost, computed from the selected fields, is checked before execution. The actual cost is refunded to the bucket after execution. A single query is capped at 1,000 points. Restore rates are 100 pts/s (Standard), 200 (Advanced), 1,000 (Plus) and 2,000 (Commerce Components). — [Shopify docs, current](https://shopify.dev/docs/api/usage/limits); [Shopify GraphQL limits](https://shopify.dev/docs/apps/build/apis/graphql-admin/rate-limits)
- Redis's own tutorial implements fixed window, sliding log, sliding counter, token bucket and leaky bucket as Lua via EVAL. It warns that Lua blocks the event loop, so scripts should stay short. It recommends the sliding window counter as the best balance for most APIs. — [redis.io tutorial](https://redis.io/tutorials/howtos/ratelimiting/); [redis.io rate limiter use case](https://redis.io/docs/latest/develop/use-cases/rate-limiter/)

### Inferences
- Summary matrix, synthesized from the sources above:

  | Algorithm | State/key | CPU per check | Burst behavior | Accuracy |
  |---|---|---|---|---|
  | Fixed window | 1 int + TTL | O(1) INCR | up to 2x at edges | low |
  | Sliding log | N timestamps (ZSET) | O(log N) | exact | exact |
  | Sliding counter (2-window) | 2 ints | O(1) | smoothed | ~0.003% error (Cloudflare) |
  | Sliding counter (k sub-buckets) | k ints (hash) | O(k) | smoothed | tunable by k |
  | Token bucket | tokens + last_refill (2 values) | O(1), needs atomic RMW | burst ≤ capacity | exact for its model |
  | Leaky bucket (queue) | FIFO queue | O(1) + scheduler | none: output smoothed, adds latency | exact |
  | Leaky bucket (meter) / GCRA | 1 timestamp (TAT) | O(1) | burst ≤ τ | exact for its model |

- A leaky bucket "as a meter" is equivalent to GCRA and to a token bucket with a mirrored view: the bucket fills instead of draining. A leaky bucket "as a queue" delays requests instead of rejecting them. That is a shaper, not a policer, and is rarely right for an API gateway because it holds connections open.
- Token bucket math: tokens = min(capacity, tokens + (now − last) × rate); allow if tokens ≥ cost, then tokens −= cost. GCRA maps onto it with capacity = τ/T + 1 and rate = 1/T. GCRA needs one fewer stored field and no float accumulation.
- Cost-based limiting (Shopify points, the IETF draft `c` parameter) generalizes every bucket algorithm: replace "1 request" with "cost units". This matters for GraphQL and LLM token-metered gateways.

### Gaps
- No 2024–2026 primary benchmark compares the CPU or latency of these algorithms on Redis/Valkey/Dragonfly. The 2026 arXiv paper is analytic only.
- Cloudflare's 0.003% figure is from 2017. No newer Cloudflare accuracy measurement was found.

## 2. Distributed state options

### Takeaway
The dominant production pattern is still centralized Redis (sharded, with atomic Lua). Hyperscale designs (Uber 2026, Cloudflare, Envoy two-stage) move toward local enforcement plus asynchronous aggregation, trading a few seconds of staleness for removing the per-request network hop.

### Cited Findings
- **GitHub (sharded, replicated Redis):** the app shards keys across Redis clusters, each with 1 primary for writes and replicas for reads. Atomic Lua scripts: RATE_SCRIPT increments and resets on a new window, and stores the expiry under a companion `:exp` key. CHECK_SCRIPT reads both. GitHub moved off Memcached because per-DC memcache broke counts when requests crossed DCs, and cache eviction reset windows. Redis was chosen over the MySQL KV store to keep write load off MySQL primaries. — [GitHub blog, Apr 2021, updated Mar 2023](https://blog.github.com/engineering/infrastructure/how-we-scaled-github-api-sharded-replicated-rate-limiter-redis/)
- **Redis Cluster constraint:** a Lua script may only touch keys in one hash slot. Single-key algorithms are unaffected. The two-key sliding counter must use hash tags, e.g. `{user123}:curr` / `{user123}:prev`. — [redis.io tutorial](https://redis.io/tutorials/howtos/ratelimiting/)
- **Envoy / Lyft ratelimit service (envoyproxy/ratelimit):** Go gRPC service with fixed windows anchored to the Unix epoch, plus opt-in calendar MONTH/WEEK/YEAR. Redis is the backend, optionally with a separate Redis for per-second limits. Pipelining gives one write and one read per request. `REDIS_PIPELINE_WINDOW` batches writes and is required for Cluster mode. A local freecache of over-limit keys skips Redis for already-blocked keys. Near-limit stats fire at 80% (`NEAR_LIMIT_RATIO`). Rules can run in `shadow_mode`. Memcache is experimental. Config is YAML `domain` + nested `descriptors` (key/value/rate_limit). — [envoyproxy/ratelimit README](https://github.com/envoyproxy/ratelimit)
- **Envoy two-stage design:** a coarse local token bucket absorbs large bursts before they hit the global service, then a fine-grained global limit applies. **RLQS (quota-based):** Envoy buckets requests, periodically reports load, and receives quota assignments from a Rate Limit Quota Service, giving fair sharing across Envoy instances. Envoy docs say no open-source reference RLQS server exists. It can be used with Google Cloud's service. — [Envoy docs, current](https://www.envoyproxy.io/docs/envoy/latest/intro/arch_overview/other_features/global_rate_limiting)
- **Cloudflare (per-PoP, async):** anycast routes an IP to the same PoP, so each PoP counts in isolation. Twemproxy plus Twemcache use consistent hashing to limit key remapping on resize. Only GET/SET/INCR are used. Increments are asynchronous, so they never block requests. Once over the limit, a mitigation flag is set PoP-wide. Servers cache the mitigation locally until its known end time, which removes further lookups for that client. — [Cloudflare, 2017 (older)](https://blog.cloudflare.com/counting-things-a-lot-of-different-things/)
- **Uber Global Rate Limiter (2026):** Uber replaced per-service Redis-backed token buckets. Those added latency, needed deploys to change thresholds, and fragmented observability. The new design has 3 tiers: rate-limit clients in the service-mesh data plane enforce locally, zone aggregators collect metrics, and regional/global controllers compute limits and push drop-ratio directives back. The token bucket was fully deprecated in favor of probabilistic dropping, e.g. drop 10%. It runs at more than 80M RPS across 1,100 services and absorbed a 15x surge. Uber judged that central Redis would need "hundreds of Redis clusters". Decisions lag by up to 2–3 s. Clients fail open if the control plane is down. — [Uber blog, Feb 2026](https://www.uber.com/blog/ubers-rate-limiting-system/); [InfoQ, Feb 17 2026](https://www.infoq.com/news/2026/02/uber-openai-rate-limiting)
- **OpenAI (Codex/Sora, 2026):** a real-time access engine runs a "waterfall": allow up to the rate limit, then draw from a credit balance. The access decision is synchronous. Credit debits settle asynchronously via a stream processor, with idempotency keys to prevent double charges. No latency or RPS numbers were published. — [InfoQ, Feb 2026](https://www.infoq.com/news/2026/02/uber-openai-rate-limiting)
- **DragonflyDB:** native GCRA `CL.THROTTLE` command, which removes the need for custom Lua for GCRA. — [Dragonfly docs](https://www.dragonflydb.io/docs/command-reference/strings/cl.throttle); [Dragonfly blog](https://dragonflydb.io/blog/introducing-a-rate-limiting-api-by-dragonfly)
- The 2026 survey argues rate limiting should pick AP (availability over consistency): "losing a few rate limit counts during a partition is preferable to dropping all legitimate traffic". It acknowledges that async replication loses acknowledged writes on failover. — [arXiv:2602.11741](https://arxiv.org/html/2602.11741)

### Inferences
- Design spectrum, from most accurate and slowest to least accurate and fastest:
  1. Synchronous central store per request (GitHub, Stripe): exact, +1 RTT per request.
  2. Central store plus local negative cache (Envoy freecache, Cloudflare mitigation flag): near-exact. Blocked traffic costs 0 RTT.
  3. Local bucket with periodic quota lease or report (Envoy RLQS): bounded overshoot of about nodes × lease size.
  4. Local enforcement with async aggregation and pushed drop ratios (Uber GRL): seconds of lag, no hot path dependency.
- Consistent-hash sharding of keys to limiter nodes (Cloudflare, GitHub app-side sharding) gives each key a single writer. That avoids CRDT merging for most cases. G-counter or PN-counter CRDTs over gossip only become attractive for multi-region active-active limits that cannot tolerate cross-region RTT.
- Valkey (the BSD-licensed Redis fork) should be drop-in for EVAL/EVALSHA, Functions and Cluster hash-tag semantics, since the scripts above use only core commands. This is not verified against a source in this research.
- Redis Functions (Redis 7+) are a cleaner deployment unit than EVALSHA. They are loaded once, survive restarts, and avoid NOSCRIPT retries. No rate-limiter-specific writeup was found.

### Gaps
- No primary 2024–2026 source quantifies Valkey or Dragonfly versus Redis throughput for rate-limit scripts.
- No production writeup was found for CRDT or gossip rate-limit counters. The design is plausible, but its claims are unsourced here.
- No public open-source RLQS server implementation exists, per the Envoy docs.
- Redis Functions vs EVALSHA for rate limiting: no authoritative comparison found.

## 3. Failure modes

### Takeaway
Industry consensus is to fail open for rate limiters: Stripe, Uber and the AP argument all point that way. Pair this with tight timeouts and in-flight caps on the limiter client. Clock skew is avoided by using one time source (store `TIME` or app time used consistently) and TTLs padded beyond the window. Races are avoided by doing the read-modify-write atomically in Lua.

### Cited Findings
- **Fail open:** "catching exceptions at all levels so that any coding or operational errors would fail open". Stripe also advises dark-launching limiters, using feature flags or kill switches, and returning 429 for user limits versus 503 for load shedding. — [Stripe, 2017 (older)](https://stripe.com/blog/rate-limiters)
- Uber's GRL fails open when its control plane is unavailable. — [Uber blog, 2026](https://www.uber.com/blog/ubers-rate-limiting-system/)
- **Latency budget:** envoyproxy/ratelimit waits only until the caller's gRPC deadline, then errors so the caller applies its failure mode. An I/O timeout closes and redials dead connections. `REDIS_MAX_INFLIGHT` rejects excess calls immediately as backpressure. It exposes `/ready` (Redis PING) and `/healthcheck`. — [envoyproxy/ratelimit](https://github.com/envoyproxy/ratelimit)
- **Race conditions:** a non-atomic read-modify-write loses updates. Example: a counter goes 31 to 32 instead of 33 under 2 concurrent requests. The fix is a Lua script. — [arXiv:2602.11741](https://arxiv.org/html/2602.11741); [Figma 2017](https://www.figma.com/blog/an-alternative-approach-to-rate-limiting/)
- **Clock skew and replica staleness (GitHub):** reset times "wobbled" when computed as Redis TTL plus Ruby `Time.now`. The fix was to store the reset timestamp. Replicas do not expire keys themselves, and primaries expire lazily, so a stale replica read plus a primary write gave contradictory responses. The fix moved expiry logic into the app and ignores stale data. Keys get TTL = reset + 1 s so skew never deletes live windows. An open issue remains: counting at request end lets in-flight requests overshoot. — [GitHub, 2021/2023](https://blog.github.com/engineering/infrastructure/how-we-scaled-github-api-sharded-replicated-rate-limiter-redis/)
- **GCRA clock:** use the data store's clock (Redis `TIME`) to avoid drift across app nodes. — [Brandur, 2015](https://brandur.org/rate-limiting)
- **Hot keys and thundering herd:** Cloudflare caches the mitigation decision locally until its known expiry. envoyproxy/ratelimit caches over-limit keys locally. Both stop a blocked hot key hammering the store. — [Cloudflare](https://blog.cloudflare.com/counting-things-a-lot-of-different-things/); [envoyproxy/ratelimit](https://github.com/envoyproxy/ratelimit)
- Removing the external Redis dependency "significantly reduced tail latency" at Uber. — [InfoQ, 2026](https://www.infoq.com/news/2026/02/uber-openai-rate-limiting)
- **Client herd after 429:** Discord tells clients to honor `Retry-After` / `retry_after` and not hard-code limits. It temporarily IP-bans clients exceeding 10,000 invalid (401/403/429) requests per 10 minutes. — [Discord docs](https://docs.discord.com/developers/topics/rate-limits)

### Inferences
- Use a per-route fail mode: fail open by default, and fail closed only on abuse-sensitive routes such as login, OTP and signup, where a local fallback bucket can stand in.
- Hard p99 budget suggestion: limiter call ≤ 1–2 ms in-DC with a deadline about 5 ms, then fall back to the local bucket. No source states this specific number. It is derived from the deadline-based design above.
- Partitions: a local fallback token bucket sized at global_limit / N_nodes bounds overshoot during a store outage.
- Add jitter to `Retry-After` and reset values to avoid synchronized client retries. This is a standard practice, not sourced here.

### Gaps
- No published p99 Redis latency figure for a rate-limit hot path was found in 2024–2026 sources.
- Hot-key sharding techniques, such as splitting one key into k sub-counters, are not documented in the fetched primary sources.

## 4. Published engineering writeups: what each chose

### Takeaway
Stripe and GitHub chose a synchronous Redis-centered design, Cloudflare uses per-PoP memcache with async counts, Figma uses Redis sliding sub-bucket counters, Shopify uses a cost-based leaky bucket, Lyft/Envoy uses fixed windows in Redis behind a gRPC service, Uber (2026) moved to control-plane probabilistic shedding, and Discord exposes per-route buckets via headers.

### Cited Findings
- **Stripe (2017):** runs 4 limiter types: request-rate token bucket in Redis, concurrent-requests limiter, fleet-usage load shedder (reserves capacity for critical traffic such as charges, returns 503), and worker-utilization load shedder (sheds test-mode traffic first, reduces gradually to avoid oscillation). — [Stripe](https://stripe.com/blog/rate-limiters)
- **GitHub (2021/2023):** sharded, replicated Redis with Lua, app-side sharding and reads from replicas. Fixes for wobble and stale replicas are detailed in Section 3. — [GitHub](https://blog.github.com/engineering/infrastructure/how-we-scaled-github-api-sharded-replicated-rate-limiter-redis/)
- **Cloudflare (2017):** sliding window counter in Twemcache per PoP, 0.003% error. — [Cloudflare](https://blog.cloudflare.com/counting-things-a-lot-of-different-things/)
- **Figma (2017):** sliding window counters in a Redis hash with 1/60 sub-buckets, about 2.4 MB vs 20 MB. After a spam attack, Figma switched from 429s to shadow bans because attackers made new accounts. — [Figma](https://www.figma.com/blog/an-alternative-approach-to-rate-limiting/)
- **Shopify (current docs):** calculated query cost with a leaky bucket and refunds of unused cost. — [Shopify](https://shopify.dev/docs/api/usage/limits)
- **Lyft / Envoy:** envoyproxy/ratelimit, a Go service with fixed windows in Redis. — [GitHub repo](https://github.com/envoyproxy/ratelimit)
- **Uber (2026):** GRL, 80M+ RPS, 1,100 services, probabilistic drop, 2–3 s lag, fail open. — [Uber](https://www.uber.com/blog/ubers-rate-limiting-system/); [InfoQ](https://www.infoq.com/news/2026/02/uber-openai-rate-limiting)
- **Discord (current docs):** per-route buckets identified by `X-RateLimit-Bucket`, also sharing across similar routes. Headers: Limit, Remaining, Reset, Reset-After. Scope is `user`, `global` or `shared`. Global cap is 50 req/s per bot or user, with interactions exempt. — [Discord](https://docs.discord.com/developers/topics/rate-limits)
- **OpenAI (2026):** rate limit then credits waterfall, with async settlement. — [InfoQ](https://www.infoq.com/news/2026/02/uber-openai-rate-limiting)

### Inferences
- Trend from 2017 to 2026: from "an algorithm in Redis" toward control-plane-driven, adaptive, policy-based limiting with local enforcement. For a new gateway, Redis-backed GCRA or sliding counter is still the right MVP. Design the data plane so a local-plus-aggregator mode can be added later.

### Gaps
- Stripe, Cloudflare and Figma posts are 2017. No 2024–2026 updates from these companies were found in this pass.
- No Discord engineering-blog internals were found, only public API docs.

## 5. Multi-dimensional, hierarchical, concurrency and adaptive limits

### Takeaway
Real gateways evaluate several limits per request: per key, IP, route, tenant and global. Envoy descriptors and Discord scopes model this as a tree. Concurrency limits, based on Little's law, protect the backend. Rate limits protect fairness. Adaptive algorithms (Netflix Vegas, Gradient2, AIMD) derive the concurrency limit from latency automatically.

### Cited Findings
- **Envoy descriptors:** a domain plus nested descriptor keys and values (with `*` wildcard) build hierarchical limits, e.g. tenant then route then user. Every matching descriptor is checked. — [envoyproxy/ratelimit](https://github.com/envoyproxy/ratelimit)
- **Discord scopes:** limits apply at user, global and shared (per-resource) levels at once. — [Discord](https://docs.discord.com/developers/topics/rate-limits)
- **Stripe** separates request-rate limits from concurrent-request limits. The concurrency limiter protects CPU-heavy endpoints. — [Stripe](https://stripe.com/blog/rate-limiters)
- **Netflix concurrency-limits:** based on Little's law (Limit = avg RPS × avg latency). Each node estimates its limit like a TCP congestion window.
  - Vegas estimates queue = L × (1 − minRTT/sampleRTT). It does +1 if queue < α (2–3) and −1 if queue > β (4–6).
  - Gradient2 compares long-term and short-term EMAs of latency, and cuts aggressively on a sustained divergence.
  - AIMD is a loss-based option for clients.
  - Partitions give percentage shares, e.g. live 0.9 and batch 0.1. Unclassified traffic uses only spare capacity.
  - Enforced in a gRPC interceptor (UNAVAILABLE), a servlet filter (429) and an adaptive executor.
  — [Netflix/concurrency-limits](https://github.com/Netflix/concurrency-limits)
- **IETF headers:** draft-ietf-httpapi-ratelimit-headers defines `RateLimit-Policy` (q quota, qu unit = requests | content-bytes | concurrent-requests, w window, pk partition key) and `RateLimit` (a available, w, pk, c cost). It is not yet an RFC. The fetch reported version -12 dated 20 Nov 2026. — [IETF datatracker](https://datatracker.ietf.org/doc/draft-ietf-httpapi-ratelimit-headers/)
  - **Flag:** that page summary said the older `r`/`t` (remaining/reset) parameters were replaced by `a` and that examples still show `r`. Verify the exact parameter names against the live draft before implementing, because the draft has churned between versions.
- **Uber's** move from static to adaptive, policy-based shedding is discussed in its 2026 "From static rate limiting to intelligent load management" post. — [Uber](https://uber.com/us/en/blog/from-static-rate-limiting-to-intelligent-load-management)

### Inferences
- Hierarchical quota evaluation: check all applicable limits (global, tenant, API key, route, IP) in one atomic Lua or Function call. Put the keys in one slot via a hash tag on the tenant, e.g. `{tenant42}:...`. Deny on the first violation, and only decrement or commit if all limits pass. This avoids partially consumed quotas.
- Use rate limits at the edge for fairness and abuse, and adaptive concurrency limits (Gradient2 or AIMD) in front of each upstream for protection. Expose both via `RateLimit-Policy` with `qu="concurrent-requests"` for the latter.
- For an LLM or AI-gateway use case, cost-unit limiting (tokens), Shopify-style refund-after-execution, and OpenAI-style credit waterfalls are the current direction.

### Gaps
- No primary source on hierarchical quota borrowing, where a child tenant borrows unused parent quota, was fetched.
- The Uber "intelligent load management" post was not fully read. Its specific algorithms are unverified here.
