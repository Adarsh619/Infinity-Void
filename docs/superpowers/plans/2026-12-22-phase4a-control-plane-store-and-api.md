# Phase 4a: control plane store and admin API — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** a control plane, `ivcontrol`, that stores versioned config and API keys in Postgres and manages them through an authenticated, audited HTTP API.

**Architecture:**
- One new package, `internal/control`, holds the Postgres store (`Store`) and the HTTP API (`API`).
- Config documents are stored whole and validated with the gateway's own loaders. API keys are rows.
- `cmd/ivcontrol` wires them together with the same reload, metrics and shutdown patterns as the other binaries. Gateways don't talk to it until 4b.

**Tech Stack:**
- Go 1.27.5 standard library: `net/http` with method patterns, `embed`
- `github.com/jackc/pgx/v5` v5.13.0 (MIT)
- Postgres 18
- The existing `internal/config`, `internal/rls`, `internal/keystore`, `internal/keyhash` and `internal/obs`

**Spec:** [`docs/superpowers/specs/2026-12-22-phase4-control-plane-design.md`](../specs/2026-12-22-phase4-control-plane-design.md). Its 4a behaviours are cited as "B<n>" and its assumptions as "A<n>".

## Global Constraints

- **Owner rules:** ask before every commit, push and merge. One branch and one PR per task. Merge only when the PR is `CLEAN`.
- **TDD:** write the failing test first and watch it fail.
- **Gateway and `ratelimitd` behaviour** doesn't change, apart from the new log lines in Task 1.
- **Secrets:**
  - A plaintext API key appears in exactly one place: the response that creates it (B8).
  - `IV_DATABASE_URL` and the pepper are never logged or returned, not even inside a wrapped error (B14).
  - Only hashes reach Postgres (B5).
- **Every write** is one transaction: increment `state.seq`, make the change, add one `audit_log` row (B2).
- **No new dependency** except pgx. Migrations and routing use the standard library.
- **Database tests** have the build tag `integration`, read `IV_TEST_DATABASE_URL`, and give each test its own schema. CI's required `integration` check runs them.
- **Ports:** admin API 8090, `ivcontrol` metrics 9092 (host 19092). Local test Postgres uses host port 15432. Don't use host ports 5432, 6379 or 9090.

## Review Focus

1. **Two administrators activate at the same time.** One gets 200 and the other 409, and the audit log has exactly one entry. Test: `TestActivateRace` in Task 2.
2. **A write fails halfway.** No version, key, `seq` change or audit row remains. Test: `TestWritesAreAtomic` in Task 2.
3. **Secrets in errors.** A malformed or unreachable `IV_DATABASE_URL` with a password must never show the password. Tests: `TestOpenErrorsOmitPassword` in Task 2 and `TestRunNeverLogsSecrets` in Task 5.
4. **A viewer tries to write.** Every write endpoint returns 403 and changes nothing. New endpoints must be covered automatically. Test: `TestRolesOnEveryRoute` in Task 3, driven by the API's own route table.
5. **Postgres disappears while running.** Requests return 503 within a few seconds instead of hanging, and work again once it's back. Test: `TestStoreDown` in Task 3 and the manual check in Task 5.

---

### Task 1: Log why Valkey can't be reached

**Files:**
- Create: `internal/limiter/storelog.go`, `internal/limiter/storelog_test.go`
- Modify: `cmd/gateway/main.go`, `cmd/ratelimitd/main.go`, `cmd/ratelimitd/main_test.go`

**Interfaces:**
- Produces:
  ```go
  // LogStoreErrors returns an OnStoreError hook that logs the first error at once,
  // then at most one line per interval with the number of errors since the last line.
  func LogStoreErrors(log *slog.Logger, interval time.Duration) func(error)
  ```

- [ ] **Step 1: Write the failing tests:**
  - `TestLogStoreErrors`, inside `testing/synctest` for a fake clock:
    - The first error logs one WARN with the cause and `errors=1`.
    - 100 more within 30s log nothing.
    - The next one after 30s logs one line with `errors=101`.
  - `TestLogStoreErrorsConcurrent`: 50 goroutines report at once, and exactly one line is logged.
  - In `cmd/ratelimitd`, `TestRunHungStoreAndDrain` also expects a WARN containing `valkey`.
