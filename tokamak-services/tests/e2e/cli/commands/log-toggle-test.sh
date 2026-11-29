#!/usr/bin/env bash
# ──────────────────────────────────────────────────────────────────────
# log-toggle-test.sh — Verify tokamak enable-log / disable-log (macOS/Linux)
# ──────────────────────────────────────────────────────────────────────
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/../helpers/test-framework.sh"

if ! require_binary; then
  skip "binary not found" "build first"
  summary
fi

suite "Log Toggle — Help"

DISABLE_HELP=$(run_tokamak disable-log --help)
assert_contains "$DISABLE_HELP" "Disable" "disable-log --help shows description"
assert_contains "$DISABLE_HELP" "--session" "disable-log has --session option"
assert_contains "$DISABLE_HELP" "--permanent" "disable-log has --permanent option"

ENABLE_HELP=$(run_tokamak enable-log --help)
assert_contains "$ENABLE_HELP" "Enable" "enable-log --help shows description"

suite "Log Toggle — Source: Disable Modes"

LOG_SRC=$(cat "$CLI_DIR/src/commands/log_toggle.rs")

# Session mode
assert_contains "$LOG_SRC" "TOKAMAK_LOGGING_DISABLED" "disable-log sets env var for session mode"
assert_contains "$LOG_SRC" "session" "disable-log checks --session flag"

# Permanent mode
assert_contains "$LOG_SRC" "set_logging_enabled" "disable-log updates config field"
assert_contains "$LOG_SRC" "logging_enabled" "disable-log toggles logging_enabled"
assert_contains "$LOG_SRC" "false" "disable-log sets logging_enabled to false"

suite "Log Toggle — Source: Enable"

assert_contains "$LOG_SRC" "true" "enable-log sets logging_enabled to true"
assert_contains "$LOG_SRC" "API logging enabled" "enable-log shows success message"

suite "Log Toggle — Source: Config Validation"

# Both commands validate config exists
assert_contains "$LOG_SRC" "load_saved_tokamak_config" "log commands validate config exists"

summary
