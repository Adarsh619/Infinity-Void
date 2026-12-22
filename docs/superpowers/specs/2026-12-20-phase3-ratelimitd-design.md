# Phase 3 design: `ratelimitd` (Envoy RLS) and shadow mode

> Status: **Implemented** (22 Dec 2026). This is the spec that the Phase 3 plan implements: [plan](../plans/2026-12-20-phase3-ratelimitd.md).
> Roadmap row ([02 · Architecture §8](../../02-architecture.md)): "`ratelimitd`: Envoy `rls.proto` v3 gRPC service, descriptors, shadow mode".

## Goal

The same GCRA engine the gateway embeds is also available as a standalone gRPC service. It speaks Envoy's rate-limit service protocol (`envoy.service.ratelimit.v3.RateLimitService/ShouldRateLimit`), so Envoy, Envoy Gateway and Istio can use it as their global limiter with no code of ours in the data path. Both the gateway and `ratelimitd` gain **shadow mode**: a policy is evaluated and counted, but never enforced.

## Out of scope (Phase 3)

- The control plane (Postgres, admin API, pushed policies): Phase 4. `ratelimitd` reads a YAML file and reloads it on SIGHUP, like the gateway.
- Our own `.proto` files and `buf`: Phase 3 uses the official generated Go stubs.
- Quota modes (`quota_mode` other than `DEFAULT`), negative hits (`is_negative_hits`) and refunds: Phase 5 (reserve and settle).
- Calendar units (`week`, `month`, `year`): Phase 5b.
- Wildcard values with a trailing `*`, `replaces`, `detailed_metric`, `value_to_metric` and `share_threshold` from envoyproxy/ratelimit.
- Per-request limit overrides (`RateLimitDescriptor.limit`): accepted and ignored (see behaviour 7).

## Protocol facts (checked 20 Dec 2026)

Source: the Envoy v3 API docs (1.41.0-dev) and `github.com/envoyproxy/go-control-plane/envoy` v1.40.0 on pkg.go.dev.

- **`RateLimitRequest`:** `domain` (string), `descriptors` (repeated `RateLimitDescriptor`), `hits_addend` (uint32; unset means 1), `quota_mode`.
- **`RateLimitDescriptor`:**
  - `entries`: repeated `Entry{key, value}`.
  - `limit`: a `RateLimitOverride` with `requests_per_unit`, `unit` and `unit_multiplier`.
  - `hits_addend`: `UInt64Value`, which overrides the request-level value.
  - `is_negative_hits`: bool.
- **`RateLimitResponse`:**
  - `overall_code`: one of `UNKNOWN`, `OK`, `OVER_LIMIT`.
  - `statuses`: repeated `DescriptorStatus{code, current_limit, limit_remaining (uint32), duration_until_reset, shadow_over_limit (bool)}`.
  - Also response and request headers to add, `raw_body`, `dynamic_metadata` and `quota_mode`.
- **`RateLimit`:** `name`, `requests_per_unit` (uint32), `unit` (`UNKNOWN`, `SECOND`, `MINUTE`, `HOUR`, `DAY`, `WEEK`, `MONTH`, `YEAR`), `unit_multiplier`.
- **Go package:** `github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3`. It lives in its own module, `github.com/envoyproxy/go-control-plane/envoy`.
- **envoyproxy/ratelimit config:** a top-level `domain`; `descriptors` with `key`, optional `value`, `rate_limit{name, unit, requests_per_unit, unlimited}`, `shadow_mode` and nested `descriptors`. A key-only entry matches any value for that key. The most specific match wins. The nesting depth must equal the number of entries in the request descriptor.

## 3 behaviour

### Shadow mode (gateway and `ratelimitd`)

1. **Config:**
   - A policy gains `shadow: true` (gateway route and preauth policies) or `shadow_mode: true` (`ratelimitd` descriptors, the envoyproxy/ratelimit spelling).
   - `limiter.Policy` gains `Shadow bool`. The limiter ignores it; the callers act on it.
