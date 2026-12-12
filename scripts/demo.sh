#!/usr/bin/env bash
# Creates a team with a budget and a key, then sends requests through the gateway.
set -euo pipefail

ADMIN=${1:-http://localhost:8081/admin/v1}
API=${2:-http://localhost:8080/v1}
TOKEN=${3:-dev-admin-token-change-me}
TEAM_NAME=${TEAM_NAME:-demo-$(date +%s)}

json() { python3 -c "import json,sys; print(json.load(sys.stdin)$1)"; }

echo "creating team $TEAM_NAME"
TEAM_ID=$(curl -fsS -X POST "$ADMIN/teams" -H "Authorization: Bearer $TOKEN" \
  -d "{\"name\":\"$TEAM_NAME\",\"monthly_token_limit\":200000,\"requests_per_minute\":60,\"redaction_mode\":\"redact\"}" | json '["id"]')

KEY=$(curl -fsS -X POST "$ADMIN/teams/$TEAM_ID/keys" -H "Authorization: Bearer $TOKEN" -d '{"name":"demo"}' | json '["key"]')
echo "key: ${KEY:0:20}..."

echo
echo "== normal request (the email address is redacted before it leaves)"
curl -fsS -D /dev/stderr "$API/chat/completions" -H "Authorization: Bearer $KEY" \
  -d '{"model":"assistant","messages":[{"role":"user","content":"Summarise the mail from anna.schmidt@example.de"}]}' \
  2> >(grep -iE '^x-(sovgate|request)' >&2) | json '["choices"][0]["message"]["content"]'

echo
echo "== streaming request"
curl -fsSN "$API/chat/completions" -H "Authorization: Bearer $KEY" \
  -d '{"model":"assistant","stream":true,"messages":[{"role":"user","content":"Hello"}]}' | grep -v '^$' | tail -n 3

echo
echo "== usage this month"
curl -fsS "$ADMIN/teams/$TEAM_ID/usage" -H "Authorization: Bearer $TOKEN"
echo
echo "export SOVGATE_KEY=$KEY"
