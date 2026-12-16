# Tech Stack, Delivery Pipelines, Security and Legal/Compliance for an OSS Distributed Rate Limiter + API Gateway (late 2026)

Research date: 2026-12-16. Fifteen web searches were run, and their result pages were summarised. No full documents were fetched. Where a claim rests on secondary commentary, the notes say so. Jurisdiction tags: [EU], [US], [IN].

## Q1. Language trade-offs for high-performance proxies (Go, Rust, Java, C++)

### Takeaway
No credible head-to-head benchmark of Go, Rust (Pingora) and C++ (Envoy) proxies exists for 2025. Proxy performance depends heavily on the setup, so the team must run its own open-loop benchmark. Go has the strongest rate-limiter ecosystem (envoyproxy/ratelimit). Its GC overhead fell sharply with Green Tea, the default GC in Go 1.26. Rust/Pingora gives lower memory use and memory safety without GC, but its API is not yet stable and it has had request-smuggling CVEs.

### Cited Findings
- Envoy docs: no single QPS, latency or throughput figure can characterise a network proxy. Results depend on the setup. — [Envoy: how to benchmark](https://www.envoyproxy.io/docs/envoy/latest/faq/performance/how_to_benchmark_envoy)
- The zoxy benchmark harness compares HAProxy, nginx, Envoy and Pingora with the same round-robin policy and an open-loop ramp. Its README says the repo is a harness, not a result, because the load generator shares CPU with the proxy. — [zoxy-io/benchmark](https://github.com/zoxy-io/benchmark)
- Cloudflare reports that, under identical traffic, Pingora uses about 70% less CPU and 67% less memory than the nginx-based service it replaced. This figure is vendor-reported, via a secondary write-up. — [besthub.dev summary](https://www.besthub.dev/articles/why-cloudflare-dropped-nginx-for-the-new-pingora-proxy-5bd843730eef); [Cloudflare: open sourcing Pingora](https://blog.cloudflare.com/pingora-open-source)
- Pingora is an Apache-2.0 Rust *framework* (library and toolset), not a ready-made binary. Its API stability is not guaranteed. — [Cloudflare blog](https://blog.cloudflare.com/pingora-open-source); [InfoQ 2024](https://www.infoq.com/news/2024/03/cloudflare-open-sources-pingora)
- The `pingora-limits` crate counts in-flight events and estimates event rates in-process. It does not coordinate across nodes, as far as the sources show. — [docs.rs pingora-limits](https://docs.rs/crate/pingora-limits/0.8.1/source/src/lib.rs); [How Pingora keeps count](https://blog.cloudflare.com/how-pingora-keeps-count/)
- Cloudflare disclosed request-smuggling vulnerabilities in Pingora used as an ingress proxy. They are fixed in Pingora 0.8.0. — [Cloudflare blog tag: pingora](https://blog.cloudflare.com/tag/pingora/rss) (via search summary; affected range not verified)
- envoyproxy/ratelimit (Lyft origin) is a Go gRPC service with a Redis backend. It implements Envoy's v3 `rls.proto`, and Envoy calls it over gRPC. Envoy keeps no counters itself. Configuration is file/runtime-based. — [GitHub envoyproxy/ratelimit README](https://raw.githubusercontent.com/envoyproxy/ratelimit/f4e76690d9ce6590707ffd7d28c33a24b99302da/README.md); [Envoy global rate limiting](https://www.envoyproxy.io/docs/envoy/v1.6.0/intro/arch_overview/global_rate_limiting); [Redis with Envoy](https://redis.io/docs/latest/integrate/envoy/)
- Go 1.25 shipped the experimental "Green Tea" GC (`GOEXPERIMENT=greenteagc`). It cut GC time by about 10%, and by up to 40% on some workloads. Go 1.26 makes Green Tea the default, with a 10–40% GC-overhead reduction in GC-heavy programs. Newer amd64 CPUs (Ice Lake, Zen 4+) gain about 10% more from vector scanning. The opt-out `nogreenteagc` is expected to go in Go 1.27. — [Go blog: Green Tea](https://go.dev/blog/greenteagc); [Go 1.26 release notes](https://go.dev/doc/go1.26)
- The official Go material measures GC *CPU overhead*, not pause or tail latency. Claims of "steadier latency" come from third parties. — [Go blog](https://go.dev/blog/greenteagc); counterpoint: [dev.to "No, Go 1.26 did not make your service 40% faster"](https://dev.to/zmey56/no-go-126-did-not-make-your-service-40-faster-3a41)
- Anecdotal: Rust uses about 50 MB vs Go's about 200 MB on edge nodes. One team chose Go for an LLM proxy for ecosystem and productivity reasons. Both points are low-quality, single-author sources. — [dev.to Go vs Rust vs Python LLM proxy](https://dev.to/gauravdagde/we-evaluated-go-rust-and-python-for-our-llm-proxy-go-won-and-not-for-the-reason-youd-expect-4a2j); [dev.to Go vs Rust vs C++ reverse proxy on Mac](https://dev.to/kanywst/go-vs-rust-vs-c-deep-dive-into-reverse-proxy-performance-on-mac-pingoraenvoytraefiknginx-g40)
- A markaicode Envoy "benchmark" page had fabricated numbers that were later removed. Discount that site. — [markaicode](https://markaicode.com/benchmarks/envoy-production-benchmark-latency/)

### Inferences
- **Recommended default: Go** for the data plane and the rate-limit service. Reasons: Envoy RLS-compatible prior art (envoyproxy/ratelimit), Traefik/KrakenD/Tyk ecosystem precedent, fast onboarding, and Go 1.26 GC improvements. Use `net/http` + `httputil.ReverseProxy` over `fasthttp`. fasthttp is not net/http-compatible and lacks full HTTP/2, which matters for upstream desync (see Q4).
- **Rust/Pingora** is the choice if p99 memory footprint and memory safety without GC dominate. Cost: a steeper learning curve and Pingora API churn. A hybrid is viable: a Go control plane with a Rust data plane.
- **Java (Netty / Spring Cloud Gateway)** and **C++ (Envoy)**: use Envoy as a *front proxy* calling our RLS over gRPC rather than writing C++. Java adds JVM tuning cost for a small OSS team.
- Benchmark methodology: open-loop (wrk2 or k6 with constant-arrival-rate) on separate load-generator hosts, with HDR histograms for p50/p99/p999, as the zoxy README cautions.

### Gaps
- No primary-source benchmarks from 2025–2026 compare Go net/http vs fasthttp vs Pingora vs Envoy on identical hardware.
- Java Spring Cloud Gateway and Netty 2025 performance data was not researched for lack of tool budget.
- Hiring and learning-curve data (e.g., Stack Overflow survey 2025) was not retrieved.

## Q2. Storage: Redis vs Valkey vs Dragonfly vs KeyDB; config store; control plane

### Takeaway
Valkey (BSD-3, Linux Foundation) is the lowest-licence-risk Redis-protocol store for an OSS project. Redis 8 is back to an OSI licence via AGPLv3 in a tri-license, but AGPL is policy-restricted at many companies. Dragonfly is BSL (not OSI). KeyDB development has slowed. Code against the RESP protocol so that Redis, Valkey and Dragonfly are interchangeable.

### Cited Findings
- In May 2025, alongside Redis 8.0 GA, Redis added AGPLv3 as a third option next to RSALv2 and SSPLv1. — [InfoQ, May 2025](https://www.infoq.com/news/2025/05/redis-agpl-license); [The Register, 2025-05-01](https://www.theregister.com/2025/05/01/redis_returns_to_open_source/)
- Valkey was forked from Redis 7.2.4 under the Linux Foundation and is BSD-3-Clause. — [AWS: Compare Redis OSS and Valkey](https://aws.amazon.com/elasticache/redis/resources/); [Redis: what is Valkey](https://redis.io/blog/what-is-valkey/)
- Redis 8 bundles search, JSON and vector sets into its core. Valkey ships some of these as separate modules. — [encore.dev, Nov 2026](https://encore.dev/articles/valkey-vs-redis)
- Percona (December 2025, vendor view) counts about 80 Valkey PRs per month vs about 42 for Redis in 2025. — [Percona: community erosion](https://www.percona.com/blog/community-erosion-post-license-change-quantifying-the-power-of-open-source/)
- Valkey 8.0 added I/O threading (not a fully multithreaded engine) and improved memory efficiency. Valkey 8.1 brought further performance gains. — [InfoQ Valkey 8.0](https://www.infoq.com/news/2024/10/valkey-80-memory-efficiency); [The New Stack Valkey 8.1](https://thenewstack.io/valkey-8-1s-performance-gains-disrupt-in-memory-databases/)
- Dragonfly uses BSL 1.1, which is not OSI-approved and forbids offering it as a managed service. It converts to Apache-2.0 in 2029, per secondary sources. Vendor benchmarks show Dragonfly ahead on multi-core throughput, and other summaries show Valkey ahead on pipelined workloads. — [Dragonfly: Redis 8.0 vs Valkey 8.1 (vendor)](https://dragonflydb.io/blog/redis-8-0-vs-valkey-8-1-a-technical-comparison); [singhajit.com comparison](https://singhajit.com/redis-vs-dragonflydb-vs-keydb/)
- KeyDB development slowed after Snap acquired it in 2022. This is secondary and unverified against GitHub activity. — [elest.io](https://blog.elest.io/valkey-vs-redis-vs-keydb-which-in-memory-store-after-the-license-change/); [devopsboys 2026](https://devopsboys.com/blog/redis-vs-dragonfly-vs-keydb-2026)

### Inferences
- **Counters:** Valkey 8.x (Cluster mode) as the default, with Redis 8 and Dragonfly as test-matrix targets. Atomic Lua/`FCALL` scripts implement token bucket / GCRA / sliding-window. Use hash tags (`{tenant}`) to keep multi-key scripts on one slot.
- **Config / control plane:** Postgres for durable policy CRUD and audit, plus a gRPC/protobuf control-plane API (xDS-like push or watch). etcd only if leader election / watch semantics are needed without Postgres LISTEN/NOTIFY. Reuse Envoy `rls.proto` v3 for the data-plane-to-limiter RPC so that Envoy and Istio users can plug in.
- Client library: `valkey-go` or `go-redis` (both RESP-compatible). Choosing the license-clean Valkey avoids AGPL "network use" questions for downstream adopters.

### Gaps
- No primary benchmark for Valkey 8.1/9.0 vs Redis 8.x vs Dragonfly on rate-limit-style workloads (INCR + EXPIRE, Lua). A Valkey 9.0 release was mentioned but its details were not retrieved.
- etcd vs Postgres control-plane trade-offs were not researched with sources.

## Q3. Infra and pipelines: local dev, Kubernetes, CI security, testing, observability

### Takeaway
GitHub Artifact Attestations alone reach SLSA v1.0 Build L2. Build L3 needs a reusable workflow that isolates signing from the build. Keyless Sigstore signing via the Actions OIDC token removes long-lived keys. OpenSSF Scorecard checks (Pinned-Dependencies, Token-Permissions, Branch-Protection, Dangerous-Workflow) give a concrete CI hardening target.

### Cited Findings
- GitHub artifact attestations alone provide SLSA v1.0 Build Level 2. Reusable workflows that isolate the build from the calling workflow can meet Build L3. — [GitHub Docs: artifact attestations](https://docs.github.com/en/actions/concepts/security/artifact-attestations); [GitHub blog: reach SLSA L3](https://github.blog/enterprise-software/devsecops/enhance-build-security-and-reach-slsa-level-3-with-github-artifact-attestations/)
- On GitHub Free, Pro or Team plans, artifact attestations work only for public repos. — [GitHub Docs](https://docs.github.com/actions/security-guides/using-artifact-attestations-to-establish-provenance-for-builds)
- The slsa-github-generator reusable workflows are "not sufficient" alone for all Build L3 requirements. — [slsa-github-generator](https://github.com/sgammon/slsa-github-generator)
- Fulcio exchanges a GitHub Actions OIDC token for a short-lived cosign certificate (keyless). Signatures are logged in the Rekor transparency log. — [GitHub blog 2022: SLSA 3 for Go](https://github.blog/2022-04-07-slsa-3-compliance-with-github-actions/)
- SLSA v1.1 spec: [slsa.dev/spec/v1.1](https://slsa.dev/spec/v1.1/onepage). GitHub docs still reference v1.0, and no official v1.1-to-GitHub mapping was found.
- OpenSSF Scorecard checks include Pinned-Dependencies (hash-pin Actions, Dockerfiles, scripts; Medium), Token-Permissions (read-only default `GITHUB_TOKEN`; High), Branch-Protection (High) and Dangerous-Workflow (Critical). — [scorecard.dev](https://scorecard.dev/); [ossf/scorecard checks.md](https://redirect.github.com/ossf/scorecard/blob/main/docs/checks.md)

### Inferences (proposed pipeline; tools named are standard, not individually sourced)
- **Local:** Docker Compose (gateway, limiter, Valkey cluster, Postgres, OTel Collector, Prometheus, Grafana, Tempo/Jaeger, toxiproxy).
- **Deploy:** Kubernetes + Helm chart. Use a PodDisruptionBudget, HPA on RPS, and a NetworkPolicy so that only the gateway reaches Valkey.
- **CI (GitHub Actions) PR gate:** `golangci-lint`, `go vet`, `go test -race`, native Go fuzzing (`go test -fuzz`) on header and limit-key parsers, `govulncheck`, CodeQL, Trivy or Grype image scan, license scan, DCO check.
- **Release:** multi-arch image built by `ko` or `docker buildx`, with an SBOM (Syft, SPDX/CycloneDX) attached. Sign with keyless `cosign sign` and attach the attestation with `actions/attest-build-provenance` from a reusable workflow (L3 path). Renovate or Dependabot with hash-pinned Actions, plus the Scorecard Action.
- **Perf/chaos:** k6 (constant-arrival-rate) and vegeta/wrk2 for HTTP, ghz for gRPC RLS. Use toxiproxy to inject Valkey latency and partitions, then verify the fail-open/fail-closed policy.
- **Observability:** OpenTelemetry SDK (traces, metrics) to an OTel Collector, then Prometheus (RED metrics plus `ratelimit_decisions_total{result}`), Tempo/Jaeger, and Grafana dashboards.
- Keep the repo public so free-tier artifact attestations work.

### Gaps
- No sources were fetched for k6/vegeta/ghz/toxiproxy, OTel or Helm specifics. They are mature, widely used tools, but no 2025–2026 citations are included.
- Scorecard risk weights should be confirmed in the official `checks.md`.

## Q4. Security checklist

### Takeaway
A rate limiter directly addresses OWASP API4:2023 (Unrestricted Resource Consumption). As a reverse proxy, the gateway's biggest protocol risk is HTTP/1.1 desync / request smuggling. 2025 research says HTTP/1.1 *upstream* is the danger even with HTTP/2 on the client side. Hashed API keys and IPs in Redis are pseudonymised data, not anonymous.

### Cited Findings
- OWASP API Security Top 10 2023: API4:2023 is Unrestricted Resource Consumption, formerly "Lack of Resources and Rate Limiting" (2019). Mitigations: per-client rate limits and call caps, payload size limits, and container resource limits. — [OWASP API Security Project](https://owasp.org/projects/api-security-project); [Rapid7](https://www.rapid7.com/blog/post/2023/06/08/owasp-top-10-api-security-risks-2023/); [Palo Alto](https://www.paloaltonetworks.com/blog/cloud-security/demystifying-api-security); [Cloudflare explainer](https://www.cloudflare.com/learning/security/api/owasp-api-security-top-10)
- PortSwigger "HTTP/1.1 Must Die" (James Kettle, Black Hat USA 2025): the worst desync is on reverse-proxy-to-origin HTTP/1.1 connections. Client-side HTTP/2 with HTTP/1.1 upstream is still unsafe, and TLS does not fix it. New classes are 0.CL and Expect-based desync (e.g., CVE-2025-32094). Interim advice: strict request validation and normalisation, and consider disabling upstream connection reuse. — [PortSwigger research](https://portswigger.net/research/http1-must-die); [http1mustdie.com](https://http1mustdie.com/); [Black Hat whitepaper](https://i.blackhat.com/BH-USA-25/Presentations/US-25-Kettle-HTTP1-Must-Die-The-Desync-Endgame-wp.pdf)
- nginx gained HTTP/2-to-backend support only in late 2025. Apache's was still experimental. — [agwa.name](https://www.agwa.name/blog/post/fastcgi_is_the_better_protocol_for_reverse_proxies)
- Pingora had request-smuggling bugs when used as ingress, fixed in 0.8.0. This is real-world evidence for the threat. — [Cloudflare blog tag](https://blog.cloudflare.com/tag/pingora/rss)
- EDPB Guidelines 01/2025 on Pseudonymisation: hashed data may still be personal data depending on context. — [EDPB news](https://edpb.europa.eu/news/news/2025/edpb-adopts-pseudonymisation-guidelines-and-paves-way-improve-cooperation_en); [Eversheds summary](https://www.eversheds-sutherland.com/en/global/insights/new-edpb-guidelines-on-pseudonymization)
- OpenSSF Scorecard as a supply-chain baseline (see Q3). — [scorecard.dev](https://scorecard.dev/)

### Inferences (checklist)
- [ ] **API4 / rate limiting:** per-key, per-IP and per-route limits. Global body-size, header-count/size and timeout caps. Limit before auth to stop credential stuffing (API2).
- [ ] **Desync:** reject ambiguous `Content-Length` + `Transfer-Encoding`, obs-fold, and bare CR/LF in headers. Normalise `Expect`. Prefer HTTP/2 or h2c upstream. Make connection reuse configurable. Add fuzz tests and a smuggling regression suite.
- [ ] **Header injection:** strip and overwrite `X-Forwarded-*` and `Forwarded` from untrusted hops. Use a trusted-proxy CIDR list for the client IP; otherwise IP-based limits can be spoofed.
- [ ] **SSRF (API7):** routes come only from the control plane. Block link-local and metadata IPs (169.254.169.254) and loopback in dynamic upstreams. No user-controlled upstream URLs.
- [ ] **TLS:** TLS 1.3 by default (1.2 opt-in). mTLS between gateway, limiter and control plane. Short-lived certs via cert-manager or SPIFFE.
- [ ] **Secrets:** K8s Secrets via External Secrets / Vault. No secrets in Helm values. Valkey ACLs + TLS.
- [ ] **Key hashing in Redis:** store `HMAC-SHA-256(secret_pepper, api_key)`, never raw keys or plain SHA-1. Treat hashed IPs as pseudonymised personal data (EDPB). Truncate IPs (/24 for IPv4, /48–/64 for IPv6) where exact identity is not needed. *Note: this matches the user's repo-creation choice. GitHub's SHA-256 object format is a separate, git-level setting and is unrelated to application key hashing. SHA-256 repos still have limited tooling and hosting interop.*
- [ ] **Threat model:** STRIDE per component (gateway, RLS, Valkey, control plane, admin API), kept in `docs/threat-model.md`.
- [ ] **Disclosure:** `SECURITY.md` with GitHub Private Vulnerability Reporting, a 90-day embargo, and CVE via the GitHub CNA. This also prepares for CRA Article 14-style reporting (Q5).
- [ ] **Supply chain:** Scorecard ≥ 7, hash-pinned Actions, least-privilege `permissions:`, signed releases, SBOM.

### Gaps
- STRIDE, OWASP Cheat Sheets and the SECURITY.md template were not fetched. OWASP API Top 10 items other than API4 were not verified individually (API7 = SSRF and API2 = Broken Authentication come from general knowledge).
- The Pingora advisory's affected-version range was not verified.

## Q5. Legal / compliance

### Takeaway
Use **Apache-2.0** (express patent grant, Envoy/Pingora/K8s ecosystem norm) with a **DCO**, not a CLA. IPs and API keys in logs are personal data in the EU under the relative-identifiability test (Breyer 2016, refined by EDPS v SRB 2025), so set short retention. The EU CRA's Article 14 reporting for manufacturers started on 11 Sep 2026. OSS-steward obligations appear to start on 11 Dec 2027. A non-commercial hobby project is likely out of scope, but that changes if it is monetised. Purely AI-generated code is not copyrightable in the US. Adopt a kernel-style "Assisted-by" disclosure policy. The EU AI Act matters only if ML-based limiting is added, and even then it is unlikely to be high-risk.

### Cited Findings
**Licensing [global]**
- Apache-2.0 Section 2: each contributor grants an irrevocable patent license for claims its contribution necessarily infringes. The license terminates if the licensee sues alleging patent infringement by the Work. — [Interoperable Europe: Apache 2.0 text](https://interoperable-europe.ec.europa.eu/licence/apache-license-version-20); [Apache License FAQ](https://www-previous.staged.apache.org/foundation/license-faq.html)
- MIT has no express patent grant; Apache-2.0 gives recipients an express one. This is a secondary source. — [socket.dev glossary](https://socket.dev/glossary/apache-license-2-0)
- Pingora is Apache-2.0. — [Cloudflare blog](https://blog.cloudflare.com/pingora-open-source)
- Dependency licences: Valkey BSD-3 (compatible). Redis 8 AGPLv3/SSPL/RSAL (avoid vendoring or linking). Dragonfly BSL (not OSI). — see Q2 sources.

**Contributions and AI-assisted code [US, project policy]**
- US Copyright Office, Part 2 report (29 Jan 2025): works generated solely by AI are not copyrightable. AI used as an assistive tool, or AI material inside a larger human work, does not bar protection. Human selection, arrangement or modification can be protected, decided case by case. The Office did not recommend changing the law. Part 3 (training) was released in pre-publication form on 9 May 2025. — [copyright.gov NewsNet 1060](https://copyright.gov/newsnet/2025/1060.html); [copyright.gov/ai](https://copyright.gov/ai/); [LoC blog](https://blogs.loc.gov/copyright/2025/02/inside-the-copyright-offices-report-copyright-and-artificial-intelligence-part-2-copyrightability/); [Sidley](https://datamatters.sidley.com/2025/02/07/u-s-copyright-office-issues-report-on-artificial-intelligence-and-copyrightability/)
- Linux kernel "AI Coding Assistants" policy (shipped with Linux 7.0): AI agents MUST NOT add `Signed-off-by`, because only humans can certify the DCO. The human submitter reviews the code, ensures licence compliance and takes full responsibility. AI involvement is disclosed with an `Assisted-by: AGENT_NAME:MODEL_VERSION` tag. — [kernel.org coding-assistants](https://kernel.org/doc/html/latest/process/coding-assistants.html); [Tom's Hardware](https://www.tomshardware.com/software/linux/linux-lays-down-the-law-on-ai-generated-code-yes-to-copilot-no-to-ai-slop-and-humans-take-the-fall-for-mistakes-after-months-of-fierce-debate-torvalds-and-maintainers-come-to-an-agreement)

**Privacy: IPs and API keys in logs**
- [EU] CJEU *Breyer* (C-582/14, 19 Oct 2016): a dynamic IP address is personal data for a website operator that has legal means to obtain identifying information from a third party such as an ISP. The case also recognised a legitimate interest in processing to keep websites functional, which is relevant to security and rate-limit logging. — [CJEU judgment PDF](https://collab.dpa.gr/wp-content/uploads/2023/07/CJEU_C-582.14-Breyer_en.pdf); [Bird & Bird](https://twobirds.com/en/insights/2016/global/cjeu-decision-on-dynamic-ip-addresses-touches-fundamental-dp-law-questions); [Inside Privacy](https://www.insideprivacy.com/international/cjeu-confirms-dynamic-ip-addresses-to-be-personal-data/)
- [EU] CJEU *EDPS v SRB* (C-413/23 P, 4 Sep 2025): pseudonymised data is not personal data "in all cases and for every person". Identifiability is judged from the perspective of the holder, which extends Breyer's relative approach. — [Clifford Chance](https://www.cliffordchance.com/insights/resources/blogs/talking-tech/en/articles/2025/09/pseudonymized-data-after-edps-v-srb.html); [Garrigues](https://www.garrigues.com/en_GB/new/pseudonymized-data-personal-data-key-points-following-european-court-justices-judgment-edps-v); [heise](https://heise.de/-10632820)
- [EU] The EDPB pseudonymisation guidelines (01/2025) take a stricter line, treating hashed or pseudonymised data as generally personal. Commentators question whether this aligns with CJEU case law. — [Eversheds](https://www.eversheds-sutherland.com/en/global/insights/new-edpb-guidelines-on-pseudonymization)
- [IN] DPDP Rules 2025 were notified on 13 Nov 2025 (PIB says 14 Nov), with an 18-month phased rollout. Rules 1, 2 and 17–21 (Data Protection Board) apply immediately. Rule 4 (Consent Managers) applies from 13 Nov 2026. Substantive fiduciary obligations (Rules 3, 5–16, 22, 23: notice, security safeguards, breach notification, retention/erasure) apply from 13 May 2027. — [PIB explainer PDF](https://static.pib.gov.in/WriteReadData/specificdocs/documents/2025/nov/doc20251117695301.pdf); [YourStory](https://yourstory.com/2025/11/digital-personal-data-protection-dpdp-rules-2025-rollout-over-18-months); [Baker Botts](https://ourtake.bakerbotts.com/post/102lund/india-notifies-final-rules-for-digital-data-protection-act); [Mondaq](https://www.mondaq.com/india/data-protection/1708434/operationalising-indias-data-protection-regime-analysing-the-newly-notified-dpdp-rules-2025)

**EU Cyber Resilience Act [EU]**
- Article 14 reporting of actively exploited vulnerabilities and severe incidents (via ENISA's Single Reporting Platform) applies to manufacturers from 11 Sep 2026. Essential requirements and the remaining obligations apply from 11 Dec 2027. Reporting breaches can draw fines of up to €15M or 2.5% of worldwide turnover. — [Travers Smith](https://www.traverssmith.com/knowledge/knowledge-container/the-eu-cyber-resilience-acts-vulnerability-and-incident-reporting-requirements-are-now-live/); [CSA research note](https://labs.cloudsecurityalliance.org/research/csa-research-note-eu-cra-reporting-deadline-20260903-csa-sty/); [Orrick, Sep 2026](https://www.orrick.com/en/Insights/2026/09/EU-Cyber-Resilience-Act-New-Guidance-Clarifies-Scope-Reporting)
- Open-source *steward* reporting (Art. 24(3)) applies from 11 Dec 2027, per the Commission/ENISA position and an ENISA SRP FAQ revised on 9 Sep 2026. Older sources (Patchstack, TechTarget) said Sep 2026. This conflict is resolved in favour of Dec 2027 by the newer secondary sources. ENISA's FAQ was not verified directly. — [anwalt.de](https://www.anwalt.de/rechtstipps/cyber-resilience-act-reporting-for-open-source-software-stewards-11-september-2026-or-11-december-2027-282162.html); [Goodwin, Sep 2026](https://www.goodwinlaw.com/en/insights/publications/2026/09/alerts-lifesciences-technology-preparing-for-eu-cyber-resilience-act); contra [TechTarget](https://www.techtarget.com/cybersecurity/feature/EU-Cyber-Resilience-Act-reporting-What-CISOs-need-to-know)
- FOSS placed on the market in the course of a commercial activity can make the responsible entity a *manufacturer* with full obligations. — [Goodwin](https://www.goodwinlaw.com/en/insights/publications/2026/09/alerts-lifesciences-technology-preparing-for-eu-cyber-resilience-act); [GitHub blog: EU software legislation](https://github.blog/open-source/maintainers/what-the-eus-new-software-legislation-means-for-developers/); [Linux Foundation OSPO/CRA](https://www.linuxfoundation.org/blog/how-ospos-are-preparing-organizations-for-the-eu-cyber-resilience-act)

**EU AI Act [EU]**
- Digital Omnibus on AI: standalone Annex III high-risk obligations move from 2 Aug 2026 to 2 Dec 2027. Annex I embedded high-risk obligations move from 2 Aug 2027 to 2 Aug 2028. Most transparency obligations remain. A regulation was dated 8 Jul 2026, and Orrick (29 Jul 2026) reports it in force. Check the Official Journal entry. — [Gibson Dunn](https://www.gibsondunn.com/eu-ai-act-omnibus-agreement); [Orrick, Jul 2026](https://www.orrick.com/ja-JP/Insights/2026/07/EU-AI-Act-Update-Digital-Omnibus-Finalizes-8-Compliance-Changes); [EP legislative train](https://www.europarl.europa.eu/legislative-train/package-digital-package/file-digital-omnibus-on-ai); [Euronews](https://www.euronews.com/2025/11/19/european-commission-delays-full-implementation-of-ai-act-to-2027)

### Inferences (compliance checklist)
- [ ] **LICENSE = Apache-2.0** plus a `NOTICE` file. CI licence scan allow-list: MIT, BSD, Apache, ISC, MPL-2.0 (file-level). Deny AGPL, SSPL and BSL in linked deps.
- [ ] **DCO** (`Signed-off-by`, enforced by the DCO GitHub App) rather than a CLA. A DCO adds less friction, and Apache-2.0 §5 already covers inbound=outbound. A CLA is only needed if a future relicense or commercial dual-licence is planned.
- [ ] **AI_POLICY.md / CONTRIBUTING:** AI-assisted contributions are allowed. Humans sign off and take responsibility. Disclose AI help with `Assisted-by:` or `Co-Authored-By:` trailers. No pasting of code with unknown licences. Reviewers apply the same bar. Note: purely AI-generated portions may lack US copyright, but this does not invalidate the project licence over the human-authored whole.
- [ ] **Privacy by design** [EU/US/IN]: a configurable log redaction mode (raw / truncated / HMAC'd IP). Never log raw API keys; log only a key ID or prefix. Default access-log retention ≤ 30 days, with counters TTL'd to the window. Document the legal basis (GDPR Art. 6(1)(f) legitimate interest, security) in a `PRIVACY.md` for operators. The project itself is software, so **deployers** are the controllers/fiduciaries. Ship defaults that make GDPR, CCPA/CPRA (IP = personal information) and DPDP (security safeguards, breach notice, erasure from May 2027) easy.
- [ ] **CRA readiness:** a non-commercial OSS project is likely out of scope or at most steward-adjacent. Still adopt steward-style hygiene now: SECURITY.md, a vuln-handling process, SBOM per release, signed artifacts, and support periods stated in `SUPPORT.md`. If a company monetises it (paid support or SaaS), re-assess manufacturer status. Manufacturer Article 14 reporting is already live.
- [ ] **EU AI Act:** a rules-based limiter is not an AI system. If ML anomaly-based limiting is added, it is likely a minimal-risk system. Keep a model card and human-override switch, and avoid profiling natural persons. Re-check if the system is used for access to essential services.

### Gaps
- No US CCPA/CPRA source was fetched on IP addresses as "personal information". This is stated from general knowledge only.
- The CRA's "open-source software steward" definition and the Commission's 2026 guidance text were not read directly.
- No primary source for DCO vs CLA (developercertificate.org) was retrieved.
- GPAI obligations (from 2 Aug 2025) were not confirmed via search. They are only relevant if the project ships a general-purpose model, which it will not.
- No India-specific case law exists on whether IP addresses are personal data. DPDP defines personal data broadly as data about an identifiable individual, but no source was retrieved.
