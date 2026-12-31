#!/usr/bin/env bash
# Starts a Jira Data Center in Docker and answers its setup pages, so that the live tests have a real one: http://127.0.0.1:8080, the administrator
# admin, whose token is in the file $JIRA_TOKEN_FILE. It is for CI. The licence is one of those that Atlassian publishes to test apps with. It ends after three hours.
set -euo pipefail
version=${JIRA_VERSION:-10.3}
token=${JIRA_TOKEN_FILE:?the file for the token}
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

# Jira has no database of its own any more. The password is for this one run, on an address that only this machine reaches.
docker run -d --name jira-db --network host -e POSTGRES_USER=jira -e POSTGRES_PASSWORD=jira -e POSTGRES_DB=jira -e POSTGRES_INITDB_ARGS="--encoding=UTF8 --locale=C" \
  postgres:16-alpine -c listen_addresses=127.0.0.1 -c port=15432
until docker exec jira-db pg_isready -q -h 127.0.0.1 -p 15432 -U jira; do
  ((SECONDS < 120)) || { docker logs --tail 20 jira-db >&2; exit 1; }
  sleep 1
done
docker run -d --name jira --network host -e JVM_MAXIMUM_MEMORY=2g -e ATL_TOMCAT_ADDRESS=127.0.0.1 \
  -e ATL_JDBC_URL=jdbc:postgresql://127.0.0.1:15432/jira -e ATL_JDBC_USER=jira -e ATL_JDBC_PASSWORD=jira \
  -e ATL_DB_DRIVER=org.postgresql.Driver -e ATL_DB_TYPE=postgres72 -e ATL_DB_SCHEMA_NAME=public "atlassian/jira-software:$version"
state() { curl -s -m 10 "$base/status" | tr -d '{}"' || true; }
until s=$(state); [[ "$s" == state:FIRST_RUN ]]; do
  ((SECONDS < 420)) || { echo "Jira is '$s' and not FIRST_RUN after $SECONDS seconds" >&2; docker logs --tail 40 jira >&2; exit 1; }
  sleep 5
done

python3 -I "$(dirname "$0")/jira-setup.py" "$base" "$licence" "$token" || { docker logs --tail 40 jira >&2; exit 1; }
for what in myself serverInfo; do # a private Jira tells a stranger nothing
  curl -sS --fail-with-body -H @<(printf 'Authorization: Bearer %s' "$(<"$token")") "$base/rest/api/2/$what"; echo
done
