#!/usr/bin/env bash
# Starts Rampart as it runs in a cluster, but in Docker on this machine: http://127.0.0.1:26080, the user admin, whose password is in the file
# $RAMPART_PASSWORD_FILE. It takes the newest image that Rampart published of its branch RAMPART_REF, with the resources of the same commit. Its
# operator reads the kind cluster rampart, where this makes the tenant acme and names it the tracker at 127.0.0.1:50051. It is for CI.
#
# Each call to kubectl names that cluster, so no other one is touched.
set -euo pipefail
password=${RAMPART_PASSWORD_FILE:?the file for the password of admin}
ref=${RAMPART_REF:-main}
from=https://github.com/taha2samy-3/Rampart
image=ghcr.io/taha2samy-3/rampart
work=${RUNNER_TEMP:-$(mktemp -d)}/rampart
mkdir -p "$work/wasm/sarif"
k() { kubectl --context kind-rampart "$@"; }

git clone -q --bare --filter=blob:none --single-branch --branch "$ref" --depth 20 "$from" "$work/git"
sha=
for c in $(git -C "$work/git" log --format=%H); do # the newest commits have no image while their own checks run
  docker pull -q "$image:$c" 2>/dev/null && { sha=$c; break; }
done
[[ -n $sha ]] || { echo "none of the last 20 commits of $ref has an image" >&2; exit 1; }
echo "Rampart $(git -C "$work/git" log -1 --format='%h %s' "$sha")"
git -C "$work/git" show "$sha:deploy/rampart-crds.yaml" > "$work/crds.yaml"

docker pull -q ghcr.io/rampart-aspm/parsers/sarif:v1
id=$(docker create ghcr.io/rampart-aspm/parsers/sarif:v1)
docker cp -q "$id:/parser.wasm" "$work/wasm/sarif/parser.wasm"; docker rm "$id" > /dev/null

k apply --server-side -f "$work/crds.yaml" > /dev/null
k wait --for=condition=Established crd --all --timeout=60s > /dev/null
k create namespace rampart-system
k create namespace acme
k apply -f - <<'YAML'
apiVersion: rampart.aspm.dev/v1alpha1
kind: Tenant
metadata: {name: default}
spec: {displayName: Acme, namespaces: [acme]}
---
apiVersion: rampart.aspm.dev/v1alpha1
kind: ClusterExternalTracker
metadata: {name: container}
spec: {protocol: grpc, endpoint: "127.0.0.1:50051", timeoutSeconds: 30, tls: {insecure: true}}
---
apiVersion: rampart.aspm.dev/v1alpha1
kind: Application
metadata: {name: shop, namespace: acme}
spec: {displayName: Shop, businessCriticality: critical, internetFacing: true}
---
apiVersion: rampart.aspm.dev/v1alpha1
kind: ClusterParser
metadata: {name: sarif}
spec:
  category: sast
  runtime: wasm
  detect: {filenames: ["*.sarif"], filenameWeight: 100}
  source: {oci: "ghcr.io/rampart-aspm/parsers/sarif:v1"}
YAML
kind get kubeconfig --name rampart > "$work/kubeconfig"

# The passwords are for this one run, on addresses that only this machine reaches.
docker run -d --name rampart-db --network host -e POSTGRES_USER=rampart_owner -e POSTGRES_PASSWORD=rampart -e POSTGRES_DB=rampart \
  postgres:16-alpine -c listen_addresses=127.0.0.1 -c port=25432
SECONDS=0
until docker exec rampart-db pg_isready -q -h 127.0.0.1 -p 25432 -U rampart_owner -d rampart; do
  ((SECONDS < 90)) || { docker logs --tail 20 rampart-db >&2; exit 1; }
  sleep 1
done
docker exec -i rampart-db psql -q -v ON_ERROR_STOP=1 -h 127.0.0.1 -p 25432 -U rampart_owner -d rampart <<'SQL'
CREATE ROLE rampart_app LOGIN PASSWORD 'rampart';
CREATE ROLE rampart_system LOGIN BYPASSRLS PASSWORD 'rampart';
SQL
umask 077
openssl rand -hex 16 | tr -d '\n' > "$password"
openssl rand -hex 16 | tr -d '\n' > "$work/session"
db() { echo "postgres://$1:rampart@127.0.0.1:25432/rampart?sslmode=disable"; }
docker run -d --name rampart --network host --user "$(id -u):$(id -g)" -v "$work:/run/try:ro" -v "$password:/run/password:ro" \
  -e RAMPART_DATABASE_URL="$(db rampart_app)" -e RAMPART_DATABASE_DIRECT_URL="$(db rampart_app)" \
  -e RAMPART_DATABASE_SYSTEM_URL="$(db rampart_system)" -e RAMPART_DATABASE_MIGRATE_URL="$(db rampart_owner)" -e RAMPART_DATABASE_AUTO_MIGRATE=true \
  -e RAMPART_SERVER_PUBLIC_URL=http://127.0.0.1:26080 -e RAMPART_SERVER_HTTP_ADDR=127.0.0.1:26080 -e RAMPART_SERVER_OPS_ADDR=127.0.0.1:26090 \
  -e RAMPART_AUTH_SESSION_KEY_FILE=/run/try/session -e RAMPART_AUTH_BOOTSTRAP_ADMIN_PASSWORD_FILE=/run/password -e RAMPART_AUTH_BOOTSTRAP_ADMIN_KEEP_ENABLED=true \
  -e RAMPART_FEEDS_ENABLED=false -e RAMPART_WASM_DIR=/run/try/wasm \
  -e RAMPART_OPERATOR_MODE=on -e RAMPART_OPERATOR_KUBECONFIG=/run/try/kubeconfig -e RAMPART_OPERATOR_NAMESPACE=rampart-system \
  "$image:$sha" -target=all
SECONDS=0
until curl -fsS -m 2 http://127.0.0.1:26090/readyz > /dev/null 2>&1; do
  ((SECONDS < 120)) || { echo "Rampart is not ready after $SECONDS seconds" >&2; docker logs --tail 40 rampart >&2; exit 1; }
  sleep 1
done
echo "Rampart is ready"
