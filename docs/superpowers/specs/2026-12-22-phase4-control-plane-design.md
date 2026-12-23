# Phase 4 design: control plane

> Status: **done**, released as `v0.1.0` (24 Dec 2026). It extends [02 · Architecture](../../02-architecture.md) §2, §5 and §8.
> Roadmap row: "Control plane: Postgres, admin API, policy versions, push to gateways, Helm chart".

## Why

Today every gateway reads its own YAML files. With three gateways, changing one limit or revoking one API key means editing three machines and sending three SIGHUPs. Nothing records who changed what, and undoing a bad change means finding the old file. Phase 4 puts config and keys in one place with history, and keeps the gateways running when that place is down.

## Split

Phase 4 is too large for one plan. Each part produces working, mergeable software.

| Plan | Scope | Usable result |
|---|---|---|
| **4a** ([plan](../plans/2026-12-22-phase4a-control-plane-store-and-api.md)) | Postgres store, admin API, config versions, API keys, audit log, `ivcontrol` binary | Manage and audit config and keys with `curl`; gateways still read files |
| **4b** ([plan](../plans/2026-12-22-phase4b-nodes-follow-control-plane.md)) | Gateways and `ratelimitd` fetch the active config and keys from `ivcontrol`, and report what they run | One change reaches every node within seconds |
| **4c** ([plan](../plans/2026-12-23-phase4c-kubernetes.md)) | Helm chart, published images, readiness, network policy, secrets from a secret manager | The whole system runs on Kubernetes |

This document specifies all three parts in full.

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

## 4b: nodes follow the control plane

A **node** is one running `gateway` or `ratelimitd`. In 4b a node can take its config, and a gateway its API keys, from `ivcontrol` instead of local files. Running from files stays the default and works as before.

### Assumptions (rule on these at review)

9. **One endpoint, `POST /v1/nodes/poll`, both fetches and reports.** This replaces the earlier idea of `GET /v1/nodes/snapshot` with an `ETag`. A node says what it runs in the same call that asks for news, so the fleet view needs no second endpoint.
10. **A snapshot is one JSON document, cached in one file.** This replaces the earlier idea of a directory of YAML files per snapshot. One file can be replaced atomically, so config and keys can't get mixed up. The node still checks the config with `config.Parse` or `rls.Parse`, the same code that reads local files.
11. **Every gateway gets the same config and all active key hashes.** Different configs for different groups of gateways, and gradual rollouts, are out of scope. Run a second `ivcontrol` for a separate group.
12. **A node without the control plane keeps working, and so do keys revoked in the meantime.** The alternative, refusing traffic, would make the control plane a single point of failure.

### Snapshot and polling

19. **The snapshot** holds `etag`, `kind`, `version`, `config` (the active YAML document), `pepper_check` and, for gateways, `keys`: `id`, `tenant` and `hash` of every key that isn't revoked, ordered by id.
    - It is read in one database transaction, so the parts belong together.
    - `etag` is the SHA-256 of all other fields. The same content always has the same `etag`, on every copy of `ivcontrol`.
20. **`POST /v1/nodes/poll`**, role `node`. The body is JSON of at most 16 KiB, because escaping can make a 1,000-byte error several times longer:

    | Field | Meaning |
    |---|---|
    | `kind` | `gateway` or `ratelimitd` |
    | `node` | The node's name, 1 to 253 of `[A-Za-z0-9._-]` |
    | `etag` | The last snapshot the node received, whether or not it could use it; empty at first |
    | `version` | The config version it is running; 0 if none |
    | `error` | Why it couldn't use the snapshot in `etag`; empty if it could. Cut to 1,000 bytes |
    | `restart_required` | Settings that changed but need a restart, at most 20 names of 64 bytes |

    - **200** with the snapshot, at once, if its `etag` differs from the node's.
    - **204** if nothing changed for 25 seconds.
    - **404 `no_active_config`** if no version of that kind was active for 25 seconds.
    - **503** if Postgres doesn't answer.
21. **A change reaches a waiting node within about 2 seconds.** While a poll waits, `ivcontrol` reads `state.seq` once a second for each. It builds a new snapshot only when `seq` has moved, and once for all nodes of that kind. This works with several copies of `ivcontrol`, and a waiting poll holds no database connection.
22. **When `ivcontrol` shuts down,** waiting polls get 204 at once, so they don't use up the 10-second drain.

### Roles

