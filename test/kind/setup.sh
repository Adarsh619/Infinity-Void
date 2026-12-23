#!/usr/bin/env bash
# Creates the kind cluster "iv-kind" and a fresh installation of the chart for kind_test.go.
# Run it again for a fresh installation on the same cluster. Remove everything: kind delete cluster --name iv-kind
set -euo pipefail
cd "$(dirname "$0")/../.."
export MSYS_NO_PATHCONV=1 # Git Bash would rewrite "/CN=..."; every path here is relative

cluster=iv-kind
work=test/kind/.work
control=infinity-void-ivcontrol.iv.svc
mkdir -p "$work"
export KUBECONFIG="$work/kubeconfig" # never your own

build() {
  docker build -q --provenance=false -t infinity-void:kind . >/dev/null
  CGO_ENABLED=0 GOOS=linux GOARCH="$(docker version --format '{{.Server.Arch}}')" go build -o "$work/probe" ./test/kind/probe
}
create() {
  if kind get clusters 2>/dev/null | grep -qx "$cluster"; then
    kind export kubeconfig --name "$cluster" --quiet
  else
    kind create cluster --name "$cluster" --config test/kind/cluster.yaml --wait 120s --quiet \
      --image kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5
  fi
}
echo "building the image and creating the cluster"
build & b=$!
create & c=$!
failed=0 # wait for both: a script that ends early would leave the other running
wait "$b" || failed=1
wait "$c" || failed=1
[[ $failed == 0 ]]
kubectl wait --for=condition=Ready node --all --timeout=120s >/dev/null # or all pods land on the first ready one
kind load docker-image infinity-void:kind --name "$cluster" --quiet

echo "creating namespaces, secrets and clients"
kubectl delete namespace iv edge foreign --ignore-not-found --wait >/dev/null
for ns in iv edge foreign; do kubectl create namespace "$ns" >/dev/null; done

ssl() { openssl "$@" 2>"$work/openssl.log" || { cat "$work/openssl.log" >&2; return 1; }; } # prints progress to stderr
# authority <name>: a new private authority. certificate <authority> <name> <DNS name>: signed by it.
authority() {
  ssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 2 -subj "/CN=iv-kind $1" \
    -keyout "$work/$1.key" -out "$work/$1.crt"
}
certificate() {
  ssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=$3" -keyout "$work/$2.key" -out "$work/$2.csr"
  printf 'subjectAltName=DNS:%s\n' "$3" >"$work/san.cnf"
  ssl x509 -req -in "$work/$2.csr" -CA "$work/$1.crt" -CAkey "$work/$1.key" -CAcreateserial -days 2 \
    -extfile "$work/san.cnf" -out "$work/$2.crt"
}
# Two of them: "ca" signs for ivcontrol, "extra" for an upstream.
authority ca
certificate ca tls "$control"
authority extra
certificate extra private private.edge.svc

IV_KEY_PEPPER="$(openssl rand -hex 32)"
export IV_KEY_PEPPER
echo "keys:" >"$work/admin-keys.yaml"
for role in admin node; do
  go run ./cmd/ivkey new -id "kind-$role" -tenant "$role" >"$work/$role.txt"
  sed -n 's/^API key (shown once): //p' "$work/$role.txt" | tr -d '\r\n' >"$work/$role.key"
  sed -n '/^  - id/,$p' "$work/$role.txt" >>"$work/admin-keys.yaml"
done
printf '%s' "$IV_KEY_PEPPER" >"$work/pepper"
openssl rand -hex 16 | tr -d '\r\n' >"$work/password"

secret() { kubectl create secret generic --namespace iv "$@" >/dev/null; }
secret iv-pepper --from-file=IV_KEY_PEPPER="$work/pepper"
secret iv-node-key --from-file=IV_NODE_KEY="$work/node.key"
secret iv-database --from-file=POSTGRES_PASSWORD="$work/password"
secret iv-admin-keys --from-file=admin-keys.yaml="$work/admin-keys.yaml"
secret iv-control-tls --type=kubernetes.io/tls --from-file=tls.crt="$work/tls.crt" --from-file=tls.key="$work/tls.key" --from-file=ca.crt="$work/ca.crt"

kubectl create configmap iv-extra-ca --namespace iv --from-file=ca.crt="$work/extra.crt" >/dev/null

kubectl apply -f test/kind/clients.yaml >/dev/null
kubectl wait --namespace edge --for=condition=Ready pod/client pod/echo --timeout=120s >/dev/null
kubectl wait --namespace foreign --for=condition=Ready pod/client --timeout=120s >/dev/null
for ns in edge foreign; do
  kubectl exec -i --namespace "$ns" client -- sh -c 'cat >/tmp/probe && chmod +x /tmp/probe' <"$work/probe"
done
for file in private.crt private.key; do
  kubectl exec -i --namespace edge client -- sh -c "cat >/tmp/$file" <"$work/$file"
done
kubectl exec --namespace edge client -- sh -c '/tmp/probe serve /tmp/private.crt /tmp/private.key >/tmp/serve.log 2>&1 &'

echo "installing the chart"
helm install infinity-void deploy/helm/infinity-void --namespace iv --values test/kind/values.yaml >/dev/null
echo "ready for: go test -count=1 -tags=kind -timeout 15m ./test/kind/"
