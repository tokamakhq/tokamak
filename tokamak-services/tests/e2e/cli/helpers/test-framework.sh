#!/usr/bin/env bash
# ──────────────────────────────────────────────────────────────────────
# test-framework.sh — Lightweight bash test framework for Tokamak E2E
# ──────────────────────────────────────────────────────────────────────
set -euo pipefail

# Colors
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
CYAN='\033[0;36m'
BOLD='\033[1m'
NC='\033[0m'

# Counters
_PASS=0
_FAIL=0
_SKIP=0
_SUITE_NAME=""
_FAILURES=()

# ── Paths ────────────────────────────────────────────────────────────
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd)"
CLI_DIR="$REPO_ROOT/tokamak-cli"

# Isolated test config
# Hermetic HOME — this must come before anything runs the binary.
#
# The CLI always reads $HOME/.tokamak, so pointing TOKAMAK_E2E_CONFIG_DIR
# somewhere else bought no isolation on its own: any test that ran a mutating
# command (auth, config claude, the log toggles) wrote the developer's real
# ~/.tokamak. And `--api-url` cannot make a run network-safe either, because
# the URL resolver maps every loopback address to the local gateway and
# everything else to dev/prod — so a "should be unreachable" endpoint happily
# completes a real login against a local stack and overwrites real
# credentials. Isolation has to come from HOME.
if [[ -n "${TOKAMAK_E2E_CONFIG_DIR:-}" ]]; then
  TOKAMAK_E2E_HOME="$(dirname "$TOKAMAK_E2E_CONFIG_DIR")"
else
  TOKAMAK_E2E_HOME="$(mktemp -d -t tokamak-e2e-home-XXXXXX)"
fi
mkdir -p "$TOKAMAK_E2E_HOME"
# Absolutise: a relative TOKAMAK_E2E_CONFIG_DIR leaves dirname returning ".",
# and a relative HOME would follow the cwd if a test ever changed directory.
TOKAMAK_E2E_HOME="$(cd "$TOKAMAK_E2E_HOME" && pwd)"
export TOKAMAK_E2E_REAL_HOME="$HOME"

# Refuse to sandbox onto the real home. The variable's previous documented
# default was $HOME/.tokamak-test, so a caller following the old docs would
# land TOKAMAK_E2E_HOME exactly on $HOME, the export below would be a no-op,
# and the mutating suites would write the developer's real ~/.tokamak — the
# very thing this block exists to prevent. Fall back to a fresh temp dir and
# say so, rather than failing a run that used to work.
if [[ "$TOKAMAK_E2E_HOME" == "$(cd "$TOKAMAK_E2E_REAL_HOME" 2>/dev/null && pwd)" ]]; then
  TOKAMAK_E2E_HOME="$(mktemp -d -t tokamak-e2e-home-XXXXXX)"
  echo "warning: TOKAMAK_E2E_CONFIG_DIR sits directly in your home directory," >&2
  echo "         which would disable the sandbox; using $TOKAMAK_E2E_HOME instead." >&2
fi
export TOKAMAK_E2E_HOME
export HOME="$TOKAMAK_E2E_HOME"
export TOKAMAK_E2E_CONFIG_DIR="$HOME/.tokamak"

# Never let a test run mutate the machine: no transparent CLI self-update
# before launches, and no Claude Code install reconciliation (launches use
# whatever `claude` is already on PATH).
export TOKAMAK_DISABLE_AUTO_UPDATE=1
export TOKAMAK_SKIP_CLAUDE_PIN=1
export TOKAMAK_E2E_API_URL="${TOKAMAK_E2E_API_URL:-https://api-dev.example.com}"
export TOKAMAK_E2E_SKIP_LIVE="${TOKAMAK_E2E_SKIP_LIVE:-0}"

# Detect platform once
_UNAME_S="$(uname -s)"
_UNAME_M="$(uname -m)"
IS_MINGW=false
if [[ "$_UNAME_S" == MINGW* ]] || [[ "$_UNAME_S" == MSYS* ]] || [[ "$_UNAME_S" == CYGWIN* ]]; then
  IS_MINGW=true
  # Native Windows Rust reads USERPROFILE before HOME. Keep both isolated.
  export USERPROFILE="$(cygpath -w "$HOME")"
fi

# Binary path — auto-detect or override
if [[ -n "${TOKAMAK_E2E_BINARY:-}" ]]; then
  TOKAMAK_BIN="$TOKAMAK_E2E_BINARY"
elif $IS_MINGW; then
  TOKAMAK_BIN="$CLI_DIR/dist/tokamak-windows-x64.exe"
elif [[ "$_UNAME_S" == "Darwin" ]]; then
  if [[ "$_UNAME_M" == "arm64" ]]; then
    TOKAMAK_BIN="$CLI_DIR/dist/tokamak-darwin-arm64"
  else
    TOKAMAK_BIN="$CLI_DIR/dist/tokamak-darwin-x64"
  fi
else
  if [[ "$_UNAME_M" == "aarch64" ]]; then
    TOKAMAK_BIN="$CLI_DIR/dist/tokamak-linux-arm64"
  else
    TOKAMAK_BIN="$CLI_DIR/dist/tokamak-linux-x64"
  fi
