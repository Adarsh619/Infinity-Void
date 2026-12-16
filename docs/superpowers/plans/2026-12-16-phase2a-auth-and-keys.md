# Phase 2a: API-key auth and hashed key dimensions. Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Also load `andrej-karpathy-skills:karpathy-guidelines`. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Only known, non-revoked API keys get through `api_key` and `tenant` routes, a local per-IP limit runs before auth, and no raw key or client IP reaches the limiter stores.

**Architecture:**
- **New package `keyhash`:** HMAC-SHA-256 with a pepper from the environment. It is used for the key-file lookups and for every bucket key.
- **New package `keystore`:** loads a YAML file of hashed keys.
- **Changed packages:** `config` gains `api_keys_file`, `preauth` and two new key kinds. `gateway.New` gains an `Options` argument carrying the hasher, the key store and the pre-auth limiter.
- **New CLI `cmd/ivkey`:** mints keys.

**Tech Stack:** Go 1.27 (toolchain go1.27.5), stdlib `crypto/hmac`, `crypto/sha256`, `crypto/rand`, `go.yaml.in/yaml/v3`; existing `limiter`, `local`, `valkey`, `headers` packages.

**Spec:** [`docs/superpowers/specs/2026-12-16-phase2-design.md`](../specs/2026-12-16-phase2-design.md) (2a section), plus [`docs/02-architecture.md`](../../02-architecture.md) §3 and [`docs/06-security-compliance.md`](../../06-security-compliance.md).

## Global Constraints

- The pepper comes only from env `IV_KEY_PEPPER`. It must be at least 32 bytes. It is never logged and never written to a file.
- Hashes are written as **64 lowercase hex chars**: `hex(HMAC-SHA-256(pepper, input))`.
- Key `id` and `tenant` match `^[A-Za-z0-9_-]{1,64}$`.
- The API-key header is `X-API-Key`. A value may be at most 256 bytes, and exactly one value is allowed.
- New error bodies follow the existing `{"error":"<code>"}` shape:
  - `missing_api_key`: 401
  - `invalid_api_key`: 401
  - `multiple_api_keys`: 400
  - `api_key_too_long`: 400
  - `rate_limited`: 429 (unchanged)
- Identity headers sent to the upstream: `X-IV-Key-Id` and `X-IV-Tenant`. Any client-sent header with the `X-IV-` prefix is removed before proxying, on every route.
- Bucket keys passed to `Limiter.Allow`:
  - `ip` → `hasher.Sum(clientIP)`
  - `header:<Name>` → `hasher.Sum(value)`
  - `api_key` → key id
  - `tenant` → tenant
  - pre-auth → `hasher.Sum(clientIP)` under the policy name from config
- Branch per task, commit with `-s` and the `Co-Authored-By` trailer. **Never push or merge without the owner's approval.**

## Review Focus

1. **Spoofed identity:** a client sends `X-IV-Tenant: acme` on an `ip` route. The upstream must not see it. Tested in Task 4 (`TestClientIdentityHeadersStripped`).
2. **Present but empty `X-API-Key:` header:** must get 401 `missing_api_key`, not a bucket keyed `""`. Tested in Task 4 (`TestAPIKeyEmptyHeader`).
3. **Pre-auth on unmatched paths:** key-guessing against unknown paths must still count against the pre-auth limit, so pre-auth runs before route matching. Tested in Task 4 (`TestPreauthCountsUnmatchedPaths`).
4. **Revoked key:** gets 401 `invalid_api_key`, never 429 and never proxied. Tested in Task 4 (`TestAPIKeyRevoked`).
5. **Key file with uppercase hex, or a hash 63 chars long:** rejected at load, so a mistyped hash can't silently lock a partner out. Tested in Task 2 (`TestLoadRejects`).

---

### Task 1: `keyhash`: peppered HMAC

**Files:**
- Create: `internal/keyhash/keyhash.go`
- Test: `internal/keyhash/keyhash_test.go`

