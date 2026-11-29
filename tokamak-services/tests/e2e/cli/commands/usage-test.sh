#!/usr/bin/env bash
# ──────────────────────────────────────────────────────────────────────
# usage-test.sh — Verify tokamak usage command (macOS/Linux)
# ──────────────────────────────────────────────────────────────────────
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/../helpers/test-framework.sh"

if ! require_binary; then
  skip "binary not found" "build first"
  summary
fi

suite "Usage — Help"

USAGE_HELP=$(run_tokamak usage --help)
assert_contains "$USAGE_HELP" "usage" "usage --help shows command"
assert_contains "$USAGE_HELP" "--period" "usage --help lists --period option"
assert_contains "$USAGE_HELP" "limits" "usage --help lists limits subcommand"

LIMITS_HELP=$(run_tokamak usage limits --help)
assert_contains "$LIMITS_HELP" "Usage" "usage limits --help shows command"
assert_contains "$LIMITS_HELP" "--provider" "usage limits --help lists --provider option"
assert_contains "$LIMITS_HELP" "--json" "usage limits --help lists --json option"

suite "Usage — Source: Period Options"

USAGE_SRC=$(cat "$CLI_DIR/src/commands/usage.rs")
assert_contains "$USAGE_SRC" '"day"' "usage supports day period"
assert_contains "$USAGE_SRC" '"week"' "usage supports week period"
assert_contains "$USAGE_SRC" '"month"' "usage supports month period"

suite "Usage — Source: API Endpoint"

assert_contains "$USAGE_SRC" "/v1/usage/me" "usage calls /v1/usage/me endpoint"
assert_contains "$USAGE_SRC" "/v1/usage/limits/current" "usage limits calls current limits endpoint"
assert_contains "$USAGE_SRC" "start_date" "usage sends start_date param"
assert_contains "$USAGE_SRC" "end_date" "usage sends end_date param"

suite "Usage — Source: Display Fields"

assert_contains "$USAGE_SRC" "Total Tokens" "usage shows total tokens"
assert_contains "$USAGE_SRC" "Input Tokens" "usage shows input tokens"
assert_contains "$USAGE_SRC" "Output Tokens" "usage shows output tokens"
assert_contains "$USAGE_SRC" "Requests" "usage shows request count"
assert_contains "$USAGE_SRC" "Usage Limit Status" "usage limits shows status heading"
assert_contains "$USAGE_SRC" "Retry After" "usage limits shows retry-after"
assert_contains "$USAGE_SRC" "Reset At" "usage limits shows reset time"

suite "Usage — Source: Error Handling"

assert_contains "$USAGE_SRC" "Invalid period" "usage validates period parameter"
assert_contains "$USAGE_SRC" "Failed to fetch" "usage handles API errors"

summary
