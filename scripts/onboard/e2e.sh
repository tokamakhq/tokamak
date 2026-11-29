#!/usr/bin/env bash
#
# Fresh-stack acceptance test for the onboarding flow (docs/onboarding.md).
#
#   bash scripts/onboard/e2e.sh [--keep] [--project NAME]
#
# Brings up a COMPLETELY ISOLATED stack: its own compose project, its own network,
# fresh volumes, a throwaway env file, and host ports from 49000-49999 only. It
# never touches tokamak-services/.env or any other project. Then it runs the real
# user path (make start, onboard, rerun, doctor, a deliberate failure) and asserts
# the outcome from the outside with curl and the usage API.
#
# Not part of the default CI: the first run builds every image (about 15 minutes
# on 4 cores). Needs Docker with the Compose plugin, make, python3 and curl.
#
# Environment:
#   E2E_DIR           working directory for the env file and credentials (default: mktemp)
#   E2E_REAL_BASE_URL, E2E_REAL_KEY_ENV, E2E_REAL_MODEL, E2E_REAL_PRICE_IN, E2E_REAL_PRICE_OUT
#                     optional: also onboard ONE real OpenAI-compatible endpoint (spends real
#                     money, keep it tiny). E2E_REAL_KEY_ENV names the variable holding the key.
set -euo pipefail

KEEP=0
PROJECT=tokamak-onb
while [ $# -gt 0 ]; do
  case "$1" in
    --keep) KEEP=1 ;;
    --project) PROJECT=${2:?--project needs a name}; shift ;;
    -h|--help) sed -n '2,22p' "$0"; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
  shift
done

