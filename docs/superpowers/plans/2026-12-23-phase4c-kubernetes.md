# Phase 4c: Kubernetes — Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** install the whole system on Kubernetes with one Helm chart and a published, verifiable image.

**Architecture:**
- The programs learn what Kubernetes needs: a health listener that is up before the first config, TLS certificates that renew without a restart, and Valkey with a password and TLS.
- A release workflow builds one multi-platform image and packages the chart when the owner pushes a tag.
- The chart takes secrets only by name. CI renders it in many variants, and installs it on `kind`.

**Tech Stack:**
- Go 1.27.5 standard library, `go-redis` v9 (already used)
- Helm 4.3.3 (chart `apiVersion: v2`), kind 0.33.0 with Kubernetes 1.37.0, kubeconform 0.8.0
- GitHub Actions, GHCR, GitHub artifact attestations, Trivy

**Spec:** [`docs/superpowers/specs/2026-12-22-phase4-control-plane-design.md`](../specs/2026-12-22-phase4-control-plane-design.md), section "4c: Kubernetes". Behaviours are cited as "B<n>", assumptions as "A<n>".

## Global Constraints

- **Owner rules:** ask before every commit, push and merge. One branch and one PR per task. Merge only when the PR is `CLEAN`.
- **Publishing:** nothing is pushed to GHCR and no tag is created without the owner. The owner pushes the release tag.
- **TDD:** write the failing test first and watch it fail. For the chart, that is a render test or a `kind` test.
- **Existing setups don't change:** every new flag and variable is off by default. Compose behaves as before.
- **Secrets:** the Valkey password never appears in a log or an error. The chart never renders a secret value (B47).
- **Actions** are pinned by commit SHA with the version in a comment. Verified on 23 Dec 2026:

  | Action | Version | Commit |
  |---|---|---|
  | `docker/setup-buildx-action` | v4.4.1 | `f87e5991a6d7451dcb8d9637bfbc97413f497069` |
  | `docker/build-push-action` | v7.4.0 | `c3c9e263c25d99ce0380d002d59b67737d91b0dc` |
  | `docker/login-action` | v4.8.0 | `8aa5831fb8d48d8f76594c7ddde61ae58019f550` |
  | `actions/attest` | v4.2.2 | `1e69f48acb82d1966a394da916b4c1698aa569d6` |
  | `azure/setup-helm` | v5.1.0 | `2f5e7bc67f1f9972ab16657bb795f36d8f04de0e` |
  | `helm/kind-action` | v1.15.2 | `ea822c7bf1874f08e5a491df991c228edffc3376` |

- **Permissions** are granted per job. Only the publishing job gets write access (B44).
- **kind node image:** `kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5`.

## Review Focus

1. **A pod waits for its first config.** Kubernetes must neither restart it nor send it traffic, for however long it waits. Tests: `TestHealthListener` in Task 1 and "first config" in Task 5.
2. **Connecting to Valkey takes longer than `store_timeout`,** which is normal with TLS to another zone. The connection must still be made; otherwise every limit silently fails open for good. Test: `TestSlowHandshake` in Task 2.
3. **A rolling update or a scale-down under load.** No request fails. Test: "rolling update" in Task 5.
4. **A missing or misspelled setting.** The chart fails with a message that names it, instead of installing something that crash-loops or runs unprotected. Test: `TestChartRefuses` in Task 4.
5. **A tag pushed by mistake,** from a branch or with the wrong version. The release fails before it publishes anything. Test: `check-release.sh` cases in Task 3.

---

### Task 1: Health listener and renewed certificates

**Files:**
- Create: `internal/health/health.go`, `internal/health/health_test.go`, `cmd/ivcontrol/cert.go`, `cmd/ivcontrol/cert_test.go`
- Modify: `cmd/gateway/main.go`, `cmd/gateway/control_test.go`, `cmd/ratelimitd/main.go`, `cmd/ratelimitd/control_test.go`, `cmd/ivcontrol/main.go`

