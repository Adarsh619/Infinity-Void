# 05 · Delivery pipelines (CI/CD, testing, release)

Previous: [04 · Tech stack](04-tech-stack.md) · [Index](README.md) · Next: [06 · Security & compliance](06-security-compliance.md)

## Branch flow

`main` is protected: no force-push, no deletion, and pull requests need CI to pass. Work happens on short feature branches, each merged through a pull request with a DCO sign-off (`git commit -s`).

## CI (`.github/workflows/ci.yml`, every push and pull request)

| Stage | Tool | Gate |
|---|---|---|
| Format and lint | `gofmt`, `go vet`, `golangci-lint` | fail on any finding |
| Unit tests | `go test -race -cover ./...` | fail on failure |
| Integration | `go test -tags=integration ./...` against a Valkey 8 service container | fail on failure |
| Fuzz (short) | `go test -fuzz` on the config, key, header, path and descriptor code, 20 s per target; `fuzz-ok` sums them up as one check | fail on crash |
| Vulnerabilities | `govulncheck`, CodeQL | fail on reachable vulnerabilities |
| Dependencies | Dependabot (gomod, actions, docker) | weekly update pull requests |
| Release checks | `.github/scripts/*_test.sh` | fail on failure |
| Helm chart | `go test -tags=chart ./test/chart/`: renders the chart in several variants and checks the objects; `helm lint`, `kubeconform` for Kubernetes 1.30 and 1.37 | fail on failure |
| Kubernetes | `test/kind`: installs the chart on a 3-node `kind` cluster: first config, limits, key revocation, TLS, network rules, and no failed request during rolling updates, an `ivcontrol` outage and upgrades | fail on failure |
| Image | builds `linux/amd64` and `linux/arm64`; Trivy scans the first, pinned by digest, in a job without secrets | fail on a HIGH or CRITICAL vulnerability that has a fix |

All workflows set `permissions: contents: read` by default (least privilege) and pin actions by commit SHA.

## Release (`.github/workflows/release.yml`, on a `v*` tag)

The workflow publishes one image with all three programs, `ghcr.io/adarsh619/infinity-void:<version>`, and the chart `oci://ghcr.io/adarsh619/charts/infinity-void`.

1. **Check,** read-only: the tag is `vMAJOR.MINOR.PATCH`, its commit is on `main`, and it equals the chart's `version` and `appVersion`. A mistaken tag stops here, before anything is published.
2. **Publish,** in the GitHub environment `release`, the only job that may write:
   1. Stop if the image or chart version already exists. Versions are never overwritten, and there is no `latest`.
   2. Build and push the image for `linux/amd64` and `linux/arm64`, with an SBOM (SPDX).
   3. Put the image's digest into the chart, then push the chart.
   4. Attest both with GitHub artifact attestations. They are signed through Sigstore with GitHub's OIDC token, so there is no long-lived key and no separate `cosign` step. That reaches **SLSA Build L2**. **L3** needs a reusable workflow that keeps signing apart from the build (Phase 6). Attestations on free plans need a **public** repo.
   5. Create the GitHub Release, with the commands to verify and install.

**Set up once** (done for `v0.1.0`): the owner creates the environment `release` with themselves as required reviewer, and a ruleset that protects `v*` tags. Without the environment, GitHub creates an unprotected one, and a pushed tag publishes without asking.

**To release:** through a pull request, set `version` and `appVersion` in `deploy/helm/infinity-void/Chart.yaml`, the versions in the [Kubernetes guide](08-kubernetes.md) and in `test/chart/chart_test.go`, and add what users must change to the guide's [upgrade table](08-kubernetes.md#upgrade). Then tag the merge commit and push the tag. Release one version at a time: a third tag cancels a second one that is still waiting.

**After a release,** check from a machine without a GHCR login that `helm pull` and `gh attestation verify` work. Both packages were public right after `v0.1.0`. A new package may start private: then make it public in its settings on GitHub.

**Bump by hand:** Dependabot does not update the pinned digests of Trivy, Valkey and Postgres (`ci.yml`), the `kind` node image and clients (`test/kind`), kubeconform (`test/chart/chart_test.go`), the trial images in the chart's `values.yaml`, BuildKit and the SBOM generator (`release.yml`).