23. **`node`** is a third role in the admin key file. A node key may only poll. A `viewer` may not poll, because a snapshot contains key hashes. An `admin` may do everything. A key removed during a wait gets 401 instead of the next snapshot.

### Fleet view

24. **Each poll updates one row** in a new table, `nodes`: `kind`, `name`, `version`, `error`, `restart_required`, `key_id` (the node key it used) and `last_seen`. The key is `(kind, name)`. This doesn't change `state.seq` and isn't audited. Rows not seen for 7 days are deleted.
25. **`GET /v1/nodes`**, role `viewer`, lists them by kind and name, each with `active_version`, so a node that lags is easy to spot. A connected node is seen at least every 30 seconds.
26. **Request log:** polls answered with 204 aren't logged. They would be two lines a minute for every node.

### The node

27. **Settings,** the same for both programs:

    | Setting | Default |
    |---|---|
    | `-control-url` | empty: run from files |
    | `-control-allow-plaintext` | false |
    | `-node-name` | the host name |
    | `-state-dir` | empty: no cache, with a WARN |
    | `IV_NODE_KEY` | required with `-control-url`; never logged |

    - `-config` and `-control-url` together are an error, so it is never unclear which one counts.
    - An `http://` URL is refused unless its host is loopback or `-control-allow-plaintext` is set. A user name, password, query or fragment in the URL is an error, and the error doesn't repeat it.
    - Redirects aren't followed, so the node key goes to the configured host only.
28. **Starting:**
    1. Ask the control plane, for up to 5 seconds.
    2. If that brings no usable snapshot, use the cached one, and log a WARN with its age.
    3. Without a usable cache, keep asking, and log why. No port is open until a config arrives.
29. **Running:** the node polls again as soon as a poll ends, but starts at most one a second. Whatever a broken control plane or proxy answers, it can't make the node spin. Polls use HTTP/1.1: Go's HTTP/2 client would keep using a connection that a firewall has silently dropped.
    - After an error it waits 1 second, doubling up to 30, with random variation. The first success resets this.
    - A poll that takes longer than 35 seconds is an error.
    - Errors are logged at most once every 30 seconds, and the recovery is logged too.
30. **Applying a snapshot** is all or nothing, like SIGHUP. If it doesn't load, the old one keeps running, and the next poll reports why. The node doesn't fetch the same broken snapshot again.
31. **Settings that need a restart** (`listen`, `valkey_addr` and the others listed in Phases 2 and 3) keep their running values. The node logs and reports them.
32. **The cache** is `snapshot-<kind>.json` in `-state-dir`, with mode 0600. It is replaced atomically, and only after the snapshot has been applied. If it can't be written, the node logs a WARN, keeps running, and tries again after later polls. Nodes must not share a `-state-dir`.
33. **`pepper_check`** is `HMAC(pepper, "iv-pepper-check")`. A node with another pepper refuses the snapshot with an error that names `IV_KEY_PEPPER`. This applies to the cache too. Without the check, every API key would get 401 for no visible reason.
34. **`api_keys_file`** in a config from the control plane only says that the gateway uses API keys; the keys come from the snapshot. No keys at all is valid: every key gets 401.
35. **SIGHUP** does nothing in this mode except log that config comes from the control plane.
36. **In file mode, a relative `api_keys_file`** is now looked up next to `gateway.yaml`, not in the working directory. The same document then works in both modes.
37. **Metrics:** `iv_control_polls_total{result}`, with `result` = `changed`, `unchanged` or `error`, and `iv_control_last_success_timestamp_seconds`, which is 0 if the control plane has never answered. Alert when that time is more than 5 minutes ago. Applying a snapshot, or refusing one while running, also counts in `iv_config_reloads_total`.

## 4c: Kubernetes

One Helm chart runs the whole system: `gateway`, `ratelimitd` (optional) and `ivcontrol`. Its image is published by a release workflow that anyone can verify.

### Assumptions (rule on these at review)

13. **In the chart, nodes always follow the control plane.** Running from files stays possible with Compose and on plain machines. A chart that supports both would double its settings and tests. The cost: Kubernetes needs a Postgres, and the first config must be uploaded once after the installation.
14. **GitHub's artifact attestations sign the image and the chart; there is no separate `cosign` step.** This changes [05 · Pipelines](../../05-pipelines.md).
    - They use the same Sigstore signing without a long-lived key, record how the image was built, and are checked with `gh attestation verify`.
    - It is one less third-party action with permission to publish. In March 2026 attackers took over the tags of `trivy-action`, a scanner that thousands of pipelines ran with such permissions.