# A port or URL exported in the calling shell would override the throwaway env file
# (Compose gives the process environment priority), so start from a clean slate.
for v in GATEWAY_HTTP_PORT TOKAMAK_GATEWAY_HTTP_PORT GATEWAY_METRICS_PORT WEB_PORT ADMIN_PORT DOCS_PORT POSTGRES_PORT POSTGRES_HOST_PORT \
         REDIS_PORT API_PUBLIC_URL TOKAMAK_API_BASE_URL TOKAMAK_DELEGATION_JWKS_URL ADMIN_BACKEND_URL CORS_ALLOWED_ORIGINS \
         TOKAMAK_AUTH_BROWSER_ORIGINS TOKAMAK_NETWORK_NAME COMPOSE_PROFILES PREVIEW_AUTH_MODE; do unset "$v"; done

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
DOCKER_DIR=$ROOT/infra/docker/tokamak
E2E_DIR=${E2E_DIR:-$(mktemp -d "${TMPDIR:-/tmp}/tokamak-onboard-e2e.XXXXXX")}
mkdir -p "$E2E_DIR"
ENV_FILE=$E2E_DIR/env
NETWORK=${PROJECT//-/_}_net
TIMINGS=$E2E_DIR/timings.txt
: > "$TIMINGS"
PASS=0
FAIL=0

say()  { printf '\n== %s\n' "$*"; }
ok()   { PASS=$((PASS + 1)); printf '  PASS  %s\n' "$*"; }
bad()  { FAIL=$((FAIL + 1)); printf '  FAIL  %s\n' "$*"; }
check(){ local what=$1; shift; if "$@"; then ok "$what"; else bad "$what"; fi; }
# Timings go to the timings file and stderr, never stdout: some steps capture stdout as JSON.
timed(){ local name=$1 t0 t1 rc=0; shift; t0=$(date +%s); "$@" || rc=$?; t1=$(date +%s); printf '%s %ss\n' "$name" $((t1 - t0)) | tee -a "$TIMINGS" >&2; return "$rc"; }
py()   { python3 -c "$@"; }

# ---- guards: this script may only ever touch its own project --------------------
if docker compose ls -a --format json 2>/dev/null | py 'import sys,json
name=sys.argv[1]
d=json.load(sys.stdin)
sys.exit(0 if any(p.get("Name")==name for p in d) else 1)' "$PROJECT"; then
  echo "refusing to run: a compose project named '$PROJECT' already exists. Pick another with --project or remove it yourself." >&2
  exit 1
fi
if docker network inspect "$NETWORK" >/dev/null 2>&1; then
  echo "refusing to run: network '$NETWORK' already exists" >&2; exit 1
fi

dc() { docker compose --env-file "$ENV_FILE" -p "$PROJECT" -f "$DOCKER_DIR/compose.yml" "$@"; }

teardown() {
  if [ "$KEEP" = 1 ]; then
    echo; echo "stack kept: project $PROJECT, env $ENV_FILE"
    echo "  remove it with: docker compose --env-file $ENV_FILE -p $PROJECT -f $DOCKER_DIR/compose.yml down -v --remove-orphans (with COMPOSE_PROFILES='*')"
    return
  fi
  say "teardown ($PROJECT only)"
  COMPOSE_PROFILES='*' dc down -v --remove-orphans >/dev/null 2>&1 || true
  docker network rm "$NETWORK" >/dev/null 2>&1 || true
}
trap teardown EXIT

# ---- isolated env: ports 49000-49999, own network, generated secrets --------------
say "environment ($E2E_DIR)"
make -s -C "$ROOT/tokamak-services" setup ENV_FILE="$ENV_FILE" >/dev/null
PORTS=$(py '
import random, socket
picked = []
while len(picked) < 7:
    p = random.randint(49000, 49999)
    if p in picked: continue
    with socket.socket() as s:
        if s.connect_ex(("127.0.0.1", p)) != 0: picked.append(p)
print(*picked)')
read -r GW GWM WEB ADMIN DOCS PG REDIS <<< "$PORTS"
py '
import sys
path, gw, gwm, web, admin, docs, pg, redis, net = sys.argv[1:]
origins = ",".join(f"http://{h}:{p}" for p in (web, admin) for h in ("localhost", "127.0.0.1"))
ov = {
  "GATEWAY_HTTP_PORT": gw, "GATEWAY_METRICS_PORT": gwm, "WEB_PORT": web, "ADMIN_PORT": admin, "DOCS_PORT": docs,
  "POSTGRES_HOST_PORT": pg, "REDIS_PORT": redis, "TOKAMAK_NETWORK_NAME": net,
  "API_PUBLIC_URL": f"http://localhost:{gw}/", "TOKAMAK_API_BASE_URL": f"http://localhost:{gw}/",
  "TOKAMAK_DELEGATION_JWKS_URL": f"http://tokamak-gateway:{gw}/.well-known/tokamak-authz-jwks.json",
  "ADMIN_BACKEND_URL": f"http://tokamak-gateway:{gw}",
  "CORS_ALLOWED_ORIGINS": origins, "TOKAMAK_AUTH_BROWSER_ORIGINS": origins,
}
lines = [l for l in open(path).read().splitlines() if l.split("=")[0] not in ov]
open(path, "w").write("\n".join(lines + [f"{k}={v}" for k, v in ov.items()]) + "\n")
' "$ENV_FILE" "$GW" "$GWM" "$WEB" "$ADMIN" "$DOCS" "$PG" "$REDIS" "$NETWORK"
for p in $GW $GWM $WEB $ADMIN $DOCS $PG $REDIS; do
  [ "$p" -ge 49000 ] && [ "$p" -le 49999 ] || { echo "port $p outside 49000-49999" >&2; exit 1; }
done
echo "  project $PROJECT, network $NETWORK, gateway :$GW, web :$WEB, admin :$ADMIN"
GATEWAY=http://localhost:$GW
export COMPOSE_ENV_FILE=$ENV_FILE COMPOSE_PROJECT_NAME=$PROJECT TOKAMAK_ONBOARD_DIR=$E2E_DIR/state
ONBOARD=(python3 "$ROOT/scripts/onboard/onboard.py")

# ---- start -----------------------------------------------------------------------
say "image build (cached layers make repeat runs fast)"
COMPOSE_PROFILES=api,web,admin,demo timed build dc build >/dev/null
say "make tokamak-start (setup, preflight, migrate, seed, start)"
timed start make -C "$DOCKER_DIR" start >"$E2E_DIR/start.log" 2>&1 || { tail -30 "$E2E_DIR/start.log"; bad "make start"; exit 1; }
ok "make start"
check "gateway healthz" curl -fsS "$GATEWAY/healthz" >/dev/null

# ---- uncertainty probe: is POST /v1/me/bootstrap needed before org creation? ------
say "probe: organization creation without /v1/me/bootstrap"
"${ONBOARD[@]}" --prepare >/dev/null
JWT=$(curl -fsS -X POST "$GATEWAY/auth/preview-login" | py 'import sys,json;print(json.load(sys.stdin)["access_token"])')
CODE=$(curl -sS -o /dev/null -w '%{http_code}' -X POST "$GATEWAY/v1/organizations" -H "Authorization: Bearer $JWT" \
  -H 'Content-Type: application/json' -d '{"name":"bootstrap probe","template":"api_only"}')
echo "  POST /v1/organizations before any /v1/me/bootstrap -> HTTP $CODE"
echo "bootstrap_probe_http $CODE" >> "$TIMINGS"

# ---- onboard, twice -----------------------------------------------------------------
count() { # count <path> <jq-ish python expr over d>
  curl -fsS "$GATEWAY$1" -H "Authorization: Bearer $JWT" | py "import sys,json
d=json.load(sys.stdin)
d=d if isinstance(d,list) else d.get('data', d.get('items', []))
print(len(d))"
}
say "first onboarding run (demo preset, non-interactive)"
timed onboard "${ONBOARD[@]}" --preset demo --org "Tokamak Local" --yes --json >"$E2E_DIR/run1.json" 2>"$E2E_DIR/run1.err" \
  && ok "onboard exit 0" || { cat "$E2E_DIR/run1.err"; bad "onboard exit 0"; }
check "run 1 reported ok" py 'import json,sys;sys.exit(0 if json.load(open(sys.argv[1]))["ok"] else 1)' "$E2E_DIR/run1.json"
P1=$(count /v1/admin/providers); O1=$(count /v1/me/organizations); K1=$(count /auth/api-keys)

say "second run (must create nothing)"
timed rerun "${ONBOARD[@]}" --preset demo --org "Tokamak Local" --yes --json >"$E2E_DIR/run2.json" 2>"$E2E_DIR/run2.err" \
  && ok "rerun exit 0" || { cat "$E2E_DIR/run2.err"; bad "rerun exit 0"; }
P2=$(count /v1/admin/providers); O2=$(count /v1/me/organizations); K2=$(count /auth/api-keys)
check "providers unchanged ($P1 -> $P2)" test "$P1" = "$P2"
check "organizations unchanged ($O1 -> $O2)" test "$O1" = "$O2"
check "api keys unchanged ($K1 -> $K2)" test "$K1" = "$K2"
check "key was reused" py 'import json,sys;sys.exit(0 if not json.load(open(sys.argv[1]))["key_is_new"] else 1)' "$E2E_DIR/run2.json"

# ---- independent assertions, from the outside ---------------------------------------
say "independent assertions with the saved key"
CRED=$E2E_DIR/state/credentials.env
check "credentials file is 0600" test "$(stat -c %a "$CRED")" = 600
KEY=$(grep '^TOKAMAK_API_KEY=' "$CRED" | cut -d= -f2-)
check "/v1/models lists usagestub-mini" bash -c 'curl -fsS "$0/v1/models" -H "Authorization: Bearer $1" | grep -q usagestub-mini' "$GATEWAY" "$KEY"
CHAT=$(curl -fsS "$GATEWAY/v1/chat/completions" -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"usagestub-mini","messages":[{"role":"user","content":"hi"}],"max_tokens":16}')
check "chat usage is the stub's 13 prompt / 7 completion" py 'import json,sys
u=json.loads(sys.argv[1])["usage"]
sys.exit(0 if (u["prompt_tokens"], u["completion_tokens"]) == (13, 7) else 1)' "$CHAT"
sleep 8
TODAY=$(date -u +%F); NEXT=$(date -u -d '+1 day' +%F); PREV=$(date -u -d '-1 day' +%F)
USAGE=$(curl -fsS "$GATEWAY/v1/usage/me?start_date=$PREV&end_date=$NEXT" -H "Authorization: Bearer $JWT")
echo "  usage on $TODAY: $(echo "$USAGE" | py 'import sys,json;t=json.load(sys.stdin)["total_usage"];print(t["request_count"],"requests",t["total_prompt_tokens"],"+",t["cache_read_tokens"],"cached +",t["total_completion_tokens"],"tokens $"+t["estimated_cost_usd"])')"
# 2 smoke requests per run x 2 runs + the chat above = 5 requests at $0.024 each
check "metered 5 requests at \$0.120" py 'import json,sys
from decimal import Decimal
t=json.loads(sys.argv[1])["total_usage"]
sys.exit(0 if (t["request_count"], Decimal(t["estimated_cost_usd"])) == (5, Decimal("0.12")) else 1)' "$USAGE"
"${ONBOARD[@]}" --doctor >"$E2E_DIR/doctor-pass.txt" 2>&1 && ok "doctor passes on a healthy stack" || { cat "$E2E_DIR/doctor-pass.txt"; bad "doctor passes on a healthy stack"; }

# ---- doctor must catch a broken stack -----------------------------------------------
say "doctor with tokamak-core stopped"
dc stop tokamak-core >/dev/null 2>&1
if "${ONBOARD[@]}" --doctor >"$E2E_DIR/doctor-fail.txt" 2>&1; then bad "doctor exits non-zero with core down"; else ok "doctor exits non-zero with core down"; fi
check "doctor names tokamak-core" grep -Eq 'FAIL +tokamak-core' "$E2E_DIR/doctor-fail.txt"
dc start tokamak-core >/dev/null 2>&1
for _ in $(seq 1 60); do curl -fsS "$GATEWAY/healthz" >/dev/null 2>&1 && break; sleep 2; done
sleep 10

# ---- negative: unreachable provider saves nothing ------------------------------------
say "unreachable provider is refused before anything is saved"
if "${ONBOARD[@]}" --preset compatible --base-url http://nonexistent.invalid:1/v1 --provider-name e2e-bad --models x \
     --price-in 1 --price-out 1 --yes >"$E2E_DIR/neg.txt" 2>&1; then bad "unreachable provider must fail"; else ok "unreachable provider fails"; fi
JWT=$(curl -fsS -X POST "$GATEWAY/auth/preview-login" | py 'import sys,json;print(json.load(sys.stdin)["access_token"])')
P3=$(count /v1/admin/providers)
check "no orphan provider row ($P2 -> $P3)" test "$P2" = "$P3"

# ---- optional: one real OpenAI-compatible endpoint ------------------------------------
if [ -n "${E2E_REAL_BASE_URL:-}" ]; then
  say "real provider path (spends real money; keep it tiny)"
  timed real "${ONBOARD[@]}" --preset compatible --provider-name e2e-real --base-url "$E2E_REAL_BASE_URL" \
    --api-key-env "${E2E_REAL_KEY_ENV:?set E2E_REAL_KEY_ENV}" --models "${E2E_REAL_MODEL:?set E2E_REAL_MODEL}" \
    --price-in "${E2E_REAL_PRICE_IN:-0}" --price-out "${E2E_REAL_PRICE_OUT:-0}" --yes >"$E2E_DIR/real.txt" 2>&1 \
    && ok "real provider onboarded and smoke-tested" || { sed -E 's/(Bearer )[A-Za-z0-9._-]+/\1[redacted]/' "$E2E_DIR/real.txt" | tail -15; bad "real provider"; }
fi

say "timings"
cat "$TIMINGS"
echo
echo "passed $PASS, failed $FAIL"
[ "$FAIL" = 0 ]
