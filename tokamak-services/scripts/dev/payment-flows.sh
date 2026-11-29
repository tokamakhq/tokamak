#!/usr/bin/env bash
#
# The payment-flow walk: every money path this stack has, driven end to end
# against a LIVE local stack and scripts/dev/fakestripe.
#
# WHY IT EXISTS. The unit and DB-backed suites prove the money core against a
# real PostgreSQL and an in-process fake. They cannot prove the surfaces a
# customer touches: the gateway's route policy, the delegation JWT, the
# checkout callback's binding token, the webhook's signature verification, the
# balance the web app reads, and the 402 envelope. This walk does, and it found
# things the suites could not — see the integration PR's body.
#
# WHAT IT IS NOT: it is not CI. It needs a stack, a provider stand-in and a
# handful of seeded rows, and it is written to be read as much as run.
#
# SETUP (see the integration PR body for the full recipe):
#   1. bring up a stack; note the gateway's host port
#   2. go build -o /tmp/fakestripe ./scripts/dev/fakestripe && /tmp/fakestripe \
#        -addr 127.0.0.1:12111 \
#        -webhook-url http://localhost:<gw>/v1/billing/webhooks/stripe \
#        -webhook-secret <the stack's TOKAMAK_BILLING_STRIPE_WEBHOOK_SECRET>
#   3. point billing at it with TOKAMAK_BILLING_STRIPE_BASE_URL (test band only —
#      stripegw refuses the override on the live band)
#   4. echo the billing subject id into /tmp/subj.txt and a user access token
#      into /tmp/tok.jwt
#
# Every money assertion POLLS rather than sleeps: the webhook path is
# store-then-drain by design (B3), so a fixed sleep tests the drain interval
# rather than the credit.
#
# IT NEEDS A FRESH BILLING SCHEMA, and it checks. The flows assert ABSOLUTE
# figures (credit 25.00, then 40.00, then 10.00) because that is what makes
# "credited the principal exactly" a statement about the fee arithmetic rather
# than about a delta. Run it twice without resetting and the second run reports
# failures that are really the first run's balance — so the precondition gate
# below refuses to start instead of producing that confusion. Reset with:
#
#   psql -c 'DROP SCHEMA tokamak_billing CASCADE' && docker restart <billing>
set -uo pipefail
# Every endpoint and credential comes from the environment, with the defaults
# compose.billing-dev.yml publishes. The internal token has NO default: the
# fixed 35-character value this script once carried was removed from compose
# because a committed token that authenticates is a credential. Read it from
# the checkout's .env (where `make setup` put it) when the caller did not.
ENV_FILE=${ENV_FILE:-"$(cd "$(dirname "$0")/../.." && pwd)/.env"}
envval(){ grep -E "^$1=" "$ENV_FILE" 2>/dev/null | tail -n1 | cut -d= -f2-; }
GW=${GW:-http://localhost:8080}
FAKE=${FAKE:-http://localhost:12111}
BILLING=${BILLING:-http://localhost:8093}
INT_TOKEN=${INT_TOKEN:-$(envval TOKAMAK_BILLING_INTERNAL_TOKENS | cut -d, -f1)}
OPS_TOKEN=${OPS_TOKEN:-$(envval TOKAMAK_BILLING_OPS_TOKENS | cut -d, -f1)}
SUBJ=${SUBJ:-$(cat "${SUBJ_FILE:-/tmp/subj.txt}")}
TOK=${TOK:-$(cat "${TOK_FILE:-/tmp/tok.jwt}")}
if [ -z "$INT_TOKEN" ]; then
  echo "INT_TOKEN is empty: set it, or run \`make -C tokamak-services setup\` so $ENV_FILE carries TOKAMAK_BILLING_INTERNAL_TOKENS" >&2
  exit 1
fi
if [ -z "$OPS_TOKEN" ]; then
  echo "OPS_TOKEN is empty: set it, or put TOKAMAK_BILLING_OPS_TOKENS in $ENV_FILE (the same value the stack runs with)" >&2
  exit 1
fi
PASS=0; FAIL=0
say(){ printf '\n\033[1m== %s\033[0m\n' "$*"; }
ok(){  PASS=$((PASS+1)); printf '  \033[32mPASS\033[0m %s\n' "$*"; }
no(){  FAIL=$((FAIL+1)); printf '  \033[31mFAIL\033[0m %s\n' "$*"; }
bint(){ if [ -n "${3:-}" ]; then curl -s -m 30 -X POST "$BILLING$1" -H "Authorization: Bearer $2" -H 'Content-Type: application/json' -d "$3"; else curl -s -m 30 "$BILLING$1" -H "Authorization: Bearer $2"; fi; }
field(){ python3 -c "import sys,json
try: d=json.load(sys.stdin)
except Exception: print(''); raise SystemExit
cur=d
for k in '$1'.split('.'):
    cur = cur.get(k) if isinstance(cur,dict) else None
    if cur is None: break
print('' if cur is None else cur)"; }
avail(){ curl -s -m 10 $GW/v1/billing/credits -H "Authorization: Bearer $TOK" | field available; }
# await_avail <predicate-python-expr on Decimal v> <label>
await_avail(){ local expr="$1" label="$2" i v
  for i in $(seq 1 40); do v=$(avail)
    # The figure crosses into python through the ENVIRONMENT, not the source
    # text: a value spliced into `-c` is code, and this file is the template
    # the next script copies. `expr` is this script's own literal.
    if [ -n "$v" ] && V="$v" python3 -c "
import os
from decimal import Decimal
v=Decimal(os.environ['V'])
raise SystemExit(0 if ($expr) else 1)"; then ok "$label (available=$v after ${i}s)"; return 0; fi
    sleep 1
  done
  no "$label — available stayed $v after 40s"; return 1; }

say "PRECONDITION — a fresh billing schema"
PRE=$(curl -s -m 10 $GW/v1/billing/credits -H "Authorization: Bearer $TOK")
PRE_AVAIL=$(echo "$PRE" | field available)
PRE_STATE=$(echo "$PRE" | field activation_state)
PRE_FROZEN=$(echo "$PRE" | field frozen)
echo "    available=$PRE_AVAIL activation_state=$PRE_STATE frozen=$PRE_FROZEN"
if [ -z "$PRE_AVAIL" ]; then
  no "the credits surface did not answer — is the stack up and the token valid?"; exit 1
fi
if [ "$PRE_AVAIL" != "0.000000000000" ] || [ "$PRE_FROZEN" = "True" ]; then
  no "this subject already holds credit or is frozen: the absolute assertions below
      would report the PREVIOUS run's balance as a failure. Reset the billing
      schema and re-provision, then run again."
  exit 1
fi
ok "the subject starts empty, so the figures below mean what they say"

say "FLOW 1 — an org lifecycle fact provisions the billing subject (BS-16)"
EV=$(python3 -c 'import uuid;print(uuid.uuid4())')
BODY="{\"event_id\":\"$EV\",\"kind\":\"org.created\",\"billing_subject_id\":\"$SUBJ\",\"subject_version\":1,\"occurred_at\":\"2026-08-31T10:00:00Z\",\"payload\":{\"billing_subject_id\":\"$SUBJ\",\"created_by\":\"user:1\",\"is_personal\":false}}"
R=$(bint /internal/v1/subjects/lifecycle "$INT_TOKEN" "$BODY"); echo "    -> $R"
case "$(echo "$R" | field outcome)" in
  applied) ok "org.created applied — the subject and its wallet exist" ;;
  stale)   ok "org.created is STALE: the subject already exists at this version or later (BS-11a's ordering rule)" ;;
  *)       no "org.created outcome unexpected" ;;
esac
R=$(bint /internal/v1/subjects/lifecycle "$INT_TOKEN" "$BODY"); echo "    -> $R"
[ "$(echo "$R" | field outcome)" = "duplicate" ] && ok "the same fact replays as duplicate (BS-16 key)" || no "replay was not recognised"
R=$(bint /internal/v1/subjects/lifecycle "$INT_TOKEN" "{\"event_id\":\"$(python3 -c 'import uuid;print(uuid.uuid4())')\",\"kind\":\"org.merged\",\"billing_subject_id\":\"$SUBJ\",\"subject_version\":9,\"payload\":{\"into_billing_subject_id\":\"$SUBJ\"}}")
echo "    -> $R"
echo "$R" | grep -q 'merged into itself' && ok "a self-merge is refused (LG-28b), and not acknowledged" || no "the self-merge was not refused"

say "FLOW 2 — the subject's status, as core's admission reads it"
ST=$(bint "/internal/v1/subjects/$SUBJ/status" "$INT_TOKEN"); echo "    -> $ST"
[ "$(echo "$ST" | field activation.mode)" = "DISABLED" ] && ok "activation mode DISABLED (the default posture)" || no "unexpected activation mode"
[ -n "$(echo "$ST" | field status.lease_id)" ] && ok "the status carries its C1b lease" || no "no lease on the status"

say "FLOW 3 — the customer buys credit: POST /v1/billing/deposits (public, via the gateway)"
KEY="payflow-$(date +%s)"
DEP=$(curl -s -m 20 -X POST $GW/v1/billing/deposits -H "Authorization: Bearer $TOK" \
  -H 'Content-Type: application/json' -d "{\"amount\":\"25.00\",\"currency\":\"USD\",\"client_operation_key\":\"$KEY\"}")
echo "    -> $DEP"
DEPID=$(echo "$DEP" | field deposit_id); SESS=$(echo "$DEP" | field checkout_session_id)
[ -n "$DEPID" ] && [ -n "$SESS" ] && ok "deposit $DEPID -> checkout $SESS" || { no "no deposit came back"; exit 1; }
P=$(echo "$DEP" | field quote.principal); F=$(echo "$DEP" | field quote.fee); G=$(echo "$DEP" | field quote.gross)
echo "    quote: principal=$P fee=$F gross=$G"
P="$P" F="$F" G="$G" python3 -c "
import os
from decimal import Decimal
p,f,g=Decimal(os.environ['P']),Decimal(os.environ['F']),Decimal(os.environ['G'])
# 5.5% of 25.00 = 1.375, rounded half-up at the minor unit = 1.38, and the
# customer pays principal+fee. The floor (0.80) does not bind at this size.
raise SystemExit(0 if f==Decimal('1.38') and g==p+f else 1)" \
  && ok "the fee is 5.5% (half-up at the minor unit) and is charged ON TOP of the principal" \
  || no "the quote does not match the launch schedule"
D2=$(curl -s -m 20 -X POST $GW/v1/billing/deposits -H "Authorization: Bearer $TOK" \
  -H 'Content-Type: application/json' -d "{\"amount\":\"25.00\",\"currency\":\"USD\",\"client_operation_key\":\"$KEY\"}" | field deposit_id)
[ "$D2" = "$DEPID" ] && ok "the same client_operation_key replays the same deposit" || no "a replay minted a second purchase: $D2"

say "FLOW 4 — the customer pays; the webhook is stored and the drain credits ONCE"
BEFORE=$(avail); echo "    available before: $BEFORE"
PAY=$(curl -s -m 30 -X POST "$FAKE/_control/pay?session=$SESS"); echo "    -> $PAY"
[ "$(echo "$PAY" | field webhook_status)" = "200" ] && ok "the webhook's Stripe-Signature verified" || no "the webhook was rejected"
[ "$(echo "$PAY" | field webhook_body)" = '{"received":true,"stored":true}' ] && ok "the event was STORED, not applied inline (B3's store-and-drain)" || no "unexpected webhook body"
await_avail "v == Decimal('25')" "the drain credited the principal exactly"
CREDITED=$(avail)

say "FLOW 4b — redelivering the SAME event must not credit twice"
curl -s -m 30 -X POST "$FAKE/_control/pay?session=$SESS" >/dev/null
sleep 12   # longer than the 10s drain interval, so a second credit WOULD have landed
NOW=$(avail); echo "    available after redelivery: $NOW"
[ "$NOW" = "$CREDITED" ] && ok "no double credit across the drain interval" || no "DOUBLE CREDIT: $CREDITED -> $NOW"

say "FLOW 5 — the deposit reads back terminal, with its grant and its refund window"
DGET=$(curl -s -m 10 "$GW/v1/billing/deposits/$DEPID" -H "Authorization: Bearer $TOK")
[ "$(echo "$DGET" | field payment_status)" = "SUCCEEDED" ] && ok "payment_status SUCCEEDED" || no "payment not succeeded"
[ "$(echo "$DGET" | field credited_principal)" = "25.000000000000" ] && ok "credited_principal is the principal, not the gross" || no "credited the wrong figure"
[ -n "$(echo "$DGET" | field grant_id)" ] && ok "the credit is a GRANT (a lot), not a scalar balance" || no "no grant id"
[ -n "$(echo "$DGET" | field credit_refundable_until)" ] && ok "the refund window is recorded on the deposit" || no "no refund window"

say "FLOW 6 — the audited operator refund (B4b), a real provider round trip"
REF=$(bint "/internal/v1/ops/deposits/$DEPID/refund" "$OPS_TOKEN" '{"actor":"payflow-operator","reason":"integration walk"}')
echo "    -> $REF"
[ "$(echo "$REF" | field refund_order.state)" = "SUCCEEDED" ] && ok "the refund order reached SUCCEEDED" || no "the refund order did not succeed"
[ -n "$(echo "$REF" | field refund_order.provider_refund_id)" ] && ok "it names the provider's refund object" || no "no provider refund id"
[ "$(echo "$REF" | field settled_by_this_call)" = "True" ] && ok "THIS call wrote the refund_debit" || no "the call did not settle"
await_avail "v == Decimal('0')" "the credit was taken back"

say "FLOW 6b — refunding again is a replay, not a second reversal"
REF2=$(bint "/internal/v1/ops/deposits/$DEPID/refund" "$OPS_TOKEN" '{"actor":"payflow-operator","reason":"retry"}')
[ "$(echo "$REF2" | field settled)" = "True" ] && ok "the retry still reports settled (the money DID go back)" || no "the retry lost the outcome"
[ "$(echo "$REF2" | field settled_by_this_call)" = "False" ] && ok "but it did not settle a second time" || no "the retry re-settled"
[ "$(avail)" = "0.000000000000" ] && ok "the balance did not move" || no "the retry moved money"
RCOUNT=$(curl -s -m 10 "$FAKE/_control/state" | python3 -c 'import sys,json;print(len(json.load(sys.stdin)["charges"]))')
echo "    charges at the provider: $RCOUNT"

say "FLOW 7 — a second purchase, then a DISPUTE freezes the wallet (B4a)"
KEY2="payflow-d-$(date +%s)"
DEP2=$(curl -s -m 20 -X POST $GW/v1/billing/deposits -H "Authorization: Bearer $TOK" \
  -H 'Content-Type: application/json' -d "{\"amount\":\"40.00\",\"currency\":\"USD\",\"client_operation_key\":\"$KEY2\"}")
DEPID2=$(echo "$DEP2" | field deposit_id); SESS2=$(echo "$DEP2" | field checkout_session_id)
[ -n "$SESS2" ] && ok "second deposit $DEPID2 -> $SESS2" || no "second deposit failed"
curl -s -m 30 -X POST "$FAKE/_control/pay?session=$SESS2" >/dev/null
await_avail "v == Decimal('40')" "the second purchase credited"
CH=$(curl -s -m 10 "$FAKE/_control/state" | SESS="$SESS2" python3 -c "
import os,sys,json
d=json.load(sys.stdin)
s=[x for x in d['sessions'] if x['id']==os.environ['SESS']][0]
print(s['charge'])")
echo "    charge: $CH"
DIS=$(curl -s -m 30 -X POST "$FAKE/_control/dispute?charge=$CH"); echo "    -> $DIS"
[ "$(echo "$DIS" | field webhook_status)" = "200" ] && ok "charge.dispute.created accepted" || no "the dispute webhook was rejected"
for i in $(seq 1 30); do
  FR=$(curl -s -m 10 $GW/v1/billing/credits -H "Authorization: Bearer $TOK" | field frozen)
  [ "$FR" = "True" ] && break; sleep 1
done
[ "$FR" = "True" ] && ok "the dispute FROZE the wallet (after ${i}s)" || no "the wallet was not frozen: frozen=$FR"
DQ=$(bint "/internal/v1/ops/disputes" "$OPS_TOKEN"); echo "    -> $(echo "$DQ" | head -c 300)"
echo "$DQ" | grep -q "$CH" && ok "the dispute is on the operator queue" || no "the dispute is not queued"

say "FLOW 8 — an EXTERNAL refund (a dashboard refund we did not issue) is reversed once"
KEY3="payflow-x-$(date +%s)"
DEP3=$(curl -s -m 20 -X POST $GW/v1/billing/deposits -H "Authorization: Bearer $TOK" \
  -H 'Content-Type: application/json' -d "{\"amount\":\"10.00\",\"currency\":\"USD\",\"client_operation_key\":\"$KEY3\"}")
DEPID3=$(echo "$DEP3" | field deposit_id); SESS3=$(echo "$DEP3" | field checkout_session_id)
curl -s -m 30 -X POST "$FAKE/_control/pay?session=$SESS3" >/dev/null
sleep 12
B3=$(avail); echo "    available with the third purchase: $B3"
CH3=$(curl -s -m 10 "$FAKE/_control/state" | SESS="$SESS3" python3 -c "
import os,sys,json
d=json.load(sys.stdin)
s=[x for x in d['sessions'] if x['id']==os.environ['SESS']][0]
print(s['charge'])")
XR=$(curl -s -m 30 -X POST "$FAKE/_control/external-refund?charge=$CH3"); echo "    -> $XR"
[ "$(echo "$XR" | field webhook_status)" = "200" ] && ok "charge.refunded (external) accepted" || no "the external-refund webhook was rejected"
sleep 12
X3=$(curl -s -m 10 "$GW/v1/billing/deposits/$DEPID3" -H "Authorization: Bearer $TOK")
echo "    refunded_total=$(echo "$X3" | field refunded_total) reversed_total=$(echo "$X3" | field reversed_total) exposure=$(echo "$X3" | field reversible_exposure)"
V="$(echo "$X3" | field refunded_total)" python3 -c "
import os
from decimal import Decimal
raise SystemExit(0 if Decimal(os.environ['V']) == Decimal('10') else 1)" \
  && ok "the external refund is booked on refunded_total" || no "refunded_total did not move"
V="$(echo "$X3" | field reversed_total)" python3 -c "
import os
from decimal import Decimal
raise SystemExit(0 if Decimal(os.environ['V']) == 0 else 1)" \
  && ok "reversed_total stays 0 — that column is B4a's CHARGEBACK aggregate, not a refund" || no "a refund was booked as a chargeback"
await_avail "v == Decimal('0')" "the external refund took the credit back"
curl -s -m 30 -X POST "$FAKE/_control/external-refund?charge=$CH3" >/dev/null 2>&1
sleep 12
X3B=$(curl -s -m 10 "$GW/v1/billing/deposits/$DEPID3" -H "Authorization: Bearer $TOK")
[ "$(echo "$X3B" | field refunded_total)" = "$(echo "$X3" | field refunded_total)" ] \
  && ok "a redelivered external refund does not book twice" || no "the external refund was double-counted"

say "FLOW 9 — the inbox and the deposit queue an operator can actually read"
IB=$(bint "/internal/v1/ops/inbox" "$OPS_TOKEN"); echo "    -> $(echo "$IB" | head -c 240)"
echo "$IB" | grep -q 'events\|count\|\[\]' && ok "the ops inbox answers" || no "the ops inbox did not answer"
DL=$(bint "/internal/v1/ops/deposits" "$OPS_TOKEN")
echo "    -> $(echo "$DL" | head -c 200)"
echo "$DL" | grep -q 'deposits\|count' && ok "the ops deposit queue answers (it lists the NONTERMINAL ones, so a credited deposit is correctly absent)" || no "the ops deposit queue did not answer"

printf '\n\033[1m%d passed, %d failed\033[0m\n' "$PASS" "$FAIL"
