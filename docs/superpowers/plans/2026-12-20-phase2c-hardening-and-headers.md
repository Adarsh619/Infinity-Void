# Phase 2c: Hardening and IETF headers. Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Also load `andrej-karpathy-skills:karpathy-guidelines`. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Close the gaps deferred from Phases 1–2b, add switchable IETF `RateLimit` headers, harden the proxy, add fuzzing, and restore a meaningful k6 baseline.

**Architecture:** No new subsystems. Each task tightens one existing package (`limiter`, `config`, `headers`, `gateway`, `cmd`/`deploy`) behind its current interface, plus fuzz targets and a bench Compose override.

**Tech Stack:** Go 1.27 (stdlib `testing` fuzzing, `net`, `net/http/httputil`), existing OTel propagation, k6 in Docker.

**Spec:** [`docs/superpowers/specs/2026-12-16-phase2-design.md`](../specs/2026-12-16-phase2-design.md), section "2c behaviour" (assumptions 14–20). The deferred findings come from the three plan ledgers in `.superpowers/sdd/`.

## Global Constraints

- **Policy names:** `^[A-Za-z0-9_.-]{1,64}$`.
- **`rate_limit_headers`:** one of `legacy` (default), `ietf`, `both`, `none`.
- **IETF format:** exactly as in spec assumption 14, with the policy name as a quoted Structured Field string.
- **Upstream failure body:** `{"error":"upstream_unavailable"}` with status 502.
- **Upstream timeouts:** dial 5s, response headers 30s.
- **Git:**
  - One branch per task; sign off commits with `-s` and add the `Co-Authored-By` trailer.
  - **Ask the owner before every commit, push and merge.**
  - Before merging, re-check every check. If any is failing or the merge state is not `CLEAN`, stop and report.

## Review Focus

1. **An existing config breaks on upgrade.** The sample, the e2e config and every test fixture must still load after the new validation rules. Task 2: `TestLoadSample` and the e2e suite.
2. **A client receives both legacy and IETF headers when it asked for one.** Each mode emits exactly its own set. Task 3: `TestHeaderModes` checks for absent headers too.
3. **A slow upstream holds a goroutine forever.** The response-header timeout must produce a JSON 502 within its bound. Task 4: `TestUpstreamTimeout` with a 50 ms test timeout.
4. **A fuzz target finds a panic** in config, header or IP parsing. Parsers must return errors, never panic. Task 5 runs every target for 20s in CI.
5. **A spoofed `X-Forwarded-Proto: https` from an untrusted client** must not reach the upstream as trusted. Task 4: `TestForwardedProtoUntrusted`.

---

### Task 1: Limiter: policy names, precision bounds, GCRA test gaps

**Files:**
- Modify: `internal/limiter/limiter.go`
- Test: `internal/limiter/gcra_test.go`, `internal/limiter/valkey/valkey_test.go`

**Interfaces:**
- Produces: `Policy.Validate` returns an error if the name doesn't match the Global Constraints regex, if `T*(Burst+1)` in **ns** exceeds `MaxInt64/2`, if `T*(Burst+1)` exceeds `1<<53` µs, or if `Period µs % Rate` is more than 1% of `T`.

- [ ] **Step 1: Write failing tests:**
  - `TestPolicyValidate` gets new bad cases:
    - names `"a:b"`, `"a}b"`, `"a\x00b"`, `"a b"`, and 65 × `"x"`;
    - `{Rate:1, Period:8760h, Burst:400}` (ns overflow);
    - `{Rate:1, Period:24h, Burst:200000}` (over 2^53 µs);
    - `{Rate:500001, Period:1s, Burst:1}` (truncation over 1%).

    It also gets good cases: `"echo-per-ip"`, `"partner.v2"` and `{Rate:3, Period:1s, Burst:1}` (truncation under 1%).
  - `TestGCRARefillBoundary`: after the 11th request is denied, `now+99_999` µs is still denied and `now+100_000` µs is allowed.
  - `TestGCRADeniedResetAfter`: after 10 allowed requests, the 11th returns `ResetAfter == 1s`.
  - `TestGCRARemainingWithCost`: `cost=3` on a new key with burst 10 gives `Remaining == 7`.
  - `TestValkeyMatchesGo` (miniredis `SetTime`): for a fixed sequence of (time, cost) pairs, the Lua `Decision` (`Allowed`, `Remaining`, `RetryAfter`, `ResetAfter`) equals `limiter.GCRA`'s, and the key TTL equals `ResetAfter` within 1 ms.
