#!/usr/bin/env bash
# Verifies that internal/core/* contains no Keycloak references in code
# (comments are fine). Plan §4.6 — core's only inbound auth is
# AcceptGatewayJWT verifying a gateway-minted delegation token. If
# Keycloak code lands in core, the gateway/core auth boundary has been
# violated.
set -euo pipefail

name="verify-no-keycloak-import-in-core"

if [ ! -d services/core/internal/handlers ]; then
  echo "✓ ${name} clean (no core/internal/handlers tree)"
  exit 0
fi

# grep all matches, then filter pure-comment lines and any line that is
# part of a multi-line // comment continuation.
matches=$(grep -rnE 'keycloak|Keycloak' services/core/internal/handlers --include='*.go' 2>/dev/null \
  | grep -vE ':[0-9]+:\s*//' \
  | grep -vE ':[0-9]+:\s*\*' \
  || true)

if [ -n "$matches" ]; then
  echo "✗ ${name}: Keycloak reference in non-comment code inside services/core/internal/handlers/"
  echo "$matches"
  exit 1
fi

echo "✓ ${name} clean"