2. **Gateway:**
   - When a shadow policy denies, the request is still served and the outcome is `shadow_limited`. This applies to route and preauth policies alike.
   - The shadow policy's rate-limit headers and `Retry-After` are not sent: clients never see a limit that isn't enforced. An enforced route limit that allows still sends its own headers, even after a preauth shadow deny.
   - Each shadow deny is counted when the policy decides, in `iv_shadow_denials_total{policy}`. This holds whatever the request's final outcome, even `no_route` or `unauthorized`.
   - Requests a shadow policy allows behave normally, headers included.
   - A store failure with fail-closed on a shadow policy is also admitted, as `shadow_limited`.
3. **`ratelimitd`:** a shadow descriptor that is over its limit returns a bare `code: OK` with no `current_limit`, because Envoy can turn that field into `X-RateLimit-*` headers. The deny is visible in metrics (behaviour 18). Envoy's `shadow_over_limit` status field is only in its 1.41-dev docs, not in the released stubs (v1.40.0). It never makes `overall_code` `OVER_LIMIT`.
4. **Changing `shadow`** is a reloadable change.

### `ratelimitd` config (`ratelimitd.yaml`)

```yaml
grpc_listen: ":8081"          # default
metrics_listen: ":9091"       # optional; /metrics and /healthz
valkey_addr: "valkey:6379"    # required
store_timeout: 5ms            # default; explicit value must be > 0
domains:
  - domain: edge
    descriptors:
      - key: remote_address                 # any value: one bucket per address
        rate_limit: {unit: second, requests_per_unit: 10}
      - key: generic_key
        value: partner
        rate_limit: {name: partner, unit: minute, requests_per_unit: 100, burst: 20, fail_open: false}
        descriptors:
          - key: path
            shadow_mode: true
            rate_limit: {unit: second, requests_per_unit: 5}
```

5. **Strict decoding**, like `gateway.yaml`:
   - Unknown keys are errors. That includes the envoyproxy/ratelimit fields we don't support, which get a clear error rather than being ignored.
   - Only one YAML document is allowed.
   - Null values are errors. A blank `value:` would silently match anything, and a blank `rate_limit:` would silently drop the limit.
   - `domains` must not be empty, and domain names must be unique.
6. **Each descriptor node:**
   - `key` is required.
   - `value` is optional; when absent, the node matches any value for the key.
   - `domain`, `key` and `value` must match `^[A-Za-z0-9_.:/-]{1,128}$` and contain no `*`.
   - Siblings must not repeat the same `(key, value)` pair.
   - A node without `rate_limit` exists only to hold children, so it must have some.
   - `shadow_mode` needs an enforceable `rate_limit` on the same node.
   - `rate_limit` fields:
     - `unit`: one of `second`, `minute`, `hour`, `day`.
     - `requests_per_unit`: at least 1.
     - `burst`: optional; defaults to `requests_per_unit`.
     - `fail_open`: optional; defaults to `true`.
     - `name`: optional.
     - `unlimited: true`: mutually exclusive with every other `rate_limit` field. The node matches but never limits.
   - Every limiting node becomes a `limiter.Policy`: Rate is `requests_per_unit`, Period is one `unit`, and Burst and FailOpen come from the config. It must pass `Policy.Validate`.
7. **Policy names** are bucket namespaces in a Valkey instance shared with the gateway:
   - **Form:** every `ratelimitd` policy is named `rls.` plus either the `name` or a generated name, `<domain>.<key>[_<value>]` per level joined by `.`. In a generated name, any character outside `[A-Za-z0-9_.-]` (such as `/` or `:`) becomes `_`.
   - **Uniqueness:** names must be unique across all domains. A collision, including one caused by that replacement, is a load error that names both paths.
   - **Length:** a generated name longer than the 64-character limit is a load error that suggests setting `name`.
   - **Reserved prefix:** the gateway rejects policy names starting with `rls.`, so the two processes can never share a bucket by accident.
