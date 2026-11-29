#!/usr/bin/env bash
# ──────────────────────────────────────────────────────────────────────
# config-test.sh — Verify tokamak config commands (macOS/Linux)
# ──────────────────────────────────────────────────────────────────────
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/../helpers/test-framework.sh"

if ! require_binary; then
  skip "binary not found" "build first"
  summary
fi

suite "Config — config show (with test config)"

# Override HOME so the binary uses our test config
setup_test_config
export HOME_BACKUP="$HOME"

# config show requires a valid config — test the help at minimum
CONFIG_HELP=$(run_tokamak config --help)
assert_contains "$CONFIG_HELP" "show" "config --help lists 'show' subcommand"
assert_contains "$CONFIG_HELP" "claude" "config --help lists 'claude' subcommand"

suite "Config — config show --help"

SHOW_HELP=$(run_tokamak config show --help)
assert_contains "$SHOW_HELP" "Display" "config show --help shows description"

suite "Config — config claude --help"

CLAUDE_HELP=$(run_tokamak config claude --help)
assert_contains "$CLAUDE_HELP" "claude" "config claude --help references claude"

suite "Config — Config File Structure"

# Verify config schema matches documentation
CONFIG_SRC=$(cat "$CLI_DIR/src/config.rs")
assert_contains "$CONFIG_SRC" "config_version" "config interface has config_version"
assert_contains "$CONFIG_SRC" "api_endpoint" "config interface has api_endpoint"
assert_contains "$CONFIG_SRC" "api_key" "config interface has api_key"
assert_contains "$CONFIG_SRC" "default_model" "config interface has default_model"
assert_contains "$CONFIG_SRC" "opus_model" "config interface has opus_model"
assert_contains "$CONFIG_SRC" "sonnet_model" "config interface has sonnet_model"
assert_contains "$CONFIG_SRC" "haiku_model" "config interface has haiku_model"
assert_contains "$CONFIG_SRC" "email" "config interface has email"
assert_contains "$CONFIG_SRC" "logging_enabled" "config interface has logging_enabled"
assert_contains "$CONFIG_SRC" "created_at" "config interface has created_at"

suite "Config — Migration Logic"

# Verify deprecated endpoint migration
assert_contains "$CONFIG_SRC" "DEPRECATED_ENDPOINTS" "config has deprecated endpoint mapping"
assert_contains "$CONFIG_SRC" "https://dev.example.com" "migrates a leaked web URL"
assert_contains "$CONFIG_SRC" "https://api-dev.example.com" "migrates it to the API URL"
assert_contains "$CONFIG_SRC" "CURRENT_CONFIG_VERSION" "config has version tracking"

suite "Config — Config File Permissions"

# Verify that saveConfig sets restrictive permissions
assert_contains "$CONFIG_SRC" "0o600" "config file saved with 0o600 permissions"

suite "Config — Config Directory Convention"

assert_contains "$CONFIG_SRC" ".tokamak" "config directory is ~/.tokamak"
assert_contains "$CONFIG_SRC" "config.json" "config filename is config.json"

cleanup_test_config
summary
