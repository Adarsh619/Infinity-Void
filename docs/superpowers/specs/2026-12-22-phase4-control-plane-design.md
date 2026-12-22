# Phase 4 design: control plane

> Status: **Draft for review** (22 Dec 2026). It extends [02 · Architecture](../../02-architecture.md) §2, §5 and §8.
> Roadmap row: "Control plane: Postgres, admin API, policy versions, push to gateways, Helm chart".

## Why

Today every gateway reads its own YAML files. With three gateways, changing one limit or revoking one API key means editing three machines and sending three SIGHUPs. Nothing records who changed what, and undoing a bad change means finding the old file. Phase 4 puts config and keys in one place with history, and keeps the gateways running when that place is down.

## Split

Phase 4 is too large for one plan. Each part produces working, mergeable software.

| Plan | Scope | Usable result |
|---|---|---|
| **4a** ([plan](../plans/2026-12-22-phase4a-control-plane-store-and-api.md)) | Postgres store, admin API, config versions, API keys, audit log, `ivcontrol` binary | Manage and audit config and keys with `curl`; gateways still read files |
| **4b** | Gateways and `ratelimitd` fetch the active config and keys from `ivcontrol`, and report what they run | One change reaches every node within seconds |
| **4c** | Helm chart, published images, readiness, network policy, secrets from a secret manager | The whole system runs on Kubernetes |

This document specifies 4a in full. For 4b and 4c it fixes the decisions that 4a depends on. Each gets its own detailed section before its plan is written, as in Phase 2.

## Out of scope (Phase 4)

- A web UI, tenant self-service, billing and plans.
- OIDC or SSO login for administrators. Admin keys come first; the auth check is one function that OIDC can replace later.
- Editing single routes or policies through the API. A change is a new version of the whole config document (assumption 1).
- Multi-region Postgres. High availability of Postgres is the operator's choice of database service.
- Per-tenant limits stored in the database. They belong with Phase 5's budgets.

## Assumptions (rule on these at review)

1. **Config is stored as whole YAML documents, not as `routes` and `policies` tables.** This changes [02 §5](../../02-architecture.md).
   - The control plane validates a document with the same code the gateway loads it with, so the two can't disagree.
   - Rollback is "activate version 6", and a document can still be kept in Git and applied from CI.
   - The cost: no `PATCH /routes/x`. Two people editing at once are caught by a version check, not merged.
2. **API keys are rows**, because they change one at a time and far more often than config.
3. **Nodes fetch changes by HTTP long polling, not a gRPC stream (4b).** This changes [04 · Tech stack](../../04-tech-stack.md).
   - It needs no protobuf files or code generation, passes through ordinary proxies, and can be tried with `curl`.
   - A change still arrives within about 2 seconds.
4. **The control plane holds the same `IV_KEY_PEPPER` as the gateways**, because it creates API keys and must hash them the same way.
5. **Administrators use admin keys** from a separate key file in the existing `keys.yaml` format, where `tenant` is the role: `admin` or `viewer` (and `node` in 4b). It reuses `keystore`, `keyhash` and `ivkey` unchanged.
6. **Postgres 18**, not 17 as doc 04 says and not 19, whose first release was in November 2026.
7. **The project stays non-commercial.** If you decide to sell it, tell me before 4c: published images and release processes are where the EU Cyber Resilience Act matters first.
8. **GCRA stays the default algorithm.** Nothing in Phase 4 depends on this.

## 4a behaviour

### Store

1. **Tables** (all in one schema):

   | Table | Columns |
   |---|---|
   | `state` | one row: `seq` |
   | `configs` | `kind`, `version`, `body`, `sha256`, `comment`, `created_by`, `created_at`; key `(kind, version)`, unique `(kind, sha256)` |
   | `active` | `kind`, `version` (must exist in `configs`) |
   | `api_keys` | `id`, `tenant`, `hash` (unique), `created_by`, `created_at`, `revoked_at` |
   | `audit_log` | `id`, `at`, `actor`, `action`, `target` |

   `kind` is `gateway` or `ratelimitd`.