**Interfaces:**
- Produces:
  ```go
  package health

  // Start serves /healthz and /readyz on addr. addr "" does nothing; every method of the result still works.
  // Not ready until Ready is called; the reason is then "waiting for a config".
  func Start(addr string) (*Server, error)
  func (s *Server) Ready()                 // /readyz = 200
  func (s *Server) NotReady(reason string) // /readyz = 503 with reason
  func (s *Server) Close() error
  ```
  ```go
  package main // ivcontrol

  // certReloader's Get is a tls.Config.GetCertificate that reads the files again at most once per interval.
  func newCertReloader(certFile, keyFile string, interval time.Duration, log *slog.Logger) (*certReloader, error)
  func (c *certReloader) Get(*tls.ClientHelloInfo) (*tls.Certificate, error)
  ```

- [ ] **Step 1: Write the failing tests:**
  - `TestStart`: the three states of B38, `Start("")`, and an address that is taken returns an error at once.
  - `TestHealthListener` in both programs, against `nodetest`:
    - With no snapshot, `/healthz` is 200 (B38) and `/readyz` is 503.
    - After `Publish`, `/readyz` turns 200, and the program's own port answers by then.
    - With an in-flight request holding the drain open, `/readyz` is 503 again and `/healthz` still 200.
    - In file mode, `/readyz` is 200 once the program serves.
  - `TestCertReloader` (B39):
    - A replaced pair is served after the interval, and not before.
    - A broken or half-written pair is logged once per interval, without the key, and the old one stays in use.
    - 50 parallel handshakes pass the race detector.
- [ ] **Step 2:** Run `go test ./internal/health/ ./cmd/...`. Expected: FAIL (undefined names).
- [ ] **Step 3: Implement.**
  - Both programs get `-health-listen`. The listener opens before `Syncer.Start`, and closes last, after the drain.
  - `Ready` is called only once the program's listeners are bound. In the gateway that means `net.Listen` first, then `Serve`.
  - `ivcontrol` uses the reloader with an interval of one minute.
- [ ] **Step 4:** Run `go test ./...`, the Linux `-race` run for the changed packages with `-tags=integration`, and `golangci-lint run`. Expected: PASS and 0 issues.
- [ ] **Step 5:** Ask, then commit: `feat: health listener for nodes, renewed certificates in ivcontrol`

### Task 2: Valkey with a password and TLS

**Files:**
- Modify: `internal/limiter/valkey/valkey.go`, `internal/limiter/valkey/valkey_test.go`, `internal/limiter/valkey/integration_test.go`, `cmd/gateway/main.go`, `cmd/ratelimitd/main.go`, `docs/06-security-compliance.md`

**Interfaces:**
- Produces:
  ```go
  package valkey

  // Auth is how to log in to Valkey. The zero value is a plain connection without a password.
  type Auth struct {
      Username, Password string
      TLS                bool
  }
  // AuthFromEnv reads the B40 variables. Its errors never contain a value.
  func AuthFromEnv() (Auth, error)
  func NewClient(addr string, auth Auth, onDialError func(error)) *redis.Client
  ```

- [ ] **Step 1: Write the failing tests:**
  - `TestAuthFromEnv`: the table of B40, including `IV_VALKEY_TLS=yes` and a username without a password, which are errors.
  - `TestPassword`, with miniredis: the right password works; a wrong or missing one gives a store error that doesn't contain the password.
  - `TestTLS`: a TLS server with a certificate for its host name works when its authority is trusted. An unknown authority and a wrong host name are refused, and the reason reaches `onDialError`.
  - `TestSlowHandshake`: a server that takes 200ms for the TLS handshake, with a store timeout of 5ms. The first calls time out, and within 3 seconds calls succeed.
  - `TestValkeyPassword` (tag `integration`): the same against the real Valkey, with a user made by `ACL SETUSER` that has only the permissions the script needs. The needed permissions go into the docs.