15. **For the same reason, the image scan runs in its own job,** without secrets or write permission, from a Trivy image pinned by digest, not through `trivy-action`.
16. **New gateway pods can't start while `ivcontrol` or Postgres is down,** because a new pod has no cached config. Running pods, and containers that restart inside their pod, are unaffected. A persistent volume for every gateway pod would remove this limit, but makes autoscaling slow and fragile.
17. **The first release is `v0.1.0`.** You push the tag yourself: publishing is public and hard to undo.

### Programs

38. **`-health-listen`**, a new flag of `gateway` and `ratelimitd`, default empty (off). It opens at once, before a config arrives, and serves:
    - `/healthz`: 200 while the process runs.
    - `/readyz`: 200 while it serves traffic; 503 with a short reason while it waits for its first config or shuts down. The state of Valkey doesn't matter here: each policy's `fail_open` covers that, and taking every pod out of service at once would not help.
39. **`ivcontrol` picks up a renewed TLS certificate without a restart.** It looks at the files at most once a minute. If the new pair doesn't load, it logs an error and keeps the old one. Certificates in Kubernetes usually renew themselves every few weeks.
40. **Valkey with a password and TLS.** Managed Valkey services usually require both, and today neither is possible. Both data-plane programs read:

    | Variable | Meaning |
    |---|---|
    | `IV_VALKEY_USERNAME`, `IV_VALKEY_PASSWORD` | Sent when connecting; the password is never logged. A username without a password is an error |
    | `IV_VALKEY_TLS` | `true` = TLS 1.2 or later with a verified certificate; `false` or unset = plain. Anything else is an error |

    They are environment variables and not part of the config document, because that is stored in Postgres and readable by every viewer. Connecting may take longer than `store_timeout`: TLS, login and the first script need several round trips. A request still waits only `store_timeout`, but its call goes on in the background for up to 2 seconds. So the connection gets made, and a request that timed out may still be counted, but only once. At most 3 such calls per connection can be under way (300 on a machine with up to 10 CPUs); beyond that a request gets a store error at once, so that an overloaded Valkey answers live requests instead of abandoned ones. Before this change, a Valkey more than about 1 to 2 ms away might never have been connected, with or without TLS.

### Release

41. **`.github/workflows/release.yml` runs on a `v*` tag** whose commit is on `main` and whose version equals the chart's `version` and `appVersion`. Otherwise it fails before publishing anything.
42. **It publishes:**
    - the image `ghcr.io/adarsh619/infinity-void:<version>`, for `linux/amd64` and `linux/arm64`, with all three programs and an SBOM;
    - the chart `oci://ghcr.io/adarsh619/charts/infinity-void`, with the image's digest as its default;
    - attestations for both, and a GitHub Release with the commands to verify and install them.
43. **There is no `latest` tag,** and the workflow never overwrites a version that exists.
44. **Permissions** are granted per job. Only the publishing job may write, and it runs in the GitHub environment `release`, where you can require your own approval.
45. **CI builds the image on every pull request** and fails if Trivy finds a HIGH or CRITICAL vulnerability that has a fix.

### Chart

46. **`deploy/helm/infinity-void`** needs Kubernetes 1.30 or later. A `values.schema.json` rejects unknown and misspelled settings.
47. **Secrets are never values.** The chart takes the names of existing Secrets and refuses to render without them:

    | Setting | Keys in the Secret | Used by |
    |---|---|---|
    | `secrets.pepper` | `IV_KEY_PEPPER` | all three |
    | `secrets.nodeKey` | `IV_NODE_KEY` | `gateway`, `ratelimitd` |
    | `secrets.database` | `IV_DATABASE_URL` | `ivcontrol` |
    | `secrets.adminKeys` | `admin-keys.yaml` | `ivcontrol` |
    | `secrets.valkey` (optional) | `IV_VALKEY_USERNAME`, `IV_VALKEY_PASSWORD` | `gateway`, `ratelimitd` |

    Each program gets only the Secrets in its row. The guide shows how to fill them from a secret manager with the External Secrets Operator.
