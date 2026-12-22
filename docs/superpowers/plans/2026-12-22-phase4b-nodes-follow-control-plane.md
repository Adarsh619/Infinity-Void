# Phase 4b: nodes follow the control plane — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** gateways and `ratelimitd` take their config and API keys from `ivcontrol`, pick up a change within about 2 seconds, and keep running when `ivcontrol` is down.

**Architecture:**
- `ivcontrol` gets two endpoints: `POST /v1/nodes/poll`, a long poll that returns a snapshot and records what the node runs, and `GET /v1/nodes`, the fleet view.
- A new package, `internal/node`, holds the wire types and the client loop: poll, back off, cache, report. It doesn't import pgx, so the data-plane binaries don't grow a database driver.
- `internal/app` and `internal/rls` get an `Apply` step that takes a parsed config. Reloading files and applying snapshots both go through it.

**Tech Stack:** Go 1.27.5 standard library, the existing packages, Postgres 18. No new dependency.

**Spec:** [`docs/superpowers/specs/2026-12-22-phase4-control-plane-design.md`](../specs/2026-12-22-phase4-control-plane-design.md), section "4b: nodes follow the control plane". Behaviours are cited as "B<n>", assumptions as "A<n>".

## Global Constraints

- **Owner rules:** ask before every commit, push and merge. One branch and one PR per task. Merge only when the PR is `CLEAN`.
- **TDD:** write the failing test first and watch it fail.
- **File mode doesn't change,** except that a relative `api_keys_file` is looked up next to `gateway.yaml` (B36).
- **Secrets:** `IV_NODE_KEY`, the pepper and key hashes never appear in a log or an error, on either side. An error about `-control-url` doesn't repeat the URL (B27).
- **Values from the spec:** poll wait 25s; `state.seq` read every 1s; client timeout 35s; back-off 1s to 30s; first fetch 5s; poll body 16 KiB; node error 1,000 bytes; `nodes` rows kept 7 days.
- **Database tests** have the build tag `integration` and read `IV_TEST_DATABASE_URL`, as in 4a. Process tests take their ports from `internal/testport`.
- **Time-dependent client tests** use `testing/synctest` with a fake `http.RoundTripper`, not real sleeps.

## Review Focus

1. **The control plane goes away while nodes run, and a node restarts during the outage.** Traffic continues, and the restarted node starts from its cache. Tests: `TestSyncerOutage` and `TestStartFromCache` in Task 2, `TestRunFollowsControlPlane` in Task 3, and the manual check in Task 5.
2. **An active config that this node can't load,** for example because `ivcontrol` is newer. The old config keeps running, the fleet view shows the error, and the node doesn't fetch in a tight loop. Test: `TestSyncerBadSnapshot` in Task 2.
3. **An API key is revoked.** Every connected gateway refuses it within seconds. Tests: `TestPollSeesChanges` in Task 1 and the e2e test in Task 5.
4. **A different pepper on one side.** The node refuses the snapshot and names `IV_KEY_PEPPER`, instead of answering 401 to every client. Test: `TestSyncerPepperMismatch` in Task 2.
5. **`ivcontrol` restarts with many nodes waiting.** It stops promptly, and the nodes don't all return in the same instant. Tests: `TestRunStopsWithWaitingPolls` in Task 1 and the back-off check in `TestSyncerOutage` in Task 2.

---

### Task 1: Poll endpoint, `node` role and fleet view

**Files:**
- Create:
  - `internal/node/wire.go`
  - `internal/control/migrations/0002_nodes.sql`
  - `internal/control/nodes.go`, `internal/control/nodes_test.go` (tag `integration`)
- Modify:
  - `internal/control/api.go` (routes, role check, request log)
  - `internal/control/api_test.go`
  - `cmd/ivcontrol/main.go`, `cmd/ivcontrol/run_test.go`

