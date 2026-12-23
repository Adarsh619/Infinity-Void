# 08 · Kubernetes

Previous: [07 · Control plane API](07-api.md) · [Index](README.md)

The Helm chart in [`deploy/helm/infinity-void`](../deploy/helm/infinity-void) installs the gateway, the control plane `ivcontrol` and, if you want it, `ratelimitd` for Envoy. In Kubernetes, the gateway and `ratelimitd` always take their config and API keys from `ivcontrol`.

- [Try it](#try-it) on a cluster on your own machine, in about 10 minutes.
- [Install it for production](#install-it-for-production).
- [Operate it](#operate-it): changes, upgrades, outages, alerts.

The commands are for a Unix shell. On Windows, use Git Bash. Run them in the root of a clone of this repository.

## Try it

**You need** Docker, [`kind`](https://kind.sigs.k8s.io), `kubectl`, [Helm](https://helm.sh) and Go. Docker Desktop's own Kubernetes works too; then skip the first command of step 1.

This installation keeps no data and sends admin keys unencrypted inside the cluster. Never use it in production.

1. Create a cluster and a namespace:

   ```sh
   kind create cluster --name infinity-void
   kubectl create namespace infinity-void
   kubectl config set-context --current --namespace infinity-void
   ```

2. Create the pepper, which protects all key hashes, and two keys: one for you and one for the nodes.

   ```sh
   export IV_KEY_PEPPER="$(openssl rand -hex 32)"
   go run ./cmd/ivkey new -id me -tenant admin
   go run ./cmd/ivkey new -id nodes -tenant node
   ```

   Each `ivkey` call prints a key, once, and an entry with its hash. Put the keys into variables:

   ```sh
   export IV_ADMIN_KEY=<the key of "me">
   export IV_NODE_KEY=<the key of "nodes">
   ```

   Create a file `admin-keys.yaml` with both entries. Git ignores files with this name.

   ```yaml
   keys:
     - id: "me"
       tenant: "admin"
       hash: <printed>
     - id: "nodes"
       tenant: "node"
       hash: <printed>
   ```

3. Store them as Secrets. The chart takes only the names of Secrets, never their values.

   ```sh
   kubectl create secret generic iv-pepper --from-literal=IV_KEY_PEPPER="$IV_KEY_PEPPER"
   kubectl create secret generic iv-node-key --from-literal=IV_NODE_KEY="$IV_NODE_KEY"
   kubectl create secret generic iv-database --from-literal=POSTGRES_PASSWORD="$(openssl rand -hex 16)"
   kubectl create secret generic iv-admin-keys --from-file=admin-keys.yaml
   ```

4. Install the chart, with a throwaway Valkey and Postgres, and something to put behind the gateway:

   ```sh
   helm install infinity-void oci://ghcr.io/adarsh619/charts/infinity-void --version 0.2.0 \
     --set secrets.pepper=iv-pepper,secrets.nodeKey=iv-node-key,secrets.database=iv-database,secrets.adminKeys=iv-admin-keys \
     --set trial.enabled=true,ivcontrol.allowPlaintext=true
   kubectl create deployment echo --image=hashicorp/http-echo:1.0 --port=5678
   kubectl expose deployment echo
   kubectl rollout status deployment/infinity-void-ivcontrol
   ```

   `ivcontrol` may restart a few times until Postgres is up. The gateway pods run but stay "not ready": they wait for a first config.

5. Open a second terminal and leave this running in it:

   ```sh
   kubectl port-forward service/infinity-void-ivcontrol 8090
   ```

   Back in the first one, upload the [example config](../deploy/helm/examples/gateway.yaml) and activate it:

   ```sh
   auth="Authorization: Bearer $IV_ADMIN_KEY"; api=http://localhost:8090/v1
   curl -H "$auth" --data-binary @deploy/helm/examples/gateway.yaml $api/configs/gateway/versions
   curl -H "$auth" --data '{"version":1}' $api/configs/gateway/activate
   kubectl rollout status deployment/infinity-void-gateway
   ```

6. Send requests. In a third terminal, run `kubectl port-forward service/infinity-void-gateway 8080:80`. Then:

   ```sh
   for i in $(seq 12); do curl -s -o /dev/null -w '%{http_code} ' http://localhost:8080/echo; done; echo
   ```

   The first 10 answers are 200, the last two 429. Create an API key and use it:

   ```sh
   curl -H "$auth" --data '{"id":"my-app","tenant":"acme"}' $api/keys
   curl -i -H "X-API-Key: <the key from the answer>" http://localhost:8080/partner
   ```

7. Remove everything:

   ```sh
   kind delete cluster --name infinity-void
   rm admin-keys.yaml
   ```

   On another cluster, run `helm uninstall infinity-void` and `kubectl delete namespace infinity-void` instead of the first command.

## Install it for production

### What you need

| | |
|---|---|
| Kubernetes | 1.30 or later, with a network plugin that enforces NetworkPolicies. Autoscaling also needs the [metrics server](https://github.com/kubernetes-sigs/metrics-server) |
| Postgres | 18, with backups. It holds all configs, key hashes and the audit log. Connect to it directly, not through PgBouncer |
| Valkey | 8, a single primary, not a cluster. Ideally with a password and TLS |
| TLS for `ivcontrol` | A certificate for `infinity-void-ivcontrol.<namespace>.svc`, for example from [cert-manager](https://cert-manager.io). Public authorities don't sign such names, so you need an authority of your own |

The names here are for a release called `infinity-void`. For another release name, they start with `<release>-infinity-void`.

### Check what you install

The release workflow signs the chart and the image, and the chart names the image by its digest. With the [GitHub CLI](https://cli.github.com), logged in, check the chart:

```sh
gh attestation verify oci://ghcr.io/adarsh619/charts/infinity-void:0.2.0 --repo Adarsh619/Infinity-Void \
  --signer-workflow Adarsh619/Infinity-Void/.github/workflows/release.yml
```

The release notes have the same command for the image.

### Namespace

All commands from here on use the current namespace:

```sh
kubectl create namespace infinity-void
kubectl config set-context --current --namespace infinity-void
```

### Secrets

| Secret | Keys |
|---|---|
| `iv-pepper` | `IV_KEY_PEPPER` |
| `iv-node-key` | `IV_NODE_KEY` |
| `iv-database` | `IV_DATABASE_URL`, for example `postgres://ivcontrol:PASSWORD@db.example.com:5432/ivcontrol?sslmode=verify-full` |
| `iv-admin-keys` | `admin-keys.yaml` |
| `iv-valkey` | `IV_VALKEY_PASSWORD`, and `IV_VALKEY_USERNAME` if the user isn't the default one |

**From a secret manager:** adapt [`external-secrets.yaml`](../deploy/helm/examples/external-secrets.yaml) for the External Secrets Operator. It works with Vault and the secret managers of the large clouds.

**By hand:** the folder `secrets/` keeps the values out of Git, and `read -rs` keeps them out of your shell's history.

1. Create the pepper and two keys:

   ```sh
   umask 077; mkdir -p secrets
   openssl rand -hex 32 | tr -d '\r\n' >secrets/IV_KEY_PEPPER
   export IV_KEY_PEPPER="$(cat secrets/IV_KEY_PEPPER)"
   go run ./cmd/ivkey new -id me -tenant admin
   go run ./cmd/ivkey new -id nodes -tenant node
   ```

   **Save the pepper in your password manager now.** Without it, every API key and admin key is lost. Save your admin key there too: it is shown only once.

2. Create `secrets/admin-keys.yaml` from the two printed entries, as in [Try it](#try-it), step 2.

3. Enter the other values. Each command waits for you to paste one:

   ```sh
   ask() { printf '%s: ' "$1"; read -rs value; echo; printf %s "$value" >"secrets/$1"; }
   ask IV_NODE_KEY
   ask IV_DATABASE_URL
   ask IV_VALKEY_USERNAME
   ask IV_VALKEY_PASSWORD
   ```

4. Create the Secrets, then delete the files:

   ```sh
   kubectl create secret generic iv-pepper --from-file=secrets/IV_KEY_PEPPER
   kubectl create secret generic iv-node-key --from-file=secrets/IV_NODE_KEY
   kubectl create secret generic iv-database --from-file=secrets/IV_DATABASE_URL
   kubectl create secret generic iv-admin-keys --from-file=secrets/admin-keys.yaml
   kubectl create secret generic iv-valkey --from-file=secrets/IV_VALKEY_USERNAME --from-file=secrets/IV_VALKEY_PASSWORD
   rm -r secrets
   ```

**About these values:**

- **Special characters** in the database password must be percent-encoded in the URL.
- **Certificates of Postgres and Valkey** from a private authority, as many managed databases such as Amazon RDS use, need [one more step](#private-certificate-authorities).
- **Least privilege in Valkey:** [doc 06](06-security-compliance.md#valkey) has the user that is enough.

### TLS for the control plane

With cert-manager, where `my-ca` is a [CA issuer](https://cert-manager.io/docs/configuration/ca/) that you set up:

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata: {name: iv-control-tls}
spec:
  secretName: iv-control-tls
  dnsNames: [infinity-void-ivcontrol.infinity-void.svc]
  issuerRef: {kind: ClusterIssuer, name: my-ca}
```

cert-manager also writes the authority's certificate into the Secret as `ca.crt`. `ivcontrol.tls.ca` below makes the nodes trust it.

### Private certificate authorities

Skip this if Postgres, Valkey and your upstreams have certificates from public authorities. Otherwise download the certificate of their authority, for example the bundle that your database provider offers, and store it:

```sh
kubectl create configmap iv-extra-ca --from-file=ca.crt=<downloaded file>
```

For several authorities, put all certificates into one file. Then add this to `my-values.yaml` below:

```yaml
extraCA: {configMap: iv-extra-ca}
```

**For Postgres, the URL also needs `sslmode=verify-full`.** With `require`, the connection is encrypted, but nobody checks who answers, even with this setting.

The gateway, `ratelimitd` and `ivcontrol` then trust these authorities besides the public ones, for every outgoing TLS connection. That includes the connection to `ivcontrol`. **Whoever can change this ConfigMap can pose as any of these servers,** so guard it like a Secret. This needs version `0.2.0` or later.

### Install

```yaml
# my-values.yaml
secrets: {pepper: iv-pepper, nodeKey: iv-node-key, database: iv-database, adminKeys: iv-admin-keys, valkey: iv-valkey}
valkey: {tls: true}
ivcontrol:
  tls: {secretName: iv-control-tls, ca: true}
gateway:
  autoscaling: {enabled: true} # decide now: switching it on later drops to 1 pod for a moment
# Only with Envoy. It has no authentication, so say who may call it:
# ratelimitd:
#   enabled: true
#   allowedFrom: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: envoy}}}]
metrics:
  allowedFrom: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: monitoring}}}]
```

```sh
helm install infinity-void oci://ghcr.io/adarsh619/charts/infinity-void --version 0.2.0 \
  --values my-values.yaml
```

Don't add `--wait`: the gateway becomes ready only after the next step. All settings are in the chart's [`values.yaml`](../deploy/helm/infinity-void/values.yaml).

### The first config

Start from [`gateway.yaml`](../deploy/helm/examples/gateway.yaml), and from [`ratelimitd.yaml`](../deploy/helm/examples/ratelimitd.yaml) if you use it. Then follow the notes that `helm install` printed: they contain the commands for your installation. Until the first upgrade, `helm get notes infinity-void` shows them again. They read your admin key from `IV_ADMIN_KEY`: set it with `read -rs IV_ADMIN_KEY; export IV_ADMIN_KEY`.

On Windows, also in Git Bash, add `--ssl-no-revoke` to `curl` if the authority is your own: Windows otherwise asks it whether the certificate was revoked, and gets no answer. The certificate is still verified.

- **Ports:** `listen` and `metrics_listen` must match the chart's `gateway.port` and `gateway.metricsPort`. For `ratelimitd`, `grpc_listen` and `metrics_listen` must match its own two. Port 8070 is taken by the health checks: a config that uses it stops the program, and the error in its log names the setting.
- **`valkey_addr`** is your Valkey, as `host:port`. With TLS, the certificate must be valid for that host.
- **Envoy** calls `ratelimitd` at `infinity-void-ratelimitd.<namespace>.svc:8081`. The [README](../README.md#envoy-ratelimitd) says what to configure in Envoy.
- **`trusted_proxies`:** see the next section.

### Traffic from outside

| In front of the gateway | Set |
|---|---|
| An ingress controller, a Gateway API implementation or an HTTP load balancer | Leave `gateway.service.type: ClusterIP`, and route to the Service `infinity-void-gateway`, port 80. List the proxy's addresses in `trusted_proxies`, as narrowly as you can: everyone in that range can claim to be any client. The proxy itself must see the real client addresses |
| A TCP load balancer that terminates TLS and passes the client's address through, such as an AWS NLB with client IP preservation | `gateway.service.type: LoadBalancer`. Kubernetes then keeps the address too |

If this is wrong, every client seems to have the proxy's address, and **all of them share one per-IP limit**. Check it: `/echo` in the example must count two clients separately.

The gateway itself serves plain HTTP. **Never expose it directly to the internet:** API keys would travel unencrypted. It doesn't understand the PROXY protocol.

## Operate it

### Change something

| Change | What to do |
|---|---|
| Routes and limits | Upload and activate a new version ([API](07-api.md)). It reaches every pod within about 2 seconds, without a restart |
| Roll back a config | Activate the older version |
| `valkey_addr`, `store_timeout` in a config | Activate it, then restart that program: `kubectl rollout restart deployment/infinity-void-gateway` or `.../infinity-void-ratelimitd` |
| `listen`, `grpc_listen`, `metrics_listen` in a config | Activate it, then run `helm upgrade` with the same new `port` or `metricsPort`. **Don't just restart:** the pods would listen on a port that nobody uses |
| API keys | Through the API; no restart |
| `iv-admin-keys` | `kubectl rollout restart deployment/infinity-void-ivcontrol` |
| `iv-database` | The same |
| `iv-node-key` | Add the new key to `iv-admin-keys` and restart `ivcontrol`. Then change the Secret and restart the gateway and `ratelimitd`. Last, remove the old key and restart `ivcontrol` again |
| `iv-valkey` | Restart the gateway and `ratelimitd` |
| `iv-control-tls`, renewed | Nothing. If its authority changed, restart the gateway and `ratelimitd` |
| `iv-extra-ca` | [Two rounds](#replace-a-private-authority), so that no connection breaks |
| `iv-pepper` | Avoid it: **a new pepper invalidates every API key and admin key** |

### Replace a private authority

1. Add the new certificate to the file and keep the old one. Update the ConfigMap and restart all three programs:

   ```sh
   kubectl create configmap iv-extra-ca --from-file=ca.crt=<file> --dry-run=client -o yaml | kubectl apply -f -
   kubectl rollout restart deployment --selector app.kubernetes.io/instance=infinity-void
   ```

2. Give the servers their new certificates.
3. Remove the old certificate from the file, and repeat the commands. Until then the old authority is still trusted.

### Upgrade

**Back up Postgres first:** a new `ivcontrol` may update the database schema when it starts, and an older one can't work with a newer schema.

```sh
helm upgrade infinity-void oci://ghcr.io/adarsh619/charts/infinity-void --version <new> --values my-values.yaml
```

Use `--values`, not `--reuse-values`: a new chart may have settings that the old one didn't know, and then refuses to install.

No request is lost: old pods finish their work while new ones take over. Behind a cloud load balancer there is [one exception](../deploy/helm/infinity-void/README.md#good-to-know).

**What to change for a new version:**

| To | Change |
|---|---|
| `0.2.0` | `extraEnv` no longer accepts `SSL_CERT_FILE` and `SSL_CERT_DIR`. If you used them for a private authority, use [`extraCA.configMap`](#private-certificate-authorities). The database schema is the same as in `0.1.0` |

**To go back,** run `helm rollback infinity-void`. If `ivcontrol` then stops with "the database is newer", the schema had changed. Then:

1. `kubectl scale deployment/infinity-void-ivcontrol --replicas=0`, so that nothing changes the database.
2. Restore the backup.
3. `kubectl scale deployment/infinity-void-ivcontrol --replicas=2`.
4. **Revoke again every API key that you revoked after the backup:** the restore made them valid. Keys and configs created since then are gone.

### When something is down

| Down | Effect |
|---|---|
| `ivcontrol` or Postgres | The gateway and `ratelimitd` keep running with their last config, also if a container restarts. Changes don't arrive, so **an API key that you want to revoke keeps working**. **New pods can't start,** so autoscaling and rolling updates wait |
| Valkey | Each policy's `fail_open` decides: let requests through (the default) or refuse them. The limits inside each pod still apply |
| `ratelimitd` | Envoy lets requests through, unless `failure_mode_deny` is on |

### Watch it

The metrics are on each pod's port `metrics`, not on a Service, so that a load balancer can't publish them. Allow your Prometheus in `metrics.allowedFrom`. For the Prometheus Operator:

```yaml
apiVersion: monitoring.coreos.com/v1
kind: PodMonitor
metadata: {name: infinity-void}
spec:
  selector: {matchLabels: {app.kubernetes.io/instance: infinity-void}}
  podMetricsEndpoints: [{port: metrics}]
```

Many installations of the operator select only monitors with a certain label, often `release`; add yours.

[Doc 05](05-pipelines.md#observability) lists the metrics and the alerts to set. In Kubernetes, also alert on gateway pods that aren't ready.

### If it doesn't work

| Symptom | Look at |
|---|---|
| Gateway pods stay "not ready" | `kubectl logs deployment/infinity-void-gateway`. "waiting for the control plane" means that no config is active, or that `ivcontrol` can't be reached |
| `ivcontrol` restarts again and again | Its log. Usually Postgres can't be reached or refuses the login |
| `certificate signed by unknown authority` | For `ivcontrol`: set `ivcontrol.tls.ca: true`, and check that the Secret has `ca.crt`. For Postgres, Valkey or an upstream: [add their authority](#private-certificate-authorities), and check that the file is in PEM format (`-----BEGIN CERTIFICATE-----`) |
| Nobody reaches `ratelimitd` or the metrics | `allowedFrom` is empty |
| Limits hit the wrong clients | [Traffic from outside](#traffic-from-outside) |
