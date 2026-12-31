#!/usr/bin/env bash
# Tests the chart: it lints, each shape renders resources with a spec the CRD accepts (a key the CRD does not define is dropped by the API server
# without a word, so one is a failure here), the examples of the documentation are accepted too, and a configuration that cannot work is refused
# when the chart is rendered, not when the pod fails.
set -euo pipefail
here=$(cd "$(dirname "$0")/.." && pwd)
crds="$here/testdata/crds"   # copies of three CRDs of Rampart (deploy/crds): refresh them when Rampart changes them
chart="$here/charts/rampart-tracker-jira"
out=$(mktemp -d); trap 'rm -rf "$out"' EXIT

for shape in cluster namespace; do
  helm lint --strict "$chart" -f "$chart/ci/$shape-values.yaml" >/dev/null
  helm template r "$chart" -n "$([ $shape = namespace ] && echo acme || echo tools)" -f "$chart/ci/$shape-values.yaml" > "$out/$shape.yaml"
done
helm template r "$chart" -n tools --set tracker.enabled=false --set replicaCount=3 > "$out/bare.yaml"

python3 -I - "$out" "$crds" "$here" <<'PY'
import sys, os, re, yaml
out, crds, here = sys.argv[1:4]
def docs(f): return [d for d in yaml.safe_load_all(open(os.path.join(out, f + '.yaml'))) if d]
def one(ds, kind): return next(d for d in ds if d['kind'] == kind)
def crd_spec(kind):
    d = yaml.safe_load(open(os.path.join(crds, kind.lower() + '.yaml')))
    return d['spec']['versions'][0]['schema']['openAPIV3Schema']['properties']['spec']
types = {'string': str, 'integer': int, 'boolean': bool, 'object': dict, 'array': list}
def check(v, schema, path):
    t = schema.get('type')
    if t and not (isinstance(v, types[t]) and not (t == 'integer' and isinstance(v, bool))):
        raise AssertionError(f'{path}: {v!r} is not {t}')
    if 'enum' in schema: assert v in schema['enum'], f'{path}: {v!r} is not one of {schema["enum"]}'
    for k in schema.get('required', []): assert k in v, f'{path}.{k} is missing'
    if t == 'object' and not schema.get('x-kubernetes-preserve-unknown-fields'):
        props, more = schema.get('properties', {}), schema.get('additionalProperties')
        for k in v: assert k in props or more, f'{path}.{k} is not in the CRD: the API server would drop it'
        for k in v: check(v[k], props.get(k) or more, f'{path}.{k}')
cluster, ns, bare = docs('cluster'), docs('namespace'), docs('bare')
kinds = lambda ds: sorted(d['kind'] for d in ds)
assert kinds(cluster) == ['ClusterExternalTracker', 'Deployment', 'Service'], kinds(cluster)
assert kinds(ns) == ['Deployment', 'ExternalTracker', 'NetworkPolicy', 'Service'], kinds(ns)
assert kinds(bare) == ['Deployment', 'Service'] and one(bare, 'Deployment')['spec']['replicas'] == 3, kinds(bare)

ca, na = one(cluster, 'ClusterExternalTracker'), one(ns, 'ExternalTracker')
assert 'namespace' not in ca['metadata'], 'a cluster resource has no namespace'
assert na['metadata']['namespace'] == 'acme' and na['metadata']['name'] == 'jira'
for ds, a in ((cluster, ca), (ns, na)):
    check(a['spec'], crd_spec(a['kind']), a['kind'] + '.spec')
    s = a['spec']
    assert s['protocol'] == 'grpc' and s['service']['namespace'] == ('tools' if a is ca else 'acme') and s['service']['port'] == 50051 and s['enabled'] is True and s['timeoutSeconds'] == 30
    assert s['service']['name'] == one(ds, 'Service')['metadata']['name'], 'the resource must name the Service the chart creates'
# Rampart uses TLS unless it is told not to, and refuses a tenant's tracker whose Service is in another namespace
assert ca['spec']['tls'] == {'insecure': True} and na['spec']['tls'] == {'insecure': False}, 'Rampart must be told what the service speaks'

for name, ds in (('cluster', cluster), ('namespace', ns), ('bare', bare)):
    p = one(ds, 'Deployment')['spec']['template']['spec']; c = p['containers'][0]
    assert p['automountServiceAccountToken'] is False and p['securityContext']['runAsNonRoot'] is True, name
    assert c['securityContext'] == {'allowPrivilegeEscalation': False, 'readOnlyRootFilesystem': True, 'capabilities': {'drop': ['ALL']}}, name
    assert {m['name'] for m in c.get('volumeMounts', [])} == {v['name'] for v in p.get('volumes', [])}, name
    probe = 'tcpSocket' if name == 'namespace' else 'grpc'
    assert probe in c['readinessProbe'] and probe in c['livenessProbe'], name
env = {e['name']: e['value'] for e in one(ns, 'Deployment')['spec']['template']['spec']['containers'][0]['env']}
assert env == {'TRACKER_LISTEN': ':50051', 'TLS_CERT_FILE': '/var/run/secrets/tls/tls.crt', 'TLS_KEY_FILE': '/var/run/secrets/tls/tls.key', 'HTTPS_PROXY': 'http://proxy.example.com:3128'}, env

# The YAML that people copy
n = 0
for f, text in [('README.md', None), ('server.go', None)]:
    text = open(os.path.join(here, f)).read()
    blocks = re.findall(r'```yaml\n(.*?)```', text, re.S) if f.endswith('.md') else re.findall(r'const exampleYAML = `(.*?)`', text, re.S)
    for b in blocks:
        for d in yaml.safe_load_all(b):
            if d.get('apiVersion', '').startswith('rampart.aspm.dev/'):
                check(d['spec'], crd_spec(d['kind']), f + ' ' + d['kind'] + '.spec'); n += 1
assert n >= 3, f'only {n} examples were found'
print(f'chart ok: three shapes and {n} examples are what the CRDs accept')
PY

n=0
refuse() { # refuse <why> <args...>: rendering must fail
  local why=$1; shift
  if helm template r "$chart" "$@" >/dev/null 2>&1; then echo "chart accepted: $why" >&2; exit 1; fi
  n=$((n+1))
}
refuse "a namespace that is not the release's" --set tracker.scope=namespace --set tracker.namespace=acme
refuse "an unknown scope"                    --set tracker.scope=tenant
refuse "a timeout of nothing"                --set tracker.timeoutSeconds=0
refuse "a misspelled key"                    --set tracker.namespce=acme
refuse "a port that needs privileges"        --set service.port=443
refuse "no replica"                          --set replicaCount=0
refuse "a network policy with no callers"    --set networkPolicy.enabled=true
echo "chart refuses what cannot work ($n cases)"
