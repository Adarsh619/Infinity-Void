# Infinity Void

A distributed rate limiter and API gateway, written in Go. The gateway runs limiting inside its request pipeline:

- a local GCRA stage absorbs bursts;
- a global stage keeps counts in Valkey, updated atomically;
- each policy chooses to fail open or fail closed.

The same engine also runs as a gRPC rate-limit service that Envoy can call.

> Status: **Phases 1 to 4 complete**: the rate-limit engine, the gateway (API keys, hot reload, metrics), the Envoy rate-limit service, and the control plane with a Helm chart for Kubernetes. The first release is [`v0.1.0`](https://github.com/Adarsh619/Infinity-Void/releases/tag/v0.1.0). See the [documentation index](docs/README.md).

## Quick start

Requires Docker.

```powershell
docker compose -f deploy/compose/docker-compose.yml up -d --build
curl.exe -i http://localhost:8080/api/echo          # 200 + X-RateLimit-* headers
curl.exe -s -w "%{http_code} " (1..15 | % { "-o"; "NUL"; "http://localhost:8080/api/echo" })   # one burst: 200 x10, then 429s
docker compose -f deploy/compose/docker-compose.yml down
```

Routes and limits are set in [`deploy/compose/gateway.yaml`](deploy/compose/gateway.yaml).

### API keys (`/api/partner`)

The stack ships one **dev-only** key and a dev-only pepper (see `deploy/compose/keys.dev.yaml`):

```powershell
curl.exe -i -H "X-API-Key: O5HHR6QAIPMS4WIT3QT533IHV5" http://localhost:8080/api/partner   # 200
curl.exe -i -H "X-API-Key: wrong" http://localhost:8080/api/partner                        # 401 invalid_api_key
```

The dev key's hash was made with the dev pepper, so the dev key **stops working once you set a real `IV_KEY_PEPPER`**. Mint new keys with that pepper (below). The gateway logs a WARN at startup while the dev pepper is in use.

To use your own keys, keep them in two files that Git ignores: `deploy/compose/.env` for the pepper and `deploy/compose/keys.yaml` for the key hashes. Never put them in `keys.dev.yaml`, which is public.

1. Copy `deploy/compose/.env.example` to `deploy/compose/.env`, and set `IV_KEY_PEPPER` to the output of `openssl rand -hex 32`. The example already points `IV_KEYS_FILE` at `keys.yaml`.
2. Mint a key:

   ```powershell
   $env:IV_KEY_PEPPER = "<same value as in .env>"
   go run ./cmd/ivkey new -id my-app -tenant me   # prints the key once and the keys.yaml entry
   ```

3. Create `keys.yaml` with a first line of `keys:`, paste the printed entry under it, and run `docker compose -f deploy/compose/docker-compose.yml up -d`.

For later keys, add the entry and reload the gateway (SIGHUP, see below); no restart needed. Only the HMAC hash is stored; the key itself is never written to disk.

### Metrics, logs & reload

- **Metrics:** Prometheus metrics are served at `http://localhost:19090/metrics` (container port 9090), with a health check at `/healthz`. `/healthz` is **liveness only**: it says the process is up, not that Valkey or the upstreams are reachable. Both run on a separate `metrics_listen` port, never the public port.
- **Access log:** every request gets one JSON line on stdout. Client IPs are truncated to /24 or /48; the log carries the key id but never the key.
- **Reload without restart:** after editing `gateway.yaml` or `keys.yaml`, run:

  ```powershell
  docker compose -f deploy/compose/docker-compose.yml kill -s HUP gateway
  ```

  A bad file is rejected and the old config keeps serving. A change to `listen`, `valkey_addr`, `store_timeout` or `metrics_listen` is logged as "restart required" and only takes effect after a restart.
- **Tracing (optional):** set `OTEL_EXPORTER_OTLP_ENDPOINT` (for example `http://otel-collector:4318`) to export traces over OTLP/HTTP.

### Shadow mode

Add `shadow: true` to a policy in `gateway.yaml` to try a limit without enforcing it. Requests over the limit still pass, and `iv_shadow_denials_total` counts them.

### Envoy (`ratelimitd`)

`ratelimitd` runs the same engine as an Envoy rate-limit service (`rls.proto` v3). The stack includes an Envoy that uses it:

```powershell
curl.exe -s -o NUL -w "%{http_code} " -H "X-Test-Id: me" "http://localhost:10000/rl?[1-7]"       # 200 x5, then 429 x2
curl.exe -s -o NUL -w "%{http_code} " -H "X-Test-Id: me" "http://localhost:10000/shadow?[1-7]"   # shadow mode: always 200
```

- **Limits:** [`deploy/compose/ratelimitd.yaml`](deploy/compose/ratelimitd.yaml) uses a subset of [envoyproxy/ratelimit](https://github.com/envoyproxy/ratelimit)'s format: `domain`, nested `descriptors`, `key`, `value`, `shadow_mode` and `rate_limit` (`name`, `unit`, `requests_per_unit`, `unlimited`). It adds `burst` (default: `requests_per_unit`) and `fail_open` (default: `true`). Units are `second`, `minute`, `hour` and `day`.
- **Not supported:** `replaces`, `detailed_metric`, `value_to_metric`, `share_threshold`, `*` wildcards, and week, month or year units are rejected when the file loads. Limit overrides sent by Envoy are ignored.
- **Check-only requests** (a descriptor `hits_addend` of 0) are rejected. With `failure_mode_deny: false`, Envoy then lets the request through, so those rules aren't enforced.
- **Your own Envoy:** copy the `ratelimit` filter, the `ratelimitd` cluster and a route's `rate_limits` from [`deploy/compose/envoy.yaml`](deploy/compose/envoy.yaml). The filter's `domain` must match one in `ratelimitd.yaml`.
- **No authentication:** anyone who can reach the gRPC port (8081) can spend quota. Keep it on a private network.
- **Metrics and health:** `http://localhost:19091/metrics` and `/healthz`. `/healthz` and the gRPC health check are liveness only.
- **Reload:** as for the gateway, with `kill -s HUP ratelimitd`. A change to `grpc_listen`, `metrics_listen`, `valkey_addr` or `store_timeout` needs a restart.

### Control plane (`ivcontrol`)

`ivcontrol` keeps configs as numbered versions and API keys in Postgres, with an audit log, behind an admin API. The gateway and `ratelimitd` read their own files by default. They can [take their config from the control plane](#run-nodes-from-the-control-plane) instead.

The stack runs it on `http://localhost:8090` with a **dev-only** admin key:

```powershell
$auth = "Authorization: Bearer X3QJJLOTJTBVRR4TOSF2LTJPXA"
curl.exe -s -H $auth --data-binary "@deploy/compose/ratelimitd.yaml" "http://localhost:8090/v1/configs/ratelimitd/versions?comment=first"
curl.exe -s -H $auth "http://localhost:8090/v1/audit"
```

Every endpoint and setting is in [docs/07-api.md](docs/07-api.md). Metrics are at `http://localhost:19092/metrics`.

To use your own admin key, first set your own pepper as described under [API keys](#api-keys-apipartner). The dev admin key stops working then. Next:

1. Mint a key. Its tenant is the role, `admin` or `viewer`:

   ```powershell
   go run ./cmd/ivkey new -id alice -tenant admin
   ```

2. Create `deploy/compose/admin-keys.yaml`, which Git ignores, with a first line of `keys:` and the printed entry under it.
3. Uncomment `IV_ADMIN_KEYS_FILE=./admin-keys.yaml` in `deploy/compose/.env`, and run `docker compose -f deploy/compose/docker-compose.yml up -d`.

After later edits, reload with `docker compose -f deploy/compose/docker-compose.yml kill -s HUP ivcontrol`.

### Run nodes from the control plane

With `docker-compose.control.yml` added, the gateway and `ratelimitd` take their config from `ivcontrol`, and the gateway its API keys too. A change reaches them within about 2 seconds, without a reload.

**If you use your own pepper and admin keys,** the nodes need their own key first. With the dev defaults, skip this.

- Set `$env:IV_KEY_PEPPER` to the value in `.env`, and mint a key: `go run ./cmd/ivkey new -id my-nodes -tenant node`.
- Add the printed entry to `admin-keys.yaml`, and set `IV_NODE_KEY` in `.env` to the key itself.
- If `ivcontrol` is already running, let it read the file: `docker compose -f deploy/compose/docker-compose.yml kill -s HUP ivcontrol`.
- In the steps below, put your own admin key into `$auth`.

1. Start the stack. On a new database, both programs wait, without opening a port, until a config of their kind is active:

   ```powershell
   docker compose -f deploy/compose/docker-compose.yml -f deploy/compose/docker-compose.control.yml up -d --build
   ```

2. Upload both configs and activate them. This is for a new database, where each is version 1:

   ```powershell
   $api = "http://localhost:8090"; $auth = "Authorization: Bearer X3QJJLOTJTBVRR4TOSF2LTJPXA"
   curl.exe -s -H $auth --data-binary "@deploy/compose/gateway.yaml" "$api/v1/configs/gateway/versions"
   curl.exe -s -H $auth --data-binary "@deploy/compose/ratelimitd.yaml" "$api/v1/configs/ratelimitd/versions"
   '{"version":1,"expected":0}' | curl.exe -s -H $auth -d "@-" "$api/v1/configs/gateway/activate"
   '{"version":1,"expected":0}' | curl.exe -s -H $auth -d "@-" "$api/v1/configs/ratelimitd/activate"
   ```

   Otherwise use the version number that each upload returns. On a 409, `active` in the answer is the value for `expected`.

3. See what the nodes run, and create an API key for `/api/partner`:

   ```powershell
   curl.exe -s -H $auth "$api/v1/nodes"
   '{"id":"my-app","tenant":"me"}' | curl.exe -s -H $auth -d "@-" "$api/v1/keys"   # shows the key once
   ```

   Keys from `keys.dev.yaml` or `keys.yaml` don't work here until you import them ([how](docs/07-api.md#create-an-api-key)).

**To go back to files,** run `up -d` without the second `-f`. Any `up -d` without it does the same. The files then decide again: keys created in the control plane stop working, and a key you revoked only there works again if it is still in the key file.

**To start over with an empty database,** use both files: `docker compose -f deploy/compose/docker-compose.yml -f deploy/compose/docker-compose.control.yml down -v`. With only the first one, the nodes keep their saved config and would start from it.

**If the control plane is down,** the nodes keep running, and after a restart they use their last good config. API keys you revoke in the meantime keep working until the nodes reach it again.

## Kubernetes

A Helm chart installs the gateway, `ivcontrol` and optionally `ratelimitd`. The [Kubernetes guide](docs/08-kubernetes.md) has a 10-minute trial on your own machine and the production setup.

## Development

```powershell
go test ./...                                                     # unit tests
# integration tests need a throwaway Valkey and Postgres:
#   docker run -d -p 6380:6379 valkey/valkey:8
#   docker run -d -p 127.0.0.1:15432:5432 -e POSTGRES_PASSWORD=test public.ecr.aws/docker/library/postgres:18
$env:VALKEY_ADDR="localhost:6380"; $env:IV_TEST_DATABASE_URL="postgres://postgres:test@localhost:15432/postgres"; go test -tags=integration ./...
go test -tags=e2e ./test/e2e/                                     # needs the compose stack
go test -tags=e2econtrol ./test/e2e/                              # needs the stack with docker-compose.control.yml
go test -tags=chart ./test/chart/                                 # renders the Helm chart; needs helm and Docker
bash test/kind/setup.sh; go test -count=1 -tags=kind -timeout 15m ./test/kind/   # the chart on a real cluster; needs kind too
```

The p50/p99 load-test baseline is in [docs/05-pipelines.md](docs/05-pipelines.md#results).
