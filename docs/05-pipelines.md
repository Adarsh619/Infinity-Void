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
| Fuzz (short) | `go test -fuzz` on config and header parsers, 30 s each (Phase 2+) | fail on crash |
| Vulnerabilities | `govulncheck`, CodeQL | fail on reachable vulnerabilities |
| Dependencies | Dependabot (gomod, actions, docker) | weekly update pull requests |
| Container scan | Trivy on built images | fail on HIGH/CRITICAL |

All workflows set `permissions: contents: read` by default (least privilege) and pin actions by commit SHA.

## Release (`.github/workflows/release.yml`, on a `v*` tag)

1. Build multi-arch binaries and images (`ko` or `docker buildx`).
2. Generate an SBOM (`syft`, SPDX).
3. Sign keyless with **cosign** using GitHub's OIDC token, so there is no long-lived key.
4. Attach build provenance with GitHub artifact attestations. That reaches **SLSA Build L2**. **L3** needs a reusable workflow that keeps signing apart from the build (Phase 6). Attestations on free plans need a **public** repo.
5. Publish a GitHub Release and push to GHCR.

## Test pyramid

| Level | What | Where |
|---|---|---|
| Unit | GCRA math, local store, tiered fail modes, headers, config validation, routing | `internal/**/_test.go` |
| Integration | Lua script against real Valkey; Compose stack smoke | `-tags=integration`, `test/e2e` |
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

`outcome` is one of `allowed`, `rate_limited`, `preauth_limited`, `unauthorized`, `bad_request`, `no_route` or `limiter_error`. A Valkey outage shows up as `limiter_error` (fail-closed) or `iv_fail_open_total` (fail-open).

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
- **Since Phase 2a:** `/api/partner` requires a known API key, and a 50/s pre-auth limit applies per IP. As written, `basic.js` (random keys from one IP) now measures the 401/429 paths. The script needs a dedicated bench route before it can be re-run; deferred to Phase 2c.
- **Reproduce** (Phase 1 setup):
  ```powershell
  docker compose -f deploy/compose/docker-compose.yml up -d --build
  Get-Content test/load/basic.js -Raw | docker run --rm -i --network infinity-void_default -e BASE_URL=http://gateway:8080 grafana/k6 run -
  ```