**If publishing fails,** it depends on how far it got:

- **Before the image was pushed:** run the job again.
- **After that:** the version is used up, and running the job again stops at step 1. Release the next patch version, and delete the incomplete one on GitHub if nobody uses it.
- **Only the GitHub Release is missing:** everything else is complete. Create the Release by hand.

## Test pyramid

| Level | What | Where |
|---|---|---|
| Unit | GCRA math, local store, tiered fail modes, headers, config validation, routing | `internal/**/_test.go` |
| Integration | Lua script against real Valkey; Compose stack smoke, including a real Envoy calling `ratelimitd` | `-tags=integration`, `test/e2e` |
| Load | k6 open-loop: RPS sweep, p50/p99 overhead vs no limiting, 3-node accuracy | `test/load`, run by hand or nightly |
| Chaos | toxiproxy latency and cuts between gateway and Valkey; checks fail modes | Phase 6 |

## Supply-chain hygiene (OpenSSF Scorecard targets)

Branch protection, pinned dependencies, token permissions, SAST (CodeQL), signed releases, `SECURITY.md`, a licence, Dependabot.

## Observability

The metrics are defined in the [Phase 2 spec, "2b behaviour"](superpowers/specs/2026-12-16-phase2-design.md). They are served on `metrics_listen` at `/metrics`.

| Metric | Type | Labels |
|---|---|---|
| `iv_requests_total` | counter | `route` (matched prefix or `none`), `outcome` |
| `iv_limiter_duration_seconds` | histogram (100µs to 1s) | `route` |
| `iv_store_errors_total` | counter | none |
| `iv_fail_open_total` | counter | `route` |
| `iv_config_reloads_total` | counter | `result` = `success` or `failure` |
| `iv_shadow_denials_total` | counter | `policy` |

`outcome` is one of `allowed`, `rate_limited`, `preauth_limited`, `unauthorized`, `bad_request`, `no_route`, `limiter_error` or `shadow_limited`. A Valkey outage shows up as `limiter_error` (fail-closed) or `iv_fail_open_total` (fail-open). For a fail-closed shadow policy it is reported as `shadow_limited`, so watch `iv_store_errors_total` too.

`ratelimitd` serves its own metrics ([Phase 3 spec](superpowers/specs/2026-12-20-phase3-ratelimitd-design.md), behaviour 18), plus `iv_store_errors_total` and `iv_config_reloads_total` from above:

| Metric | Type | Labels |
|---|---|---|
| `iv_rls_requests_total` | counter | `domain` (`unknown` if not in the config), `code` = `ok`, `over_limit`, `invalid`, `canceled` or `error` |
| `iv_rls_descriptors_total` | counter | `domain`, `policy` (or `none`), `outcome` = `ok`, `over_limit`, `shadow_over_limit`, `fail_open` or `no_match` |
| `iv_rls_request_duration_seconds` | histogram (100µs to 1s) | `domain` |

Alert on `code="invalid"`, `"error"` and `"canceled"` (Envoy timed out), and on `domain="unknown"` (a domain typo, so no limits apply). With Envoy's default `failure_mode_deny: false`, all of these let requests through.

`ivcontrol` serves `iv_config_reloads_total` (reloads of its admin key file) and:

| Metric | Type | Labels |
|---|---|---|
| `iv_control_requests_total` | counter | `route` (the endpoint's pattern, or `none`), `code` |

A gateway or `ratelimitd` that follows the control plane adds:

| Metric | Type | Labels |
|---|---|---|
| `iv_control_polls_total` | counter | `result` = `changed`, `unchanged` or `error` |
| `iv_control_last_success_timestamp_seconds` | gauge, Unix time | none; 0 = no answer since the start |

Alerts for nodes that follow the control plane:

- **Cut off for 5 minutes,** so it misses config changes and key revocations: `time() - iv_control_last_success_timestamp_seconds > 300`.
- **Refused a config:** `increase(iv_config_reloads_total{result="failure"}[5m]) > 0`. It clears after 5 minutes even if the node still refuses the config; `error` in `GET /v1/nodes` shows the current state.
- **No metrics at all:** `up == 0`. A node that waits for its first config opens no port, so the other two alerts can't see it.

## Results

### Phase 1 k6 baseline (16 Dec 2026)

- **Setup:** `test/load/basic.js`, open loop at 500 req/s for 30 s (15,001 requests). Every request uses a fresh API key, so each one takes the full allowed path: local bucket plus the Valkey Lua script.
- **Environment:** Docker Desktop on the dev laptop (Windows 11). One gateway container, Valkey 8, and `hashicorp/http-echo` as the upstream. k6 runs in the same Compose network.

| Target | p50 | p95 | p99 | max | 200s |
|---|---|---|---|---|---|
| Gateway → echo | 2.53 ms | 3.81 ms | 4.64 ms | 10.65 ms | 100% |
| Direct → echo | 1.02 ms | 1.80 ms | 2.73 ms | 8.18 ms | 100% |
| **Gateway overhead** | **+1.5 ms** | +2.0 ms | **+1.9 ms** | — | — |

- **Against the PRD goal** (p99 overhead ≤ 2 ms): **indicative only, not verified.**
  - The figure is p99(gateway) − p99(direct), taken from one 30 s run of each target on a laptop. That is not the p99 of the per-request overhead.
  - The +0.1 ms margin is inside run-to-run noise. The p95 difference (+2.0 ms) being larger than the p99 difference shows how noisy it is.
  - **To verify:** run several interleaved runs and report a range (Phase 6 benchmarks).
- **Not yet measured:** the ≥ 30k RPS throughput goal and multi-node accuracy. Phase 6 benchmarks cover both.
- **Since Phase 2a:** `/api/partner` requires a known API key, and a 50/s pre-auth limit applies per IP, so the Phase 1 script would measure 401/429s. Phase 2c added a bench route (below).
- **Reproduce** (Phase 1 setup):
  ```powershell
  docker compose -f deploy/compose/docker-compose.yml up -d --build
  Get-Content test/load/basic.js -Raw | docker run --rm -i --network infinity-void_default -e BASE_URL=http://gateway:8080 grafana/k6 run -
  ```

### Phase 2c k6 baseline (20 Dec 2026)

- **Setup:** the bench override (`docker-compose.bench.yml` mounts `gateway.bench.yaml`): route `/api/bench`, key `header:X-Bench-Id`, a 1,000,000/s limit and no pre-auth. `basic.js` sends a random `X-Bench-Id` per request, so every request takes the full allowed path (local bucket, Valkey Lua script, proxy). Open loop, 500 req/s for 30 s, 0 dropped iterations in every run. All 45,002 gateway requests were `allowed` (`iv_requests_total`).
- **Runs:** 3 runs per target, alternating gateway and direct. Same laptop and Docker Desktop as Phase 1; images now pinned by digest.

| Target | p50 (3 runs) | p95 (3 runs) | p99 (3 runs) | max |
|---|---|---|---|---|
| Gateway → echo | 0.93–1.13 ms | 3.19–3.34 ms | 4.66–5.60 ms | 15.7–44.7 ms |
| Direct → echo | 0.43–0.47 ms | 1.14–1.32 ms | 1.69–1.91 ms | 4.3–8.6 ms |
| **Overhead** (paired runs) | **+0.50–0.69 ms** | +2.0–2.1 ms | **+2.9–3.9 ms** | — |

- **Against the PRD goal** (p99 overhead ≤ 2 ms): **not met in this setup.** It is still a laptop measurement (k6, gateway, Valkey and echo share one Docker VM), and the overhead is the difference of p99s, not the p99 of per-request overhead. The Phase 1 figure (+1.9 ms) is not comparable: one run, the API-key path and unpinned images. Phase 6 benchmarks on dedicated hosts decide it; profiling the allowed path (Lua round trip, HMAC, proxy) comes first.
- **Reproduce:**
  ```powershell
  docker compose -f deploy/compose/docker-compose.yml -f deploy/compose/docker-compose.bench.yml up -d --build
  Get-Content test/load/basic.js -Raw | docker run --rm -i --network infinity-void_default -e BASE_URL=http://gateway:8080 grafana/k6 run -
  Get-Content test/load/basic.js -Raw | docker run --rm -i --network infinity-void_default -e BASE_URL=http://echo:5678 grafana/k6 run -
  ```