**Interfaces:**
- Produces:
  ```go
  type Hasher struct{ /* pepper */ }
  func New(pepper []byte) (*Hasher, error)   // error if len(pepper) < 32
  func (h *Hasher) Sum(s string) string      // 64 lowercase hex chars
  func FromEnv() (*Hasher, error)            // reads IV_KEY_PEPPER; error names the variable, never its value
  ```

- [ ] **Step 1: Write failing tests**, with `pepper := []byte("0123456789abcdef0123456789abcdef")`:
  - `TestSumVector`: `Sum("hello") == "db68b47b63c2397eac785025b1c9c2103ae06c28998234a783b3eb6453d1ad70"` and `Sum("203.0.113.9") == "70cd7caa827b19fb5fb0037e889bcbcc23e6e3cdcc10d403e4f53563aed6ad12"` (computed with Python `hmac`).
  - `TestPepperMatters`: the same input under another 32-byte pepper gives a different sum.
  - `TestShortPepper`: `New(make([]byte, 31))` returns an error.
  - `TestFromEnv`: use `t.Setenv("IV_KEY_PEPPER", "")` and expect an error whose text contains `IV_KEY_PEPPER`. Then set a 32-byte value and expect a non-nil hasher.
- [ ] **Step 2:** Run `go test ./internal/keyhash/`. Expected: FAIL (`undefined: New`).
- [ ] **Step 3: Implement** with `crypto/hmac` + `sha256` + `encoding/hex`. `New` copies the pepper slice.
- [ ] **Step 4:** Run `go test -cover ./internal/keyhash/`. Expected: PASS, 100%.
- [ ] **Step 5:** Commit: `feat(keyhash): peppered HMAC-SHA-256 for keys and bucket names`

### Task 2: `keystore` and the `ivkey` CLI

**Files:**
- Create: `internal/keystore/keystore.go`, `cmd/ivkey/main.go`
- Test: `internal/keystore/keystore_test.go`, `cmd/ivkey/main_test.go`

**Interfaces:**
- Consumes: `keyhash.Hasher`
- Produces:
  ```go
  type Key struct{ ID, Tenant string; Revoked bool }
  type Store struct{ /* map[hash]Key */ }
  func Load(path string) (*Store, error)
  func (s *Store) Lookup(hash string) (Key, bool) // false for unknown AND revoked keys
  // cmd/ivkey
  func newEntry(h *keyhash.Hasher, id, tenant string) (key, yamlEntry string, err error)
  ```
  The YAML shape is in the spec's "Key file" block. Decode strictly with `KnownFields(true)`.

- [ ] **Step 1: Write failing tests:**
  - `TestLoadAndLookup`: a temp file with 2 keys (one `revoked: true`). Lookup of the active hash returns `Key{ID:"a", Tenant:"t"}, true`. Lookup of the revoked hash returns `false`. Lookup of `strings.Repeat("0",64)` returns `false`.
  - `TestLoadRejects`, each case must return an error:
    - empty `keys: []`;
    - duplicate id;
    - duplicate hash;
    - uppercase hex;
    - a 63-char hash;
    - id `"a b"`;
    - tenant longer than 64 chars;
    - an unknown field `owner:`;
    - a missing file.
  - `TestNewEntry`: with the Task 1 pepper, `newEntry(h,"partner-1","acme")` returns a key of at least 26 chars, and the YAML entry contains `id: partner-1`, `tenant: acme` and `hash: ` + `h.Sum(key)`. Two calls give different keys. An id `"bad id"` returns an error.
- [ ] **Step 2:** Run. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - `Load` validates with the Global Constraints regexes.
  - The `ivkey` key comes from `crypto/rand.Text()` (base32, 128 bits).
  - `ivkey new -id X -tenant Y` prints, in order:
    1. `API key (shown once): <key>`
    2. a blank line
    3. `Add to keys.yaml:`
    4. the YAML entry
  - It reads the pepper via `keyhash.FromEnv` and exits 1 with the error if the pepper is missing.