8. **Restart-required fields:** `grpc_listen`, `metrics_listen`, `valkey_addr` and `store_timeout`. Everything else is reloadable.

### Matching and buckets

9. **Walk:** for each request descriptor, walk the domain's tree one entry at a time. At each level, prefer the child with an equal `key` and `value`, then fall back to the key-only child.
10. **Result:**
    - **Match:** every entry matched, and the final node has a `rate_limit`.
    - **No match:**
      - A request with fewer entries than the config path. Its limit is on a deeper node, so it does not apply.
      - A request with more entries than the config path.
      - An unknown domain.
      - A final node without a `rate_limit`.
    - A no-match descriptor gets status `OK` with no `current_limit`.
11. **Bucket key:** `HMAC-SHA-256(pepper, …)` with `IV_KEY_PEPPER`, over the domain and then each key and value. Every part is written as `<byte length>:<part>`, so no two descriptors join to the same string.
    - It uses the request's own values, so a key-only node gives one bucket per value.
    - Descriptor values are often IPs or user ids, so they never reach Valkey or the logs unhashed.
    - `IV_KEY_PEPPER` is required, and the dev-pepper WARN applies, as in the gateway.

### `ShouldRateLimit`

12. **Input limits.** Any of these returns gRPC `InvalidArgument` without touching the limiter:
    - more than 64 descriptors;
    - more than 16 entries in one descriptor;
    - an empty `domain`;
    - `is_negative_hits` set;
    - a descriptor `hits_addend` of exactly 0. Envoy uses it for "check without counting", which the limiter can't do until Phase 5. Charging 1 instead would silently drain budgets.
    
    With Envoy's default `failure_mode_deny: false`, a rejected request is let through, so these cases must show up in `code="invalid"`.
    
    **A key or value is never a reason to reject.** Clients choose the values (headers, paths), and Envoy lets a request through when the call fails, so any rejected value would be a way around every limit in that call. Long values, NUL and invalid UTF-8 are therefore all accepted. Invalid UTF-8 is replaced with U+FFFD before hashing, because Envoy forwards header bytes unchanged and Go's protobuf decoder refuses them.

    The server caps received messages at 4 MiB: 64 descriptors that each repeat a header of Envoy's default maximum size, 60 KiB. Raising `max_request_headers_kb` in Envoy can break this. gRPC rejects larger messages before our metrics see them.

    `quota_mode` is not checked: it exists only in Envoy's 1.41-dev docs, and the released stubs (v1.40.0) can't read it. Reject modes other than `DEFAULT` when upgrading to stubs that have it.
13. **Cost:** the descriptor's `hits_addend` if set, else the request's `hits_addend`, else 1. `limiter.NormalizeCost` then caps the cost at Burst+1. An unset request value arrives as 0 and counts as 1.
14. **Decisions:**
    - Each matched descriptor calls the tiered limiter (local stage, then Valkey) with `context.WithoutCancel` and the cost.
    - **Status for a matched descriptor:**
      - `code`: `OK` or `OVER_LIMIT`.
      - `current_limit`: `{name, requests_per_unit, unit}` from the config.
      - `limit_remaining`: Remaining, clamped to the uint32 range.
      - `duration_until_reset`: ResetAfter.
    - **Unlimited:** `OK` with no `current_limit`. The limiter is not called; the metric outcome is `ok` with policy `none`.
    - **Fail-open admit** (`Remaining == -1`): `OK`.
    - **Fail-closed deny:** `OVER_LIMIT`.
    - In both store-failure cases the counters are unknown, so `current_limit`, `limit_remaining` and `duration_until_reset` are left out.
    - **Shadow:** behaviour 3.