- [ ] **Step 2:** Run `go test ./internal/limiter/...`. Expected: FAIL on the new validation cases.
- [ ] **Step 3:** Implement the `Validate` checks. Precompute `T` once; the regex is a package variable.
- [ ] **Step 4:** Run `go test -cover ./...`. Expected: PASS. Every existing fixture name already complies.
- [ ] **Step 5:** Ask, then commit: `fix(limiter): restrict policy names and reject imprecise policies`

### Task 2: Config and key file strictness

**Files:**
- Modify: `internal/config/config.go`, `internal/keystore/keystore.go`, `cmd/ivkey/main.go`
- Test: the matching `_test.go` files

**Interfaces:** No signature changes. These are behaviour changes only.

- [ ] **Step 1: Write failing tests.** `TestLoadRejects` gets these new cases:
  - a second YAML document after `---`;
  - `store_timeout: 0s` (error says "must be > 0");
  - path prefixes `//api`, `/api/../x` and `/api/./x`;
  - upstreams `http://:80`, `http://u:p@up`, `http://up/?q=1` and `http://up/#f`;
  - keys `"header:X Key"` and `"header: X-Key"`;
  - `listen: ":8080"` with `metrics_listen: "0.0.0.0:8080"` (same port);
  - two routes `/api` and `/api/` (the same prefix after trimming the trailing slash).

  Then:
  - `TestPrefixNormalised`: `path_prefix: /api/` loads as `/api`. `/` stays `/`.
  - Keystore: a 0-byte file gives an error containing `"no keys"`.
  - ivkey `TestNewEntryQuoted`: `newEntry(h,"null","-")` returns YAML that `keystore.Load` accepts, with `id == "null"` and `tenant == "-"`.
- [ ] **Step 2:** Run. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - Second document: `Decode(new(any))` must return `io.EOF`.
  - `store_timeout`: decode into `*time.Duration`; nil means the default, and an explicit value of 0 or less is an error.
  - Prefixes: `path.Clean` plus trimming the trailing slash, rejecting any change other than that trim.
  - Upstreams: require `u.Hostname() != ""` and an empty `User`, `RawQuery` and `Fragment`.
  - Header names: check the RFC 7230 `tchar` set.
  - Listener ports: compare with `net.SplitHostPort`, treating an empty host or a wildcard as overlapping.
  - ivkey: quote `id` and `tenant` with `%q`.
- [ ] **Step 4:** Run `go test -cover ./...`. Then run the e2e suite against Compose. Expected: PASS, and the sample config still loads.
- [ ] **Step 5:** Ask, then commit: `fix(config): strict YAML, prefixes, upstreams, header names and ports`

### Task 3: IETF `RateLimit` headers (switchable)

**Files:**
- Modify:
  - `internal/headers/headers.go`
  - `internal/config/config.go` (`RateLimitHeaders string`, default `legacy`)
  - `internal/gateway/gateway.go` (pass the mode and policy through)
- Test: `internal/headers/headers_test.go`, `internal/config/config_test.go`

**Interfaces:**
- Produces:
  ```go
  type Mode string // "legacy" | "ietf" | "both" | "none"
  func Write(h http.Header, mode Mode, p limiter.Policy, d limiter.Decision)
  func WriteTooMany(w http.ResponseWriter, mode Mode, p limiter.Policy, d limiter.Decision) // signature change
  ```
  `WriteLegacy` stays exported because `Write` uses it.

- [ ] **Step 1: Write failing tests:**
  - `TestIETFAllowed`: policy `echo-per-ip` with rate 10, period 1s, and decision `{Remaining 3, ResetAfter 1500ms}`. Expected headers:
    - `RateLimit-Policy: "echo-per-ip";q=10;w=1`
    - `RateLimit: "echo-per-ip";a=3;w=2`
  - `TestIETFTooMany`: a 429 with `a=0` plus `Retry-After`.
  - `TestHeaderModes`: a table over the 4 modes asserting exactly which of `X-RateLimit-Limit`, `RateLimit` and `RateLimit-Policy` are present or absent.
  - `TestIETFUnknownCounters`: with `Remaining -1`, no `RateLimit` and no `RateLimit-Policy`.
  - `TestPolicyPeriodRoundsUp`: period 1500ms gives `w=2`.
  - Config tests:
    - `rate_limit_headers` defaults to `legacy`;
    - `ietf` loads;
    - `bogus` is rejected;
    - it is a **reloadable** field, so it is not restart-required.