2. **Every write is one transaction** that first increments `state.seq`, then makes the change and adds one `audit_log` row. The increment locks the row, so writes happen one at a time. A failed write leaves no trace. In 4b, nodes watch `seq` for changes.
3. **`audit_log` is append-only.** A trigger rejects `UPDATE`, `DELETE` and `TRUNCATE`. Config versions are never changed or deleted either.
4. **Migrations** are numbered SQL files built into the binary. They run at startup under a Postgres advisory lock, so several copies can start together. A database newer than the binary is a startup error.
   - Connect to Postgres directly: PgBouncer refuses the timeout settings `ivcontrol` sends unless it is told to ignore them.
5. **Nothing secret is stored:** key hashes only, never a key or the pepper. `audit_log.target` holds ids and version numbers, never document contents.

### Admin API

6. **Listener:** `127.0.0.1:8090` by default. On any other address `ivcontrol` refuses to start without a TLS certificate, unless `-allow-plaintext` is set for use behind a TLS-terminating proxy.
7. **Authentication:** `Authorization: Bearer <admin key>`.
   - A missing, unknown or revoked key gets 401. An `admin` can do everything a `viewer` can. A `viewer` calling a write endpoint, or a key with any other role, gets 403.
   - The key's id is the actor in the audit log.
   - `/healthz` and `/readyz` need no key. `/readyz` checks that Postgres answers; `/healthz` is liveness only.
8. **Endpoints.** Lists are newest first, except `/v1/keys`, which is by id. They take `limit` (1–200, default 50).

   | Method and path | Role | Result |
   |---|---|---|
   | `POST /v1/configs/{kind}/versions?comment=` | admin | Body is the YAML document. 201 with the new version, or 200 with the existing one if an identical document is already stored |
   | `GET /v1/configs/{kind}/versions?before=&limit=` | viewer | Versions without bodies; the active one is marked |
   | `GET /v1/configs/{kind}/versions/{version}` | viewer | The YAML document |
   | `POST /v1/configs/{kind}/activate` | admin | Body `{"version":7,"expected":6}`. 200, or 409 with the current version if `expected` isn't active |
   | `POST /v1/keys` | admin | Body `{"id":"app","tenant":"acme"}`. 201 with the key, shown once. With `"hash"`, imports an existing key instead and returns no key |
   | `GET /v1/keys?after=&limit=` | viewer | Ids, tenants and dates; never hashes |
   | `POST /v1/keys/{id}/revoke` | admin | 200, also when it is already revoked |
   | `GET /v1/audit?before=&limit=` | viewer | Audit entries |

   - **An imported hash** must not belong to an active admin key: it would open the gateways too.
   - **If the answer to `POST /v1/keys` is lost,** the key may exist without anyone holding it. Revoke that id and create the key under a new one.