- [ ] **Step 2:** Run `go test ./internal/limiter/ ./cmd/ratelimitd/`. Expected: FAIL (undefined `LogStoreErrors`).
- [ ] **Step 3: Implement** with a mutex, the time of the last line and a counter. In both `main.go` files, `OnStoreError` calls the metric and then this hook with a 30s interval.
- [ ] **Step 4:** Run `go test ./...` and `golangci-lint run`. Expected: PASS and 0 issues.
- [ ] **Step 5:** Ask, then commit: `feat(limiter): log why the store fails, at most every 30s`

### Task 2: Postgres store

**Files:**
- Create:
  - `internal/control/store.go`
  - `internal/control/migrate.go`
  - `internal/control/migrations/0001_init.sql`
  - `internal/control/store_test.go` (tag `integration`)
- Modify:
  - `.github/workflows/ci.yml` (a Postgres service in the `integration` job)
  - `go.mod`, `go.sum`

**Interfaces:**
- Produces:
  ```go
  package control

  var ErrNotFound, ErrConflict, ErrExists error

  type Version struct {
      Version   int64     `json:"version"`
      SHA256    string    `json:"sha256"`
      Comment   string    `json:"comment"`
      CreatedBy string    `json:"created_by"`
      CreatedAt time.Time `json:"created_at"`
      Active    bool      `json:"active"`
  }
  type Key struct {
      ID        string     `json:"id"`
      Tenant    string     `json:"tenant"`
      CreatedBy string     `json:"created_by"`
      CreatedAt time.Time  `json:"created_at"`
      RevokedAt *time.Time `json:"revoked_at"`
  }
  type AuditEntry struct {
      ID     int64     `json:"id"`
      At     time.Time `json:"at"`
      Actor  string    `json:"actor"`
      Action string    `json:"action"` // config.create, config.activate, key.create, key.revoke
      Target string    `json:"target"` // "gateway/7" or a key id
  }

  func Open(ctx context.Context, url string) (*Store, error) // connects and migrates
  func (s *Store) Close()
  func (s *Store) Ping(ctx context.Context) error

  // created is false when an identical document already exists; that version is returned.
  func (s *Store) CreateVersion(ctx context.Context, actor, kind, body, comment string) (v Version, created bool, err error)
  func (s *Store) Versions(ctx context.Context, kind string, before int64, limit int) ([]Version, error) // before 0 = newest
  func (s *Store) Body(ctx context.Context, kind string, version int64) (string, error)
  // Activate returns ErrConflict and the active version if expected isn't active (0 = none).
  func (s *Store) Activate(ctx context.Context, actor, kind string, version, expected int64) (active int64, err error)

  func (s *Store) AddKey(ctx context.Context, actor, id, tenant, hash string) (Key, error) // ErrExists on id or hash
  func (s *Store) Keys(ctx context.Context, after string, limit int) ([]Key, error)
  func (s *Store) RevokeKey(ctx context.Context, actor, id string) error // no error, and no audit row, if already revoked

  func (s *Store) Audit(ctx context.Context, before int64, limit int) ([]AuditEntry, error)
  ```

