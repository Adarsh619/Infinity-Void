# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project

Infinity Void is a distributed rate limiter and API gateway written in Go (module `github.com/Adarsh619/infinity-void`, toolchain go1.27.5). Design docs live in `docs/01`–`docs/08` (07 is the admin API, 08 the Kubernetes guide). Implementation plans live in `docs/superpowers/plans/`, specs in `docs/superpowers/specs/`. Phases 1, 2a (API-key auth), 2b (hot reload + observability), 2c (hardening + IETF headers) and 3 (`ratelimitd` for Envoy + shadow mode) are complete. Phase 4 (control plane) is complete: spec `docs/superpowers/specs/2026-12-22-phase4-control-plane-design.md`, split into 4a (Postgres store, admin API, `ivcontrol`; complete), 4b (nodes fetch config and keys; complete) and 4c (Kubernetes; plan `docs/superpowers/plans/2026-12-23-phase4c-kubernetes.md`). The owner pushes release tags; nothing is published without them. `v0.1.0` (24 Dec 2026) is the first. The owner has decided that the project stays non-commercial and that GCRA stays the default algorithm. Open inputs for later phases are the deferred minors in the `.superpowers/` ledgers and the p99 overhead gap in `docs/05-pipelines.md` Results.

## Owner rules

- **Approval:** ask before every `git commit`, `git push` and PR merge, and get explicit approval for each one.
- **Branches:** `main` is protected (ruleset `protect-main`). Work goes on one branch per task, merged through a PR that needs the checks `test`, `lint`, `vuln`, `integration`, `fuzz-ok`, `image`, `chart` and `kind` to pass. Merge only when GitHub reports the PR as `CLEAN`: `UNSTABLE` means a check that isn't required, such as CodeQL, has failed.
- **Commits:** sign off with `git commit -s` and add the `Co-Authored-By` trailer.
- **Planning:** plan and execute phases with the superpowers skills (writing-plans, executing-plans, TDD) plus `andrej-karpathy-skills:karpathy-guidelines`. Write the failing test first.
- **Status:** after each task, list what is still pending.

## Commands

```powershell
go test ./...                                   # unit tests (miniredis, no Docker)
go test -run TestGCRARefill ./internal/limiter/ # single test
go vet ./...; gofmt -l .; golangci-lint run     # CI lint gates (add --build-tags integration,e2e,e2econtrol,chart,kind to cover all tests)
go test -tags=chart ./test/chart/               # renders the Helm chart; needs helm in PATH and Docker
bash test/kind/setup.sh; go test -count=1 -tags=kind -timeout 15m ./test/kind/ -v   # chart on a real cluster, about 5 minutes; run setup.sh (Git Bash) before every test run
kind delete cluster --name iv-kind              # remove that cluster
govulncheck ./...                               # CI vuln gate
docker run -d -p 6380:6379 --name iv-valkey valkey/valkey:8
docker run -d -p 127.0.0.1:15432:5432 -e POSTGRES_PASSWORD=test --name iv-postgres public.ecr.aws/docker/library/postgres:18
$env:VALKEY_ADDR="localhost:6380"; $env:IV_TEST_DATABASE_URL="postgres://postgres:test@localhost:15432/postgres"; go test -tags=integration ./...   # real Valkey and Postgres
docker compose -f deploy/compose/docker-compose.yml up -d --build    # full stack on 127.0.0.1:8080 (check `logs gateway`: restart: unless-stopped hides a crash loop)
go test -tags=e2e ./test/e2e/                   # needs the compose stack, Envoy and ratelimitd included
docker compose -f deploy/compose/docker-compose.yml -f deploy/compose/docker-compose.control.yml up -d --build   # nodes follow ivcontrol; they wait until a config of each kind is active
go test -tags=e2econtrol ./test/e2e/            # needs that stack; the e2e suite needs the base stack
docker compose -f deploy/compose/docker-compose.yml kill -s HUP gateway   # reload config + keys (ratelimitd reloads the same way)
```