- [ ] **Step 2:** Run `go test ./internal/limiter/valkey/`. Expected: FAIL (undefined names).
- [ ] **Step 3: Implement.** The TLS server name is the host in `valkey_addr`. `TestSlowHandshake` decides how: if `go-redis` ends the handshake with the caller's context, connect in the background with `DialTimeout` instead.
- [ ] **Step 4:** Run `go test ./...`, the integration tests, the Linux `-race` run for the package, and `golangci-lint run`. Expected: PASS and 0 issues.
- [ ] **Step 5:** Ask, then commit: `feat(valkey): password and TLS`

### Task 3: Image build, scan and release workflow

**Files:**
- Create: `.github/workflows/release.yml`, `.github/scripts/check-release.sh`, `.github/scripts/check-release_test.sh`, `deploy/helm/infinity-void/Chart.yaml` (name, `version: 0.1.0`, `appVersion: 0.1.0`)
- Modify: `Dockerfile`, `.github/workflows/ci.yml`, `docs/05-pipelines.md`

- [ ] **Step 1: Write the failing test.** `check-release_test.sh` creates throwaway Git repositories and expects `check-release.sh <tag>` to accept `v0.1.0` on `main` with a matching chart, and to refuse (B41): a commit that isn't on `main`, another `version`, another `appVersion`, and `v0.1`.
- [ ] **Step 2:** Run it. Expected: FAIL (no such script).
- [ ] **Step 3: Implement the script,** then the workflow:
  - Job `check`: the script. Read-only.
  - Job `publish` (B42): needs `check`, environment `release`, permissions `contents: write`, `packages: write`, `id-token: write`, `attestations: write`. In this order:
    1. Stop if the image or chart version already exists (B43).
    2. Build and push both platforms with an SBOM.
    3. Write the digest into the chart's `values.yaml`, then package and push the chart.
    4. Attest the image and the chart by digest.
    5. Create the GitHub Release as the last step.
- [ ] **Step 4: Dockerfile.** Build on `$BUILDPLATFORM` and cross-compile with `GOOS` and `GOARCH`, so no emulation is needed. Add the OCI labels for source, revision, version and licence.
- [ ] **Step 5: CI job `image`:** build `linux/amd64`, scan it with the Trivy image pinned by digest (`--severity HIGH,CRITICAL --ignore-unfixed --exit-code 1`), and build `linux/arm64` without running it (B45). No secrets, `contents: read`. Before pinning, check the Trivy version against the advisory GHSA-69fq-xp46-6x23: 0.69.4 was malicious.
- [ ] **Step 6:** Verify: the script tests pass, `docker buildx build --platform linux/amd64,linux/arm64 .` works locally, the arm64 binaries are `aarch64`, the Compose stack still builds, and both e2e suites pass. CI also runs `go vet -tags=integration,e2e,e2econtrol ./...`, which closes a gap from 4b.
- [ ] **Step 7:** Ask, then commit: `ci: build and scan the image, release workflow`

### Task 4: The chart

**Files:**
- Create under `deploy/helm/infinity-void/`:
  - `values.yaml`, `values.schema.json`, `README.md`, `.helmignore`
  - `templates/`: `_helpers.tpl`, `gateway.yaml`, `ratelimitd.yaml`, `ivcontrol.yaml`, `networkpolicies.yaml`, `trial.yaml`, `NOTES.txt`
- Create: `test/chart/chart_test.go` (build tag `chart`), `test/chart/values/*.yaml`
- Modify: `.github/workflows/ci.yml`, `.github/dependabot.yml`

