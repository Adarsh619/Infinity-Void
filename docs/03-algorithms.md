# 03 · Rate-limiting algorithms

Previous: [02 · Architecture](02-architecture.md) · [Index](README.md) · Next: [04 · Tech stack](04-tech-stack.md)

## Comparison

| Algorithm | State per key | Burst behaviour | Accuracy | Notes / who uses it |
|---|---|---|---|---|
| Fixed window | 1 counter | Up to **2× limit** at window edges | Low | Simplest; used by envoyproxy/ratelimit |
| Sliding window log | 1 timestamp per request | Exact | Exact | Memory grows with the limit; Figma measured about 20 MB vs 2.4 MB for sub-buckets |
| Sliding window counter | 2 counters | Smooth, weighted estimate | 0.003% wrong decisions in Cloudflare's 400M-request test | Cloudflare, Figma (1/60 sub-buckets) |
| Token bucket | tokens + last refill | Burst up to capacity, then rate | Exact | Stripe (per user), AWS; refill must be computed |
| Leaky bucket (queue) | queue | Smooths output; adds latency | Exact | NGINX `limit_req` with delay; Shopify (over query cost) |
| **GCRA** | **1 timestamp (TAT)** | Same as a token bucket | Exact | ATM traffic shaping, redis-cell, Dragonfly `CL.THROTTLE` |

**Choice:** GCRA for both stages. It behaves like a token bucket but stores one number, needs no background refill and keeps a single key, so it is safe in Redis Cluster. A sliding-window counter stays an option for policies stated as "N per calendar window".

## GCRA in one paragraph

Each key stores **TAT**, the *theoretical arrival time*: when the bucket would be empty again if requests kept arriving at exactly the allowed rate.

- **T** (emission interval) = `period / rate`.
- **τ** (burst tolerance) = `T × burst`.
- A request of weight `cost` asks for `new_tat = max(TAT, now) + T×cost`.
- It is **allowed** if `new_tat − τ ≤ now`. Then TAT becomes `new_tat`.
- If **denied**, `retry_after = new_tat − τ − now`.
- **Remaining** = `floor((now − (new_tat − τ)) / T)`.
- **Reset after** (time until the bucket is full again) = `new_tat − now`.

Example: rate 10/s, burst 10 gives T = 100 ms and τ = 1 s. Ten instant requests pass, the 11th waits 100 ms.

## Distributed state options considered

| Option | Verdict |
|---|---|
| Central Valkey + Lua (atomic, 1 RTT) | **Chosen** for the global stage. GitHub and Stripe use this pattern. |
| Per-node counters only | Fast, but N nodes let through about N× the limit. Kept as the local first stage. |
| Local + async batched sync (Cloudflare, Uber 2026) | Scales to millions of RPS, but decisions lag by seconds. Possible later "approximate" mode. |
| CRDT/gossip counters | No production write-ups found. Not pursued. |
| Quota leases (Envoy RLQS) | No open-source reference server. Interesting for Phase 6+. |

## Weighted cost and LLM tokens

`Allow(key, policy, cost)` charges `cost × T`. For LLM traffic the cost is unknown until the response ends:

1. **Reserve** the estimated cost at admission: prompt tokens plus `max_tokens`.
2. **Settle** at the end of the stream: charge or refund the difference. Negative adjustments move TAT back.
3. **Charge partial streams** cut off by a client disconnect.
4. **Price by token type.** Input, output, cached and reasoning tokens cost different amounts, so budgets use weighted tokens or dollars.