- **Integration tests fail, not skip,** without `IV_TEST_DATABASE_URL`. Each test gets its own schema. The store tests take about 15s on Windows, 3s on Linux.
- **Preview:** `.claude/launch.json` runs the Compose stack as `gateway` on port 8080. Stop any stack already running first; the port is fixed.
- **Other local ports:** Envoy is on 127.0.0.1:10000 and `ratelimitd` metrics on 127.0.0.1:19091. Its gRPC port (8081) has no auth and is not published. `ivcontrol` is on 127.0.0.1:8090, its metrics on 127.0.0.1:19092. The stack's Postgres is not published.
- **Ports 6380 and 19090 locally:** host ports 6379 and 9090 belong to another project (`shopsphere-redis-1`, `shopsphere-s3-1`). Don't stop them. Compose maps metrics to host 19090.
- **After recreating containers,** wait about 5s before the e2e tests: Envoy fails open until it resolves `ratelimitd`'s new address.
- **`-race`, Unix-only tests and real fuzzing** don't work natively here: there's no gcc, no SIGHUP, and file-based fuzz targets run about one input per second. Use Linux in Docker, as CI does (the volumes are only caches):

  ```powershell
  docker run --rm -v "${PWD}:/src:ro" -v iv-gomod:/go/pkg/mod -v iv-gocache:/root/.cache/go-build -w /src golang:1.27.5 go test -race ./...
  ```
- **Load test:** k6 isn't installed; run it in Docker. Start the stack with `-f deploy/compose/docker-compose.bench.yml` added (bench route `/api/bench`, no preauth), then pipe `test/load/basic.js` into `grafana/k6` (commands in the script header and `docs/05-pipelines.md` Results). Bring the stack back up without the override afterwards.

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
7. `ReverseProxy` to the upstream. Client `X-IV-*` and `X-Real-IP` headers are stripped (incl. `_` spellings); the gateway sets `X-IV-Key-Id` and `X-IV-Tenant`. `X-Forwarded-Proto/Host` pass only from trusted proxies. Upstream rate-limit headers are dropped. Upstream failure or timeout (dial 5s, response header 30s) is a JSON 502 `upstream_unavailable` with outcome `allowed`.

Limiter calls use `context.WithoutCancel(r.Context())`: a client hang-up must not abort a half-done store call (the store has its own timeout).

The limiter engine (`internal/limiter`):

- **`gcra.go`:** the pure GCRA math (TAT in µs). `NormalizeCost` caps cost at Burst+1 to prevent int64 overflow, and every store must apply it.
- **`local/`:** an in-memory store with 64 mutex shards. Idle keys are removed by `Sweep`; each binary runs `SweepEvery`.
- **`valkey/`:** the same math in one atomic Lua script (`gcra.lua`) using the server `TIME`. Keys look like `iv:{policy:key}`. Always build the client with `valkey.NewClient`: it sets the login (`AuthFromEnv`: `IV_VALKEY_USERNAME`, `IV_VALKEY_PASSWORD`, `IV_VALKEY_TLS`), no retries (a retry would count twice) and `ContextTimeoutEnabled`, and reports failed connections. `Store.Allow` waits only `store_timeout`, but the call goes on in a goroutine for up to 2s: go-redis logs in with the caller's context, so a 5ms limit would keep a distant Valkey from ever being connected. Never bound the call itself by `store_timeout`. Log both kinds of error through `limiter.LogErrors`, at most one line per 30s.
- **`tiered.go`:** the local stage, then the global stage. A local deny is final. On a store error, the policy's `FailOpen` decides. `Remaining: -1` means the counters are unknown, and no `X-RateLimit-*` headers are sent.

Config is loaded by `internal/config`:

- `gateway.yaml` is decoded strictly (unknown keys are errors) into config-only structs, so the limiter package carries no YAML tags.
- Policy names must be unique: the name is the bucket namespace. `Policy.Validate` allows only `[A-Za-z0-9_.-]{1,64}` and rejects policies whose span overflows or whose rate truncates by more than 1%.
- Real keys and peppers live only in files Git ignores: `deploy/compose/keys.yaml` and `admin-keys.yaml` (selected with `IV_KEYS_FILE` and `IV_ADMIN_KEYS_FILE`) and `deploy/compose/.env`. `keys.dev.yaml` and `admin-keys.dev.yaml` are the public DEV-ONLY samples that Compose uses by default.
- Errors and logs never repeat a value that could hold a credential (`upstream`, `valkey_addr`, anything in `keys.yaml`): they say where the problem is instead. CodeQL judges by name, so don't give a non-secret field a name like `APIKeys...` (hence `Config.KeysFile` for `api_keys_file`).
- One YAML document only. An explicit `store_timeout` must be > 0.
- `path_prefix` must be a clean absolute path; one trailing slash is trimmed (`/api/` matches as `/api`).
- `listen`, `metrics_listen` and `valkey_addr` must be `host:port`, and the two listeners must not share a port.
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