- [ ] **Step 2:** Run. Expected: FAIL.
- [ ] **Step 3: Implement.** Build the field strings with `strconv`. The policy name is safe to quote because Task 1 restricts it. The gateway passes `cfg.RateLimitHeaders` through `gateway.New` into the handler.
- [ ] **Step 4:** Run `go test -cover ./...`. Expected: PASS, with `headers` coverage at 100%.
- [ ] **Step 5:** Ask, then commit: `feat(headers): switchable IETF RateLimit/RateLimit-Policy (draft-12)`

### Task 4: Proxy hardening

**Files:**
- Modify: `internal/gateway/gateway.go`, `internal/gateway/clientip.go`
- Test: `internal/gateway/proxy_test.go` (new), `internal/gateway/clientip_test.go`

**Interfaces:**
- Produces: a new field `Options.Propagator propagation.TextMapPropagator`. When it is nil, nothing is injected upstream. `main` sets `propagation.TraceContext{}` only when tracing is on.

- [ ] **Step 1: Write failing tests:**
  - `TestUpstreamDownJSON502`: with the upstream closed, the response is 502 with `{"error":"upstream_unavailable"}` and Content-Type JSON, and the outcome is still `allowed`.
  - `TestUpstreamTimeout`: the test hook `responseHeaderTimeout` is set to 50 ms and the upstream sleeps 200 ms. The response is a 502 within 150 ms.
  - `TestForwardedProtoTrusted`: a trusted peer sending `X-Forwarded-Proto: https` gives upstream `X-Forwarded-Proto: https`.
  - `TestForwardedProtoUntrusted`: an untrusted peer sending the same header gives upstream `http`.
  - `TestXRealIPStripped`: `X-Real-IP` from the client is absent upstream.
  - `TestUpstreamRateLimitHeadersDropped`: when the upstream sets `X-RateLimit-Limit: 999` and `RateLimit: "x";a=1`, the client sees only the gateway's values.
  - `TestTraceparentPropagated`: with `Options.Propagator` set and a span in the request context, upstream receives a `traceparent` with that trace id.
  - `TestLimiterIgnoresClientCancel`: a spy limiter records `ctx.Err()`. With the request context already cancelled, the spy sees `nil`.
  - `TestStatusWriter1xx`: a 103 followed by a 200 is logged as `status 200`.
  - ClientIP: the XFF entry `1.2.3.4:5678` from a trusted peer gives `1.2.3.4`. The peer `[fe80::1%eth0]:443` with trusted `fe80::/10` is trusted.
- [ ] **Step 2:** Run. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - One `http.Transport`, cloned from the default, with `DialContext` timeout 5s and `ResponseHeaderTimeout` 30s; the test hook is an unexported package variable.
  - The proxy's `ErrorHandler` writes JSON and logs through `AccessLog`, or does nothing when that is nil.
  - `ModifyResponse` deletes any `X-RateLimit-*`, `RateLimit` and `RateLimit-Policy` headers the upstream set.
  - In `Rewrite`: copy the inbound `X-Forwarded-Proto` and `X-Forwarded-Host` when the peer is trusted, after `SetXForwarded`. Delete `X-Real-IP`. Inject the `Propagator`.
  - `statusWriter` records only codes ≥ 200.
  - `ClientIP` accepts `host:port` and zones, using `net.SplitHostPort` and then `WithZone("")`.
- [ ] **Step 4:** Run `go test -cover ./...`. Expected: PASS, gateway coverage ≥ 94%.
- [ ] **Step 5:** Ask, then commit: `fix(gateway): JSON 502, upstream timeouts, forwarded headers, propagation`

### Task 5: Fuzz tests in CI

**Files:**
- Create:
  - `internal/config/fuzz_test.go`
  - `internal/gateway/fuzz_test.go`
  - `internal/headers/fuzz_test.go`
  - `internal/keystore/fuzz_test.go`
- Modify: `.github/workflows/ci.yml` (add a `fuzz` job)

**Interfaces:** None.