**Interfaces:**
- Produces:
  ```go
  package node // wire types, shared by ivcontrol and the nodes

  type Key struct {
      ID     string `json:"id"`
      Tenant string `json:"tenant"`
      Hash   string `json:"hash"`
  }
  type Snapshot struct {
      ETag        string `json:"etag"`
      Kind        string `json:"kind"`
      Version     int64  `json:"version"`
      Config      string `json:"config"`
      PepperCheck string `json:"pepper_check"`
      Keys        []Key  `json:"keys,omitempty"`
  }
  type Report struct { // the body of a poll
      Kind            string   `json:"kind"`
      Node            string   `json:"node"`
      ETag            string   `json:"etag"`
      Version         int64    `json:"version"`
      Error           string   `json:"error"`
      RestartRequired []string `json:"restart_required"`
  }
  func ValidName(s string) bool                // B20
  func PepperCheck(h *keyhash.Hasher) string   // B33
  func (s Snapshot) Sum() string               // hex SHA-256 of the JSON with an empty ETag (B19)
  ```
  ```go
  package control

  type Node struct {
      Kind            string    `json:"kind"`
      Name            string    `json:"name"`
      Version         int64     `json:"version"`
      ActiveVersion   int64     `json:"active_version"` // 0 = none
      Error           string    `json:"error"`
      RestartRequired []string  `json:"restart_required"`
      KeyID           string    `json:"key_id"`
      LastSeen        time.Time `json:"last_seen"`
  }
  func (s *Store) Seq(ctx context.Context) (int64, error)
  // Snapshot returns ErrNotFound if no version of kind is active. ETag and PepperCheck are left empty.
  func (s *Store) Snapshot(ctx context.Context, kind string) (snap node.Snapshot, seq int64, err error)
  func (s *Store) ReportNode(ctx context.Context, keyID string, r node.Report) error
  func (s *Store) Nodes(ctx context.Context) ([]Node, error)

  // StopWaiting answers every waiting poll, now and from now on. For http.Server.RegisterOnShutdown.
  func (a *API) StopWaiting()
  ```

- [ ] **Step 1: Write the failing store tests:**
  - `TestSnapshot`:
    - Nothing active returns `ErrNotFound`.
    - A `gateway` snapshot has the active document, its version, and the keys by id without the revoked one. A `ratelimitd` snapshot has no keys.
    - `Sum()` is equal for two reads, and differs after a key is added, after one is revoked, and after another version is activated. It doesn't change when a version is only uploaded.
  - `TestSnapshotIsConsistent`: while one goroutine activates versions 1 and 2 in turn, 200 snapshots each have the body that belongs to their version.
  - `TestReportNode`: the second report of a node replaces the first. `state.seq` and `audit_log` don't change. A row last seen 8 days ago is gone after the next report. `Nodes` shows `active_version` (B25).
- [ ] **Step 2: Write the failing API tests:**
  - `TestPollSeesChanges` (B21): a poll with an empty `etag` answers at once. A second poll with that `etag` waits, and answers within 3s of each of these: activating a version, adding a key, revoking a key. Uploading a version doesn't end the wait.
  - `TestPollWait`: with the wait shortened to 1.5s, an unchanged poll gets 204, and a kind without an active version gets 404 `no_active_config`.
  - `TestPollRejects`: 400 for an unknown kind, a bad node name, an unknown field and a NUL character in `error`; 413 over 16 KiB. An `error` over 1,000 bytes is cut, not refused.
  - `TestPollStoreDown`: 503, also when Postgres disappears during the wait.
  - `TestRolesOnEveryRoute` gets the `node` role (B23): it may poll and nothing else, and a `viewer` may not poll.
  - `TestRequestLog` (B26): a poll answered with 204 isn't logged; one answered with 200 is, without hashes.
  - In `cmd/ivcontrol`, `TestRunStopsWithWaitingPolls` (B22): with 20 polls waiting, the process stops within 3s and each poll gets 204.
- [ ] **Step 3:** Run `go test -tags=integration ./internal/control/ ./cmd/ivcontrol/`. Expected: FAIL (undefined names).
- [ ] **Step 4: Implement.**
  - `0002_nodes.sql`: the table of B24, with `restart_required text[]`.
  - `Snapshot` reads `seq`, the document and the keys in one `REPEATABLE READ`, read-only transaction.
  - `ReportNode` is a plain upsert plus the 7-day delete. It doesn't use `write`, which would move `seq`.
  - The poll handler reports first, then loops: build a snapshot, compare `Sum()`, and wait for `seq` to move. It ends on a change, the 25s limit, `StopWaiting` or a client that hung up. The wait and the interval are fields of `API`, so tests can shorten them.
  - The role check becomes: `admin`, or exactly the route's role.
