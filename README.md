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

## Development

```powershell
go test ./...                                                     # unit tests
$env:VALKEY_ADDR="localhost:6380"; go test -tags=integration ./...  # needs: docker run -d -p 6380:6379 valkey/valkey:8
go test -tags=e2e ./test/e2e/                                     # needs the compose stack
```

The p50/p99 load-test baseline is in [docs/05-pipelines.md](docs/05-pipelines.md#results).