- [ ] **Step 4:** Run `go test -cover ./internal/keystore/ ./cmd/ivkey/`. Expected: PASS.
- [ ] **Step 5:** Commit: `feat(keystore): hashed API-key file and ivkey generator`

### Task 3: Config: key kinds, key file, pre-auth policy

**Files:**
- Modify: `internal/config/config.go`, `internal/config/config_test.go`, `deploy/compose/gateway.yaml`

**Interfaces:**
- Produces (added to `Config`): `APIKeysFile string` (yaml `api_keys_file`) and `Preauth *limiter.Policy` (yaml `preauth`, same `filePolicy` shape; `fail_open` is ignored because it is local only). `Route.Key` now allows `ip | api_key | tenant | header:<Name>`.

- [ ] **Step 1: Write failing tests** (extend the existing file):
  - `TestLoadSample`:
    - `/api/partner` has `Key == "api_key"`;
    - `APIKeysFile == "/etc/infinity-void/keys.yaml"`;
    - `Preauth.Name == "preauth-ip"`, `Rate 50`, `Period 1s`, `Burst 100`.
  - `TestLoadRejects` gains three cases:
    - `api_key` route without `api_keys_file`;
    - `preauth` with `rate: 0`;
    - a `preauth` name equal to a route policy name.
  - `TestLoadTenantKey`: a `key: tenant` route plus `api_keys_file` loads.
- [ ] **Step 2:** Run. Expected: FAIL.
- [ ] **Step 3: Implement.**
  - Config does **not** open the key file; `main` does (Task 5).
  - Update the sample: `/api/partner` becomes `key: api_key`, plus `api_keys_file: /etc/infinity-void/keys.yaml` and `preauth: {name: preauth-ip, rate: 50, period: 1s, burst: 100}`.
- [ ] **Step 4:** Run `go test -cover ./internal/config/`. Expected: PASS, 100%.
- [ ] **Step 5:** Commit: `feat(config): api_key/tenant keys, api_keys_file and preauth policy`

### Task 4: Gateway: pre-auth, authentication, hashed buckets, identity headers

**Files:**
- Modify: `internal/gateway/gateway.go`, `internal/gateway/gateway_test.go`

**Interfaces:**
- Consumes: `keyhash.Hasher`, `keystore.Store`, `config.Config` (Task 3), `limiter.Limiter`
- Produces (a breaking change to `New`; update the test helper `gateway()`):
  ```go
  type Options struct {
      Hasher  *keyhash.Hasher  // required
      Keys    *keystore.Store  // required if any route keys on api_key or tenant
      Preauth limiter.Limiter  // required if cfg.Preauth != nil; main passes a local.Local
  }
  func New(cfg *config.Config, l limiter.Limiter, o Options) (http.Handler, error)
  ```

- [ ] **Step 1: Write failing tests.** Use the Task 1 pepper and a key store from a temp file with keys `k-a` (tenant `acme`), `k-b` (tenant `acme`) and `k-r` (revoked). Add a spy limiter that records the `key` argument:
  - `TestAPIKeyValid`: a valid key returns 200.
  - `TestAPIKeyUnknown`: returns 401 `invalid_api_key`.
  - `TestAPIKeyRevoked`: returns 401 `invalid_api_key`, and the upstream gets 0 hits.
  - `TestAPIKeyEmptyHeader`: the header is present with an empty value, and the response is 401 `missing_api_key`.
  - `TestAPIKeyMultiple`: two `X-API-Key` values return 400 `multiple_api_keys`.
  - `TestAPIKeyTooLong`: replaces the Phase 1 `TestHeaderKeyTooLong`.
  - `TestTenantSharesBucket`: a `tenant` route with burst 1. Key A gets 200, then key B (same tenant) gets 429.
  - `TestBucketKeysHashed`: through the spy limiter:
    - an `ip` route records `hasher.Sum("203.0.113.9")`;
    - a `header:X-Client` route records `hasher.Sum("c1")`;
    - an `api_key` route records `"k-a"`.
  - `TestIdentityHeadersToUpstream`: the upstream sees `X-IV-Key-Id: k-a` and `X-IV-Tenant: acme`.
  - `TestClientIdentityHeadersStripped`: an `ip` route with `X-IV-Tenant: evil` sent by the client. The upstream sees no `X-IV-Tenant`.
  - `TestPreauthLimitsBeforeAuth`: pre-auth burst 2. Three requests with unknown keys return 401, 401, then **429**.
  - `TestPreauthCountsUnmatchedPaths`: pre-auth burst 1. `/nope` returns 404, then `/api` returns 429.
  - `TestNewRequiresKeys`: an `api_key` route with `Options.Keys == nil` makes `New` return an error. A nil `Hasher` is also an error.