`cmd/gateway/main.go` wires everything together: metrics on `metrics_listen`, SIGHUP reload, and opt-in OTLP tracing via `OTEL_EXPORTER_OTLP_ENDPOINT` (which also turns on `traceparent` propagation upstream). On SIGINT/SIGTERM it drains every server for 10s (Compose `stop_grace_period` is 15s); a second signal exits at once, and a drain timeout still exits 0. It logs a WARN while the DEV-ONLY pepper is in use. The Compose stack is in `deploy/compose/`; the Dockerfile base images and Envoy are pinned by tag + digest.

`ratelimitd` (`cmd/ratelimitd`, `internal/rls`) serves Envoy's `rls.proto` v3 on the same limiter engine, from the same image as the gateway:

- **`config.go`:** a strict subset of envoyproxy/ratelimit's YAML plus `burst` and `fail_open`. Unsupported fields and nulls are errors.
- **Policy names** all start with `rls.`, and `internal/config` rejects that prefix for gateway policies. Both processes share one Valkey, and the name is the bucket namespace.
- **`match.go`:** an exact value beats a key-only node, and the request must be exactly as deep as the config path. `BucketKey`'s format is pinned by a test: changing it resets every live bucket.
- **`service.go`:** read the config once per request. Check `Limit.Unlimited` before using its `Policy`. Never reject a descriptor value or let one fail to decode: clients choose them, and Envoy lets a request through when the call errors (`options.go`). Leave `current_limit` out for shadow denies and unknown counters, because Envoy can turn it into `X-RateLimit-*` headers. A descriptor `hits_addend` of 0 is rejected until the limiter has a non-counting check (Phase 5).
- **`holder.go`:** SIGHUP reload, all or nothing. `grpc_listen`, `metrics_listen`, `valkey_addr` and `store_timeout` need a restart.

Shadow mode (`shadow: true` in `gateway.yaml`, `shadow_mode: true` in `ratelimitd.yaml`) counts denials without enforcing them. The limiter ignores `Policy.Shadow`; the callers act on it.

The control plane (`cmd/ivcontrol`, `internal/control`) is optional: the gateway and `ratelimitd` run from files unless they get `-control-url`.

