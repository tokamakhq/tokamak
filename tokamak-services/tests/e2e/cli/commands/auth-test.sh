#!/usr/bin/env bash
# ──────────────────────────────────────────────────────────────────────
# auth-test.sh — Verify tokamak auth command (macOS/Linux)
# ──────────────────────────────────────────────────────────────────────
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/../helpers/test-framework.sh"

if ! require_binary; then
  skip "binary not found" "build first"
  summary
fi

suite "Auth — Help"

AUTH_HELP=$(run_tokamak auth --help)
assert_contains "$AUTH_HELP" "Authenticate" "auth --help shows description"
assert_contains "$AUTH_HELP" "--api-url" "auth --help lists --api-url option"

suite "Auth — Source Validation"

AUTH_SRC=$(cat "$CLI_DIR/src/commands/auth.rs" "$CLI_DIR/src/login.rs")

# Verify auth uses PKCE flow
assert_contains "$AUTH_SRC" "pkce" "auth imports pkce module"
assert_contains "$AUTH_SRC" "decode_jwt_payload" "auth decodes JWT"

# Verify config migration on auth
assert_contains "$AUTH_SRC" "migrate_config" "auth triggers config migration"
assert_contains "$AUTH_SRC" "config_exists" "auth checks if config exists"

# Verify URL resolution chain: flag > env > config > defaults
assert_contains "$AUTH_SRC" "api_url" "auth supports --api-url flag"
assert_contains "$AUTH_SRC" "TOKAMAK_BASE_URL" "auth reads TOKAMAK_BASE_URL env"
assert_contains "$AUTH_SRC" "resolve_urls" "auth uses URL resolver"

# Login no longer asks for a default model (agents that need one ask at first
# launch); it checks readiness instead: models, credits, Claude Code.
assert_contains "$AUTH_SRC" "readiness::check" "auth runs the readiness check"
assert_not_contains "$AUTH_SRC" "Select a default model" "auth does not ask for a default model"
# Login ends with a guide and never starts an agent: a child launched from
# `auth` under an installer had no usable terminal and left orphaned sessions.
assert_not_contains "$AUTH_SRC" "current_exe()" "auth does not re-run itself to launch an agent"
assert_contains "$AUTH_SRC" "getting-started/coding-agents" "auth links the coding-agent guides"

suite "Auth — Config Migration Output"

# Verify documented migration output format
assert_contains "$AUTH_SRC" "Migrated existing config" "auth shows migration message"
assert_contains "$AUTH_SRC" "api_endpoint" "migration shows api_endpoint changes"

suite "Auth — Auth Without Config (Error Handling)"

# Running auth without config should start the auth flow, not crash
# We can't fully test interactive auth, but verify the error path
# Use safe_timeout to prevent hanging on browser-open prompt
# NOTE: --api-url cannot point this at "nowhere" — the URL resolver maps any
# loopback to the local gateway (:8080) and anything else to dev/prod, so on a
# machine with the local stack up this can complete a real login. It is safe
# only because the framework sandboxes HOME; keep stdin closed and the timeout
# short so it can never block on a prompt either.
AUTH_OUT=$(safe_timeout 5 "$TOKAMAK_BIN" auth --api-url "http://localhost:99999" </dev/null 2>&1) || true
# Should either start auth flow or show connection error — not crash
assert_not_contains "$AUTH_OUT" "TypeError" "auth does not throw TypeError"
assert_not_contains "$AUTH_OUT" "undefined is not" "auth handles missing config gracefully"

suite "Auth — PKCE Module"

PKCE_SRC=$(cat "$CLI_DIR/src/login.rs")
assert_contains "$PKCE_SRC" "decode_jwt_payload" "pkce exports decode_jwt_payload"

suite "Auth — URL Resolver"

URL_SRC=$(cat "$CLI_DIR/src/urls.rs")
assert_contains "$URL_SRC" "resolve_urls" "url-resolver exports resolve_urls"

summary