**Interfaces:**
- Consumes: `-health-listen` (Task 1), the Valkey variables (Task 2), `Chart.yaml` (Task 3).
- Produces these values, which Tasks 5 and 6 use:

  | Value | Default |
  |---|---|
  | `image.repository`, `image.tag`, `image.digest` | `ghcr.io/adarsh619/infinity-void`, the `appVersion`, empty |
  | `secrets.pepper`, `.nodeKey`, `.database`, `.adminKeys`, `.valkey` | empty; the first four are required |
  | `valkey.tls` | `false` |
  | `gateway.replicas`, `.autoscaling.enabled`, `.minReplicas`, `.maxReplicas`, `.targetCPU` | 2, `false`, 2, 10, 70 |
  | `gateway.port`, `.metricsPort`; `ratelimitd.port`, `.metricsPort` | 8080, 9090; 8081, 9091 |
  | `gateway.service.type`, `gateway.resources`, `gateway.extraEnv`, and the same for the other two | `ClusterIP`, small requests, empty |
  | `ratelimitd.enabled`, `ratelimitd.replicas`, `ratelimitd.allowedFrom` | `false`, 2, empty |
  | `ivcontrol.replicas`, `.tls.secretName`, `.tls.ca`, `.allowPlaintext`, `.allowedFrom` | 2, empty, `false`, `false`, empty |
  | `metrics.allowedFrom`, `networkPolicies.enabled` | empty, `true` |
  | `trial.enabled` | `false` |

- [ ] **Step 1: Write the failing tests.** Each runs `helm template` and checks the parsed objects:
  - `TestChartRefuses`: a missing required Secret, neither TLS nor `allowPlaintext`, an unknown setting (B46), and `gateway.replica` as a typo. Each error names the setting.
  - `TestPodSecurity`: every container in every variant follows B49.
  - `TestSecretsPerProgram`: the exact table of B47. No rendered object is a `Secret`. With the trial stores, Postgres and `ivcontrol` read `POSTGRES_PASSWORD` from `secrets.database` (B53).
  - `TestProbes`: readiness and liveness use the health port, and no liveness probe can fail while a node waits for a config.
  - `TestTLS`: with a TLS Secret, the control URL is `https://` with the Service's name, and `SSL_CERT_FILE` is set only if `ivcontrol.tls.ca` is on.
  - `TestNetworkPolicies`: one policy per row of B52. Every policy's selector matches the pods of exactly one program, and every Service selects its own pods only.
  - `TestSelectorsAreStable`: selectors contain no version, so `helm upgrade` works.
  - `TestAvailability`: with autoscaling on, the Deployment has no `replicas`; budgets, spread and the 5s/30s shutdown times follow B50 and B51.
  - Every variant in `test/chart/values/` passes `helm lint --strict` and `kubeconform -strict` for Kubernetes 1.30.0 and 1.37.0.
- [ ] **Step 2:** Run `go test -tags=chart ./test/chart/`. Expected: FAIL (no templates).
- [ ] **Step 3: Write the chart.** `helm` is needed locally: ask the owner before installing it (`go install helm.sh/helm/v4/cmd/helm@v4.3.3`).
- [ ] **Step 4:** Run the tests again. Expected: PASS. Add them to CI as job `chart`, and the Dependabot ecosystem for the chart's image references if it supports them.
- [ ] **Step 5:** Ask, then commit: `feat(helm): chart for the gateway, ratelimitd and ivcontrol`

### Task 5: The chart on a real cluster

**Files:**
- Create: `test/kind/kind_test.go` (build tag `kind`), `test/kind/cluster.yaml` (one control-plane node, two workers), `test/kind/values.yaml`, `test/kind/setup.sh`
- Modify: `.github/workflows/ci.yml`

