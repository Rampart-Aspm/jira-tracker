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

# Each page of the setup is a form with a token that is also a cookie. The state is FIRST_RUN before the pages are there, so the first one is
# asked for until it is a form.
form() { # form <name>: gets the page, and says whether it is one with a form
  [[ $(curl -s -m 60 -o "$work/form.html" -w '%{http_code}' -b "$jar" -c "$jar" "$base/secure/$1!default.jspa") == 200 ]] && grep -q 'name="atl_token"' "$work/form.html"
}
words() { python3 -I -c 'import html,re,sys; t=re.sub(r"(?s)<(script|style|head).*?</\1>|<[^>]+>"," ",open(sys.argv[1],encoding="utf-8",errors="replace").read()); print(re.sub(r"\s+"," ",html.unescape(t))[:1500])' "$1"; }
page() { # page <name> <fields...>
  local name=$1 code token args=() f; shift
  form "$name" || { echo "$name is not a form:" >&2; words "$work/form.html" >&2; exit 1; }
  echo "$name asks for: $(grep -oE '<(input|select|textarea)[^>]* name="[^"]+"' "$work/form.html" | sed 's/.* name="//; s/"//' | sort -u | tr '\n' ' ')"
  token=$(awk '$6 == "atlassian.xsrf.token" {print $7}' "$jar")
  for f in "$@"; do args+=(--data-urlencode "$f"); done
  code=$(curl -s -m 600 -o "$work/answer.html" -w '%{http_code} %{redirect_url}' -b "$jar" -c "$jar" -H 'X-Atlassian-Token: no-check' --data-urlencode "atl_token=$token" "${args[@]}" "$base/secure/$name.jspa")
  echo "$name: $code"
  [[ "$code" == 302* ]] || { words "$work/answer.html" >&2; exit 1; } # the next page is a redirect; the same page again says what was wrong
}
end=$((SECONDS + 300))
until form SetupMode; do
  ((SECONDS < end)) || { echo "the setup pages did not come" >&2; words "$work/form.html" >&2; docker logs --tail 40 jira >&2; exit 1; }
  sleep 3
done
echo "The setup pages are there after $SECONDS seconds"
page SetupMode setupOption=classic
page SetupDatabase databaseOption=internal
page SetupApplicationProperties title=Test mode=private "baseURL=$base" nextStep=true
page SetupLicense "setupLicenseKey=$licence"
page SetupAdminAccount username=admin password=admin confirm=admin fullname=Admin email=admin@example.com
page SetupMailNotifications noemail=true
await RUNNING 120
curl -fsS -u admin:admin "$base/rest/api/2/myself" -o /dev/null
curl -fsS "$base/rest/api/2/serverInfo"; echo