9. **Creating a version doesn't use it.** Upload, review, then activate. Rolling back is activating an older version. `expected` is `0` when nothing is active yet.
10. **Documents are validated on upload** with `config.Parse` or `rls.Parse`, the gateway's own loaders. An invalid one gets 400 with the loader's message, cut to 1,000 bytes. As in the gateway's log, it never repeats `upstream` or `valkey_addr`, the two fields where a password could plausibly stand; other values are quoted to help find the mistake. In a `gateway` document, `api_keys_file` must be `keys.yaml` if it is set, because 4b delivers that file.
11. **Limits:** config documents up to 128 KiB (hundreds of routes; the YAML library's duplicate check takes about 1 second at that size and minutes at 1 MiB), JSON bodies up to 4 KiB with unknown fields rejected, and comments up to 200 characters.
12. **Errors** are JSON: `{"error":"<code>","detail":"<text>"}`. A database error is logged and returned as 503 `store_unavailable`, without its cause.
13. **Request log:** one JSON line per request with method, path, status, duration and actor, except for health checks that succeed. Never the `Authorization` header, a body or a query string, and for `/v1/keys/{id}/revoke` the pattern instead of the path, in case someone pastes a key there.

### Process

14. **`ivcontrol`** is a third binary in the same image. Settings are flags; secrets are environment variables:

    | Setting | Default |
    |---|---|
    | `-listen` | `127.0.0.1:8090` |
    | `-metrics-listen` | empty (off) |
    | `-admin-keys-file` | `/etc/infinity-void/admin-keys.yaml` |
    | `-tls-cert`, `-tls-key` | empty |
    | `-allow-plaintext` | false |
    | `IV_DATABASE_URL` | required; never logged, not even inside an error |
    | `IV_KEY_PEPPER` | required; the dev-pepper WARN applies |

15. **SIGHUP** reloads the admin key file, all or nothing. SIGTERM drains for up to 10 seconds, as in the gateway.
16. **Metrics:** `iv_control_requests_total{route, code}`, where `route` is the endpoint's pattern, never the path.
17. **Postgres being down** makes the API return 503 and `/readyz` fail. Gateways are unaffected: in 4a they don't use it, and in 4b they keep their last config.

### Valkey errors in the log

18. **Both data-plane binaries log why Valkey can't be reached.** Today only `iv_store_errors_total` shows it, so a wrong `valkey_addr` with fail-open silently removes every limit.
    - The first error is logged at once as a WARN with its cause.
    - Further errors are counted and logged at most once every 30 seconds, with the number since the last line.
    - Failed connections get their own line, throttled the same way, with the real reason (such as `connection refused`). The limiter's own error can't show it: the 5 ms store timeout ends before the connection attempt does.

## 4b decisions (detailed section to follow)

- **Endpoint:** `GET /v1/nodes/snapshot?kind=`, role `node`. It returns the active document, plus `keys.yaml` for gateways, with an `ETag` over both. With `If-None-Match` it holds the request for up to 30 seconds until something changes.
- **Files, not a new config path:** the node writes each snapshot to its own directory and loads it with the existing loaders. A snapshot that fails to load is reported and the previous one keeps running.
- **Control plane down:** nodes keep running, and restart from the last snapshot on disk. A key revoked during an outage keeps working until the node reconnects.
- **Pepper check:** the snapshot carries `HMAC(pepper, "iv-pepper-check")`. A node with a different pepper refuses the snapshot with a clear error, instead of rejecting every API key.
- **Fleet view:** `GET /v1/nodes` shows each node's version, last contact and last error.

## 4c decisions (detailed section to follow)

- One Helm chart with `gateway`, `ratelimitd` (optional) and `ivcontrol`. Valkey and Postgres are external by default, with small in-cluster ones for trying it out.
- Secrets come only from existing Kubernetes Secrets. The docs show filling them from a secret manager with the External Secrets Operator.
- Readiness probes, a PodDisruptionBudget, autoscaling for the gateway, and a NetworkPolicy so that only our pods reach Valkey, Postgres and the `ratelimitd` gRPC port.
- Images are published to GHCR, signed and with an SBOM, as [05 · Pipelines](../../05-pipelines.md) describes. CI installs the chart on `kind`.

## Threats added by the control plane

| Threat | Control |
|---|---|
| Someone reaches the admin API from the network | Loopback by default; TLS required elsewhere (B6); admin keys (B7) |
| A stolen admin key changes limits | The audit log names the key; revoke it and reload (B15); roll back the config (B9) |
| An administrator hides a change | `audit_log` rejects edits (B3), and the API has no way around it. The role that owns the tables, which is `ivcontrol`'s own, and superusers can still drop the trigger, so guard `IV_DATABASE_URL` |
| A leaked database backup exposes API keys | Hashes only; the pepper is not in the database (B5) |
| A config points a route at an internal address | Admins are trusted to set upstreams; every version records who created it |
| A bad config breaks every gateway at once | Validated before it is stored (B10); nodes keep the old config if it fails to load (4b) |