- [ ] **Step 2:** Run. Expected: FAIL.
- [ ] **Step 3: Implement.** Steps in order inside `ServeHTTP`:
  1. canonical path;
  2. body cap;
  3. pre-auth (`Preauth.Allow(ctx, Sum(ip), *cfg.Preauth, 1)`; deny → `WriteTooMany`);
  4. match;
  5. key resolution;
  6. route limit;
  7. strip `X-IV-*`, set identity headers, proxy.

  Strip and set the identity headers inside `Rewrite` on `pr.Out.Header`. Pass the identity through the request context, under an unexported context key.
- [ ] **Step 4:** Run `go test -cover ./internal/gateway/`. Expected: PASS, ≥ 94% coverage.
- [ ] **Step 5:** Commit: `feat(gateway): API-key auth, preauth limit, hashed bucket keys, identity headers`

### Task 5: Wire it up: main, Compose, e2e, docs

**Files:**
- Modify: `cmd/gateway/main.go`, `deploy/compose/docker-compose.yml`, `test/e2e/smoke_test.go`, `README.md`, `docs/06-security-compliance.md` (key inventory: `IV_KEY_PEPPER`)
- Create: `deploy/compose/.env.example`, `deploy/compose/keys.yaml` (one dev key, minted with `ivkey` under the dev pepper)

**Interfaces:** Consumes everything above. `main` calls `keyhash.FromEnv()`, loads `keystore.Load(cfg.APIKeysFile)` when it is set, builds `Preauth: local.New(nil)` when `cfg.Preauth != nil`, and passes `gateway.Options`.

- [ ] **Step 1: Write the failing e2e tests:**
  - `TestPartnerValidKey`: `X-API-Key: <dev key from keys.yaml comment>` returns 200.
  - `TestPartnerUnknownKey`: returns 401 `invalid_api_key`.
  - Keep `TestSmoke` and `TestPartnerNeedsKey`.
- [ ] **Step 2: Compose.**
  - The `gateway` service gets `environment: IV_KEY_PEPPER: ${IV_KEY_PEPPER:-dev-only-pepper-change-me-0123456789}`. The default is dev only, with a comment saying so.
  - Mount `./keys.yaml` at `/etc/infinity-void/keys.yaml:ro`.
  - `.env.example` documents the variable.
  - The dev key in `keys.yaml` is minted with `ivkey new` under the dev pepper. The plaintext key appears only as a `# dev key: ...` comment in that file, for the e2e test.
- [ ] **Step 3:** Run `docker compose -f deploy/compose/docker-compose.yml up -d --build`, then `go test -tags=e2e ./test/e2e/ -v`. Expected: all 4 PASS.
- [ ] **Step 4: Check startup errors by hand.**
  - Run `docker compose run --rm -e IV_KEY_PEPPER= gateway`. Expected: exit 1, and the log names `IV_KEY_PEPPER` without printing any value.
  - Then run `docker compose down`.
- [ ] **Step 5: Docs.**
  - README quick start: how to mint a key (`go run ./cmd/ivkey new -id me -tenant me`) and call `/api/partner`.
  - Add `IV_KEY_PEPPER` to docs/06 as a secret (name and location only).
- [ ] **Step 6:** Commit: `feat: wire API-key auth into the gateway binary and compose stack`