48. **Traffic to `ivcontrol`** carries admin and node keys. You must either name a TLS Secret (`ivcontrol.tls.secretName`) or set `ivcontrol.allowPlaintext: true`; otherwise the chart doesn't render. With `ivcontrol.tls.ca: true`, the nodes also trust the `ca.crt` in that Secret, in addition to the public authorities. It is a separate setting because a chart can't look into a Secret.
49. **Every pod** runs as a non-root user with a read-only root filesystem, no capabilities, the `RuntimeDefault` seccomp profile and no service account token. `-state-dir` is an `emptyDir`.
50. **Availability:**
    - `gateway`: 2 replicas, or autoscaling from 2 to 10 at 70% CPU.
    - `ratelimitd`: 2 replicas; off by default. `ivcontrol`: 2 replicas.
    - Each has a PodDisruptionBudget that lets one pod go at a time, and prefers different machines.
51. **Rolling updates lose no request.** A pod that ends first waits 5 seconds (`preStop` sleep) until load balancers have noticed, then drains for up to 10. `terminationGracePeriodSeconds` is 30.
52. **NetworkPolicies** (on by default) limit who may connect:

    | To | From |
    |---|---|
    | `ivcontrol` API | our nodes, plus `ivcontrol.allowedFrom` |
    | `ratelimitd` gRPC, which has no authentication | only `ratelimitd.allowedFrom` |
    | metrics ports | only `metrics.allowedFrom` |
    | the trial Valkey and Postgres | the programs that use them |
    | `gateway` HTTP | anyone |

    They need a network plugin that enforces them. Outgoing traffic isn't limited, because upstreams can be anywhere. An external Valkey or Postgres must be protected where it runs.
53. **`trial.enabled: true`** adds one Valkey and one Postgres without persistent storage, to try the chart out. The Postgres password is the key `POSTGRES_PASSWORD` in the `secrets.database` Secret, which then needs no `IV_DATABASE_URL`. The notes after installation say that all data is lost when they restart. Off by default.
54. **Listener ports** come from the config document, not from the chart. The chart's `gateway.port`, `gateway.metricsPort` and their `ratelimitd` counterparts must match it. The guide has two documents that do.

### Checks

55. **CI installs the chart on a real cluster** (`kind`, which enforces NetworkPolicies) for every pull request: upload and activate configs, send traffic, revoke a key, reach `ivcontrol` over TLS with a private authority, roll the gateway without a failed request, and confirm that a foreign pod can't reach Valkey.

### Added after `v0.1.0`

56. **`extraCA.configMap`** names a ConfigMap whose key `ca.crt` holds one or more certificate authorities. All three programs trust them in addition to the public ones, for every outgoing TLS connection: Postgres, Valkey, upstreams and `ivcontrol`. It is a ConfigMap because the certificates are public, and because tools such as trust-manager write one. A missing key or ConfigMap keeps the pod from starting.

## Threats added by the control plane

| Threat | Control |
|---|---|
| Someone reaches the admin API from the network | Loopback by default; TLS required elsewhere (B6); admin keys (B7) |
| A stolen admin key changes limits | The audit log names the key; revoke it and reload (B15); roll back the config (B9) |
| An administrator hides a change | `audit_log` rejects edits (B3), and the API has no way around it. The role that owns the tables, which is `ivcontrol`'s own, and superusers can still drop the trigger, so guard `IV_DATABASE_URL` |
| A leaked database backup exposes API keys | Hashes only; the pepper is not in the database (B5) |
| A config points a route at an internal address | Admins are trusted to set upstreams; every version records who created it |
| A bad config breaks every gateway at once | Validated before it is stored (B10); nodes keep the old config if it fails to load (4b) |
| A stolen node key (4b) | It can read configs and key hashes, which are useless without the pepper, and add or overwrite rows in the fleet view; give each node its own key, so that `key_id` shows it. It can't change anything else (B23). Replace it in the admin key file and reload |
| Someone poses as the control plane (4b) | TLS, required beyond loopback unless switched off explicitly; no redirects (B27) |
| The control plane is down for long (4b) | Nodes keep running, also after a restart if they have a cache (B28, B32). Revoked keys keep working until the node reconnects, so alert on the last success (B37) |
| Someone changes the cache file (4b) | It has the same trust as `gateway.yaml` and `keys.yaml`: whoever can write it controls the node. Mode 0600 (B32) |
| A published image is not what the source says (4c) | Built only by the release workflow, from a tag on `main`; attestations show commit and workflow (B41, B42) |
| A CI action is taken over (4c) | Actions pinned by commit; only the publishing job can write (B44); the scanner has no secrets (A15) |
| Secrets end up in Helm values or in Git (4c) | The chart accepts only the names of existing Secrets (B47) |
| A pod in the cluster spends rate-limit quota or reads the store (4c) | NetworkPolicies (B52), and a password and TLS for Valkey (B40) |
