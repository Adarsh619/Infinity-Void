# 07 · Control plane API

Previous: [06 · Security, privacy & legal](06-security-compliance.md) · [Index](README.md) · Next: [08 · Kubernetes](08-kubernetes.md)

`ivcontrol` stores gateway and `ratelimitd` configs as numbered versions, manages API keys, and records every change. A gateway or `ratelimitd`, called a **node** here, can [follow it](#nodes) instead of reading local files.

The design is in the [Phase 4 spec](superpowers/specs/2026-12-22-phase4-control-plane-design.md).

## Before you start

The examples are for PowerShell and the Compose stack, which serves the API on `http://localhost:8090` with a public **dev-only** admin key:

```powershell
$api = "http://localhost:8090"
$auth = "Authorization: Bearer X3QJJLOTJTBVRR4TOSF2LTJPXA"
```

JSON bodies are piped into `curl.exe`, because PowerShell versions disagree on how to quote them as arguments.

## Authentication and roles

Send `Authorization: Bearer <admin key>`. Admin keys live in a file in the `keys.yaml` format, where `tenant` is the role:

| Role | May do |
|---|---|
| `viewer` | Everything marked viewer below |
| `node` | Poll for config; nothing else. For gateways and `ratelimitd` |
| `admin` | Everything |

Any other role is refused with 403. The key's `id` is the actor in the audit log, so give each person their own key. After editing the file, reload it with SIGHUP. A broken file is rejected, and the old keys keep working.

## Endpoints

`{kind}` is `gateway` or `ratelimitd`.

| Method and path | Role | Purpose |
|---|---|---|
| `POST /v1/configs/{kind}/versions` | admin | Upload a config |
| `GET /v1/configs/{kind}/versions` | viewer | List versions |
| `GET /v1/configs/{kind}/versions/{version}` | viewer | Download one |
| `POST /v1/configs/{kind}/activate` | admin | Choose the active version |
| `POST /v1/keys` | admin | Create or import an API key |
| `GET /v1/keys` | viewer | List API keys |
| `POST /v1/keys/{id}/revoke` | admin | Revoke an API key |
| `GET /v1/audit` | viewer | Read the audit log |
| `GET /v1/nodes` | viewer | See what every node runs |
| `POST /v1/nodes/poll` | node | Used by the nodes themselves |
| `GET /healthz` | none | The process is up |
| `GET /readyz` | none | Postgres answers too |

### Upload a config

```powershell
curl.exe -s -H $auth --data-binary "@deploy/compose/ratelimitd.yaml" "$api/v1/configs/ratelimitd/versions?comment=first"
```

- The body is the YAML document, up to 128 KiB. It is checked with the same code that will load it.
- The answer is 201 with the new version. If the same document is already stored, it is 200 with the existing version.
- `comment` is optional, up to 200 characters.
- Uploading changes nothing else. A version is used only after you activate it.
- In a `gateway` document, `api_keys_file` must be `keys.yaml` if it is set. The Compose `gateway.yaml` can be uploaded unchanged.

### List and download versions

```powershell
curl.exe -s -H $auth "$api/v1/configs/ratelimitd/versions?limit=10"
curl.exe -s -H $auth "$api/v1/configs/ratelimitd/versions/1"
```

The list is newest first and marks the active version. For the next page, pass the last version number you got as `before`.

### Activate a version, or roll back

```powershell
'{"version":1,"expected":0}' | curl.exe -s -H $auth -d "@-" "$api/v1/configs/ratelimitd/activate"
```

`expected` is the version you believe is active, or 0 if none is. If someone else changed it first, you get 409 with the version that is active now. To roll back, activate an older version.

### Create an API key

```powershell
'{"id":"my-app","tenant":"acme"}' | curl.exe -s -H $auth -d "@-" "$api/v1/keys"
```

- **The `key` in the answer is shown only once.** Only its hash is stored.
- An id can't be used again, even after the key is revoked.
- If the answer gets lost, revoke that id and create a key with a new one.
- To import a key you already use, add its `hash` from `keys.yaml`. The answer then contains no key. A hash that belongs to an active admin key is refused.

### List and revoke API keys

```powershell
curl.exe -s -H $auth "$api/v1/keys?limit=10"
curl.exe -s -H $auth -X POST "$api/v1/keys/my-app/revoke"
```

The list is ordered by id and never contains hashes. For the next page, pass the last id you got as `after`. Revoking a key twice is not an error.

### Read the audit log

```powershell
curl.exe -s -H $auth "$api/v1/audit?limit=20"
```

Newest first, with `before` for the next page. The actions are `config.create`, `config.activate`, `key.create` and `key.revoke`. Entries can't be changed or deleted through the API, and the database rejects edits.

### See what the nodes run

```powershell
curl.exe -s -H $auth "$api/v1/nodes"
```

Each node shows:

- `version` and `active_version`. If they differ for more than a few seconds, look at `error`.
- `error`: why the node couldn't use the last config it received. It still runs `version`.
- `restart_required`: settings that changed but only take effect after a restart, such as `listen`.
- `last_seen`: a connected node is seen at least every 30 seconds. Nodes not seen for 7 days are removed.
- `key_id`: the node key it used.

A node on version 0 has no config yet. If it also restarts again and again, its config names a port that it can't open; only the node's own log says so.

### Check health

```powershell
curl.exe -s "$api/healthz"
curl.exe -s "$api/readyz"
```

## Errors

Errors are JSON: `{"error":"<code>","detail":"<text>"}`. `limit` in any list is 1 to 200, with a default of 50.

| Status | `error` | Meaning |
|---|---|---|
| 400 | `bad_request` | A parameter or the JSON body is wrong |
| 400 | `invalid_config` | The config document was rejected; `detail` says why |
| 401 | `unauthorized` | The admin key is missing, unknown or revoked |
| 403 | `forbidden` | The key's role may not do this |
| 404 | `not_found` | No such endpoint, method, config kind, version or key |
| 404 | `no_active_config` | Only for polls: no version of this kind is active |
| 409 | `conflict` | `expected` isn't the active version; `active` is |
| 409 | `exists` | The key id or hash is already in use |
| 413 | `body_too_large` | Over 128 KiB for a config, 16 KiB for a poll, or 4 KiB for other JSON |
| 503 | `store_unavailable` | Postgres did not answer. Check the audit log before repeating a change: it may have been saved |

## Running `ivcontrol`

| Setting | Default | Purpose |
|---|---|---|
| `-listen` | `127.0.0.1:8090` | API address |
| `-metrics-listen` | off | Address for `/metrics` and `/healthz`, without authentication |
| `-admin-keys-file` | `/etc/infinity-void/admin-keys.yaml` | Admin keys |
| `-tls-cert`, `-tls-key` | none | PEM files; TLS 1.2 or later. A renewed certificate is picked up within a minute |
| `-allow-plaintext` | `false` | Allow plain HTTP beyond loopback, behind a proxy that terminates TLS |
| `IV_DATABASE_URL` | required | Postgres 18 URL. Its password can go in `PGPASSWORD` instead |
| `IV_KEY_PEPPER` | required | The same pepper as the gateways |

- **Any address other than loopback** needs TLS or `-allow-plaintext`; otherwise `ivcontrol` refuses to start.
- **Database TLS:** for a Postgres on another machine, add `sslmode=verify-full` to the URL. The default accepts an unencrypted connection.
- **Connect to Postgres directly,** not through PgBouncer.
- **Postgres being down** makes the API answer 503 and `/readyz` fail. It recovers without a restart, and gateways are unaffected. At startup, though, `ivcontrol` exits if it can't connect, so run it under something that restarts it, as Compose does.
- **Metric:** `iv_control_requests_total{route, code}`.

## Nodes

A gateway or `ratelimitd` follows the control plane when it gets `-control-url`. The README shows it [on the Compose stack](../README.md#run-nodes-from-the-control-plane).

| Setting | Default | Purpose |
|---|---|---|
| `-control-url` | empty: run from files | `ivcontrol`'s address. It can't be combined with `-config` |
| `-control-allow-plaintext` | `false` | Allow an `http://` address beyond loopback. Only for a private network |
| `-node-name` | the host name | The name in `GET /v1/nodes`. Give each node of one kind its own |
| `-state-dir` | none | Directory for the last good config. One per node; it must exist and be writable |
| `-health-listen` | off | Address for `/healthz` (the process is up) and `/readyz` (it serves traffic). It opens at once, before the first config, and must not share a port with the config |
| `IV_NODE_KEY` | required | An admin key with the role `node` |
| `IV_KEY_PEPPER` | required | The same pepper as `ivcontrol`; a node with another one refuses the config |

- **At startup** a node asks the control plane for 5 seconds, then uses the config in `-state-dir`, then waits. It opens no port until it has a config, except `-health-listen`. **While `ratelimitd` waits, Envoy lets requests through without limits,** unless `failure_mode_deny` is `true`.
- **A config that a node can't use** changes nothing: the old one keeps running, and the error is in `GET /v1/nodes`.
- **While the control plane is down,** nodes keep running and try again every 30 seconds at most. Revoked API keys keep working until then.
- **All gateways get the same config** and every active API key.
- **SIGHUP** does nothing in this mode except write a log line.
- **Certificates:** a node trusts the system's certificate authorities. For a private one on Linux, point `SSL_CERT_FILE` at its certificate.
- **Proxies:** `HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY` apply. An `http://` address would send the node key to such a proxy in clear text, so list `ivcontrol` in `NO_PROXY`.
- **Replacing a node key:** add a second one, reload `ivcontrol`, restart the nodes with it, then remove the old one and reload again.
- **Metrics:** `iv_control_polls_total` and `iv_control_last_success_timestamp_seconds`. The [alerts to set](05-pipelines.md) are in the pipelines doc.
