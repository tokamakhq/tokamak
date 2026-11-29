#!/usr/bin/env bash
# Verifies that internal/gateway/* does not import any database client.
# Plan §6.1 / §6.2 — gateway is the public-facing slice; DB access lives
# in core. The depguard fence catches the structural couplings but this
# script makes the rule visible at the import-level in plain shell.
#
# internal/gateway/rbac/cache/ is allowed (Redis-only, not DB).
set -euo pipefail

name="verify-no-db-from-gateway"

if [ ! -d services/core/internal/gateway ]; then
  echo "✓ ${name} clean (no core/internal/gateway tree)"
  exit 0
fi

# Patterns we never want to see inside the gateway tree.
pattern='"gorm\.io/|"database/sql"|"github.com/jackc/pgx|"github.com/lib/pq|pgxpool\.|gorm\.DB'

matches=$(grep -rnE "$pattern" services/core/internal/gateway --include='*.go' 2>/dev/null \
  | grep -v '^services/core/internal/gateway/rbac/cache/' \
  || true)

if [ -n "$matches" ]; then
  echo "✗ ${name}: DB imports found inside services/core/internal/gateway/"
  echo "$matches"
  exit 1
fi

echo "✓ ${name} clean"