- [ ] **Step 1: Write the fuzz targets.** Each one seeds from existing test inputs and asserts **no panic**, plus one invariant:
  - `FuzzConfigLoad`: arbitrary bytes written to a temp file and passed to `Load`. A config that loads has `len(Routes) ≥ 1`.
  - `FuzzKeystoreLoad`: arbitrary bytes passed to `Load`. If it succeeds, every id matches `ValidName`.
  - `FuzzClientIP`: an arbitrary `RemoteAddr` and XFF. The result is an IP, or the raw `RemoteAddr` when that isn't an IP. It never returns an XFF entry when the peer is untrusted.
  - `FuzzCanonical`: an arbitrary path. If `canonical(p)` is true, then `path.Clean(p)` equals `p`, or `p` minus a trailing slash.
  - `FuzzHeadersWrite`: an arbitrary `Decision` with a valid policy. `Write` in every mode never panics, and every emitted value parses as an integer where the field expects one.
- [ ] **Step 2:** Run each target locally with `go test -run=^$ -fuzz=^FuzzX$ -fuzztime=20s ./internal/<pkg>/`. Expected: no failures. Commit any crashers that show up as regression seeds under `testdata/fuzz/`, together with their fixes.
- [ ] **Step 3: CI.** Add a `fuzz` job that runs the 5 targets for 20s each, as a matrix with one target per entry. Make it a required check in the `protect-main` ruleset **only with the owner's approval**.
- [ ] **Step 4:** Ask, then commit: `test: fuzz config, keystore, ClientIP, canonical paths and headers in CI`

### Task 6: Operations: shutdown, Compose, bench and docs

**Files:**
- Modify:
  - `cmd/gateway/main.go`
  - `Dockerfile`
  - `deploy/compose/docker-compose.yml`
  - `.github/dependabot.yml`
  - `test/load/basic.js`
  - `README.md`, `docs/05-pipelines.md`, `docs/06-security-compliance.md`
- Create: `deploy/compose/docker-compose.bench.yml`, `deploy/compose/gateway.bench.yaml`

**Interfaces:** None.

- [ ] **Step 1: Shutdown in `main`.**
  - Shut down **every** server and join the errors with `errors.Join`.
  - On a drain timeout, log it and exit 0.
  - After the first signal, call `stop()`, so a second Ctrl-C exits immediately.
  - Close the Valkey client only after the servers have returned.
  - Log a WARN at startup when `IV_KEY_PEPPER` equals the known dev default.
- [ ] **Step 2: Image and Compose.**
  - Pin the Dockerfile to `golang:1.27.5` and the distroless image by tag and digest. Record the digests from `docker buildx imagetools inspect`.
  - Compose: `stop_grace_period: 15s`, `restart: unless-stopped`, `hashicorp/http-echo:1.0`, and publish the gateway port as `127.0.0.1:8080:8080`.
  - Dependabot: add the `docker-compose` ecosystem for `/deploy/compose`.
- [ ] **Step 3: Bench.**
  - `gateway.bench.yaml` has no `preauth` and a route `/api/bench` with key `header:X-Bench-Id`, `rate: 1000000`, `period: 1s` and `burst: 1000000`.
  - The override mounts it in place of `gateway.yaml`.
  - `basic.js` targets `/api/bench` with a random `X-Bench-Id`, adds `dropped_iterations: ['count==0']`, and uses PowerShell `Get-Content -Raw |` in its usage comment.
  - Run the baseline 3 times, alternating gateway and direct runs, and record the p50/p99 ranges in docs/05 Results.
- [ ] **Step 4: Docs.**
  - README: `/healthz` is **liveness only**, and the dev key stops working once a real pepper is set.
  - docs/06: the "accepted, not fixed" items from spec 2c.
- [ ] **Step 5: Verify.** Run the e2e suite (all PASS), then `docker compose stop` with a request in flight. Expected: it drains, exits 0, and is not SIGKILLed.
- [ ] **Step 6:** Ask, then commit: `chore: graceful shutdown, pinned images, compose hardening, bench baseline`

---

## Deferred findings not in this plan

These are mostly test-strength gaps with no user-visible effect. They stay in the ledgers for Phase 6, the hardening phase:

- **Local limiter tests:**
  - `TestLocalConcurrent` start barrier.
  - `TestLocalSweep` boundary and partial sweep.
- **Missing tests:**
  - `ivkey main()` exit codes and output order.
  - Pre-auth limiter error → 503, and pre-auth bucket key = `Sum(ip)`.
  - `statusWriter` Flush/Hijack. A WebSocket `101` is logged as `200`.
- **Weak tests:**
  - The outcome-table test doesn't check exclusivity, and some rows are missing.
  - `TestConcurrentReloads` can't detect a missing mutex.
  - The `store_timeout` restart branch is untested.
- **Header routes:** a `header:<Name>` route uses the first value when the header appears more than once. Only `X-API-Key` rejects multiple values.
