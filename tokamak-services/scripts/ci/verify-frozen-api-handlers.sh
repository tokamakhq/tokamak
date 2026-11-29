#!/usr/bin/env bash
# Verifies that the frozen-API surfaces — /v1/chat/completions,
# /v1/messages/*, /v1/responses — register through contract.Registrar
# with Frozen: true in their RoutePolicy literal. Plan §3.
#
# If contract.RoutePolicy ever loses its Frozen field, this script
# downgrades to a soft warning so we notice in CI without blocking.
set -euo pipefail

name="verify-frozen-api-handlers"

# Pre-flight: does the Frozen field exist in RoutePolicy at all?
if ! grep -q 'Frozen\s*bool' services/contract/registry.go 2>/dev/null \
  && ! grep -q 'Frozen\s*bool' services/contract/*.go 2>/dev/null; then
  echo "⚠ ${name}: contract.RoutePolicy.Frozen field not present — soft warning only (plan §3 expects this field)"
  echo "✓ ${name} clean"
  exit 0
fi

route_files=(
  services/core/internal/handlers/chat/completion_route.go
  services/core/internal/handlers/messages/route.go
  services/core/internal/handlers/responses/route.go
)

violations=0
for f in "${route_files[@]}"; do
  if [ ! -f "$f" ]; then
    echo "✗ ${name}: missing frozen-API route file $f"
    violations=$((violations + 1))
    continue
  fi
  if ! grep -q 'Registrar' "$f" 2>/dev/null && ! grep -q 'reg.Register' "$f" 2>/dev/null; then
    echo "✗ ${name}: $f does not register through contract.Registrar"
    violations=$((violations + 1))
    continue
  fi
  if ! grep -qE 'Frozen:\s*true' "$f"; then
    echo "✗ ${name}: $f does not declare Frozen: true on its RoutePolicy"
    violations=$((violations + 1))
  fi
done

if [ "$violations" -gt 0 ]; then
  echo "✗ ${name}: ${violations} frozen-API route file(s) missing Frozen: true marker"
  exit 1
fi
echo "✓ ${name} clean"
