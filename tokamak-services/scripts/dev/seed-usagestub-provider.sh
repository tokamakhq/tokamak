#!/usr/bin/env bash
#
# Register tests/cmd/usagestub as a PRICED provider on a local stack, so paid
# inference can run through the credit gate with no real provider key.
#
# Idempotent: re-running finds the existing provider and re-applies the price.
# Prints `TEST_BILLING_PAID_MODEL=<model_public_id>` last, for the e2e suite.
#
#   GW=http://localhost:8080 USAGESTUB_URL=http://usagestub:9876/v1 bash scripts/dev/seed-usagestub-provider.sh
#
# USAGESTUB_URL is the address CORE reaches the stub on (the compose service
# name), not the host port. The price is $1.00 per 1K prompt tokens and $2.00
# per 1K completion tokens — deliberately large, so the stub's fixed 13/7
# tokens settle as a visible $0.027 rather than a rounding artefact.
set -euo pipefail
GW=${GW:-http://localhost:8080}
USAGESTUB_URL=${USAGESTUB_URL:-http://usagestub:9876/v1}
PROVIDER_NAME=${PROVIDER_NAME:-usagestub}
MODEL_ID=${MODEL_ID:-usagestub-mini}

py(){ python3 -c "$1"; }
J=${TOKEN:-$(curl -sS -X POST "$GW/auth/preview-login" -H 'Content-Type: application/json' \
  | py 'import sys,json;print(json.load(sys.stdin)["access_token"])')}
auth=(-H "Authorization: Bearer $J" -H 'Content-Type: application/json')

PROVIDERS=$(curl -sS "$GW/v1/admin/providers" "${auth[@]}")
# Operator-supplied names reach python through the environment, not the
# source text — a value spliced into `-c` is code.
PID=$(echo "$PROVIDERS" | NAME="$PROVIDER_NAME" py "import os,sys,json
d=json.load(sys.stdin); d=d if isinstance(d,list) else d.get('data',[])
print(next((p['id'] for p in d if p.get('name')==os.environ['NAME']),''))")
if [ -z "$PID" ]; then
  echo "== registering provider $PROVIDER_NAME -> $USAGESTUB_URL"
  R=$(curl -sS -X POST "$GW/v1/admin/providers" "${auth[@]}" -d "{
    \"name\":\"$PROVIDER_NAME\",\"vendor\":\"openai\",\"base_url\":\"$USAGESTUB_URL\",
    \"api_key\":\"stub-key-not-checked\",\"active\":true,\"category\":\"llm\",
    \"auto_enable_new_models\":true,\"selected_model_ids\":[\"$MODEL_ID\",\"usagestub-error\"]}")
  echo "   -> $(echo "$R" | cut -c1-300)"
  PID=$(echo "$R" | py 'import sys,json;d=json.load(sys.stdin);print(d.get("id") or d.get("data",{}).get("id",""))')
  [ -n "$PID" ] || { echo "provider create returned no id" >&2; exit 1; }
else
  echo "== provider $PROVIDER_NAME exists ($PID); syncing models"
  curl -sS -X POST "$GW/v1/admin/providers/$PID/sync" "${auth[@]}" \
    -d "{\"auto_enable_new_models\":true,\"selected_model_ids\":[\"$MODEL_ID\",\"usagestub-error\"]}" | cut -c1-200; echo
fi

# Price EVERY model the provider serves, not just the one we chat with: core
# refuses to boot at TOKAMAK_BILLING_MODE=AUTHORITY while any servable
# provider-model row has no catalog pricing (its cost would be invented at the
# $3/$6 per 1M fallback), and usagestub also exposes "usagestub-error".
#
# Prices and activation go through the catalog admin API: the price is
# an OVERRIDE on the offering itself, because only an edit that targets an
# offering writes its provider_models.pricing when that is still empty (a model
# default is not mirrored into such an offering, which then stays unbillable and
# bypasses the credit gate). The offering is activated after it is priced. An
# offering already on the fixture price with a populated billing price gets no
# new version, so a re-run writes nothing. The script fails unless the
# offering's billing price is populated afterwards.
ROWS=$(curl -sS "$GW/v1/admin/models/provider-models" "${auth[@]}" | PID="$PID" py "import os,sys,json
d=json.load(sys.stdin); d=d if isinstance(d,list) else d.get('data',[])
for x in d:
    if x.get('provider_id')==os.environ['PID']: print(x['id'], x['model_public_id'], x['provider_original_model_id'])")
[ -n "$ROWS" ] || { echo "no provider models found for $PID after sync" >&2; exit 1; }
PUBLIC=""
while read -r PMID MPUB ORIG; do
  [ -n "$PMID" ] || continue
  echo "== pricing $PMID ($MPUB)"
  GW="$GW" J="$J" PMID="$PMID" MPUB="$MPUB" py '
import json, os, sys, urllib.error, urllib.parse, urllib.request
base = os.environ["GW"] + "/v1/admin/models/manage"
pmid, mpub = os.environ["PMID"], os.environ["MPUB"]
price = {"lines": [
    {"unit": "per_1k_prompt_tokens", "amount_micro_usd": 1000000, "currency": "USD"},
    {"unit": "per_1k_completion_tokens", "amount_micro_usd": 2000000, "currency": "USD"},
]}
reason = "seed-usagestub-provider: local paid-inference fixture"

def call(method, path, body=None):
    req = urllib.request.Request(base + path, method=method,
        data=None if body is None else json.dumps(body).encode(),
        headers={"Authorization": "Bearer " + os.environ["J"], "Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=30) as r:
            return json.load(r)
    except urllib.error.HTTPError as e:
        sys.exit("   %s %s -> HTTP %d: %s" % (method, path, e.code, e.read().decode(errors="replace")[:300]))

def units(p):
    return sorted((l["unit"], l["amount_micro_usd"]) for l in ((p or {}).get("lines") or []))

found = None
listing = call("GET", "/models?" + urllib.parse.urlencode({"q": mpub}))
for m in sorted(listing.get("data", []), key=lambda m: m["public_id"] != mpub):
    detail = call("GET", "/models/%d" % m["id"])
    found = next(((detail["model"], o) for o in detail["offerings"] if o["public_id"] == pmid), None)
    if found:
        break
if not found:
    sys.exit("   offering %s is not in the catalog admin API" % pmid)
model, offering = found
history = call("GET", "/models/%d/prices" % model["id"])
group = next((g for g in history.get("overrides") or [] if g["offering_id"] == offering["id"]), None)
current = next((v for v in (group or {}).get("versions") or [] if v.get("open")), None)

def billing_price():
    rows = json.load(urllib.request.urlopen(urllib.request.Request(
        os.environ["GW"] + "/v1/admin/models/provider-models",
        headers={"Authorization": "Bearer " + os.environ["J"]}), timeout=30))
    rows = rows if isinstance(rows, list) else rows.get("data", [])
    return next((r.get("pricing") for r in rows if r["id"] == pmid), None)

if current and units(current["price"]) == units(price) and units(billing_price()) == units(price):
    print("   offering %d already has the fixture override" % offering["id"])
else:
    v = call("POST", "/models/%d/prices" % model["id"],
             {"offering_id": offering["id"], "price": price, "reason": reason})
    print("   override version %d on offering %d" % (v["id"], offering["id"]))
if not offering["active"]:
    call("PATCH", "/offerings/%d" % offering["id"], {"active": True, "reason": reason})
    print("   activated offering %d" % offering["id"])
if units(billing_price()) != units(price):
    sys.exit("   offering %s has no billing price after the fixture override" % pmid)
' || exit 1
  [ "$ORIG" = "$MODEL_ID" ] && PUBLIC=$MPUB
done <<< "$ROWS"
[ -n "$PUBLIC" ] || { echo "provider model $MODEL_ID not found among the provider's models" >&2; exit 1; }
echo "TEST_BILLING_PAID_MODEL=$PUBLIC"
