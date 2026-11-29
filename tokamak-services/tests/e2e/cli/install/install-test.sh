#!/usr/bin/env bash
# ──────────────────────────────────────────────────────────────────────
# install-test.sh — Verify Tokamak CLI install flow (macOS/Linux)
# ──────────────────────────────────────────────────────────────────────
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/../helpers/test-framework.sh"

suite "Install — Binary Existence"

if ! require_binary; then
  skip "binary exists at expected path" "no binary at $TOKAMAK_BIN — run build tests first"
  summary
fi

assert_file_exists "$TOKAMAK_BIN" "binary exists at $TOKAMAK_BIN"
assert_executable "$TOKAMAK_BIN" "binary is executable"

suite "Install — Simulated Install to Temp Directory"

INSTALL_DIR=$(mktemp -d)
INSTALL_BIN="$INSTALL_DIR/tokamak$(binary_ext)"
cp "$TOKAMAK_BIN" "$INSTALL_BIN"
chmod +x "$INSTALL_BIN" 2>/dev/null || true

assert_file_exists "$INSTALL_BIN" "copied binary to temp install dir"
assert_executable "$INSTALL_BIN" "installed binary is executable"

# Verify it runs
VERSION_OUT=$("$INSTALL_BIN" version 2>&1) || true
assert_contains "$VERSION_OUT" "." "installed binary outputs version"

# Verify --version flag
VERSION_FLAG=$("$INSTALL_BIN" --version 2>&1) || true
assert_contains "$VERSION_FLAG" "." "installed binary --version flag works"

suite "Install — Config Directory Bootstrap"

# Tokamak expects ~/.tokamak — verify installer would create it
TOKAMAK_HOME="$HOME/.tokamak"
if [[ -d "$TOKAMAK_HOME" ]]; then
  pass "~/.tokamak directory exists"
else
  skip "~/.tokamak directory exists" "no prior install"
fi

suite "Install — Install Paths (Convention Checks)"

# The update command installs to ~/.local/bin on Linux/macOS
EXPECTED_INSTALL_DIR="$HOME/.local/bin"

# Check the install dir convention from update.ts
SOURCE_UPDATE=$(cat "$CLI_DIR/src/commands/update.rs")
assert_contains "$SOURCE_UPDATE" ".local" "update.ts references ~/.local/bin install path"
assert_contains "$SOURCE_UPDATE" "tokamak" "update.ts references tokamak binary name"

# Verify chmod for non-Windows
assert_contains "$SOURCE_UPDATE" "set_permissions" "update.ts sets executable permission (set_permissions)"
assert_contains "$SOURCE_UPDATE" "codesign" "update.ts prepares macOS binaries with codesign"

SOURCE_INSTALL=$(cat "$REPO_ROOT/tokamak-web/public/install.sh")
assert_contains "$SOURCE_INSTALL" "prepare_macos_binary" "install.sh prepares macOS binaries"
assert_contains "$SOURCE_INSTALL" "codesign --force --sign -" "install.sh ad-hoc signs macOS binaries"
# The Bun build needed a JIT/W^X entitlement set; the Rust binary must be
# signed plainly, so assert those entitlements are *gone* from both the
# installer and the CLI's own updater.
assert_not_contains "$SOURCE_INSTALL" "com.apple.security.cs.allow-jit" "install.sh no longer grants Bun JIT entitlements"
assert_not_contains "$SOURCE_UPDATE" "com.apple.security.cs.allow-jit" "update no longer grants Bun JIT entitlements"

suite "Install — Download Integrity"

# The manifest publishes sha256_<binary>; the installer must verify the
# reassembled download before moving it into place. This is the one moment the
# user is piping a remote script into a shell.
assert_contains "$SOURCE_INSTALL" "sha256_" "install.sh reads the manifest checksum"
assert_contains "$SOURCE_INSTALL" "failed checksum verification" "install.sh refuses a mismatched download"
assert_contains "$SOURCE_INSTALL" "verify_download" "install.sh verifies before installing"
assert_contains "$SOURCE_UPDATE" "verify_downloaded_binary" "update verifies before installing"

