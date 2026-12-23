# infinity-void

Installs the Infinity Void gateway, its control plane `ivcontrol` and, if you want it, the Envoy rate-limit service `ratelimitd`. The gateway and `ratelimitd` take their config and API keys from `ivcontrol`.

The [Kubernetes guide](https://github.com/Adarsh619/Infinity-Void/blob/main/docs/08-kubernetes.md) leads through a trial and a production installation.

**Needs:** Kubernetes 1.30 or later, a Postgres and a Valkey (or `trial.enabled`), and a network plugin that enforces NetworkPolicies.

## Secrets

Create these in the namespace first. The chart takes only their names.

| Setting | Keys in the Secret |
|---|---|
| `secrets.pepper` | `IV_KEY_PEPPER`: at least 32 random characters, for example from `openssl rand -hex 32` |
| `secrets.nodeKey` | `IV_NODE_KEY`: a key whose role in `admin-keys.yaml` is `node` |
| `secrets.database` | `IV_DATABASE_URL`; with `trial.enabled`, `POSTGRES_PASSWORD` instead |
| `secrets.adminKeys` | `admin-keys.yaml`: the admin key file, which holds only hashes |
| `secrets.valkey` (optional) | `IV_VALKEY_PASSWORD` and, if needed, `IV_VALKEY_USERNAME` |

[docs/07-api.md](https://github.com/Adarsh619/Infinity-Void/blob/main/docs/07-api.md) explains how to make admin and node keys.

## Install

```sh
helm install infinity-void oci://ghcr.io/adarsh619/charts/infinity-void --version <version> \
  --set secrets.pepper=iv-pepper,secrets.nodeKey=iv-node-key,secrets.database=iv-database,secrets.adminKeys=iv-admin-keys \
  --set ivcontrol.tls.secretName=iv-control-tls
```

The pods stay "not ready" until you activate a first config. The notes after the installation show how. So don't use `--wait` or `--rollback-on-failure` for the first installation: they would time out, and the second one removes the release again.

## Good to know

- **Settings** are described in [values.yaml](values.yaml). Unknown and misspelled ones are refused.
- **TLS:** the certificate in `ivcontrol.tls.secretName` must be for `<name>-ivcontrol.<namespace>.svc`. If a private authority signed it, add `ivcontrol.tls.ca=true` and `ca.crt` to the Secret.
- **Private authorities:** if Postgres, Valkey or an upstream has a certificate from an authority of its own, put the authority's certificate into a ConfigMap under the key `ca.crt`, and set `extraCA.configMap` to its name. All three programs then trust it, besides the public ones, for every outgoing TLS connection, including the one to `ivcontrol`. Whoever can change that ConfigMap can pose as any of these servers, so guard it like a Secret. For Postgres, also use `sslmode=verify-full`: `require` never checks who answers.
- **Ports** come from the config document. `gateway.port`, `gateway.metricsPort` and their `ratelimitd` counterparts must match it.
- **Client addresses:** limits per IP need the client's real address. With `gateway.service.type` `LoadBalancer` or `NodePort` the chart sets `externalTrafficPolicy: Local` to keep it. Behind an ingress or a load balancer that terminates HTTP, list its addresses in `trusted_proxies` in the gateway config; otherwise all clients share one limit.
- **Rolling updates behind a cloud load balancer:** a pod keeps serving for 5 seconds after Kubernetes starts to stop it, then finishes its open requests. With `externalTrafficPolicy: Local`, the load balancer must notice through its health check that a machine has no gateway pod left. If that takes longer, a few requests can fail during a rollout. An ingress in front of a `ClusterIP` Service doesn't have this problem.
- **Autoscaling:** decide at installation. Switching it on in a running release takes the gateway down to 1 pod for a moment, until the autoscaler reacts. Switching it off goes straight to `gateway.replicas`.
- **`ratelimitd` has no authentication.** Nobody can reach it until you list your Envoy in `ratelimitd.allowedFrom`.
- **A changed Secret** reaches the pods only after `kubectl rollout restart`. A renewed TLS certificate for `ivcontrol` needs no restart, unless its authority (`ca.crt`) changed: then restart the gateway and `ratelimitd`, or they can't reach `ivcontrol` and miss key revocations.
- **`trial.enabled`** loses all data when its pods end. Never use it in production.
