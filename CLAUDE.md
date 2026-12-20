# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project

Infinity Void is a distributed rate limiter and API gateway written in Go (module `github.com/Adarsh619/infinity-void`, toolchain go1.27.5). Design docs live in `docs/01`–`docs/06`. Implementation plans live in `docs/superpowers/plans/`, specs in `docs/superpowers/specs/`. Phases 1, 2a (API-key auth) and 2b (hot reload + observability) are complete. Phase 2c (hardening + IETF headers, plan `docs/superpowers/plans/2026-12-20-phase2c-hardening-and-headers.md`) is in progress.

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
go test -tags=e2e ./test/e2e/                   # needs the compose stack (also checks localhost:19090/metrics)
docker compose -f deploy/compose/docker-compose.yml kill -s HUP gateway   # reload config + keys
```

- **Ports 6380 and 19090 locally:** host ports 6379 and 9090 belong to another project (`shopsphere-redis-1`, `shopsphere-s3-1`). Don't stop them. Compose maps metrics to host 19090.
- **`-race` is CI-only:** there's no gcc on this Windows machine.
- **Load test:** k6 isn't installed; run it in Docker (see `test/load/basic.js` and `docs/05-pipelines.md` Results).

## Architecture

The request path in `internal/gateway/gateway.go`. `ServeHTTP` is a thin wrapper that adds timing, a status-capturing writer and a deferred `observe` (one metric and one access-log line per request). It calls `serve`:

1. Body cap: `MaxBytesReader`, 10 MiB, wrapped with the server's own writer.
2. Canonical path check: `.`, `..` and empty segments get a 400.
3. Pre-auth: an optional local per-IP limit on `HMAC(clientIP)`. It runs before routing.
4. Longest-prefix route match on segment boundaries. No match returns 404 with route `none`.
5. Key, by route `key`:
   - `ip`: `HMAC(ClientIP)`. `X-Forwarded-For` is trusted only from `trusted_proxies`.
   - `api_key` / `tenant`: authenticates `X-API-Key` against the key store; the bucket is the key id or the tenant.
   - `header:<Name>`: `HMAC(value)`.
6. `limiter.Limiter.Allow`: returns 429 via `internal/headers`, or 503 on a limiter error.
7. `ReverseProxy` to the upstream. Client `X-IV-*` headers are stripped; the gateway sets `X-IV-Key-Id` and `X-IV-Tenant`.

The limiter engine (`internal/limiter`):

- **`gcra.go`:** the pure GCRA math (TAT in µs). `NormalizeCost` caps cost at Burst+1 to prevent int64 overflow, and every store must apply it.
- **`local/`:** an in-memory store with 64 mutex shards. Idle keys are removed by `Sweep`.
- **`valkey/`:** the same math in one atomic Lua script (`gcra.lua`) using the server `TIME`. Keys look like `iv:{policy:key}`. Always build the client with `valkey.NewClient`: it sets `ContextTimeoutEnabled`, without which the per-call timeout does not bound a hung server.
- **`tiered.go`:** the local stage, then the global stage. A local deny is final. On a store error, the policy's `FailOpen` decides. `Remaining: -1` means the counters are unknown, and no `X-RateLimit-*` headers are sent.

Config is loaded by `internal/config`:

- `gateway.yaml` is decoded strictly (unknown keys are errors) into config-only structs, so the limiter package carries no YAML tags.
- Policy names must be unique: the name is the bucket namespace. `Policy.Validate` allows only `[A-Za-z0-9_.-]{1,64}` and rejects policies whose span overflows or whose rate truncates by more than 1%.
- One YAML document only. An explicit `store_timeout` must be > 0.
- `path_prefix` must be a clean absolute path; one trailing slash is trimmed (`/api/` matches as `/api`).
- `listen` and `metrics_listen` must be `host:port` and must not share a port.
- `upstream` needs a host and no userinfo, query or fragment. `header:<Name>` must be an RFC 9110 token.
- `rate_limit_headers` (reloadable): `legacy` (default, `X-RateLimit-*`), `ietf` (`RateLimit` + `RateLimit-Policy`, draft-12, q = Burst, w = time to refill), `both` or `none`. A 429 always has `Retry-After`.

Phase 2a/2b additions:

- **API keys** (`internal/keyhash`, `internal/keystore`, `cmd/ivkey`): keys are stored and bucketed only as HMAC-SHA-256 with `IV_KEY_PEPPER`, which is always required, including for client-IP hashing. Before auth, a local per-IP `preauth` limit runs. Client-sent `X-IV-*` headers are stripped (including `_` spellings), and the gateway sets `X-IV-Key-Id` and `X-IV-Tenant`.
- **Observability** (`internal/obs`):
  - `gateway.ServeHTTP` records exactly one outcome per request, deferred so that it also survives an `ErrAbortHandler` panic.
  - `route` is the matched prefix or `none`, never the raw request path.
  - The access log has no key, hash, query string or full IP.
- **Reload** (`internal/app`):
  - `app.Reload()` (on SIGHUP) rebuilds config, keys and handler. It swaps them atomically only if all three succeed.
  - Limiter state lives in `app.Deps` and survives reloads.
  - `listen`, `valkey_addr`, `store_timeout` and `metrics_listen` need a restart.

`cmd/gateway/main.go` wires everything together: metrics on `metrics_listen`, SIGHUP reload, and opt-in OTLP tracing via `OTEL_EXPORTER_OTLP_ENDPOINT`. The Compose stack is in `deploy/compose/`.

Execution ledgers for plans live in `.superpowers/` (gitignored). They record rulings and deferred minor issues that later plans pick up.