fi

# Helper: get the .exe suffix on Windows
binary_ext() {
  if $IS_MINGW; then echo ".exe"; else echo ""; fi
}

# Helper: run a command with timeout (MINGW-safe)
# Usage: safe_timeout <seconds> <command> [args...]
safe_timeout() {
  local secs="$1"; shift
  if $IS_MINGW; then
    # timeout(1) sends POSIX signals that don't kill Windows .exe reliably
    "$@" &
    local pid=$!
    ( sleep "$secs" && kill $pid 2>/dev/null ) &
    local watchdog=$!
    wait $pid 2>/dev/null
    local rc=$?
    kill $watchdog 2>/dev/null || true
    wait $watchdog 2>/dev/null || true
    return $rc
  else
    timeout "$secs" "$@"
  fi
}

# ── Framework Functions ──────────────────────────────────────────────

suite() {
  _SUITE_NAME="$1"
  echo -e "\n${BOLD}${CYAN}━━━━ Suite: ${_SUITE_NAME} ━━━━${NC}\n"
}

pass() {
  local name="$1"
  _PASS=$((_PASS + 1))
  echo -e "  ${GREEN}✓${NC} ${name}"
}

fail() {
  local name="$1"
  local reason="${2:-}"
  _FAIL=$((_FAIL + 1))
  _FAILURES+=("${_SUITE_NAME}: ${name}")
  echo -e "  ${RED}✗${NC} ${name}"
  if [[ -n "$reason" ]]; then
    echo -e "    ${RED}→ ${reason}${NC}"
  fi
}

skip() {
  local name="$1"
  local reason="${2:-skipped}"
  _SKIP=$((_SKIP + 1))
  echo -e "  ${YELLOW}○${NC} ${name} (${reason})"
}

# assert_eq <expected> <actual> <test_name>
assert_eq() {
  local expected="$1" actual="$2" name="$3"
  if [[ "$expected" == "$actual" ]]; then
    pass "$name"
  else
    fail "$name" "expected='$expected' actual='$actual'"
  fi
}

# assert_contains <haystack> <needle> <test_name>
assert_contains() {
  local haystack="$1" needle="$2" name="$3"
  if [[ "$haystack" == *"$needle"* ]]; then
    pass "$name"
  else
    fail "$name" "output does not contain '$needle'"
  fi
}

# assert_not_contains <haystack> <needle> <test_name>
assert_not_contains() {
  local haystack="$1" needle="$2" name="$3"
  if [[ "$haystack" != *"$needle"* ]]; then
    pass "$name"
  else
    fail "$name" "output unexpectedly contains '$needle'"
  fi
}

# assert_file_exists <path> <test_name>
assert_file_exists() {
  local filepath="$1" name="$2"
  if [[ -f "$filepath" ]]; then
    pass "$name"
  else
    fail "$name" "file not found: $filepath"
  fi
}

# assert_dir_exists <path> <test_name>
assert_dir_exists() {
  local dirpath="$1" name="$2"
  if [[ -d "$dirpath" ]]; then
    pass "$name"
  else
    fail "$name" "directory not found: $dirpath"
  fi
}

# assert_exit_code <expected_code> <test_name> <command...>
assert_exit_code() {
  local expected="$1" name="$2"
  shift 2
  local actual=0
  "$@" >/dev/null 2>&1 || actual=$?
  if [[ "$actual" -eq "$expected" ]]; then
    pass "$name"
  else
    fail "$name" "expected exit code $expected, got $actual"
  fi
}

# assert_executable <path> <test_name>
assert_executable() {
  local filepath="$1" name="$2"
  if [[ -x "$filepath" ]]; then
    pass "$name"
  else
    fail "$name" "not executable: $filepath"
  fi
}

# run_tokamak <args...> — run binary and capture output
run_tokamak() {
  "$TOKAMAK_BIN" "$@" 2>&1 || true
}

# run_tokamak_rc <args...> — run binary and return exit code
run_tokamak_rc() {
  local rc=0
  "$TOKAMAK_BIN" "$@" >/dev/null 2>&1 || rc=$?
  echo "$rc"
}

# require_live — skip test if live API tests are disabled
require_live() {
  if [[ "$TOKAMAK_E2E_SKIP_LIVE" == "1" ]]; then
    return 1
  fi
  return 0
}

# require_binary — skip test if binary not found
require_binary() {
  if [[ ! -f "$TOKAMAK_BIN" ]]; then
    return 1
  fi
  return 0
}

# setup_test_config — create isolated test config
setup_test_config() {
  mkdir -p "$TOKAMAK_E2E_CONFIG_DIR"
  cat > "$TOKAMAK_E2E_CONFIG_DIR/config.json" << EOF
{
  "config_version": 2,
  "api_endpoint": "${TOKAMAK_E2E_API_URL}",
  "api_key": "tok_test_e2e_key",
  "default_model": "test-model",
  "opus_model": "test-opus",
  "sonnet_model": "test-sonnet",
  "haiku_model": "test-haiku",
  "email": "e2e@test.example.com",
  "logging_enabled": true,
  "project": "",
  "created_at": "2025-01-01T00:00:00.000Z"
}
EOF
}

