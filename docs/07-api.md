# 07 · Control plane API

Previous: [06 · Security, privacy & legal](06-security-compliance.md) · [Index](README.md)

`ivcontrol` stores gateway and `ratelimitd` configs as numbered versions, manages API keys, and records every change. **Gateways and `ratelimitd` don't read from it yet:** until Phase 4b they keep using their own files.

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
- In a `gateway` document, `api_keys_file` must be `keys.yaml` if it is set. The Compose `gateway.yaml` has a full path there, so change that line in a copy before you upload it.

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
| 409 | `conflict` | `expected` isn't the active version; `active` is |
| 409 | `exists` | The key id or hash is already in use |
| 413 | `body_too_large` | Over 128 KiB for a config, or 4 KiB for JSON |
| 503 | `store_unavailable` | Postgres did not answer. Check the audit log before repeating a change: it may have been saved |

## Running `ivcontrol`

| Setting | Default | Purpose |
|---|---|---|
| `-listen` | `127.0.0.1:8090` | API address |
| `-metrics-listen` | off | Address for `/metrics` and `/healthz`, without authentication |
| `-admin-keys-file` | `/etc/infinity-void/admin-keys.yaml` | Admin keys |
| `-tls-cert`, `-tls-key` | none | PEM files; TLS 1.2 or later. A renewed certificate needs a restart |
| `-allow-plaintext` | `false` | Allow plain HTTP beyond loopback, behind a proxy that terminates TLS |
| `IV_DATABASE_URL` | required | Postgres 18 URL. Its password can go in `PGPASSWORD` instead |
| `IV_KEY_PEPPER` | required | The same pepper as the gateways |

- **Any address other than loopback** needs TLS or `-allow-plaintext`; otherwise `ivcontrol` refuses to start.
- **Database TLS:** for a Postgres on another machine, add `sslmode=verify-full` to the URL. The default accepts an unencrypted connection.
- **Connect to Postgres directly,** not through PgBouncer.
- **Postgres being down** makes the API answer 503 and `/readyz` fail. It recovers without a restart, and gateways are unaffected. At startup, though, `ivcontrol` exits if it can't connect, so run it under something that restarts it, as Compose does.
- **Metric:** `iv_control_requests_total{route, code}`.