15. **Overall result:**
    - `overall_code` is `OVER_LIMIT` if any status is `OVER_LIMIT`, otherwise `OK`.
    - Statuses keep the order of the request's descriptors.
    - The call stops between descriptors once Envoy has hung up or its deadline has passed, and returns `Canceled` or `DeadlineExceeded`. A store call already running is allowed to finish.
    - A limiter error (not a policy decision) returns gRPC `Unavailable`, so Envoy's `failure_mode_deny` decides.
16. **Ignored fields:** `RateLimitDescriptor.limit` overrides are ignored. The config is the authority, and the field is documented as not supported. Response headers, `raw_body` and `dynamic_metadata` are left empty.

### Process, metrics and operations

17. **Binary:** `cmd/ratelimitd` serves gRPC on `grpc_listen`.
    - **Services:** `RateLimitService` and `grpc.health.v1.Health`, reporting SERVING; liveness only. No reflection.
    - **Metrics:** `metrics_listen` serves `/metrics` and `/healthz`.
    - **SIGHUP:** reloads `ratelimitd.yaml`. The new config is swapped in atomically and only when it is fully valid; limiter state is kept.
    - **Shutdown:** SIGINT or SIGTERM runs `GracefulStop`, bounded at 10 s, then `Stop`. A second signal exits at once, and a drain timeout still exits 0. New connections get 3 s to finish their handshake, because gRPC's stop waits for unfinished ones (120 s by default). An open health `Watch` stream uses the full 10 s.
18. **Metrics:** label values come from config only, so cardinality stays bounded.
    - `iv_rls_requests_total{domain, code}`. A domain not in the config is labelled `unknown`; `code` is `ok`, `over_limit`, `invalid`, `canceled` or `error` (the `Unavailable` case).
    - `iv_rls_descriptors_total{domain, policy, outcome}`. `outcome` is `ok`, `over_limit`, `shadow_over_limit`, `fail_open` or `no_match`; `policy` is `none` for `no_match`.
    - `iv_rls_request_duration_seconds{domain}`.
    - Existing instruments reused: `iv_store_errors_total` and `iv_config_reloads_total{result}`.
19. **Image:** one image with both binaries, `/gateway` (the default entrypoint) and `/ratelimitd`. Compose overrides the entrypoint for `ratelimitd`.
20. **Compose:**
    - A `ratelimitd` service. Its gRPC port is internal only, and metrics are on `127.0.0.1:19091`.
    - An `envoy` service pinned by tag and digest on `127.0.0.1:10000`, with the HTTP `ratelimit` filter pointed at `ratelimitd` (domain `edge`, `failure_mode_deny: false`) and a route to `echo`.
    - An e2e test shows Envoy returning 429 once the `ratelimitd` limit is spent.

## Assumptions (rule on these at review)

1. Phase 3 is `ratelimitd`, not the control plane: the roadmap order stands. The open question in 01-overview is answered "yes, RLS first".
2. Use the official `go-control-plane/envoy` stubs (≥ v1.40.0) and `google.golang.org/grpc`, not vendored protos with `buf`.
3. The config is a **compatible subset** of envoyproxy/ratelimit, with two additions (`burst`, `fail_open`). Configs that use features we don't support fail loudly rather than half-working.
4. A descriptor `hits_addend` of 0 is rejected. This replaces the original assumption that Envoy gives 0 no "check only" meaning: envoyproxy/ratelimit and Envoy Gateway both do (checked 22 Dec 2026). Supporting it needs a non-counting check in the limiter, planned with Phase 5's cost accounting.
5. The `rls.` prefix and the gateway's rejection of it are the only isolation between the two processes' buckets in a shared Valkey.
6. Shadow mode hides rate-limit headers on the requests it would have limited. Clients see headers only for limits that are enforced.
7. `ratelimitd`'s local stage reuses the descriptor policy, the same shortcut and caveat as the gateway.
8. The Envoy image tag is the latest stable `v1.x` at implementation time, pinned by digest. The docs showed only 1.41.0-dev, so the implementer reads the stable tag from the registry.