# cleanup_test_config — remove isolated test config
cleanup_test_config() {
  rm -rf "$TOKAMAK_E2E_CONFIG_DIR"
}

# ==================================================================
# Mock API Server helpers
# ==================================================================

MOCK_SERVER_PID=""
MOCK_API_PORT="${MOCK_API_PORT:-18932}"
MOCK_API_KEY="${MOCK_API_KEY:-tok_e2e_mock_key}"
MOCK_API_EMAIL="${MOCK_API_EMAIL:-e2e@test.example.com}"
MOCK_API_TOKEN=""
MOCK_SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# start_mock_api_server [port]
start_mock_api_server() {
  local port="${1:-$MOCK_API_PORT}"
  MOCK_API_PORT="$port"
  local mock_script="$MOCK_SCRIPT_DIR/mock-api-server.mjs"

  if [[ ! -f "$mock_script" ]]; then
    fail "mock API server script" "not found: $mock_script"
    return 1
  fi

  # Start node mock server in background
  MOCK_PORT="$port" MOCK_API_KEY="$MOCK_API_KEY" MOCK_EMAIL="$MOCK_API_EMAIL" \
    node "$mock_script" "$port" > "/tmp/tokamak-mock-stdout.txt" 2> "/tmp/tokamak-mock-stderr.txt" &
  MOCK_SERVER_PID=$!

  # Wait for server to be ready (up to 10 seconds)
  local ready=false
  for _ in $(seq 1 40); do
    sleep 0.25
    if curl -sf "http://127.0.0.1:$port/health" >/dev/null 2>&1; then
      ready=true
      break
    fi
    # Check if process died
    if ! kill -0 "$MOCK_SERVER_PID" 2>/dev/null; then
      fail "mock API server startup" "process exited prematurely"
      cat "/tmp/tokamak-mock-stderr.txt" 2>/dev/null || true
      return 1
    fi
  done

  if ! $ready; then
    fail "mock API server startup" "server did not respond on port $port after 10s"
    stop_mock_api_server
    return 1
  fi

  # Read startup line for the mock token
  sleep 0.2
  local startup_line
  startup_line=$(cat "/tmp/tokamak-mock-stdout.txt" 2>/dev/null | head -1)
  if [[ "$startup_line" == *"token="* ]]; then
    MOCK_API_TOKEN=$(echo "$startup_line" | grep -o 'token=[^|]*' | cut -d= -f2)
  fi

  return 0
}

# stop_mock_api_server
stop_mock_api_server() {
  if [[ -n "$MOCK_SERVER_PID" ]] && kill -0 "$MOCK_SERVER_PID" 2>/dev/null; then
    kill "$MOCK_SERVER_PID" 2>/dev/null || true
    wait "$MOCK_SERVER_PID" 2>/dev/null || true
  fi
  MOCK_SERVER_PID=""
}

# setup_mock_auth_config [config_dir]
# Creates a config.json pointing at the mock API server
setup_mock_auth_config() {
  local config_dir="${1:-$TOKAMAK_E2E_CONFIG_DIR}"
  mkdir -p "$config_dir"
  cat > "$config_dir/config.json" << EOF
{
  "config_version": 2,
  "api_endpoint": "http://127.0.0.1:${MOCK_API_PORT}",
  "api_key": "${MOCK_API_KEY}",
  "default_model": "mock-model-sonnet",
  "opus_model": "mock-model-opus",
  "sonnet_model": "mock-model-sonnet",
  "haiku_model": "mock-model-haiku",
  "email": "${MOCK_API_EMAIL}",
  "logging_enabled": true,
  "project": "",
  "created_at": "2025-01-01T00:00:00.000Z"
}
EOF
  echo "$config_dir/config.json"
}

# run_tokamak_with_mock_auth <config_dir> <args...>
# Runs the tokamak binary with HOME pointing to an isolated config
run_tokamak_with_mock_auth() {
  local config_dir="$1"; shift
  local parent_dir
  parent_dir=$(dirname "$config_dir")
  HOME="$parent_dir" "$TOKAMAK_BIN" "$@" 2>&1 || true
}

# summary — print results and exit with appropriate code
summary() {
  local total=$((_PASS + _FAIL + _SKIP))
  echo -e "\n${BOLD}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${NC}"
  echo -e "${BOLD}Results:${NC} ${GREEN}${_PASS} passed${NC}, ${RED}${_FAIL} failed${NC}, ${YELLOW}${_SKIP} skipped${NC} (${total} total)"

  if [[ ${#_FAILURES[@]} -gt 0 ]]; then
    echo -e "\n${RED}${BOLD}Failures:${NC}"
    for f in "${_FAILURES[@]}"; do
      echo -e "  ${RED}✗${NC} $f"
    done
  fi

  echo -e "${BOLD}━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━${NC}\n"

  if [[ $_FAIL -gt 0 ]]; then
    exit 1
  fi
  exit 0
}
