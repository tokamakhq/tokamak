#!/usr/bin/env bash
# Bring your own key, end to end against a running stack with
# compose.byok-dev.yml (byokstub fakes Anthropic and OpenAI):
#
#   add a key → it serves → metered at the internal price, charged nothing →
#   the key is revoked upstream → auto-disabled → fallback to Tokamak →
#   Your key only → 503 → an inference API key cannot touch provider keys.
#
# Usage: tokamak-services/tests/e2e/byok/walk.sh
#   GW=http://localhost:8080  STUB=http://localhost:9877
#   ORG_ID=<an existing org to walk in; omitted = a fresh org, archived at the end>
#   FALLBACK_PROVIDER=<platform provider public id to point at byokstub for the
#   fallback leg; omitted = fallback assertions are skipped>
#   DB_CONTAINER=tokamak-api-db-1  DB_SCHEMA=llm_api
set -euo pipefail

GW=${GW:-http://localhost:8080}
ORG_ID=${ORG_ID:-}
STUB=${STUB:-http://localhost:9877}
DB_CONTAINER=${DB_CONTAINER:-tokamak-api-db-1}
DB_SCHEMA=${DB_SCHEMA:-llm_api}
ANTHROPIC_KEY=${ANTHROPIC_KEY:-sk-ant-test-good-e2e-$RANDOM}
OPENAI_KEY=${OPENAI_KEY:-sk-proj-test-good-e2e-$RANDOM}
PASS=0

say() { printf '\n\033[1m== %s\033[0m\n' "$*"; }
ok() { PASS=$((PASS + 1)); printf '  \033[32mok\033[0m %s\n' "$*"; }
die() { printf '  \033[31mFAIL\033[0m %s\n' "$*"; exit 1; }
json() { python3 -c "import sys,json; d=json.load(sys.stdin); print(eval(sys.argv[1], {'d': d}))" "$1"; }
sql() { docker exec "$DB_CONTAINER" psql -U tokamak -d tokamak -tAc "SET search_path=$DB_SCHEMA; $1" | tail -n +2; }

token() {
  curl -fsS -X POST "$GW/auth/preview-login" -H 'Content-Type: application/json' | json "d['access_token']"
}
J=$(token)
H=(-H "Authorization: Bearer $J" -H 'Content-Type: application/json')
# Without ORG_ID the walk makes its own organization and archives it at the
# end, so it never switches features on, adds keys or writes usage in a real one.
if [ -z "$ORG_ID" ]; then
  ORG_ID=$(curl -fsS -X POST "$GW/v1/admin/organizations" "${H[@]}" \
    -d "{\"name\":\"BYOK API walk $(date +%s)\",\"owner_email\":\"${OWNER_EMAIL:-dev@tokamak.local}\"}" | json "d['data']['id']")
  trap 'curl -fsS -X POST "$GW/v1/admin/organizations/$ORG_ID/archive" "${H[@]}" >/dev/null || true' EXIT
  for _ in $(seq 30); do
    curl -fsS "$GW/v1/me/organizations" "${H[@]}" | grep -q "\"id\":$ORG_ID[,}]" && break
    sleep 1
  done
fi
curl -fsS -X PUT "$GW/v1/me/active-organization" "${H[@]}" -d "{\"organization_id\":$ORG_ID}" >/dev/null
J=$(token)
H=(-H "Authorization: Bearer $J" -H 'Content-Type: application/json')
api() { curl -sS -w '\n%{http_code}' "$@" "${H[@]}"; }
body() { sed '$d'; }
code() { tail -n1; }
curl -fsS -X POST "$STUB/_stub/reset" >/dev/null

say "0. The feature is off until a platform admin enables it"
curl -fsS -X PATCH "$GW/v1/admin/organizations/$ORG_ID/features" "${H[@]}" -d '{"features":{"byok":false}}' >/dev/null
out=$(api "$GW/v1/admin/active-org/provider-credentials")
[ "$(echo "$out" | code)" = 403 ] && echo "$out" | body | grep -q byok_disabled && ok "403 byok_disabled while off" || die "feature gate: $out"
curl -fsS -X PATCH "$GW/v1/admin/organizations/$ORG_ID/features" "${H[@]}" -d '{"features":{"byok":true}}' >/dev/null
curl -fsS -X PUT "$GW/v1/admin/organizations/$ORG_ID/byok" "${H[@]}" -d '{"fee_bps":0,"allow_fallback":true,"allowed_kinds":["anthropic","openai"]}' >/dev/null
curl -fsS -X PUT "$GW/v1/admin/active-org/provider-credentials/settings" "${H[@]}" -d '{"precedence":"org_first"}' >/dev/null
ok "byok on, org_first"

# Remove keys a previous run left, so the walk starts from zero.
for id in $(curl -fsS "$GW/v1/admin/active-org/provider-credentials" "${H[@]}" | json "' '.join(c['id'] for c in d['data']['credentials'])"); do
  curl -fsS -X DELETE "$GW/v1/admin/active-org/provider-credentials/$id" "${H[@]}" >/dev/null
done

say "1. Discover: test the pasted key and propose the template"
d=$(curl -fsS -X POST "$GW/v1/admin/active-org/provider-credentials/discover" "${H[@]}" -d "{\"kind\":\"anthropic\",\"api_key\":\"$ANTHROPIC_KEY\"}")
[ "$(echo "$d" | json "d['data']['probe']['ok']")" = True ] || die "probe: $d"
[ "$(echo "$d" | json "[m['access'] for m in d['data']['models'] if m['model_public_id']=='anthropic/claude-fable-5'][0]")" = denied ] || die "fable-5 must be denied: $d"
[ "$(echo "$d" | json "[m['access'] for m in d['data']['models'] if m['model_public_id']=='anthropic/claude-sonnet-5'][0]")" = verified ] || die "sonnet-5 must be verified"
echo "$d" | json "d['data']['client_defaults']['sonnet']" | grep -q "anthropic/claude-sonnet-5" || die "client defaults"
ok "probe ok, sonnet-5 verified, fable-5 denied, client defaults present"
bad=$(api -X POST "$GW/v1/admin/active-org/provider-credentials" -d '{"kind":"anthropic","alias":"x","api_key":"sk-ant-test-revoked-1"}')
[ "$(echo "$bad" | code)" = 422 ] && ok "a rejected key is not stored (422 key_rejected)" || die "rejected key: $bad"

say "2. Create the Anthropic and OpenAI keys"
a=$(curl -fsS -X POST "$GW/v1/admin/active-org/provider-credentials" "${H[@]}" -d "{\"kind\":\"anthropic\",\"alias\":\"Acme Anthropic (prod)\",\"api_key\":\"$ANTHROPIC_KEY\"}")
AID=$(echo "$a" | json "d['data']['id']")
echo "$a" | grep -q "$ANTHROPIC_KEY" && die "the secret must never be returned"
[ "$(echo "$a" | json "d['data']['secret_hint']")" = "sk-ant-…${ANTHROPIC_KEY: -4}" ] || die "hint"
o=$(curl -fsS -X POST "$GW/v1/admin/active-org/provider-credentials" "${H[@]}" -d "{\"kind\":\"openai\",\"alias\":\"Acme OpenAI\",\"api_key\":\"$OPENAI_KEY\"}")
OID=$(echo "$o" | json "d['data']['id']")
ok "created $AID ($(echo "$a" | json "d['data']['models_enabled']") models) and $OID; secret not echoed"
sql "SELECT ciphertext FROM org_provider_credentials WHERE public_id='$AID'" | grep -q "$ANTHROPIC_KEY" && die "secret stored in clear"
ok "secret is ciphertext at rest"

say "3. Internal price: 20% off every Anthropic model"
curl -fsS -X POST "$GW/v1/admin/active-org/model-prices/bulk-discount" "${H[@]}" -d '{"kind":"anthropic","discount_bps":2000}' >/dev/null
p=$(curl -fsS "$GW/v1/admin/active-org/model-prices" "${H[@]}")
[ "$(echo "$p" | json "[m['price']['input_per_m'] for m in d['data']['models'] if m['model_public_id']=='anthropic/claude-sonnet-5'][0]")" = 1.6 ] || die "discounted price: $p"
ok "anthropic/claude-sonnet-5 internal price \$1.6/M (list \$2/M)"

say "4. A Claude Code request is served by the org key"
before=$(sql "SELECT count(*) FROM token_usage WHERE organization_id=$ORG_ID AND credential_source='org_key'")
r=$(curl -sS -D /tmp/byok-h.txt "$GW/v1/messages" "${H[@]}" -H 'anthropic-version: 2023-06-01' \
  -d '{"model":"claude-sonnet-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}')
echo "$r" | grep -q "your own Anthropic key" || die "not served by the org key: $r"
grep -qi "X-Tokamak-Credential-Source: org_key" /tmp/byok-h.txt || die "credential source header"
ok "answered by byokstub through the org key (bare claude-sonnet-5 normalized)"
sleep 2
row=$(sql "SELECT credential_source||'|'||cost_basis||'|'||estimated_cost_usd::numeric(20,6)||'|'||list_cost_usd::numeric(20,6)||'|'||provider_cost_usd::numeric(20,6)||'|'||(org_credential_id IS NOT NULL) FROM token_usage WHERE organization_id=$ORG_ID AND credential_source='org_key' ORDER BY created_at DESC LIMIT 1")
# 1200 in + 300 out + 800 cache-read at $1.6/$8/$0.16 per M = 0.00192+0.0024+0.000128
[ "$row" = "org_key|byok_internal|0.004448|0.005560|0.000000|true" ] || die "usage row: $row"
ok "row: org_key, byok_internal, internal \$0.004448, list \$0.005560, cost to serve 0"
curl -fsS "$GW/v1/messages" "${H[@]}" -H 'anthropic-version: 2023-06-01' \
  -d '{"model":"anthropic/claude-sonnet-5","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}' | grep -q message_stop || die "stream"
ok "streaming served"
c=$(curl -fsS "$GW/v1/chat/completions" "${H[@]}" -d '{"model":"openai/gpt-6-sol","messages":[{"role":"user","content":"hi"}]}')
echo "$c" | grep -q "your own OpenAI key" || die "chat: $c"
rs=$(curl -fsS "$GW/v1/responses" "${H[@]}" -d '{"model":"openai/gpt-6-sol","input":"hi","store":false}')
echo "$rs" | grep -q "your own OpenAI key" || die "responses: $rs"
ok "chat completions and responses served by the OpenAI key"
# A stored response lives in the org's OpenAI account: its follow-ups go there.
st=$(curl -fsS "$GW/v1/responses" "${H[@]}" -d '{"model":"openai/gpt-6-sol","input":"remember this"}')
RID=$(echo "$st" | json "d['id']")
sleep 1
g=$(curl -sS -w '\n%{http_code}' "$GW/v1/responses/$RID" "${H[@]}")
[ "$(echo "$g" | code)" = 200 ] && echo "$g" | body | grep -q "\"$RID\"" || die "retrieve through the org key: $g"
[ "$(sql "SELECT count(*) FROM response_routes WHERE response_id='$RID' AND org_credential_id IS NOT NULL AND provider_id IS NULL")" = 1 ] || die "route names the org key"
d=$(curl -sS -w '\n%{http_code}' -X DELETE "$GW/v1/responses/$RID" "${H[@]}")
[ "$(echo "$d" | code)" = 200 ] && echo "$d" | body | grep -q '"deleted":true' || die "delete through the org key: $d"
[ "$(curl -sS -o /dev/null -w '%{http_code}' "$GW/v1/responses/$RID" "${H[@]}")" = 404 ] || die "the deleted response is gone upstream"
ok "a stored response is retrieved and deleted through the org key that made it"

say "5. Models, member view and the usage split"
curl -fsS "$GW/v1/models" "${H[@]}" | grep -q '"openai/gpt-6-sol"' || die "/v1/models"
m=$(curl -fsS "$GW/v1/me/org-provider-models" "${H[@]}")
[ "$(echo "$m" | json "d['data']['byok_enabled']")" = True ] || die "member view: $m"
sleep 2
u=$(curl -fsS "$GW/v1/admin/active-org/byok/usage?days=7" "${H[@]}")
[ "$(echo "$u" | json "d['data']['totals']['requests_via_keys'] >= 4")" = True ] || die "split: $u"
[ "$(echo "$u" | json "all(float(s['charged_usd']) == 0 for s in d['data']['by_source'] if s['source']=='org_key')")" = True ] || die "charged on org key: $u"
ok "via keys $(echo "$u" | json "d['data']['totals']['requests_via_keys']") requests, internal \$$(echo "$u" | json "d['data']['totals']['via_keys_cost_usd']"), charged \$0.00"

say "5b. A custom mapping, and a model the account no longer has"
cur=$(curl -fsS "$GW/v1/admin/active-org/provider-credentials/$AID" "${H[@]}")
MAP=$(echo "$cur" | json "__import__('json').dumps([{'model_public_id':m['model_public_id'],'upstream_model_id':m['upstream_model_id'],'enabled':m['enabled']} for m in d['data']['models'] if m['model_public_id'] not in ('anthropic/claude-opus-5-5','anthropic/claude-haiku-4-5-20251001')])")
curl -fsS -X PUT "$GW/v1/admin/active-org/provider-credentials/$AID/models" "${H[@]}" -d "{\"models\": $(echo "$MAP" | python3 -c "import sys,json; m=json.load(sys.stdin); m+=[{'model_public_id':'anthropic/claude-opus-5-5','upstream_model_id':'claude-opus-5-5-20260801','enabled':True},{'model_public_id':'anthropic/claude-haiku-4-5-20251001','upstream_model_id':'retired-claude-haiku-4-5','enabled':True}]; print(json.dumps(m))")}" >/dev/null
o=$(curl -fsS "$GW/v1/messages" "${H[@]}" -H 'anthropic-version: 2023-06-01' -d '{"model":"anthropic/claude-opus-5-5","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}')
[ "$(echo "$o" | json "d['model']")" = claude-opus-5-5-20260801 ] || die "the custom upstream id is what the provider sees: $o"
ok "a custom mapping sends the pinned snapshot upstream"
r404=$(curl -sS -D /tmp/byok-h404.txt -w '\n%{http_code}' "$GW/v1/messages" "${H[@]}" -H 'anthropic-version: 2023-06-01' -d '{"model":"anthropic/claude-haiku-4-5-20251001","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}')
if [ -n "${FALLBACK_PROVIDER:-}" ]; then
  [ "$(echo "$r404" | code)" = 200 ] && grep -qi "X-Tokamak-Credential-Source: org_key_fallback" /tmp/byok-h404.txt || die "a retired model falls back: $r404"
fi
st=$(curl -fsS "$GW/v1/admin/active-org/provider-credentials/$AID" "${H[@]}")
[ "$(echo "$st" | json "[(m['access'],m['enabled']) for m in d['data']['models'] if m['model_public_id']=='anthropic/claude-haiku-4-5-20251001'][0]")" = "('unlisted', False)" ] || die "the retired mapping stops: $st"
[ "$(echo "$st" | json "d['data']['status']")" = active ] || die "the key keeps serving its other models"
ok "a 404 model_not_found stops only that mapping; the key stays active"

say "5c. A budget may leave key-served traffic out"
bp=$(curl -fsS -X POST "$GW/v1/admin/active-org/usage-limits/policies?expected_organization_id=$ORG_ID" "${H[@]}" \
  -d "{\"scope_kind\":\"organization\",\"scope_id\":$ORG_ID,\"window_seconds\":3600,\"limit_requests\":1,\"enforcement_mode\":\"block\",\"exclude_org_key\":true,\"enabled\":true}")
PID=$(echo "$bp" | json "d.get('id') or d['policy']['id']")
for i in 1 2 3; do
  [ "$(curl -sS -o /dev/null -w '%{http_code}' "$GW/v1/messages" "${H[@]}" -H 'anthropic-version: 2023-06-01' -d '{"model":"anthropic/claude-sonnet-5","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}')" = 200 ] || die "a Tokamak-only budget must not limit key-served requests"
done
curl -fsS -X PATCH "$GW/v1/admin/active-org/usage-limits/policies/$PID?expected_organization_id=$ORG_ID" "${H[@]}" -d '{"exclude_org_key":false}' >/dev/null
codes=""
for i in 1 2; do
  codes="$codes $(curl -sS -o /tmp/byok-budget-body.txt -w '%{http_code}' "$GW/v1/messages" "${H[@]}" -H 'anthropic-version: 2023-06-01' -d '{"model":"anthropic/claude-sonnet-5","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}')"
done
echo "$codes" | grep -q 429 || die "the same budget counting key traffic blocks at its limit: $codes $(cat /tmp/byok-budget-body.txt)"
sp=$(curl -fsS "$GW/v1/admin/active-org/byok/budget-usage" "${H[@]}")
echo "$sp" | grep -q "\"policy_id\":$PID" || die "the budget split lists the budget: $sp"
curl -fsS -X DELETE "$GW/v1/admin/active-org/usage-limits/policies/$PID?expected_organization_id=$ORG_ID" "${H[@]}" >/dev/null
ok "a Tokamak-only budget lets key traffic through; counting it, the budget blocks at its limit"

say "6. An inference API key cannot touch provider keys"
k=$(curl -fsS -X POST "$GW/auth/api-keys" "${H[@]}" -d '{"name":"byok-e2e-inference"}' | json "d.get('key') or d.get('data',{}).get('key')")
kc=$(curl -sS -o /dev/null -w '%{http_code}' "$GW/v1/admin/active-org/provider-credentials" -H "Authorization: Bearer $k")
[ "$kc" = 403 ] || [ "$kc" = 401 ] || die "inference key reached provider keys: $kc"
ok "sk_live inference key refused ($kc)"
curl -fsS "$GW/v1/messages" -H "Authorization: Bearer $k" -H 'Content-Type: application/json' -H 'anthropic-version: 2023-06-01' \
  -d '{"model":"claude-sonnet-5","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}' | grep -q "your own Anthropic key" || die "api-key inference"
ok "…but the same key's inference is served by the org key"

say "7. A repeated 403 on one model denies the mapping, not the key"
curl -sS "$GW/v1/admin/active-org/provider-credentials/$AID/models" -X PUT "${H[@]}" \
  -d '{"models":[{"model_public_id":"anthropic/claude-sonnet-5","upstream_model_id":"claude-sonnet-5","enabled":true},{"model_public_id":"anthropic/claude-fable-5","upstream_model_id":"claude-fable-5","enabled":true}]}' >/dev/null
fable() { curl -sS -o /dev/null "$GW/v1/messages" "${H[@]}" -H 'anthropic-version: 2023-06-01' -d '{"model":"anthropic/claude-fable-5","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}'; }
fable
st=$(curl -fsS "$GW/v1/admin/active-org/provider-credentials/$AID" "${H[@]}")
[ "$(echo "$st" | json "[m['access'] for m in d['data']['models'] if m['model_public_id']=='anthropic/claude-fable-5'][0]")" != denied ] || die "one 403 must not deny the mapping"
fable; fable  # the third 403 within 10 minutes denies it
st=$(curl -fsS "$GW/v1/admin/active-org/provider-credentials/$AID" "${H[@]}")
[ "$(echo "$st" | json "d['data']['status']")" = active ] || die "403 must not disable the key"
[ "$(echo "$st" | json "[m['access'] for m in d['data']['models'] if m['model_public_id']=='anthropic/claude-fable-5'][0]")" = denied ] || die "mapping not denied"
ok "one 403 leaves fable-5 serving; the third denies it; the key stays active"

if [ -n "${FALLBACK_PROVIDER:-}" ]; then
  say "8. The key is revoked upstream → auto-disabled → fallback to Tokamak"
  curl -fsS -X POST "$STUB/_stub/revoke" -d "{\"key\":\"$ANTHROPIC_KEY\"}" >/dev/null
  f=$(curl -sS -D /tmp/byok-h.txt "$GW/v1/messages" "${H[@]}" -H 'anthropic-version: 2023-06-01' \
    -d '{"model":"anthropic/claude-sonnet-5","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}')
  echo "$f" | grep -q '"type":"message"' || die "fallback did not serve: $f"
  grep -qi "X-Tokamak-Credential-Source: org_key_fallback" /tmp/byok-h.txt || die "fallback header"
  [ "$(curl -fsS "$GW/v1/admin/active-org/provider-credentials/$AID" "${H[@]}" | json "d['data']['status']")" = invalid ] || die "not auto-disabled"
  sleep 2
  [ "$(sql "SELECT credential_source FROM token_usage WHERE organization_id=$ORG_ID ORDER BY created_at DESC LIMIT 1")" = org_key_fallback ] || die "fallback row"
  ok "served on Tokamak capacity, key auto-disabled, row tagged org_key_fallback"
  # What a member is told must match what just happened: Tokamak serves it.
  fb=$(curl -fsS "$GW/v1/me/org-provider-models" "${H[@]}" | json "[m['falls_back'] for m in d['data']['models'] if m['model_public_id']=='anthropic/claude-sonnet-5'][0]")
  [ "$fb" = True ] || die "member view: sonnet-5 should fall back, got $fb"
  ok "the member view says the failed key's model falls back to Tokamak"

  say "9. Your key only: rotate, pin, revoke again → 503"
  NEW_KEY="sk-ant-test-good-e2e-rotated-$RANDOM"
  curl -fsS -X POST "$GW/v1/admin/active-org/provider-credentials/$AID/rotate" "${H[@]}" -d "{\"api_key\":\"$NEW_KEY\"}" | grep -q '"status":"active"' || die "rotate"
  ok "rotation re-enabled the key"
  curl -fsS -X PUT "$GW/v1/admin/active-org/provider-credentials/settings" "${H[@]}" -d '{"precedence":"org_only"}' >/dev/null
  curl -fsS -X POST "$STUB/_stub/revoke" -d "{\"key\":\"$NEW_KEY\"}" >/dev/null
  n=$(curl -sS -w '\n%{http_code}' "$GW/v1/messages" "${H[@]}" -H 'anthropic-version: 2023-06-01' \
    -d '{"model":"anthropic/claude-sonnet-5","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}')
  [ "$(echo "$n" | code)" = 503 ] && echo "$n" | grep -q byok_key_unavailable || die "org_only: $n"
  # The key is now disabled; the next request must still refuse, not reach Tokamak.
  n=$(curl -sS -w '\n%{http_code}' "$GW/v1/messages" "${H[@]}" -H 'anthropic-version: 2023-06-01' \
    -d '{"model":"anthropic/claude-sonnet-5","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}')
  [ "$(echo "$n" | code)" = 503 ] && echo "$n" | grep -q byok_key_unavailable || die "org_only after the key went down: $n"
  ok "503 byok_key_unavailable, no fallback, also once the key is disabled"
  fb=$(curl -fsS "$GW/v1/me/org-provider-models" "${H[@]}" | json "[m['falls_back'] for m in d['data']['models'] if m['model_public_id']=='anthropic/claude-sonnet-5'][0]")
  [ "$fb" = False ] || die "member view under org_only: sonnet-5 must not claim a fallback, got $fb"
  ok "under Your key only, the member view says the model is unavailable, as the 503 is"
  curl -fsS -X PUT "$GW/v1/admin/active-org/provider-credentials/settings" "${H[@]}" -d '{"precedence":"org_first"}' >/dev/null
  curl -fsS -X POST "$STUB/_stub/reset" >/dev/null
  curl -fsS -X POST "$GW/v1/admin/active-org/provider-credentials/$AID/rotate" "${H[@]}" -d "{\"api_key\":\"$NEW_KEY\"}" >/dev/null
else
  say "8–9. Fallback legs skipped (set FALLBACK_PROVIDER to a platform provider pointed at byokstub)"
fi

say "10. Delete stops use on the next request"
DEL_KEY="sk-proj-test-good-e2e-del-$RANDOM"
x=$(curl -fsS -X POST "$GW/v1/admin/active-org/provider-credentials" "${H[@]}" -d "{\"kind\":\"openai\",\"alias\":\"temp\",\"api_key\":\"$DEL_KEY\",\"sort_order\":0}")
XID=$(echo "$x" | json "d['data']['id']")
curl -fsS -o /dev/null -w '' -X DELETE "$GW/v1/admin/active-org/provider-credentials/$XID" "${H[@]}"
[ "$(sql "SELECT count(*) FROM org_provider_credentials WHERE public_id='$XID' AND deleted_at IS NULL")" = 0 ] || die "delete"
[ "$(sql "SELECT ciphertext FROM org_provider_credentials WHERE public_id='$XID'")" = "" ] || die "a deleted key's secret must be erased"
ok "deleted, secret erased"

say "11. With BYOK switched off, a stored key can still be removed"
curl -fsS -X PATCH "$GW/v1/admin/organizations/$ORG_ID/features" "${H[@]}" -d '{"features":{"byok":false}}' >/dev/null
[ "$(api "$GW/v1/admin/active-org/provider-credentials" | code)" = 403 ] || die "management is off"
[ "$(api -X DELETE "$GW/v1/admin/organizations/$ORG_ID/byok/credentials/$OID" | code)" = 204 ] || die "console delete"
[ "$(sql "SELECT ciphertext FROM org_provider_credentials WHERE public_id='$OID'")" = "" ] || die "console delete must erase the secret"
[ "$(api -X DELETE "$GW/v1/admin/active-org/provider-credentials/$AID" | code)" = 204 ] || die "owner delete while off"
ok "console and owner deletes work while BYOK is off"

printf '\n\033[32mBYOK walk passed: %d checks\033[0m\n' "$PASS"
