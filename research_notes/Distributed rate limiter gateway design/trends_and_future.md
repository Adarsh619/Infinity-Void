# API Gateway & Rate Limiting: Trends and Future Directions (2024 to late 2026)

Research date: 2026-12-16. Notes cover 2024 to 2026. Items tagged **[SPECULATIVE]** are forecasts or inferences, not confirmed facts. Many sources are vendor blogs. Treat their feature claims as leads to check against official docs.

## Q1. Kubernetes Gateway API, Envoy Gateway, rate-limit policy attachment, Istio ambient

### Takeaway
Gateway API is the standard L4/L7 ingress API for Kubernetes. v1.4 (Oct 2025) and v1.5 (Feb 2026) moved core features to Standard. Rate limiting is still **not** in the core spec. It lives in implementation-specific policy CRDs such as Envoy Gateway `BackendTrafficPolicy`. That CRD supports local and global (Redis-backed) limits, and also request and response "cost" counting, which is the base for token-based limits.

### Cited Findings
- Gateway API v1.4.0 released 6 Oct 2025. Standard-channel additions: BackendTLSPolicy (gateway-to-backend TLS), `supportedFeatures` in GatewayClass status, subjectAltNames validation. Experimental additions: Mesh resource (GEP-3949), an HTTPRoute external-auth filter, Default Gateways (GEP-3793) — [Kubernetes blog v1.4](https://www.kubernetes.io/blog/2025/11/06/gateway-api-v1-4/); feature names taken from the [Ukrainian copy](https://kubernetes.io/uk/blog/2025/11/06/gateway-api-v1-4/) because the English snippet was truncated.
- Gateway API v1.5 released 27 Feb 2026 (blog dated 21 Apr 2026). Theme: "moving existing Experimental features to Standard". Six features promoted, including ListenerSet, TLSRoute, and the HTTPRoute CORS filter — [Kubernetes blog v1.5](https://kubernetes.io/blog/2026/04/21/gateway-api-v1-5/). Secondary sources name the other three as client certificate validation, certificate selection for TLS origination, and ReferenceGrant — [thenote.app summary](https://thenote.app/post/en/gateway-api-v1-5-moving-features-to-stable-7gkmwao0ux). Date conflict: that summary says 14 Mar 2026. The official blog says 27 Feb.
- ListenerSet has been in Standard since v1.5.0. It lets tenants define listeners outside the Gateway object — [gateway-api docs](https://gateway-api.sigs.k8s.io/api-types/listenerset/).
- Upgrade hazard: installing v1.5 Standard over v1.4 (or earlier) Experimental makes existing Experimental TLSRoutes unusable — [Kubernetes blog v1.5](https://kubernetes.io/blog/2026/04/21/gateway-api-v1-5/).
- Envoy Gateway global rate limit uses `BackendTrafficPolicy` with `type: Global`. It is backed by Envoy Ratelimit plus Redis, which Envoy Gateway deploys and manages — [EG global rate limit task](https://gateway.envoyproxy.io/v1.6/tasks/traffic/global-rate-limit/); [EG rate limiting concept](https://gateway.envoyproxy.io/docs/concepts/rate-limiting/).
- A policy that targets a Gateway gives each route its own bucket. Example: 100 r/s on a Gateway with 3 routes means 3 separate 100 r/s buckets — [EG global rate limit](https://gateway.envoyproxy.io/v1.8/tasks/traffic/global-rate-limit/).
- When local and global limits are both set, Envoy checks the local per-instance limit first, then the global shared limit. A request must pass both — [EG rate limiting concept](https://gateway.envoyproxy.io/docs/concepts/rate-limiting/).
- Envoy Gateway v1.3 added a per-rule `cost` with `request` and `response` sub-fields. Request cost is deducted on arrival. Response cost is deducted after the response completes. The default is 1 at request time and 0 at response time — [dev.to EG 1.3 overview](https://dev.to/reoring/envoy-gateway-130-overview-of-the-new-rate-limiting-with-cost-feature-252j); [BackendTrafficPolicy docs](https://gateway.envoyproxy.io/docs/concepts/gateway_api_extensions/backend-traffic-policy/).
- Istio ambient mode reached GA in v1.24 (Nov 2024). ztunnel, waypoints, and their APIs are Stable. ztunnel is a per-node L4 proxy for mTLS. A waypoint is an Envoy deployment, needed only for L7 features. Istio keeps supporting sidecar mode — [Istio GA blog](https://istio.io/blog/2024/ambient-reaches-ga/); [CNCF post](https://www.cncf.io/blog/2024/11/07/fast-secure-and-simple-istios-ambient-mode-reaches-general-availability-in-v1-24/); [Istio data plane docs](https://istio.io/latest/docs/ambient/architecture/data-plane/).
- Red Hat OSSM 3.2 lists Gateway API HTTPRoute and GRPCRoute on waypoints as GA. VirtualService on waypoints is still tech preview. This is a downstream distro — [Red Hat OSSM 3.2 notes](https://docs.redhat.com/ja/documentation/red_hat_openshift_service_mesh/3.2/html/release_notes/istio-ambient-mode_ossm-release-notes-support-tables).

### Inferences
- A new project should model its config as Gateway API resources: Gateway, HTTPRoute/GRPCRoute, and ListenerSet for multi-tenancy. It should attach rate-limit policy through its own policy CRD, following the `BackendTrafficPolicy` pattern (targetRef, local plus global, per-rule cost).
- Request-time cost plus response-time cost is the key primitive for token limits. Reserve or charge at request time, then reconcile when the response ends.
- Ambient mode moves mTLS to the node. The gateway can then assume mesh identity at L4 and focus on L7 policy. **[SPECULATIVE]** Sidecar-less meshes become the default for new clusters by 2027.

### Gaps
- The full v1.5 feature list was not read directly; the official page was truncated in fetch.
- No upstream GEP for standardized rate-limit policy was found. Whether one is in progress is unconfirmed.
- GAMMA (mesh support via Gateway API) status beyond the experimental Mesh resource in v1.4 was not researched.
- Gateway API Inference Extension (InferencePool) appears in the Agent Router v1.0 notes and on Alibaba docs, but its release status was not verified.

## Q2. AI / LLM gateways: token limits, cost quotas, semantic caching, routing, guardrails, MCP

### Takeaway
AI gateways became a distinct product category in 2025 and 2026. The common features are token-aware limits (TPM), USD or token budgets, model failover, caching, OTel GenAI metrics, and MCP aggregation with per-tool authorization. Token limits differ from request limits because the cost is only known after the response, often after a stream ends. Gateways therefore charge after the response, or reserve first and reconcile.

### Cited Findings
- Envoy AI Gateway v1.0.0 (GA) shipped 23 Jun 2026. It has token- and quota-aware rate limiting (`QuotaPolicy`), backend rate-limit filter injection for upstream provider quotas, and `MCPRoute`. `MCPRoute` aggregates multiple MCP servers behind one endpoint, with tool include/exclude filters and per-tool CEL authorization; `tools/list` follows the same rules as `tools/call`. It also has automatic provider failover, model-name virtualization (`modelNameOverride`), InferencePool support for self-hosted models, body redaction, OpenInference tracing, and Prometheus GenAI metrics (token usage, TTFT, inter-token latency) — [Agent Router v1.0 release notes](https://theagentrouter.ai/release-notes/v1.0/).
- **Rename:** aigateway.envoyproxy.io now returns a 301 redirect to theagentrouter.ai. The v1.0 notes say the project is now "Agent Router", an Agentic AI Foundation project with the same code and maintainers — [Agent Router v1.0](https://theagentrouter.ai/release-notes/v1.0/). A third party dates the move to 10 Sep 2026 — [TrueFoundry review](https://www.truefoundry.com/blog/envoy-ai-gateway-review).
- Envoy AI Gateway / Agent Router v0.7 (June 2026) added the first step of quota-aware limiting — [v0.7 notes](https://aigateway.envoyproxy.io/release-notes/v0.7/). v1.1.0 (21 Aug 2026) added token counting, per-request credentials, and OTel GenAI tracing — [v1.1 notes](https://aigateway.envoyproxy.io/release-notes/v1.1).
- In those docs, `QuotaPolicy` caps cumulative token spend, while usage-based rate limiting caps request velocity. Both use Envoy Gateway's Global Rate Limit API and need Redis — [usage-based rate limiting docs](https://aigateway.envoyproxy.io/docs/capabilities/traffic/usage-based-ratelimiting).
- Coverage of v1.0 says it tracks input, output, cached, and reasoning tokens separately for budgets and quotas — [IT Brief](https://itbrief.com.au/story/envoy-ai-gateway-reaches-1-0-for-production-ai-use).
- Kong: the AI Rate Limiting Advanced plugin applies token-based limits with Redis for distributed counting. It has a semantic cache plugin (embedding-based), an MCP proxy plugin, an MCP Registry (Feb 2026), and A2A traffic management with scope-based tool filtering (Apr 2026). Kong AI Gateway 3.14 is the current line — [Kong token rate limiting](https://www.konghq.com/blog/engineering/token-rate-limiting-and-tiered-access-for-ai-usage); [Kong AI Gateway 3.14](https://konghq.com/blog/product-releases/kong-ai-gateway-3-14); [Kong A2A/MCP post](https://konghq.com/blog/product-releases/kong-ai-governance-metrics-a2a-mcp); [semantic cache changelog](https://developer.konghq.com/plugins/ai-semantic-cache/changelog/). Some full features need the Konnect platform — [Zuplo comparison](https://zuplo.com/learning-center/best-api-gateways-ai-llm-workloads-2026).
- Cloudflare AI Gateway documents caching with TTL and per-request cache control, rate limiting, and (on a preview page) per-user or per-team budgets that block requests when exceeded — [Cloudflare AI Gateway features](https://developers.cloudflare.com/ai-gateway/features/). One third party says its cache matches exact prompt text, not semantic similarity — [dev.to](https://dev.to/jangwook_kim_e31e7291ad98/cloudflare-ai-gateway-zero-config-llm-proxy-for-production-j3l). Conflict: another comparison says Cloudflare has only RPM limits and no token budgets — [Arize comparison](https://arize.com/resources/best-llm-gateways-comparison/).
- LiteLLM proxy has virtual keys with USD budget caps, TPM and RPM limits, budget reset windows, Redis semantic cache, and fallback routing. It streams tokens to the client while recording token counts and cost — [backend-patterns guide](https://alivedise.github.io/backend-engineering-essentials/ai-backend-patterns/ai-gateway-patterns); [LiteLLM blog](https://www.litellm.ai/blog/what-is-an-ai-gateway).
- Portkey has rate limits, budgets, and simple and semantic caches that are opt-in — [Andela](https://www.andela.com/publication/the-ai-gateway-caching-trap-why-multi-model-bills-stay-high).
- Request limits alone do not bound token spend, so TPM limits are needed — [Inventive HQ guide](https://inventivehq.com/blog/ai-gateway-guide-what-why-and-how-to-choose).

### Inferences
- **How token limits differ from request limits:**
  1. Cost is unknown at admission. Output tokens are known only at the end of the response.
  2. With streaming (SSE), the gateway must count tokens from usage chunks or by tokenizing as data passes through.
  3. Admission control therefore checks the current balance, or reserves an estimate from prompt tokens plus max_tokens. The real cost is charged at stream end, as with Envoy Gateway response cost. One request can push the counter over the limit, so the limit is "soft by one request".
  4. Cost varies by token type (input, output, cached, reasoning) and by model, so budgets should be in USD or weighted tokens.
  5. Client disconnects mid-stream still cost money. The gateway must charge partial usage.
- A minimum useful AI feature set for a new gateway is TPM limits, USD budgets per key or team, provider failover, and OTel GenAI metrics. Semantic caching and guardrails are second-tier, and vendors differ on them.
- MCP gateway features (server aggregation, per-tool authz, tool filtering) are becoming standard. **[SPECULATIVE]** Per-tool-call rate limits and agent-identity quotas become a core feature in 2027.

### Gaps
- Apigee AI and MCP features were not researched.
- Guardrails (prompt injection, PII) were not covered in primary sources here. Agent Router v1.0 lists only body redaction.
- No source compares streaming token-count accuracy across gateways.
- The Agent Router rename has one primary source (its own site) and one third party. The governance details were not verified.

## Q3. eBPF/XDP, Wasm plugins, Rust proxies, HTTP/3

### Takeaway
XDP and eBPF are proven for L4 packet-drop DDoS defense at Cloudflare scale. Exact token buckets in XDP are hard because of limited concurrency primitives. L7 per-key rate limiting stays in the proxy. Rust proxy frameworks (Pingora) include rate-limit building blocks.

### Cited Findings
- Cloudflare L4Drop (2018) uses XDP to drop attack packets in the NIC driver. One summary reports over 10 Mpps dropped per CPU, with about 10% CPU overhead in an 8 Mpps attack — [Cloudflare L4Drop](https://blog.cloudflare.com/l4drop-xdp-ebpf-based-ddos-mitigations/); [ebpf.io summary](https://ebpf.io/blog/cloudflare-replatforming-2/).
- Cloudflare says race-free token buckets were very hard to build in XDP because it lacks concurrency primitives. Its "rakelimit" project used an eBPF socket filter on a UDP socket instead — [Cloudflare rakelimit](https://blog.cloudflare.com/building-rakelimit).
- Programmable Flow Protection (Mar 2026) lets Magic Transit customers write their own eBPF programs to classify good and bad packets. Cloudflare runs those programs across its network — [Cloudflare blog](https://blog.cloudflare.com/programmable-flow-protection).
- Pingora's `pingora_limits` crate gives rate-limiting and thread-safe event-count estimation modules — [docs.rs pingora-limits](https://docs.rs/pingora-limits/0.8.0/src/pingora_limits/lib.rs.html). A third-party proxy (grapsus) builds local and Redis-backed distributed per-route and per-client limits on it — [grapsus rate_limit](https://docs.rs/grapsus-proxy/0.5.12/grapsus_proxy/rate_limit).
- A widely shared dev.to post claims Cloudflare's "2026 DDoS stack" uses Varnish 7 and "XDP 1.0". It does not match Cloudflare's own posts and is **unreliable** — [dev.to](https://dev.to/johalputt/how-we-built-cloudflares-2026-ddos-protection-with-varnish-70-and-xdp-10-3od).

### Inferences
- Practical layering for a new project:
  1. XDP/eBPF for coarse L4 drops (per-IP SYN or UDP floods), using approximate counters.
  2. A local in-proxy token bucket for fast checks.
  3. A global Redis-backed limiter for exact per-tenant quotas.
  Envoy Gateway's local-then-global model matches layers 2 and 3.
- **[SPECULATIVE]** Customer-programmable eBPF filters (as in Cloudflare PFP) point toward user-defined L4 policy as a product feature.

### Gaps
- Cilium rate-limiting and XDP features (bandwidth manager, L4 LB) were not covered by results.
- proxy-wasm plugin status 2024 to 2026 was not researched.
- River (the memory-safe reverse proxy built on Pingora) was not found in search. Its status is unknown.
- Linkerd2-proxy and HTTP/3/QUIC support across gateways were not researched.

## Q4. Adaptive limiting, abuse detection, OWASP, zero-trust, OpenTelemetry, platform engineering

### Takeaway
OWASP API4:2023 "Unrestricted Resource Consumption" frames rate limiting as one control among several. The others are payload size, timeouts, pagination caps, and per-operation cost (for example GraphQL batching). OpenTelemetry graduated in CNCF in May 2026 and is the default telemetry standard. Platform teams own more AI infrastructure.

### Cited Findings
- API4:2023 Unrestricted Resource Consumption renames API4:2019 "Lack of Resources and Rate Limiting". The vulnerability is the same — [Salt Security](https://salt.security/blog/api4-2023-unrestricted-resource-consumption); [OWASP API4:2023 (FR)](https://owasp.org/API-Security/editions/2023/fr/0xa4-unrestricted-resource-consumption/).
- Mitigations beyond request counts are timeouts, max payload sizes, execution caps, and pagination limits — [Barracuda](https://blog.barracuda.com/2023/06/05/owasp-top-10-api-security-risks-unrestricted-resource-consumption); [Akamai](https://www.akamai.com/glossary/what-is-unrestricted-resource-consumption).
- GraphQL batching can bundle hundreds of costly operations into one request and bypass per-request limits — [Radware](https://www.radware.com/blog/posts/unlimited-resources,-unlimited-damage-the-real-cos/).
- Token bucket (allows bursts) and leaky bucket (steady rate) are the common algorithms. Limits should differ by endpoint sensitivity and cost — [Rakuten SixthSense](https://sixthsense.rakuten.com/api-security/blog/owasp-api4-unrestricted-resource-consumption).
- CNCF announced OpenTelemetry's graduation on 21 May 2026 — [CNCF announcement](https://www.cncf.io/announcements/2026/05/21/cloud-native-computing-foundation-announces-opentelemetrys-graduation/).
- OTel semantic conventions are described as the base for AI-assisted anomaly detection. Many teams still run three observability stacks — [CNCF blog May 2026](https://www.cncf.io/blog/2026/05/06/the-tools-are-ready-so-why-are-most-cloud-native-teams-still-running-three-observability-stacks/).
- Agent Router v1.1 added OTel GenAI tracing — [v1.1 notes](https://aigateway.envoyproxy.io/release-notes/v1.1).
- CNCF Annual Survey (628 respondents, Sep 2025, published Jan 2026): 82% of container users run Kubernetes in production, and Kubernetes is the preferred platform for inference at scale — [CNCF survey PDF](https://www.linuxfoundation.org/hubfs/Research%20Reports/CNCF_Annual_Survey_Report_1.15.26.pdf); [CNCF blog](https://www.cncf.io/blog/2026/01/20/kubernetes-fuels-ai-growth-organizational-culture-remains-the-decisive-factor/).
- 28% of organizations have a dedicated platform engineering team. Platform ownership shapes AI infrastructure choices — [CNCF/SlashData Nov 2026](https://www.cncf.io/announcements/2026/11/10/cncf-and-slashdata-report-finds-platform-engineering-strategies-are-shaping-ai-infrastructure-adoption/).

### Inferences
- A new limiter should support weighted cost per request: per-route cost, GraphQL query cost, and LLM tokens. A single request counter is not enough. This maps directly to OWASP API4.
- Emit OTel metrics and traces natively, including the limiter decision, remaining quota, and the key, as span attributes. Use GenAI semantic conventions for LLM routes.
- **[SPECULATIVE]** Adaptive limits (limits that tighten from backend latency or error signals, like concurrency limiters) fit a project better than ML anomaly models. ML-driven bot detection stays mainly in vendor CDNs and WAFs.

### Gaps
- No primary sources were gathered on ML-driven adaptive rate limiting, bot detection, or zero-trust gateway patterns (SPIFFE, mTLS identity) for 2024 to 2026.
- No survey data was found on adoption of OTel GenAI semantic conventions.

## Q5. Market and analyst outlook, 2027 and beyond

### Takeaway
Gartner's 2026 Hype Cycle for APIs centres on GenAI, MCP, and agentic protocols. Gartner expects MCP and agent communication protocols to take longer to mature than GraphQL, which is expected to plateau within 2 years.

### Cited Findings
- Gartner Hype Cycle for APIs, 2025 (8 Jul 2025): the API space evolves "mostly around AI" — [Gartner abstract](https://www.gartner.com/en/documents/6694934); [Boomi summary](https://boomi.com/content/report/hype-cycle-apis-gartner/).
- Gartner Hype Cycle for APIs, 2026 (22 May 2026): generative AI, MCP, and agentic protocols are reshaping how APIs are created, managed, and secured — [Gartner abstract](https://www.gartner.com/en/documents/7898077).
- Per Apollo's summary of the 2026 Hype Cycle, GraphQL reaches the Plateau of Productivity in under 2 years, sooner than MCP, gRPC, and AI agent communication protocols. Gartner defines an AI gateway as a control point for routing requests — [Apollo blog, 29 Jul 2026](https://www.apollographql.com/blog/announcement/what-we-think-the-2026-gartner-hype-cycle-gets-right-about-graphql).
- Vendors moved fast into AI/MCP governance in 2026: Kong MCP Registry (Feb), Kong A2A (Apr), Envoy AI Gateway GA (Jun), and its move to the Agentic AI Foundation as Agent Router — sources above in Q2.

### Inferences
- **[SPECULATIVE] 2027 and beyond:**
  1. API gateways and AI gateways merge into one control plane with unified token, request, and USD quotas.
  2. Agent identity and per-tool quotas for MCP and A2A become first-class concepts.
  3. Gateway API adds standardized policy attachment for rate limits and auth.
  4. Programmable L4 filters (eBPF) and Wasm L7 extensions replace closed plugins.
  5. OTel GenAI conventions become the billing and audit source of truth.
- For a portfolio or new project, the most practical forward-looking differentiators are:
  1. Gateway API-native config.
  2. Weighted-cost global limiter with reserve-then-reconcile for streaming LLM tokens.
  3. Per-tenant USD budgets.
  4. Native OTel.
  5. An optional MCP route with per-tool limits.

### Gaps
- Full Gartner reports (Magic Quadrant for API Management 2025 and 2026, market sizes) were not accessible. Only abstracts and vendor summaries were read.
- No independent market-size figures for AI gateways were found.