- [ ] **Step 1: Write the failing tests.** `setup.sh` creates the cluster, loads the image, makes a private authority with a certificate for `ivcontrol`, creates the Secrets, and installs the chart with the trial stores, TLS and `ratelimitd`. The tests then run in this order on one installation:
  1. **First config:** the gateway pods are running, not ready and not restarted. After a config is activated they are ready within 30s.
  2. **Traffic:** a request passes; the limit gives 429; a new API key works; after revoking it, 401 on every pod within 5s.
  3. **TLS:** the nodes reach `ivcontrol` over `https://`, and the gateway still trusts public authorities: a route to an upstream with a public certificate works.
  4. **`ratelimitd`:** a gRPC call from a pod that `allowedFrom` matches gets an answer; from another pod it can't connect.
  5. **NetworkPolicies:** a foreign pod reaches the gateway, but not Valkey, Postgres, `ivcontrol` or any metrics port.
  6. **Rolling update:** at 50 requests per second, `kubectl rollout restart` of the gateway finishes with no failed request.
  7. **Outage:** with `ivcontrol` scaled to 0, traffic continues, and a gateway container that is killed comes back from its cache.
  8. **Upgrade and uninstall:** `helm upgrade` with changed values keeps traffic flowing; `helm uninstall` leaves nothing behind except the owner's Secrets.
- [ ] **Step 2:** Run them locally. Expected: FAIL. `kind` is needed locally: ask the owner before installing it (`go install sigs.k8s.io/kind@v0.33.0`).
- [ ] **Step 3: Fix the chart** until they pass. A finding that a render test could have caught also gets a render test.
- [ ] **Step 4: CI job `kind`** (B55), with `helm/kind-action`. Keep it under 10 minutes. On a failure it prints pod states, events and logs. Tell the owner to add `image`, `chart` and `kind` to the ruleset's required checks.
- [ ] **Step 5:** Ask, then commit: `test: install the chart on kind`

### Task 6: Guide and first release

**Files:**
- Create: `docs/08-kubernetes.md`, `deploy/helm/examples/gateway.yaml`, `deploy/helm/examples/ratelimitd.yaml`, `deploy/helm/examples/external-secrets.yaml`
- Modify: `README.md`, `docs/README.md`, `docs/02-architecture.md`, `docs/04-tech-stack.md`, `docs/05-pipelines.md`, `docs/06-security-compliance.md`, `docs/07-api.md`, `CLAUDE.md`

- [ ] **Step 1: Write the guide:**
  - Try it on `kind` or Docker Desktop with the trial stores, step by step.
  - A production installation: the Secrets, TLS with cert-manager, an external Valkey and Postgres, the first config, ports that match the chart's (B54), `trusted_proxies` behind an ingress, and scraping the metrics.
  - Secrets from a secret manager, with `external-secrets.yaml` (`external-secrets.io/v1`).
  - Changing a Secret: which programs need `kubectl rollout restart`. Changing the pepper invalidates every key.
  - Upgrades, and why going back to an older `ivcontrol` needs a database backup.
  - What happens in an outage, including A16.
  - Verifying the image and the chart with `gh attestation verify`.
- [ ] **Step 2: Follow the guide** on a fresh `kind` cluster, exactly as written, with an image built locally. The `kind` tests use the two example documents, so these can't go stale.
- [ ] **Step 3: Update the other docs:** the changed decisions A13 to A15 in docs 04 and 05, the new secrets in doc 06, `-health-listen` in doc 07, and Phase 4 as complete in the README, docs 02 and CLAUDE.md.
- [ ] **Step 4:** Ask, then commit: `docs: Kubernetes guide`
- [ ] **Step 5: Release,** after the merge and only with the owner:
  - The owner creates the environment `release` with their own approval, and a ruleset that protects `v*` tags.
  - The owner pushes `v0.1.0`, approves the run, and makes the two new GHCR packages public; they start out private.
  - Then verify from outside: `gh attestation verify`, `docker run` on amd64, and an installation from `oci://` on a fresh `kind` cluster.

---

## Deferred, not in this plan

- `ivcontrol` answering polls from memory while Postgres is down. It would remove half of A16.
- Valkey Cluster and Sentinel. The keys are ready for a cluster; the client isn't.
- Reloading the admin key file without a signal. In Kubernetes, `kubectl rollout restart` does it.
- Gateway API and Ingress objects in the chart. A Service is enough for any of them.
- SLSA Build L3: Phase 6.