SOURCE_INSTALL_PS1=$(cat "$REPO_ROOT/tokamak-web/public/install.ps1")
assert_contains "$SOURCE_INSTALL_PS1" "sha256_" "install.ps1 reads the manifest checksum"
assert_contains "$SOURCE_INSTALL_PS1" "Get-FileHash" "install.ps1 hashes the download"
assert_contains "$SOURCE_INSTALL_PS1" "failed checksum verification" "install.ps1 refuses a mismatched download"

suite "Install — install.sh End-to-End (mock manifest)"

# The assertions above read install.sh as text. This suite actually runs it
# against a mock CDN served over file:// — curl treats it like any other URL —
# so the download, reassembly, checksum decision and install are exercised for
# real, in a throwaway HOME. Without this, a refactor could keep every string
# the greps look for while breaking the behaviour they stand for.

# The same four-hasher ladder install.sh itself walks, so the suite runs
# wherever the installer does. Empty only if none of the four exist, which the
# caller treats as "cannot run this suite" rather than a failure: an empty
# checksum would fail install.sh's 64-hex grep and make the good-download
# assertions misreport.
file_sha256_for_test() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  elif command -v openssl >/dev/null 2>&1; then
    openssl dgst -sha256 "$1" | awk '{print $NF}'
  elif command -v python3 >/dev/null 2>&1; then
    python3 -c 'import hashlib,sys; print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest())' "$1"
  else
    echo ""
  fi
}

E2E_SKIP_REASON=""
if ! curl -V 2>/dev/null | grep -q 'file'; then
  E2E_SKIP_REASON="this curl has no file:// protocol support"
elif [[ -z "$(file_sha256_for_test "$0")" ]]; then
  E2E_SKIP_REASON="no SHA-256 tool available to build the mock manifest"
fi

if [[ -n "$E2E_SKIP_REASON" ]]; then
  skip "install.sh end-to-end" "$E2E_SKIP_REASON"
else
  CDN_DIR=$(mktemp -d)
  mkdir -p "$CDN_DIR/cli"

  # A stand-in for the release binary. install.sh finishes by running
  # `tokamak auth`, so make that instantaneous and harmless.
  PAYLOAD="$CDN_DIR/payload"
  printf '#!/bin/sh\nexit 0\n' > "$PAYLOAD"
  PAYLOAD_SHA=$(file_sha256_for_test "$PAYLOAD")

  # Publish the payload under every name install.sh may ask for, so the suite
  # runs on whatever platform the runner is.
  for name in tokamak-linux-x64 tokamak-linux-x64-baseline tokamak-darwin-x64 tokamak-darwin-arm64; do
    cp "$PAYLOAD" "$CDN_DIR/cli/$name"
    (cd "$CDN_DIR/cli" && split -b 20M -d "$name" "${name}.part-" && rm "$name")
  done

  # $1 = the sha to advertise, or "none" to publish no checksum at all.
  write_mock_manifest() {
    local advertised="$1" entries="" name
    for name in tokamak-linux-x64 tokamak-linux-x64-baseline tokamak-darwin-x64 tokamak-darwin-arm64; do
      entries+="\"${name}\": 1, "
      [[ "$advertised" == "none" ]] || entries+="\"sha256_${name}\": \"${advertised}\", "
    done
    printf '{"version": "0.0.0-test", %s"claude_code_version": "0.0.0"}\n' "$entries" \
      > "$CDN_DIR/cli/manifest.json"
  }

  # Runs install.sh in a throwaway HOME and echoes its output. install.sh ends
  # with `tokamak auth </dev/tty`, which fails on a runner with no controlling
  # terminal — that is after the install, so the exit code is not the signal
  # here; what landed in HOME is.
  #
  # FAKE_HOME is rotated by its own function because the caller reads the
  # output with $(...), and an assignment made inside that subshell would never
  # reach the assertions below.
  FAKE_HOME=""
  new_fake_home() {
    if [[ -n "$FAKE_HOME" ]]; then rm -rf "$FAKE_HOME"; fi
    FAKE_HOME=$(mktemp -d)
  }
  run_install_sh() {
    env HOME="$FAKE_HOME" TOKAMAK_BASE_URL="file://$CDN_DIR" \
      bash "$REPO_ROOT/tokamak-web/public/install.sh" </dev/null 2>&1 || true
  }

  write_mock_manifest "$PAYLOAD_SHA"
  new_fake_home
  OUT=$(run_install_sh)
  assert_contains "$OUT" "Downloaded and verified" "install.sh verifies a good download"
  assert_file_exists "$FAKE_HOME/.local/bin/tokamak" "install.sh installs a verified binary"

  write_mock_manifest "0000000000000000000000000000000000000000000000000000000000000000"
  new_fake_home
  OUT=$(run_install_sh)
  assert_contains "$OUT" "failed checksum verification" "install.sh reports a tampered download"
  if [[ -e "$FAKE_HOME/.local/bin/tokamak" ]]; then
    fail "install.sh refuses to install a tampered download" "binary was installed anyway"
  else
    pass "install.sh refuses to install a tampered download"
  fi

  # Manifests published before checksums existed carry no sha256_ entry; those
  # must still install rather than hard-fail every old client.
  write_mock_manifest none
  new_fake_home
  OUT=$(run_install_sh)
  assert_contains "$OUT" "installing unverified" "install.sh warns on an unverifiable legacy manifest"
  assert_file_exists "$FAKE_HOME/.local/bin/tokamak" "install.sh still installs from a legacy manifest"

  rm -rf "$CDN_DIR" "$FAKE_HOME"
