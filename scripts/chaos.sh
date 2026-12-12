#!/usr/bin/env bash
# Chaos test against the compose stack:
#   1. send traffic, all of it should go to the primary backend
#   2. make the primary fail every request
#   3. keep sending traffic: no client error is allowed, the breaker must
#      open and requests must move to the fallback
#   4. heal the primary and check that traffic returns after the cooldown
set -euo pipefail

ADMIN=${1:-http://localhost:8081/admin/v1}
API=${2:-http://localhost:8080/v1}
TOKEN=${3:-dev-admin-token-change-me}
PRIMARY_CHAOS=${PRIMARY_CHAOS:-http://localhost:9000/chaos}
COOLDOWN=${COOLDOWN:-11}

json() { python3 -c "import json,sys; print(json.load(sys.stdin)$1)"; }
fail() { echo "FAIL: $*" >&2; curl -fsS -X POST "$PRIMARY_CHAOS" -d '{}' >/dev/null || true; exit 1; }

TEAM_ID=$(curl -fsS -X POST "$ADMIN/teams" -H "Authorization: Bearer $TOKEN" \
  -d "{\"name\":\"chaos-$(date +%s)\",\"requests_per_minute\":1000}" | json '["id"]')
KEY=$(curl -fsS -X POST "$ADMIN/teams/$TEAM_ID/keys" -H "Authorization: Bearer $TOKEN" -d '{}' | json '["key"]')

# send N requests, print "status backend" per line
send() {
  for _ in $(seq "$1"); do
    curl -sS -o /dev/null -D - -w '%{http_code}\n' "$API/chat/completions" \
      -H "Authorization: Bearer $KEY" \
      -d '{"model":"assistant","messages":[{"role":"user","content":"ping"}]}' |
      awk 'tolower($1)=="x-sovgate-backend:" {b=$2} /^[0-9][0-9][0-9]$/ {print $1, b}' | tr -d '\r'
  done
}

breaker() {
  curl -fsS "$ADMIN/backends" -H "Authorization: Bearer $TOKEN" |
    python3 -c "import json,sys; print({b['name']: b['breaker'] for b in json.load(sys.stdin)['data']}['$1'])"
}

echo "1. baseline"
out=$(send 5)
echo "$out" | grep -qv "200 primary" && fail "baseline traffic did not all go to primary: $out"
echo "   5/5 served by primary"

echo "2. primary starts failing"
curl -fsS -X POST "$PRIMARY_CHAOS" -d '{"fail_rate":1}' >/dev/null

echo "3. traffic during the outage"
out=$(send 20)
errors=$(echo "$out" | grep -vc '^200 ' || true)
[ "$errors" -eq 0 ] || fail "$errors of 20 requests failed during failover: $out"
fallback=$(echo "$out" | grep -c '200 fallback' || true)
[ "$fallback" -eq 20 ] || fail "only $fallback of 20 went to the fallback"
[ "$(breaker primary)" = "open" ] || fail "breaker for primary is $(breaker primary), want open"
echo "   20/20 succeeded via fallback, breaker for primary is open"

echo "4. primary recovers"
curl -fsS -X POST "$PRIMARY_CHAOS" -d '{}' >/dev/null
sleep "$COOLDOWN"
out=$(send 5)
echo "$out" | grep -q "200 primary" || fail "traffic did not return to primary: $out"
[ "$(breaker primary)" = "closed" ] || fail "breaker for primary is $(breaker primary), want closed"
echo "   traffic is back on primary, breaker closed"
echo "PASS"
