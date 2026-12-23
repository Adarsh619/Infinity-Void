# 04 · Tech stack & repo layout

Previous: [03 · Algorithms](03-algorithms.md) · [Index](README.md) · Next: [05 · Pipelines](05-pipelines.md)

## Decisions

| Layer | Choice | Why (alternatives rejected) |
|---|---|---|
| Language | **Go 1.26** | The Green Tea GC is the default in 1.26 (10–40% less GC overhead). Same language as envoyproxy/ratelimit and Traefik. Fast to build. *Rust/Pingora:* its API isn't stable yet, it has had smuggling fixes, and its limiter is per process only. *C++/Envoy:* we interoperate with Envoy instead of forking it. |
| HTTP proxy | `net/http` + `httputil.ReverseProxy` | Standard library, strict parsing, HTTP/2 built in. *fasthttp:* doesn't follow the HTTP spec strictly, which is a smuggling risk. |
| Counter store | **Valkey 8** (BSD-3) | Redis 8 is AGPLv3/RSAL/SSPL. Dragonfly is under the BSL. KeyDB development has slowed. Valkey runs the same Lua scripts and commands. |
| Store client | `github.com/redis/go-redis/v9` | Works with Valkey; supports cluster, pipelining and `Script` (EVALSHA with fallback to EVAL). |
| Config store | **Postgres 18** (Phase 4), client `pgx/v5` | Versioned configs, audit log. *Postgres 19:* first released in November 2026, too new. |
| Control-plane API | JSON over HTTP; nodes fetch changes by long polling (4b) | Needs no code generation, passes ordinary proxies, works with `curl`. *gRPC stream:* more machinery to save about a second. `ratelimitd` still speaks Envoy's `rls.proto` v3. |
| Config file | YAML (`gopkg.in/yaml.v3`) | Human-edited local config in Phases 1–3. |
| Observability | OpenTelemetry SDK, then Collector, Prometheus, Grafana, Tempo | OTel graduated in CNCF (May 2026); one SDK covers metrics and traces. |
| Local env | Docker Compose: valkey, gateway, upstream echo | Runs on one laptop. |
| Deploy | Kubernetes 1.30+ and a Helm chart ([guide](08-kubernetes.md)) | 82% of container users run Kubernetes in production (CNCF 2026). In the chart, nodes always follow the control plane: running from files too would double its settings and tests. |
| Release signing | GitHub artifact attestations | Keyless Sigstore signing, checked with `gh attestation verify`. *`cosign`:* one more tool with permission to publish, for the same signature. |
| Image scan | Trivy, from an image pinned by digest, in a job without secrets | *`trivy-action`:* its tags were taken over in March 2026. |
| Load and chaos testing | k6 (open-loop `constant-arrival-rate`), toxiproxy | Closed-loop tools hide tail latency (coordinated omission). |
| Licence | **Apache-2.0** + DCO sign-off | Explicit patent grant; DCO is lighter than a CLA. |

## Repo layout (Go standard)

```
infinity-void/
├── cmd/
│   ├── gateway/          # data-plane binary
│   ├── ratelimitd/       # Envoy RLS gRPC service (Phase 3)
│   ├── ivcontrol/        # control plane admin API (Phase 4)
│   └── ivkey/            # mints API keys and admin keys
├── internal/
│   ├── limiter/          # Policy, Decision, Limiter interface, GCRA math
│   │   ├── local/        # in-memory GCRA
│   │   ├── valkey/       # Lua GCRA store
│   │   └── tiered.go     # local -> global, fail-open, blocked cache
│   ├── gateway/          # router, key extraction, middleware, proxy
│   ├── control/          # Postgres store, migrations, admin API
│   ├── node/             # how a gateway or ratelimitd follows the control plane
│   ├── headers/          # 429 + RateLimit header writers
│   └── config/           # YAML load + validate (or fetched from ivcontrol)
├── deploy/
│   ├── compose/          # docker-compose.yml, sample config
│   └── helm/             # the chart, and example configs for it
├── test/
│   ├── load/             # k6 scripts
│   ├── e2e/              # smoke tests against compose
│   ├── chart/            # renders the Helm chart and checks the objects
│   └── kind/             # installs the chart on a real cluster
├── docs/                 # this documentation
└── .github/workflows/    # CI
```