fi

suite "Install — install.ps1 End-to-End (mock manifest)"

# install.ps1 is the Windows install path, and nothing anywhere executed it:
# there is no Windows job in tokamak-cli-ci, so its only coverage was the
# source greps above. A wrong property lookup in the checksum block would have
# shipped. Run it for real the same way install.sh is run — except PowerShell
# rejects file:// URIs ("The 'file' scheme is not supported"), so this one
# needs a local HTTP server.
#
# pwsh on Linux/macOS runs the script fine; the parts of install.ps1 that are
# genuinely Windows-only (the user PATH registry write) are no-ops off Windows
# and come after the checksum decision this suite is about.
PS1_SKIP_REASON=""
if ! command -v pwsh >/dev/null 2>&1; then
  PS1_SKIP_REASON="pwsh not installed"
elif ! command -v python3 >/dev/null 2>&1; then
  PS1_SKIP_REASON="python3 needed to serve the mock CDN (pwsh cannot read file:// URIs)"
fi

if [[ -n "$PS1_SKIP_REASON" ]]; then
  skip "install.ps1 end-to-end" "$PS1_SKIP_REASON"
else
  PS_CDN=$(mktemp -d)
  mkdir -p "$PS_CDN/cli"
  PS_BINARY="tokamak-windows-x64.exe"

  # install.ps1 checks the new binary's --version against the manifest, then
  # finishes by running it for auth; make both instant and harmless.
  printf '#!/bin/sh\n[ "$1" = --version ] && echo 0.0.0-test\nexit 0\n' > "$PS_CDN/payload"
  PS_SHA=$(file_sha256_for_test "$PS_CDN/payload")
  cp "$PS_CDN/payload" "$PS_CDN/cli/$PS_BINARY"
  (cd "$PS_CDN/cli" && split -b 20M -d "$PS_BINARY" "${PS_BINARY}.part-" && rm "$PS_BINARY")

  # Bind port 0 so concurrent runs cannot collide, and report what we got.
  PS_PORT_FILE=$(mktemp)
  python3 - "$PS_CDN" "$PS_PORT_FILE" >/dev/null 2>&1 <<'PYSERVE' &
import functools, http.server, socketserver, sys
root, port_file = sys.argv[1], sys.argv[2]
handler = functools.partial(http.server.SimpleHTTPRequestHandler, directory=root)
class Quiet(socketserver.TCPServer):
    allow_reuse_address = True
    def handle_error(self, *_):
        pass
with Quiet(("127.0.0.1", 0), handler) as httpd:
    with open(port_file, "w") as fh:
        fh.write(str(httpd.server_address[1]))
    httpd.serve_forever()