- **`cmd/ivcontrol`:** settings are flags, secrets are `IV_DATABASE_URL` (or `PGPASSWORD`) and `IV_KEY_PEPPER`. `checkListen` refuses any non-loopback address without TLS or `-allow-plaintext`. SIGHUP reloads only the admin key file, all or nothing. A renewed TLS certificate is picked up within a minute (`cert.go`); it reads the files outside the lock, so that slow storage can't block every handshake. The 10s drain plus `Store.Close`'s 2s limit must stay under Compose's 15s.
- **`store.go`:** all changes go through `write`: one transaction that increments `state.seq` first (which locks the row, so writes are ordered), makes the change and adds its audit row. Return `errNoChange` when there is nothing to record.
- **Errors:** `mapErr` turns Postgres errors a caller can act on into `ErrNotFound`, `ErrExists` and `ErrInvalid`. Never return Postgres's detail text or the database URL: they can hold a key hash or a password.
- **History is append-only:** triggers protect `audit_log` and `configs`. Change the schema only by adding a numbered file to `migrations/`; never edit one that has been merged.
- **`api.go`:** every endpoint is a row in `NewAPI`'s `routes` table with its role, and `TestRolesOnEveryRoute` checks each row. Authentication and the role check run before a handler can read the body. Metrics and logs use the route pattern and the key's id, never the key. A new API key appears in one place: the response of `POST /v1/keys`.
- **`nodes.go`:** the long poll. A snapshot is built once per `state.seq` and kind and shared by all waiting nodes; never build one per node. A `node` key may do nothing but poll, and a `viewer` may not poll, because snapshots contain key hashes.
- **`internal/node`:** `wire.go` has the types both sides share; a new `Snapshot` field needs `omitempty`, or mixed `ivcontrol` versions disagree on ETags. `Syncer` is the client loop: at most one poll a second, HTTP/1.1 only (Go's HTTP/2 client keeps using a connection that a firewall dropped), and a cache in `-state-dir`. The TLS handshake must offer only HTTP/1.1 too: `ivcontrol` picks HTTP/2 if it can, and then no poll works. Its time-dependent tests use `synctest`.
- **In the programs:** `app.Apply` and `rls.Holder.Apply` are `Reload` for a config that is already loaded. `internal/node/nodetest` is the fake control plane for tests of whole processes.
- **`-health-listen`** (`internal/health`, off by default, for the gateway and `ratelimitd`): `/healthz` and `/readyz` on a port that is open before the first config arrives. Bind every listener before calling `Ready`, and call `NotReady` before the drain. `/readyz` ignores Valkey's state on purpose.
- **Ports in process tests** come from `internal/testport`, never from `:0` and closing it: the OS may hand that port out again.
- **Config is stored as whole YAML documents,** validated with the gateway's own loaders, not as tables of routes and limits.

Fuzz targets (`Fuzz*` in ai, config, keystore, gateway, headers, rls) run in CI's `fuzz` job, 20s each, and `fuzz-ok` sums them up as one check. A new target must be added to the matrix in `ci.yml`: `go test -run='^$' -fuzz='^FuzzX$' -fuzztime=20s -fuzzminimizetime=100x ./internal/<pkg>/` (without the last flag, minimizing long inputs can use up the 20s). Crashers go under `testdata/fuzz/` as regression seeds.

Releases (`.github/workflows/release.yml`, steps in `docs/05-pipelines.md`): a `v*` tag publishes the image and the chart to GHCR, after the owner approves the run. The ruleset `protect-release-tags` keeps tags from being moved or deleted. The next release needs a new `version` and `appVersion` first.

- `check-release.sh` refuses a tag that isn't on `main` or doesn't equal `version` and `appVersion` in `deploy/helm/infinity-void/Chart.yaml`. It also needs exactly one line `  digest: ""` in the chart's `values.yaml`, which the workflow fills in.
- `check-unpublished.sh` keeps a version from being overwritten. It must send the `Accept` header: without it GHCR answers 404 for versions that exist. Tests for both scripts: `bash .github/scripts/<name>_test.sh`.
- Pin every action by commit and every image by digest. Only the `publish` job may write; the image scan in `ci.yml` gets no secrets and no Docker socket.

The Helm chart (`deploy/helm/infinity-void`) always runs the nodes from the control plane:

- Secrets are never values, only names of existing Secrets, and `iv.secret` errors never repeat what was given. A program gets only the keys in the spec's B47 table; `TestSecretsPerProgram` pins it.
- A NetworkPolicy rule without `from` admits everyone, so an empty `allowedFrom` must render no rule at all.
- The gateway's `LoadBalancer` and `NodePort` Services need `externalTrafficPolicy: Local`: otherwise all clients share a node's address, and so one per-IP limit.
- Extra authorities go into `SSL_CERT_DIR`, always with `/etc/ssl/certs` first: Go reads only the folders listed there. `SSL_CERT_FILE` is taken by `ivcontrol`'s authority.
- Selectors can't change after an installation: never add a label to `iv.selector`.
- Listener ports come from the config document; the chart's `port` and `metricsPort` must match it. 8070 is the health port.
- `test/kind` uploads `deploy/helm/examples/*.yaml`, so the documents in the guide can't go stale. Change the guide's commands only after running them.
- A new setting goes into `values.yaml`, `values.schema.json` (which rejects unknown ones) and `test/chart/values/full.yaml`.

Execution ledgers for plans live in `.superpowers/` (gitignored). They record rulings and deferred minor issues that later plans pick up.
