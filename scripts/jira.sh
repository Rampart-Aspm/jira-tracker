#!/usr/bin/env bash
# Starts a Jira Data Center in Docker and answers its setup pages, so that the live tests have a real one: http://127.0.0.1:8080, the administrator
# admin / admin. It is for CI. The licence is one of those that Atlassian publishes to test apps with. It ends after three hours.
set -euo pipefail
version=${JIRA_VERSION:-10.3}
base=http://127.0.0.1:8080
work=$(mktemp -d); trap 'rm -rf "$work"' EXIT

curl -fsSL https://developer.atlassian.com/platform/marketplace/timebomb-licenses-for-testing-server-apps/ -o "$work/licences.html"
licence=$(python3 -I - "$work/licences.html" <<'PY'
import html, re, sys
text = html.unescape(re.sub(r'<[^>]+>', '\n', open(sys.argv[1], encoding='utf-8').read()))
after = text.split('10 user Jira Software Data Center license, expires in 3 hours')[-1]
print(re.sub(r'\s', '', re.search(r'AAAB[A-Za-z0-9+/=\s]{200,}?X02[a-z0-9]{2,6}', after).group(0)))
PY
)
echo "a licence of ${#licence} characters"

docker run -d --name jira --network host -e JVM_MAXIMUM_MEMORY=2g -e ATL_TOMCAT_ADDRESS=127.0.0.1 "atlassian/jira-software:$version"
state() { curl -s -m 10 "$base/status" | tr -d '{}"' || true; }
until s=$(state); [[ "$s" == state:FIRST_RUN ]]; do
  ((SECONDS < 420)) || { echo "Jira is '$s' and not FIRST_RUN after $SECONDS seconds" >&2; docker logs --tail 40 jira >&2; exit 1; }
  sleep 5
done

python3 -I "$(dirname "$0")/jira-setup.py" "$base" "$licence" || { docker logs --tail 40 jira >&2; exit 1; }
curl -fsS -u admin:admin "$base/rest/api/2/myself" -o /dev/null
curl -fsS "$base/rest/api/2/serverInfo"; echo
