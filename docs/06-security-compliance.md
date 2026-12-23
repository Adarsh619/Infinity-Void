# 06 · Security, privacy & legal

Previous: [05 · Pipelines](05-pipelines.md) · [Index](README.md) · Next: [07 · Control plane API](07-api.md)

> Not legal advice. These items are tracked live in Notion: the **Security Checklist** and **AI Legal Checklist** (Project = Infinity Void).

## Threat model (STRIDE, short form)

| Threat | Example | Control |
|---|---|---|
| Spoofing | Forged `X-Forwarded-For` to dodge per-IP limits | Trust XFF only from `trusted_proxies`; otherwise use `RemoteAddr` |
| Spoofing | Someone poses as the control plane | Nodes require `https://` beyond loopback unless told otherwise, and don't follow redirects |
| Tampering | Request smuggling (CL/TE desync) | Go strict parsing, HTTP/2 upstream preferred, reject ambiguous framing |
| Repudiation | Admin changes a policy silently | Append-only `audit_log` in Postgres names the admin key behind every change |
| Information disclosure | Raw API keys or IPs in logs or Valkey | HMAC-SHA-256 with a pepper for keys; truncate IPs (/24, /48) in logs |
| Denial of service | Floods; huge bodies; slowloris | Per-IP limit before auth, body size limits, `ReadHeaderTimeout`, `MaxHeaderBytes` |
| Elevation of privilege | Unauthenticated admin API | `ivcontrol` is a separate program with admin keys and roles. It listens on loopback by default and refuses other addresses without TLS or an explicit `-allow-plaintext` |

OWASP API Security Top 10 (2023): the project's main job is **API4, Unrestricted Resource Consumption**. Weighted cost (Phase 5) covers bypass by batching, such as GraphQL batching.

### Accepted, not fixed (Phase 2c)

These are known and documented rather than fixed:

- **Wall clock stepping backwards** can deny keys until the clock catches up. The local stage uses `time.Now`; Valkey uses the server clock.
- **OTLP links gRPC packages** into the binary. That's the cost of the official exporter.
- **`Config()` and the served handler** are separate atomics during a reload. Nothing currently observes the gap.

## Secrets inventory (names only)

| Secret | What it is | Where it lives | Rotation |
|---|---|---|---|
| `IV_KEY_PEPPER` | HMAC pepper for API-key hashes and client-IP bucket names. It must be 32 bytes or more, with no surrounding whitespace. | Environment variable of the gateway, `ratelimitd`, `ivcontrol` and `ivkey`. Never stored in a file in the repo. Compose has a **dev-only** default. | Rotating it invalidates every key hash, in `keys.yaml`, `admin-keys.yaml` and the control plane's database. Re-mint the keys, then swap the files and the pepper together. |
| API keys | Partner credentials | Shown once by `ivkey`. Only their hashes live in `keys.yaml`. | Revoke with `revoked: true`, then mint a new key. |
| Admin keys | Access to the `ivcontrol` API; an admin can change every limit | Shown once by `ivkey`. Hashes live in `admin-keys.yaml`, which Git ignores. | Replace the entry and send SIGHUP to `ivcontrol`. |
| `IV_NODE_KEY` | An admin key with the role `node`. It can read every config and all API key hashes, and add or overwrite rows in the list of nodes. It can change nothing else. The same data is cached in `-state-dir` (mode 0600), and whoever can write that file controls the node. | Environment of the gateway and `ratelimitd`; never logged. Its hash is in `admin-keys.yaml`. Compose has a **dev-only** default. | Add a second node key and send SIGHUP to `ivcontrol`. Restart the nodes with it, then remove the old entry and send SIGHUP again. |
| `IV_VALKEY_USERNAME` / `IV_VALKEY_PASSWORD` | Login to Valkey. Whoever has it can reset or fill any bucket. | Environment of the gateway and `ratelimitd`. The password is never logged; Valkey names the user when it lacks a permission. Not needed for a Valkey without a password. | Add a second password to the Valkey user, restart the programs with it, then remove the old one. |
| `IV_DATABASE_URL` / `PGPASSWORD` | Postgres access for `ivcontrol`. Its role owns the tables, so whoever holds it could remove the audit log's protection. | Environment of `ivcontrol`; never logged. Compose has a **dev-only** default (`IV_POSTGRES_PASSWORD`). | Change the role's password in Postgres, then restart `ivcontrol`. |

### In Kubernetes

The chart takes only the names of existing Secrets, and each program gets only the keys it needs ([list](08-kubernetes.md#secrets)). A changed Secret reaches a program only after a restart, except a renewed certificate of `ivcontrol` ([details](08-kubernetes.md#change-something)).

### Valkey

- **TLS:** set `IV_VALKEY_TLS=true` if Valkey is on another machine. The certificate is checked against the host name in `valkey_addr`. For a private authority on Linux, point `SSL_CERT_FILE` at its certificate.
- **Least privilege:** a user of its own needs only this. Run it inside `valkey-cli`. It lasts only until Valkey restarts, unless you also save it (`ACL SAVE` with an ACL file, or `CONFIG REWRITE`) or put the user into the configuration:

  ```
  ACL SETUSER infinity-void on >PASSWORD ~iv:* -@all +eval +evalsha +get +set +time
  ```

## Privacy

| Jurisdiction | What applies | Default we ship |
|---|---|---|
| EU GDPR | Dynamic IPs are personal data where the holder can identify the user (CJEU *Breyer*, 2016). Hashed data can still be personal data (*EDPS v SRB*, 2025). | Logs keep data for 30 days or less; IPs are truncated; no raw keys |
| India DPDP Act 2023 | Rules notified 13 Nov 2025. Most duties apply from 13 May 2027. | Same defaults; document the purpose of each log field |
| US (CCPA) | Not researched in depth; IPs are likely personal information | Same defaults |

## Legal

- **Licence:** Apache-2.0. Check that dependency licences are compatible: go-redis is BSD-2, yaml.v3 is MIT/Apache, Valkey is BSD-3.
- **Contributions:** DCO sign-off (`Signed-off-by:`), no CLA.
- **AI-assisted code:** a human reviews and signs off every commit. AI help is disclosed with a `Co-Authored-By:` or `Assisted-by:` trailer. The US Copyright Office (Jan 2025) says purely AI-generated material isn't copyrightable, while human-directed work is.
- **EU Cyber Resilience Act:** a non-commercial open-source project is likely out of scope. If it is monetised, manufacturer duties apply: vulnerability reporting since 11 Sep 2026, and steward duties from 11 Dec 2027 (secondary sources, to be verified).
- **EU AI Act:** applies only if ML-based adaptive limiting is added, and even then it's likely minimal-risk.
- **`SECURITY.md`:** private vulnerability reporting through GitHub Security Advisories.
