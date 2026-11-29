#!/usr/bin/env bash
# ──────────────────────────────────────────────────────────────────────
# version-test.sh — Verify tokamak version command (macOS/Linux)
# ──────────────────────────────────────────────────────────────────────
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/../helpers/test-framework.sh"

if ! require_binary; then
  skip "binary not found" "build first"
  summary
fi

suite "Version — Subcommand"

VERSION_OUT=$(run_tokamak version)
assert_contains "$VERSION_OUT" "." "version subcommand outputs semver-like string"

# Match expected version from source
EXPECTED_VER=$(grep '^version = ' "$CLI_DIR/Cargo.toml" | head -1 | sed 's/.*"\(.*\)".*/\1/')
assert_contains "$VERSION_OUT" "$EXPECTED_VER" "version matches source ($EXPECTED_VER)"

suite "Version — Flag (--version / -V)"

VERSION_FLAG=$(run_tokamak --version)
assert_contains "$VERSION_FLAG" "$EXPECTED_VER" "--version flag outputs $EXPECTED_VER"

suite "Version — Help"

HELP_OUT=$(run_tokamak help)
assert_contains "$HELP_OUT" "tokamak" "help output contains CLI name"
assert_contains "$HELP_OUT" "version" "help lists version command"
assert_contains "$HELP_OUT" "auth" "help lists auth command"
assert_contains "$HELP_OUT" "launch" "help lists launch command"
assert_contains "$HELP_OUT" "config" "help lists config command"
assert_contains "$HELP_OUT" "usage" "help lists usage command"
assert_contains "$HELP_OUT" "update" "help lists update command"
assert_contains "$HELP_OUT" "disable-log" "help lists disable-log command"
assert_contains "$HELP_OUT" "enable-log" "help lists enable-log command"

suite "Version — Help Flag (--help / -h)"

HELP_FLAG=$(run_tokamak --help)
assert_contains "$HELP_FLAG" "tokamak" "--help flag works"

summary