PYSERVE
  PS_SERVER_PID=$!

  PS_PORT=""
  for _ in $(seq 1 50); do
    PS_PORT=$(cat "$PS_PORT_FILE" 2>/dev/null || true)
    [[ -n "$PS_PORT" ]] && break
    sleep 0.1
  done

  if [[ -z "$PS_PORT" ]]; then
    kill "$PS_SERVER_PID" 2>/dev/null || true
    skip "install.ps1 end-to-end" "the mock CDN server did not start"
  else
    write_ps_manifest() {
      local advertised="$1"
      if [[ "$advertised" == "none" ]]; then
        printf '{"version": "0.0.0-test", "%s": 1}\n' "$PS_BINARY" > "$PS_CDN/cli/manifest.json"
      else
        printf '{"version": "0.0.0-test", "%s": 1, "sha256_%s": "%s"}\n' \
          "$PS_BINARY" "$PS_BINARY" "$advertised" > "$PS_CDN/cli/manifest.json"
      fi
    }

    # install.ps1 installs to $USERPROFILE\.tokamak\versions\<release>, with
    # bin a link to it, so bin\tokamak.exe is the installed binary. Rotated in
    # its own function because the caller reads output with $(...), where an
    # assignment made in that subshell would not survive.
    PS_HOME=""
    new_ps_home() {
      if [[ -n "$PS_HOME" ]]; then rm -rf "$PS_HOME"; fi
      PS_HOME=$(mktemp -d)
    }
    run_install_ps1() {
      env -u TOKAMAK_BASE_URL \
        USERPROFILE="$PS_HOME" HOME="$PS_HOME" \
        TOKAMAK_BASE_URL="http://127.0.0.1:$PS_PORT" \
        pwsh -NoProfile -File "$REPO_ROOT/tokamak-web/public/install.ps1" 2>&1 || true
    }
    ps_installed_binary() { echo "$PS_HOME/.tokamak/bin/tokamak.exe"; }

    write_ps_manifest "$PS_SHA"
    new_ps_home
    PS_OUT=$(run_install_ps1)
    assert_contains "$PS_OUT" "Downloaded and verified" "install.ps1 verifies a good download"
    assert_file_exists "$(ps_installed_binary)" "install.ps1 installs a verified binary"

    if [[ -L "$PS_HOME/.tokamak/bin" && -d "$PS_HOME/.tokamak/versions/0.0.0-test" ]]; then
      pass "install.ps1 links bin to the release directory"
    else
      fail "install.ps1 links bin to the release directory" "$(ls -la "$PS_HOME/.tokamak" 2>&1)"
    fi

    # An install from before the versioned layout: bin is a real directory
    # holding the exe and an npm-era wrapper. It is migrated, not overwritten.
    new_ps_home
    mkdir -p "$PS_HOME/.tokamak/bin"
    printf 'old' > "$PS_HOME/.tokamak/bin/tokamak.exe"
    printf 'wrapper' > "$PS_HOME/.tokamak/bin/tokamak.cmd"
    PS_OUT=$(run_install_ps1)
    if [[ -L "$PS_HOME/.tokamak/bin" ]] && cmp -s "$(ps_installed_binary)" "$PS_CDN/payload"; then
      pass "install.ps1 migrates a pre-junction bin directory"
    else
      fail "install.ps1 migrates a pre-junction bin directory" "$PS_OUT"
    fi
    if [[ -e "$PS_HOME/.tokamak/bin/tokamak.cmd" ]]; then
      fail "install.ps1 takes the old wrapper off PATH" "tokamak.cmd still in bin"
    else
      pass "install.ps1 takes the old wrapper off PATH"
    fi

    # A binary that does not report the promised release is never linked.
    write_ps_manifest "$PS_SHA"
    sed -i 's/"version": "0.0.0-test"/"version": "9.9.9"/' "$PS_CDN/cli/manifest.json"
    new_ps_home
    PS_OUT=$(run_install_ps1)
    assert_contains "$PS_OUT" "did not start correctly" "install.ps1 refuses a binary reporting the wrong version"
    if [[ -e "$(ps_installed_binary)" ]]; then
      fail "install.ps1 leaves PATH alone after a failed version check" "bin/tokamak.exe exists"
    else
      pass "install.ps1 leaves PATH alone after a failed version check"
    fi

    write_ps_manifest "0000000000000000000000000000000000000000000000000000000000000000"
    new_ps_home
    PS_OUT=$(run_install_ps1)
    assert_contains "$PS_OUT" "failed checksum verification" "install.ps1 reports a tampered download"
    if [[ -e "$(ps_installed_binary)" ]]; then
      fail "install.ps1 refuses to install a tampered download" "binary was installed anyway"
    else
      pass "install.ps1 refuses to install a tampered download"
    fi
    if [[ -n "$(find "$PS_HOME" -name '*.tmp' 2>/dev/null)" ]]; then
      fail "install.ps1 cleans up the rejected download" "a .tmp file was left behind"
    else
      pass "install.ps1 cleans up the rejected download"
    fi

    # Pre-checksum manifests must still install, with the gap stated.
    write_ps_manifest none
    new_ps_home
    PS_OUT=$(run_install_ps1)
    assert_contains "$PS_OUT" "installing unverified" "install.ps1 warns on a legacy manifest"
    assert_file_exists "$(ps_installed_binary)" "install.ps1 still installs from a legacy manifest"

    kill "$PS_SERVER_PID" 2>/dev/null || true
    wait "$PS_SERVER_PID" 2>/dev/null || true
    rm -rf "$PS_CDN" "$PS_HOME" "$PS_PORT_FILE"
  fi