- [ ] **Step 5:** Run the tests again, then `golangci-lint run --build-tags integration,e2e`. Expected: PASS and 0 issues.
- [ ] **Step 6:** Ask, then commit: `feat(control): node polling, node role and fleet view`

### Task 2: The node's client loop

**Files:**
- Create: `internal/node/syncer.go`, `internal/node/cache.go`, `internal/node/syncer_test.go`, `internal/node/cache_test.go`
- Modify: `internal/obs/obs.go`, `internal/obs/obs_test.go`

**Interfaces:**
- Consumes: the wire types of Task 1, `limiter.LogErrors`.
- Produces:
  ```go
  package node

  type Options struct {
      URL            string // empty = file mode
      AllowPlaintext bool
      Name, StateDir string
      Key            string // from IV_NODE_KEY
  }
  // AddFlags registers the B27 flags on fs.
  func AddFlags(fs *flag.FlagSet) *Options

  // New validates o. Its errors never contain the URL or the key.
  func New(o Options, kind string, h *keyhash.Hasher, m *obs.Metrics, log *slog.Logger) (*Syncer, error)

  // Start returns once try has accepted a snapshot: fetched, cached or fetched later (B28).
  // It returns an error only when ctx ends.
  func (s *Syncer) Start(ctx context.Context, try func(Snapshot) error) error

  // Run polls until ctx ends, and passes each new snapshot to apply (B29 to B32).
  func (s *Syncer) Run(ctx context.Context, apply func(Snapshot) (restartRequired []string, err error))
  ```
  ```go
  package obs

  func (m *Metrics) ControlPoll(ctx context.Context, result string) // changed, unchanged or error; the first two also set the timestamp
  ```

- [ ] **Step 1: Write the failing tests:**
  - `TestNewRejects`: `http://10.0.0.5`, `ftp://x`, a URL with a user name, a query or a fragment, an empty key and a bad node name. `http://127.0.0.1:8090`, `https://x` and `http://x` with `AllowPlaintext` are accepted. No error contains the URL's password or the key.
  - `TestSyncerFollows`: `Start` gets version 1, then `Run` applies version 2. The poll after each snapshot carries its `etag` and version.
  - `TestSyncerBadSnapshot` (B30): `apply` fails on version 2. The next poll carries version 2's `etag`, version 1 and the error, and `apply` isn't called again until version 3 arrives. A server that keeps sending the same `etag` with 200 is polled with back-off, not in a tight loop.
  - `TestSyncerOutage`: 10 minutes of connection errors.
    - `apply` isn't called, and the waits grow from about 1s to at most 30s.
    - Two syncers don't wait equally long.
    - At most one error line is logged per 30s, and one line on recovery. After it, the next poll follows at once.
  - `TestSyncerPepperMismatch`: neither `try` nor `apply` is called, and the log and the next report name `IV_KEY_PEPPER`.
  - `TestStartFromCache`:
    - With the server hanging, `Start` uses the cache after 5s and logs its age.
    - A cache that is broken, belongs to the other kind, was made with another pepper, or is refused by `try` is skipped. `Start` then waits for the server.
    - A fetched snapshot that `try` refuses also falls back to the cache.
  - `TestCacheWrite`: the file has mode 0600 (Unix) and only ever holds an applied snapshot. A failed write leaves the old file and logs a WARN. No temporary file remains.
  - `TestSyncerNoRedirect`: a 302 to another host is an error, and that host never sees a request.
  - `TestSyncerErrorsOmitSecrets`: for 401, 403, 404, 503, a body that isn't JSON and a closed port, the log contains the status or cause, but not the key or a hash.
  - `TestControlPollMetric` (B37): each result is counted; an error doesn't move the timestamp.
- [ ] **Step 2:** Run `go test ./internal/node/ ./internal/obs/`. Expected: FAIL (undefined names).
- [ ] **Step 3: Implement.**
  - The cache file is written to a temporary file in the same directory, synced, then renamed.
  - The response body is read through a 64 MiB limit.
  - Random variation: each wait is between half and all of the back-off value.