- [ ] **Step 1: Write the schema and the failing tests.** `0001_init.sql` creates the B1 tables, the `state` row with `seq = 0`, a `CHECK (kind IN ('gateway','ratelimitd'))`, and the B3 triggers on `audit_log` and `configs`. Tests:
  - `TestMigrateTwiceAndConcurrently`: 5 parallel `Open` calls on an empty schema all succeed, and so does a later one.
  - `TestMigrateNewerDatabase`: a recorded migration 9999 makes `Open` fail with an error containing `newer`.
  - `TestVersions`:
    - Versions count from 1 separately for each kind.
    - An identical document returns the old version with `created == false`, and adds no audit row.
    - `before` and `limit` page through 5 versions without gaps or repeats.
  - `TestActivate`:
    - The first activation with `expected` 0 works, and `Versions` marks it active.
    - A wrong `expected` returns `ErrConflict` and the active version.
    - An unknown version returns `ErrNotFound`.
    - Going back to version 1 works.
  - `TestActivateRace`: two goroutines activate different versions with the same `expected`. Exactly one succeeds, and there is one new audit row.
  - `TestKeys`: add, list by id, `ErrExists` for a repeated id and for a repeated hash, revoke twice (one audit row), and `ErrNotFound` for an unknown id.
  - `TestWritesAreAtomic`: with a temporary trigger that fails every `audit_log` insert, each of the four writes returns an error and leaves `state.seq` and every table unchanged.
  - `TestSeqAdvances`: each successful write increases `state.seq`; reads don't.
  - `TestHistoryIsAppendOnly`: `UPDATE`, `DELETE` and `TRUNCATE` on `audit_log` and `configs` all fail.
  - `TestOpenErrorsOmitPassword`: for a malformed URL, a wrong password and a closed port, the error doesn't contain the password.
- [ ] **Step 2:** Start Postgres and run the tests. Expected: FAIL (undefined `Open`).
  ```powershell
  docker run -d --name iv-postgres -p 127.0.0.1:15432:5432 -e POSTGRES_PASSWORD=test public.ecr.aws/docker/library/postgres:18
  $env:IV_TEST_DATABASE_URL="postgres://postgres:test@localhost:15432/postgres"; go test -tags=integration ./internal/control/
  ```
- [ ] **Step 3: Implement.**
  - `Open` parses the URL with `pgxpool.ParseConfig`. On failure it returns a fixed `IV_DATABASE_URL is not a valid Postgres URL`, without wrapping the cause.
  - Set a 5s connect timeout, a 5s `statement_timeout` and at most 10 connections.
  - Migrations: `embed` the SQL files, take `pg_advisory_lock`, compare with a `schema_migrations(version)` table, and run each missing file in its own transaction.
  - One helper runs every write: `func (s *Store) write(ctx, actor, action string, fn func(pgx.Tx) (target string, err error)) error`. It increments `state.seq` first, which locks the row, then calls `fn`, then adds the audit row. When `fn` returns the unexported `errNoChange`, it rolls back and returns nil.
  - Map unique violations (SQLSTATE 23505) to `ErrExists`.
- [ ] **Step 4:** Run the integration tests, `go test ./...`, `govulncheck ./...` and `golangci-lint run --build-tags integration`. Expected: PASS, no vulnerabilities and 0 issues.
- [ ] **Step 5: CI.** Add a `postgres` service (`public.ecr.aws/docker/library/postgres:18`, with a `pg_isready` health check) and `IV_TEST_DATABASE_URL` to the `integration` job. If the variable is unset, the tests fail rather than skip, so CI can't pass without them.
- [ ] **Step 6:** Ask, then commit: `feat(control): Postgres store with versions, keys and audit log`

### Task 3: Admin API: auth, configs and audit

**Files:**
- Create: `internal/control/api.go`, `internal/control/api_test.go` (tag `integration`)
- Modify:
  - `internal/config/config.go` and `internal/rls/config.go` (split `Load` into read and `Parse`), with their tests
  - `internal/obs/obs.go`, `internal/obs/obs_test.go`

**Interfaces:**
- Consumes: `Store` from Task 2.
- Produces:
  ```go
  // internal/config and internal/rls: Load(path) becomes ReadFile + Parse, with the path added to errors
  func Parse(raw []byte) (*Config, error)

  // internal/control
  type API struct{ /* unexported */ }
  // admins returns the current admin key store, read once per request.
  func NewAPI(s *Store, admins func() *keystore.Store, h *keyhash.Hasher, m *obs.Metrics, log *slog.Logger) *API
  func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request)

  // internal/obs (nil-safe)
  func (m *Metrics) ControlRequest(ctx context.Context, route string, code int) // iv_control_requests_total
  ```
  The API builds its mux from one table, `[]route{pattern, role, handler}`, so that a route can't be added without a role.

