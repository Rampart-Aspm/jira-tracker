#!/usr/bin/env bash
# Installs the chart on a throwaway kind cluster, for every tenant and for one, and calls it as Rampart does. IMAGE is a tag of the image that kind
# was given (kind load docker-image). It runs in CI.
#
# It refuses to run unless the current kubectl context is a local kind cluster.
set -euo pipefail
: "${IMAGE:?the image, as repository:tag}"
here=$(cd "$(dirname "$0")/.." && pwd)
chart="$here/charts/rampart-tracker-jira"
ctx=$(kubectl config current-context)
server=$(kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}')
case "$ctx" in kind-*) ;; *) echo "refusing to run on context '$ctx': this test only runs on a kind cluster" >&2; exit 2 ;; esac
case "$server" in https://127.0.0.1:*|https://localhost:*) ;; *) echo "refusing to run against '$server': not a local API server" >&2; exit 2 ;; esac

forward=
trap '[ -z "$forward" ] || kill "$forward" 2>/dev/null || true' EXIT
diagnostics() {
  local n
  for n in tools acme; do
    kubectl -n "$n" get all,events 2>&1 | tail -30
    kubectl -n "$n" logs --prefix -l app.kubernetes.io/name=rampart-tracker-jira --tail=40 2>&1 | tail -40
  done
}
trap diagnostics ERR
common=(--set "image.repository=${IMAGE%:*}" --set "image.tag=${IMAGE##*:}" --set image.pullPolicy=Never --wait --timeout 3m)

kubectl create namespace tools
kubectl create namespace acme
kubectl apply --server-side -f "$here/testdata/crds"
kubectl wait --for=condition=Established crd/clusterexternaltrackers.rampart.aspm.dev crd/externaltrackers.rampart.aspm.dev --timeout=60s

helm install every "$chart" -n tools "${common[@]}" --set fullnameOverride=every
helm install one "$chart" -n acme "${common[@]}" --set fullnameOverride=one --set tracker.scope=namespace --set replicaCount=2
kubectl get clusterexternaltracker every -o jsonpath='{.spec}{"\n"}'
kubectl -n acme get externaltracker one -o jsonpath='{.spec}{"\n"}'

for at in tools/every acme/one; do
  kubectl -n "${at%/*}" port-forward "svc/${at#*/}" 50551:50051 >/dev/null & forward=$!
  for _ in $(seq 1 30); do (exec 3<>/dev/tcp/127.0.0.1/50551) 2>/dev/null && break; sleep 1; done
  (cd "$here" && LIVE_ADDR=127.0.0.1:50551 go test -tags live -run TestSmoke -v -count=1 .)
  kill "$forward"; wait "$forward" 2>/dev/null || true; forward=
done
echo "OK"
