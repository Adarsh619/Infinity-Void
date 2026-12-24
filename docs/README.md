# Infinity Void documentation

Draft design set, 16 Dec 2026. Read in order:

| # | Doc | What's in it |
|---|---|---|
| 01 | [Overview (PRD)](01-overview.md) | Problem, goals with numbers, non-goals, open questions |
| 02 | [Architecture & design](02-architecture.md) | Limiter vs gateway, system diagram, request pipeline, data model, failure modes, roadmap |
| 03 | [Algorithms](03-algorithms.md) | Algorithm comparison, GCRA math, distributed state options, LLM token cost |
| 04 | [Tech stack & repo layout](04-tech-stack.md) | Every stack choice with the rejected alternative |
| 05 | [Pipelines](05-pipelines.md) | CI gates, signed releases, test pyramid |
| 06 | [Security & compliance](06-security-compliance.md) | STRIDE, privacy defaults, licence, CRA/AI Act |
| 07 | [Control plane API](07-api.md) | Endpoints with examples, roles, errors, settings of `ivcontrol` and of nodes |
| 08 | [Kubernetes](08-kubernetes.md) | Try the Helm chart, install it for production, operate it |

- **Run it:** see the Quick start in the [root README](../README.md#quick-start)
- **Start here:** [Step 1: Go setup, Go basics, repo foundation](guides/step-1-go-setup-and-foundation.md)
- **Plan:** [Phase 1: engine + gateway](superpowers/plans/2026-12-16-phase1-engine-and-gateway.md) (done)
- **Phase 2:** [design spec](superpowers/specs/2026-12-16-phase2-design.md) · [2a plan: API-key auth and hashed keys](superpowers/plans/2026-12-16-phase2a-auth-and-keys.md) (done) · [2b plan: hot reload and observability](superpowers/plans/2026-12-17-phase2b-reload-and-observability.md) (done) · [2c plan: hardening and IETF headers](superpowers/plans/2026-12-20-phase2c-hardening-and-headers.md) (done)
- **Phase 3:** [design spec](superpowers/specs/2026-12-20-phase3-ratelimitd-design.md) · [plan: `ratelimitd` for Envoy and shadow mode](superpowers/plans/2026-12-20-phase3-ratelimitd.md) (done)
- **Phase 4:** [design spec](superpowers/specs/2026-12-22-phase4-control-plane-design.md) · [4a plan: control plane store and admin API](superpowers/plans/2026-12-22-phase4a-control-plane-store-and-api.md) (done) · [4b plan: nodes follow the control plane](superpowers/plans/2026-12-22-phase4b-nodes-follow-control-plane.md) (done) · [4c plan: Kubernetes](superpowers/plans/2026-12-23-phase4c-kubernetes.md) (done; released as [`v0.1.0`](https://github.com/Adarsh619/Infinity-Void/releases/tag/v0.1.0))
- **Phase 5:** [design spec](superpowers/specs/2026-12-24-phase5-ai-gateway-design.md) · [5a plan: token limits for AI traffic](superpowers/plans/2026-12-24-phase5a-token-limits.md)
- **Research:** [full report](../reports/Distributed%20rate%20limiter%20gateway%20design.md), with raw notes in [`research_notes/`](../research_notes/)
- **Live tracking (Notion):** the Infinity Void project page, plus the Security, AI Legal and Project Docs checklists filtered by Project = Infinity Void