- [ ] **Step 1: Write the failing tests** with `httptest` and a real `Store`:
  - `TestAuth`: no header, a wrong scheme, an unknown key and a revoked key all get 401 `unauthorized`. A key whose tenant isn't a known role gets 403.
  - `TestRolesOnEveryRoute`: for each entry in the route table, no key gets 401, and a viewer gets 403 exactly when the role is `admin`. After the loop, `state.seq` is unchanged.
  - `TestConfigLifecycle`: upload the Compose `gateway.yaml` with `api_keys_file: keys.yaml` (201), upload it again (200, same version), list, read it back byte for byte, activate with `expected` 0, activate again with `expected` 0 (409 with `"active":1`), and read the audit log. The actor is the admin key's id.
  - `TestConfigRejected` (table), each with 400 and nothing stored:
    - broken YAML
    - an unknown field
    - a `ratelimitd` document sent as `gateway`
    - `api_keys_file: /etc/other.yaml`
    - an `upstream` with a password, where the response doesn't contain the password
  - `TestLimits`: a body over 1 MiB gets 413. JSON with an unknown field, a 201-character comment, `limit=0`, `limit=201` and `limit=x` get 400. An unknown kind or version gets 404.
  - `TestStoreDown`: with the pool closed, `/v1/audit` gets 503 `store_unavailable` within 6s, `/readyz` 503 and `/healthz` 200.
  - `TestRequestLog`: one line per request with the actor and status. It contains no key, body or query string.
  - `TestControlMetric`: `route` is the pattern, such as `GET /v1/configs/{kind}/versions/{version}`, and `none` for an unknown path.
  - In `internal/config` and `internal/rls`, `TestParseMatchesLoad`: both give the same result for the sample files.
- [ ] **Step 2:** Run the integration tests. Expected: FAIL (undefined `NewAPI`).
- [ ] **Step 3: Implement.**
  - **Order for each request:** match the route, authenticate, check the role, then read the body through `http.MaxBytesReader`. An unauthenticated client can't make the server read a body.
  - **Errors:** one `writeError(w, status, code, detail)`. `ErrNotFound` is 404, `ErrConflict` and `ErrExists` are 409, and anything else from the store is 503 with the cause only in the log.
  - **Headers:** `Cache-Control: no-store` on every response, and `application/yaml` for documents.
- [ ] **Step 4:** Run everything as in Task 2 Step 4. Expected: PASS and 0 issues, with `internal/control` coverage ≥ 90%.
- [ ] **Step 5:** Ask, then commit: `feat(control): admin API for config versions and audit`

### Task 4: API keys through the API

**Files:**
- Modify: `internal/control/api.go`, `internal/control/api_test.go`

**Interfaces:**
- Consumes: `AddKey`, `Keys` and `RevokeKey` from Task 2, and the route table from Task 3.
- Produces: the three `/v1/keys` endpoints of B8.

- [ ] **Step 1: Write the failing tests:**
  - `TestCreateKey`: 201 with a 26-character `key`. The database holds `hasher.Sum(key)` and nowhere the key itself. Creating the same id again gets 409 `exists`.
  - `TestImportKey`: with a `hash`, the response is 201 without a `key` field. A malformed hash gets 400.
  - `TestKeyNames`: an id or tenant that fails `keystore.ValidName` gets 400.
  - `TestListKeysOmitsHashes`: the raw response body contains no stored hash.
  - `TestRevokeKey`: 200 twice, 404 for an unknown id, and one audit entry.
  - `TestKeyNeverLogged`: after creating a key, the log contains neither the key nor its hash.
- [ ] **Step 2:** Run the integration tests. Expected: FAIL with 404 responses.
- [ ] **Step 3: Implement.** Create keys with `rand.Text()`, as `cmd/ivkey` does. Store the hash before writing the response, so a key is never shown unless it exists.
- [ ] **Step 4:** Run everything as in Task 2 Step 4. Expected: PASS and 0 issues.
- [ ] **Step 5:** Ask, then commit: `feat(control): create, import, list and revoke API keys`

### Task 5: `ivcontrol` binary, Compose, e2e and docs

