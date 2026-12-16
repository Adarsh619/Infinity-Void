# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project

Infinity Void is a distributed rate limiter and API gateway written in Go (module `github.com/Adarsh619/infinity-void`, toolchain go1.27.5). Design docs live in `docs/01`–`docs/06`. Implementation plans live in `docs/superpowers/plans/`, specs in `docs/superpowers/specs/`. Phase 1 is complete; Phase 2a (API-key auth) is in progress.

## Owner rules

- **Approval:** ask before every `git commit`, `git push` and PR merge, and get explicit approval for each one.
- **Branches:** `main` is protected (ruleset `protect-main`). Work goes on one branch per task, merged through a PR that needs the checks `test`, `lint`, `vuln` and `integration` to pass.
- **Commits:** sign off with `git commit -s` and add the `Co-Authored-By` trailer.
- **Planning:** plan and execute phases with the superpowers skills (writing-plans, executing-plans, TDD) plus `andrej-karpathy-skills:karpathy-guidelines`. Write the failing test first.
- **Status:** after each task, list what is still pending.

## Commands

```powershell
go test ./...                                   # unit tests (miniredis, no Docker)
go test -run TestGCRARefill ./internal/limiter/ # single test
go vet ./...; gofmt -l .; golangci-lint run     # CI lint gates
govulncheck ./...                               # CI vuln gate
docker run -d -p 6380:6379 --name iv-valkey valkey/valkey:8
$env:VALKEY_ADDR="localhost:6380"; go test -tags=integration ./...   # real Valkey
docker compose -f deploy/compose/docker-compose.yml up -d --build    # full stack on :8080
go test -tags=e2e ./test/e2e/                   # needs the compose stack
```

- **Port 6380 locally:** host port 6379 belongs to another project's Redis (`shopsphere-redis-1`). Don't stop it.
- **`-race` is CI-only:** there's no gcc on this Windows machine.
- **Load test:** k6 isn't installed; run it in Docker (see `test/load/basic.js` and `docs/05-pipelines.md` Results).

## Architecture

The request path, in `internal/gateway/gateway.go` `ServeHTTP`:

1. Canonical path check (`.`, `..` and empty segments → 400).
2. Body cap (10 MiB).
3. Longest-prefix route match.
4. Key: `ClientIP` (X-Forwarded-For is trusted only from `trusted_proxies` CIDRs) or a header value.
5. `limiter.Limiter.Allow`.
6. 429 via `internal/headers`, or `ReverseProxy` to the upstream.

The limiter engine (`internal/limiter`):

- **`gcra.go`:** the pure GCRA math (TAT in µs). `NormalizeCost` caps cost at Burst+1 to prevent int64 overflow, and every store must apply it.
- **`local/`:** an in-memory store with 64 mutex shards. Idle keys are removed by `Sweep`.
- **`valkey/`:** the same math in one atomic Lua script (`gcra.lua`) using the server `TIME`. Keys look like `iv:{policy:key}`. Always build the client with `valkey.NewClient`: it sets `ContextTimeoutEnabled`, without which the per-call timeout does not bound a hung server.
- **`tiered.go`:** the local stage, then the global stage. A local deny is final. On a store error, the policy's `FailOpen` decides. `Remaining: -1` means the counters are unknown, and no `X-RateLimit-*` headers are sent.

Config is loaded by `internal/config`:

- `gateway.yaml` is decoded strictly (unknown keys are errors) into config-only structs, so the limiter package carries no YAML tags.
- Policy names must be unique: the name is the bucket namespace.

`cmd/gateway/main.go` wires everything together; the Compose stack is in `deploy/compose/`.

Execution ledgers for plans live in `.superpowers/` (gitignored). They record rulings and deferred minor issues that later plans pick up.
