# Infinity Void

A distributed rate limiter and API gateway, written in Go. The gateway runs limiting inside its request pipeline:

- a local GCRA stage absorbs bursts;
- a global stage keeps counts in Valkey, updated atomically;
- each policy chooses to fail open or fail closed.

The same engine also runs as a gRPC rate-limit service that Envoy can call.

> Status: **Phase 1 complete**: the rate-limit engine and a gateway walking skeleton. See the [documentation index](docs/README.md).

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

The stack ships one **dev-only** key and a dev-only pepper (see `deploy/compose/keys.yaml`):

```powershell
curl.exe -i -H "X-API-Key: O5HHR6QAIPMS4WIT3QT533IHV5" http://localhost:8080/api/partner   # 200
curl.exe -i -H "X-API-Key: wrong" http://localhost:8080/api/partner                        # 401 invalid_api_key
```

The dev key's hash was made with the dev pepper, so the dev key **stops working once you set a real `IV_KEY_PEPPER`**. Mint new keys with that pepper (below). The gateway logs a WARN at startup while the dev pepper is in use.

To mint your own key, set the pepper first (`IV_KEY_PEPPER`, 32 bytes or more). Generate one with `openssl rand -hex 32`, and put it in `deploy/compose/.env` for Compose; see `.env.example`. Then run:

```powershell
$env:IV_KEY_PEPPER = "<same value as the gateway>"
go run ./cmd/ivkey new -id my-app -tenant me   # prints the key once and the keys.yaml entry
```

Add the printed entry to `keys.yaml` and reload the gateway (SIGHUP, see below); no restart needed. Only the HMAC hash is stored; the key itself is never written to disk.

### Metrics, logs & reload

- **Metrics:** Prometheus metrics are served at `http://localhost:19090/metrics` (container port 9090), with a health check at `/healthz`. `/healthz` is **liveness only**: it says the process is up, not that Valkey or the upstreams are reachable. Both run on a separate `metrics_listen` port, never the public port.
- **Access log:** every request gets one JSON line on stdout. Client IPs are truncated to /24 or /48; the log carries the key id but never the key.
- **Reload without restart:** after editing `gateway.yaml` or `keys.yaml`, run:

  ```powershell
  docker compose -f deploy/compose/docker-compose.yml kill -s HUP gateway
  ```

  A bad file is rejected and the old config keeps serving. A change to `listen`, `valkey_addr`, `store_timeout` or `metrics_listen` is logged as "restart required" and only takes effect after a restart.
- **Tracing (optional):** set `OTEL_EXPORTER_OTLP_ENDPOINT` (for example `http://otel-collector:4318`) to export traces over OTLP/HTTP.

## Development

```powershell
go test ./...                                                     # unit tests
$env:VALKEY_ADDR="localhost:6380"; go test -tags=integration ./...  # needs: docker run -d -p 6380:6379 valkey/valkey:8
go test -tags=e2e ./test/e2e/                                     # needs the compose stack
```

The p50/p99 load-test baseline is in [docs/05-pipelines.md](docs/05-pipelines.md#results).