**Files:**
- Create:
  - `cmd/ivcontrol/main.go`, `cmd/ivcontrol/main_test.go` (tag `integration`)
  - `deploy/compose/admin-keys.dev.yaml`
  - `test/e2e/control_test.go`
  - `docs/07-api.md`
- Modify:
  - `Dockerfile`, `deploy/compose/docker-compose.yml`, `deploy/compose/.env.example`, `.gitignore`
  - `README.md`, `CLAUDE.md`, `docs/README.md`
  - `docs/02-architecture.md` (§5 data model), `docs/04-tech-stack.md` (Postgres 18, long polling), `docs/05-pipelines.md` (metric), `docs/06-security-compliance.md` (secrets, threats)

**Interfaces:**
- Consumes: `control.Open` and `control.NewAPI`.
- Produces: `ivcontrol` with the flags and variables of B14.

- [ ] **Step 1: Write the failing tests:**
  - `TestListenPolicy` (table, no database needed), for a function `checkListen(addr, cert, key string, plaintext bool) error`:
    - Loopback addresses are allowed without TLS: `127.0.0.1:0`, `[::1]:0`, `localhost:0`.
    - `:8090` and `0.0.0.0:8090` are refused without TLS or `-allow-plaintext`.
    - A certificate without a key is refused.
  - `TestRun`: start the process, upload and activate a config, reload the admin keys on SIGHUP (Unix only), then stop it cleanly.
  - `TestRunTLS`: with a certificate generated in the test, HTTPS works, and a TLS 1.1 client is refused.
  - `TestRunNeverLogsSecrets`: with a password in `IV_DATABASE_URL`, neither a failed start (closed port) nor a normal run logs the password, the pepper or an admin key.
- [ ] **Step 2:** Run them. Expected: FAIL (package does not exist).
- [ ] **Step 3: Implement `main`.**
  - Follow `cmd/ratelimitd`: flags, pepper, metrics, `control.Open`, admin keys in an `atomic.Pointer`, servers, SIGHUP, a 10s drain, then close the store.
  - Use the gateway's `http.Server` timeouts, and TLS 1.2 as the minimum version.
- [ ] **Step 4: Compose.**
  - **`postgres`:** version 18 pinned by tag and digest, a named volume, a health check and no published port. The password comes from `IV_POSTGRES_PASSWORD`, with a dev-only default.
  - **`ivcontrol`:** the same image with `entrypoint: ["/ivcontrol"]` and `-listen :8090 -allow-plaintext`. Publish `127.0.0.1:8090` and `127.0.0.1:19092`, and mount `${IV_ADMIN_KEYS_FILE:-./admin-keys.dev.yaml}`.
  - **`admin-keys.dev.yaml`:** one public DEV-ONLY admin key made with the dev pepper. `.gitignore` gets `admin-keys.yaml` and an exception for the dev file.
- [ ] **Step 5: e2e.** `TestControlPlane`: with the dev admin key, upload a config, list it, create a key and revoke it, and find all three in the audit log. It uses random names, so it can run repeatedly, and it activates nothing.
- [ ] **Step 6: Verify by hand on the stack:**
  - `docker compose stop postgres`: the API returns 503 within 6s, `/readyz` fails, and the gateway still serves.
  - `docker compose start postgres`: the API recovers without a restart.
  - `docker compose stop ivcontrol`: it exits 0.
- [ ] **Step 7: Docs.**
  - `docs/07-api.md`: every endpoint with a working `curl.exe` example, the error codes and the roles.
  - README: a "Control plane" section covering the quick start and your own admin key. It must say that gateways don't use the control plane until 4b.
  - The changed decisions (A1, A3, A6) in docs 02 and 04.
- [ ] **Step 8:** Ask, then commit: `feat(ivcontrol): control plane binary, Compose service, API docs`

---

## Deferred, not in this plan

- Nodes fetching config and keys, and the fleet view: 4b. Until then, the active version has no effect on traffic.
- The Helm chart, published images and secret managers: 4c.
- Rate limiting failed logins on the admin API. Admin keys are 128 random bits, and the listener is private.
- Deleting old versions or audit entries. Nothing here grows fast enough to need it yet.