- [ ] **Step 4:** Run `go test ./...`, the Linux `-race` run for `./internal/node/`, and `golangci-lint run`. Expected: PASS and 0 issues.
- [ ] **Step 5:** Ask, then commit: `feat(node): follow the control plane, with back-off and a local cache`

### Task 3: The gateway follows the control plane

**Files:**
- Modify:
  - `internal/app/app.go`, `internal/app/app_test.go`
  - `internal/config/config.go`, `internal/config/config_test.go` (B36)
  - `internal/keystore/keystore.go`, `internal/keystore/keystore_test.go`
  - `cmd/gateway/main.go`, `cmd/gateway/main_test.go`
  - `deploy/compose/gateway.yaml` (`api_keys_file: keys.yaml`)

**Interfaces:**
- Consumes: `node.AddFlags`, `node.New`, `Start`, `Run`, `node.Snapshot`.
- Produces:
  ```go
  package keystore
  // FromHashes builds a store from key identities and their hashes, with Load's checks. An empty list is valid.
  func FromHashes(keys map[string]Key) (*Store, error) // hash -> key

  package app
  // NewWith is New for a config that is already loaded. keys may be nil.
  func NewWith(cfg *config.Config, keys *keystore.Store, d Deps) (*App, error)
  // Apply is Reload for a config that is already loaded: all or nothing.
  func (a *App) Apply(cfg *config.Config, keys *keystore.Store) (restartRequired []string, err error)
  ```

- [ ] **Step 1: Write the failing tests:**
  - `TestFromHashes`: an empty list works (B34); a bad id, tenant or hash and a repeated id are errors that don't contain the hash.
  - `TestLoadRelativeKeysFile`: `keys.yaml` resolves to the config file's directory; an absolute path stays as it is.
  - `TestApply`: a new limit and new keys take effect. A config that can't be built keeps the old handler. `listen` keeps its running value and is returned (B31). Buckets survive. Each call counts in `iv_config_reloads_total`.
  - `TestRunFollowsControlPlane`, against a fake control plane (`httptest`):
    - The gateway starts from the snapshot, with a key that exists only there.
    - A second snapshot without that key makes it 401.
    - With the server closed, requests still work. A restarted process with the same `-state-dir` serves too.
  - `TestRunWaitsForConfig`: with no snapshot and no cache, no port opens, and SIGTERM ends the process within 2s without an error.
  - `TestRunModes`: `-config` with `-control-url` is an error; so is a missing `IV_NODE_KEY`.
- [ ] **Step 2:** Run `go test ./internal/... ./cmd/gateway/`. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - `Reload` becomes "load the files, then `Apply`". `Load` in `keystore` uses `FromHashes` after its own check for an empty file.
  - `run` takes an options struct instead of `cfgPath`. In control mode, `Start` comes before the Valkey client, because `valkey_addr` is in the snapshot; `Run` starts once the listeners do.
  - `try` builds the config, the key store and a throwaway handler, so a snapshot that `gateway.New` refuses falls back to the cache.
  - In control mode SIGHUP logs one line (B35).
- [ ] **Step 4:** Run `go test ./...`, the Linux `-race` run for `./cmd/gateway/ ./internal/app/`, and `golangci-lint run`. Expected: PASS and 0 issues.
- [ ] **Step 5:** Ask, then commit: `feat(gateway): take config and API keys from the control plane`

### Task 4: `ratelimitd` follows the control plane

**Files:**
- Modify: `internal/rls/holder.go`, `internal/rls/holder_test.go`, `cmd/ratelimitd/main.go`, `cmd/ratelimitd/main_test.go`

**Interfaces:**
- Consumes: `node.AddFlags`, `node.New`, `Start`, `Run`.
- Produces:
  ```go
  package rls
  // NewHolderWith is NewHolder for a config that is already loaded.
  func NewHolderWith(c *Config, m *obs.Metrics, log *slog.Logger) *Holder
  func (h *Holder) Apply(c *Config) (restartRequired []string)
  ```

- [ ] **Step 1: Write the failing tests:**
  - `TestHolderApply`: new limits take effect; `grpc_listen`, `metrics_listen`, `valkey_addr` and `store_timeout` keep their running values and are returned.
  - `TestRunFollowsControlPlane`: starts from a fake control plane, applies a lower limit, keeps answering when it closes, and restarts from the cache.
  - `TestRunModes`, as in Task 3.
