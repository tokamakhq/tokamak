#!/usr/bin/env bash
# ──────────────────────────────────────────────────────────────────────
# update-test.sh — Verify tokamak update command (macOS/Linux)
# ──────────────────────────────────────────────────────────────────────
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/../helpers/test-framework.sh"

if ! require_binary; then
  skip "binary not found" "build first"
  summary
fi

suite "Update — Help"

UPDATE_HELP=$(run_tokamak update --help)
assert_contains "$UPDATE_HELP" "Update" "update --help shows description"

suite "Update — Source: Platform Detection"

UPDATE_SRC=$(cat "$CLI_DIR/src/commands/update.rs")
assert_contains "$UPDATE_SRC" "consts::OS" "update detects OS platform"
assert_contains "$UPDATE_SRC" "consts::ARCH" "update detects CPU architecture"

suite "Update — Source: Binary Names"

assert_contains "$UPDATE_SRC" "-windows-x64.exe" "update knows Windows binary name"
assert_contains "$UPDATE_SRC" "-darwin-arm64" "update knows macOS ARM binary name"
assert_contains "$UPDATE_SRC" "-darwin-x64" "update knows macOS Intel binary name"
assert_contains "$UPDATE_SRC" "-linux-arm64" "update knows Linux ARM binary name"
assert_contains "$UPDATE_SRC" "-linux-x64" "update knows Linux x64 binary name"

suite "Update — Source: Download & Install Flow"

assert_contains "$UPDATE_SRC" "manifest.json" "update fetches the CLI manifest"
assert_contains "$UPDATE_SRC" ".part-" "update downloads chunked binary parts"
assert_contains "$UPDATE_SRC" "download_cli_parts" "update concatenates published binary chunks"
assert_contains "$UPDATE_SRC" "write_all" "update writes binary to disk"
assert_contains "$UPDATE_SRC" "fs::rename" "update uses atomic rename"

suite "Update — Source: Permissions"

assert_contains "$UPDATE_SRC" "set_permissions" "update sets executable permissions on Unix"
assert_contains "$UPDATE_SRC" "0o755" "update uses 0o755 permissions"

suite "Update — Source: Install Path"

# macOS/Linux: ~/.local/bin
assert_contains "$UPDATE_SRC" ".local" "update installs to ~/.local/bin on Unix"
# Windows: ~/.tokamak/bin
assert_contains "$UPDATE_SRC" ".tokamak" "update installs to ~/.tokamak/bin on Windows"

suite "Update — Source: Stale Wrapper Cleanup (Windows)"

# The Windows install layout (release directories behind a bin junction)
# lives in its own module.
WINDOWS_LAYOUT_SRC=$(cat "$CLI_DIR/src/commands/update/windows_layout.rs")
assert_contains "$WINDOWS_LAYOUT_SRC" ".ps1" "update removes stale .ps1 wrappers"
assert_contains "$WINDOWS_LAYOUT_SRC" ".cmd" "update removes stale .cmd wrappers"
assert_contains "$WINDOWS_LAYOUT_SRC" "FSCTL_SET_REPARSE_POINT" "update retargets the bin junction in place"

suite "Update — Source: Temp File Safety"

assert_contains "$UPDATE_SRC" ".tmp" "update writes to .tmp first"
# Atomic rename: write to tmp_download_path, then rename to binaryPath
assert_contains "$UPDATE_SRC" "tmp_download_path" "update uses tmp_download_path for safe write"

suite "Update — Source: Web URL Resolution"

assert_contains "$UPDATE_SRC" "get_web_url" "update resolves web URL from config"
assert_contains "$UPDATE_SRC" "band::current().web_url()" "update defaults to the band web origin (tokamak.sh for prod)"

summary
