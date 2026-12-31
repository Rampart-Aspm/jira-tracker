#!/usr/bin/env bash
# Starts a Jira Data Center in Docker and answers its setup pages, so that the live tests have a real one: http://127.0.0.1:8080, the administrator
# admin / admin. It is for CI. The licence is one of those that Atlassian publishes to test apps with. It ends after three hours.
set -euo pipefail
version=${JIRA_VERSION:-10.3}
base=http://127.0.0.1:8080
work=$(mktemp -d); trap 'rm -rf "$work"' EXIT
jar=$work/cookies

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
await() { # await <state> <seconds>
  local end=$((SECONDS + $2)) s
  until s=$(state); [[ "$s" == "state:$1" ]]; do
    ((SECONDS < end)) || { echo "Jira is '$s' and not $1 after $2 seconds" >&2; docker logs --tail 40 jira >&2; exit 1; }
    sleep 5
  done
  echo "Jira is $1 after $SECONDS seconds"
}
await FIRST_RUN 420

# Each page of the setup is a form with a token that is also a cookie.
page() { # page <name> <fields...>
  local name=$1 code; shift
  curl -s -m 60 -o /dev/null -b "$jar" -c "$jar" "$base/secure/$name!default.jspa"
  local token; token=$(awk '$6 == "atlassian.xsrf.token" {print $7}' "$jar")
  local args=(); for f in "$@"; do args+=(--data-urlencode "$f"); done
  code=$(curl -s -m 420 -o "$work/$name.html" -w '%{http_code} %{redirect_url}' -b "$jar" -c "$jar" -H 'X-Atlassian-Token: no-check' --data-urlencode "atl_token=$token" "${args[@]}" "$base/secure/$name.jspa")
  echo "$name: $code"
  grep -oiE '<(div|span)[^>]*class="[^"]*(error|aui-message)[^"]*"[^>]*>[^<]{3,200}' "$work/$name.html" | sed 's/<[^>]*>/  /' || true
}
page SetupMode setupOption=classic
page SetupDatabase databaseOption=internal
page SetupApplicationProperties title=Test mode=private "baseURL=$base" nextStep=true
page SetupLicense "setupLicenseKey=$licence"
page SetupAdminAccount username=admin password=admin confirm=admin fullname=Admin email=admin@example.com
page SetupMailNotifications noemail=true
await RUNNING 120
curl -fsS -u admin:admin "$base/rest/api/2/myself" -o /dev/null
curl -fsS "$base/rest/api/2/serverInfo"; echo