- [ ] **Step 2:** Run `go test ./internal/rls/ ./cmd/ratelimitd/`. Expected: FAIL.
- [ ] **Step 3: Implement** as in Task 3. `Reload` becomes "load the file, then `Apply`".
- [ ] **Step 4:** Run `go test ./...`, the Linux `-race` run for both packages, and `golangci-lint run`. Expected: PASS and 0 issues.
- [ ] **Step 5:** Ask, then commit: `feat(ratelimitd): take config from the control plane`

### Task 5: Compose, e2e and docs

**Files:**
- Create:
  - `deploy/compose/docker-compose.control.yml`
  - `test/e2e/nodes_test.go` (build tag `e2econtrol`)
- Modify:
  - `Dockerfile`, `deploy/compose/admin-keys.dev.yaml`, `deploy/compose/.env.example`
  - `docs/07-api.md`, `docs/02-architecture.md`, `docs/05-pipelines.md`, `docs/06-security-compliance.md`, `docs/README.md`
  - `README.md`, `CLAUDE.md`

- [ ] **Step 1: Write the failing e2e tests.** They need the override stack, so they have their own build tag and don't disturb `-tags=e2e`.
  - `TestGatewayFollowsControlPlane`: upload and activate a config with a new route, and get 200 from it within 5s. Create an API key and use it within 5s. Revoke it and get 401 within 5s. Then activate the version that was active before.
  - `TestEnvoyFollowsControlPlane`: activate a `ratelimitd` config with a limit of 2 per minute for a random descriptor value. The third request through Envoy gets 429. Then roll back.
  - `TestFleetView`: both nodes are listed with `version` equal to `active_version`, no error, and `last_seen` within 60s.
- [ ] **Step 2: Compose and image.**
  - **`docker-compose.control.yml`** overrides `gateway` and `ratelimitd`: `-control-url http://ivcontrol:8090 -control-allow-plaintext -state-dir /var/lib/infinity-void`, a named volume each, a fixed `-node-name`, and `IV_NODE_KEY` with a dev-only default. The base stack keeps running from files.
  - **`Dockerfile`:** `/var/lib/infinity-void`, owned by `nonroot`, so a new volume is writable.
  - **`admin-keys.dev.yaml`:** a public DEV-ONLY key with the role `node`, made with the dev pepper.
- [ ] **Step 3: Run it.** Start the override stack, upload and activate `gateway.yaml` and `ratelimitd.yaml` unchanged, and run `go test -tags=e2econtrol ./test/e2e/`. Expected: PASS. Go back to the base stack and run `go test -tags=e2e ./test/e2e/`. Expected: PASS.
- [ ] **Step 4: Verify by hand on the override stack:**
  - `stop ivcontrol`: the gateway and Envoy still serve. Restart the gateway: it serves within 10s and logs that it uses the cache.
  - `start ivcontrol`: the nodes reconnect within 30s, and a config activated then arrives.
  - `stop postgres` and start it again: the same, without a restart of `ivcontrol`.
  - `docker logs` of every service contains no node key and no key hash.
- [ ] **Step 5: Docs.**
  - `docs/07-api.md`: both endpoints, the `node` role and the node settings. Remove "Gateways and `ratelimitd` don't read from it yet".
  - README: running nodes from the control plane, step by step, including your own node key.
  - docs 05: the two metrics and the alert. docs 06: the node key in the secrets inventory. docs 02: the diagram and what happens in an outage.
  - CLAUDE.md: Phase 4b status, `internal/node`, the override stack and the `e2econtrol` tag.
- [ ] **Step 6:** Ask, then commit: `feat: run nodes from the control plane in Compose, e2e tests, docs`

---

## Deferred, not in this plan

- Helm, published images and secret managers: 4c.
- Different configs for groups of nodes, and gradual rollouts (A11).
- Sending only what changed. Every change resends the whole snapshot, about 1 MB at 10,000 keys.
- Changing `IV_NODE_KEY` without a restart. Two node keys can be active at once, so nodes can be restarted one by one.
- A `/readyz` for nodes: 4c, together with the Kubernetes probes.