fi

suite "Install — PATH Availability"

# If a `tokamak` on PATH is the binary under test, verify it runs from PATH.
# Asserting on whatever else happens to be named `tokamak` makes this suite
# depend on unrelated host state (a stale global install, or another tool of
# the same name), so that case is skipped rather than failed.
PATH_TOKAMAK=$(command -v tokamak 2>/dev/null || true)
if [[ -z "$PATH_TOKAMAK" ]]; then
  skip "tokamak found in PATH" "not installed globally"
elif [[ "$(readlink -f "$PATH_TOKAMAK" 2>/dev/null)" != "$(readlink -f "$TOKAMAK_BIN" 2>/dev/null)" ]]; then
  skip "PATH tokamak outputs version" "PATH has a different tokamak ($PATH_TOKAMAK)"
else
  pass "tokamak found in PATH"
  PATH_VERSION=$(tokamak version 2>&1) || true
  assert_contains "$PATH_VERSION" "." "PATH tokamak outputs version"
fi

suite "Install — Self-Update Flow (Dry Check)"

# Verify the update command exists in the binary
HELP_OUT=$("$INSTALL_BIN" help 2>&1) || true
assert_contains "$HELP_OUT" "update" "help output includes 'update' command"

# Verify update command help
UPDATE_HELP=$("$INSTALL_BIN" update --help 2>&1) || true
assert_contains "$UPDATE_HELP" "Update" "update --help shows description"

suite "Install — Upgrade Preserves Config"

# Simulate: create config, re-install, verify config untouched
TEST_CONFIG_DIR="$TOKAMAK_E2E_CONFIG_DIR"
mkdir -p "$TEST_CONFIG_DIR"

# Write test config
cat > "$TEST_CONFIG_DIR/config.json" << 'EOF'
{
  "config_version": 2,
  "api_endpoint": "https://api.tokamak.sh",
  "api_key": "tok_preserve_test",
  "default_model": "preserve-model",
  "email": "preserve@test.sh",
  "logging_enabled": true,
  "project": "preserve-project",
  "created_at": "2025-06-01T00:00:00.000Z"
}
EOF

CONFIG_BEFORE=$(cat "$TEST_CONFIG_DIR/config.json")

# Simulate re-install (copy binary again)
cp "$TOKAMAK_BIN" "$INSTALL_BIN"
chmod +x "$INSTALL_BIN" 2>/dev/null || true

CONFIG_AFTER=$(cat "$TEST_CONFIG_DIR/config.json")
assert_eq "$CONFIG_BEFORE" "$CONFIG_AFTER" "config.json unchanged after binary re-install"

# Cleanup
rm -rf "$INSTALL_DIR"
cleanup_test_config

summary
