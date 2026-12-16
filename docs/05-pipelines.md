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
