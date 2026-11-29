#!/usr/bin/env bash
# ──────────────────────────────────────────────────────────────────────
# run-tests.sh — Master test runner for Tokamak CLI E2E (macOS/Linux)
#
# Usage:
#   ./run-tests.sh                  # Run all suites
#   ./run-tests.sh --suite build    # Run only build suite
#   ./run-tests.sh --suite install  # Run only install suite
#   ./run-tests.sh --suite commands # Run only command tests
#   ./run-tests.sh --suite setup    # Run only setup flow
#   ./run-tests.sh --list           # List available suites
# ──────────────────────────────────────────────────────────────────────
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
CYAN='\033[0;36m'
BOLD='\033[1m'
NC='\033[0m'

SUITE=""
LIST_ONLY=false
TOTAL_PASS=0
TOTAL_FAIL=0
TOTAL_SUITES=0
FAILED_SUITES=()

# Parse args
while [[ $# -gt 0 ]]; do
  case "$1" in
    --suite|-s)
      SUITE="$2"
      shift 2
      ;;
    --list|-l)
      LIST_ONLY=true
      shift
      ;;
    --help|-h)
      echo "Usage: $0 [--suite <name>] [--list]"
      echo ""
      echo "Suites: install, commands, setup"
      echo ""
      echo "Environment:"
      echo "  TOKAMAK_E2E_API_URL      API endpoint (default: https://api-dev.example.com)"
      echo "  TOKAMAK_E2E_SKIP_LIVE    Set to 1 to skip live API tests"
      echo "  TOKAMAK_E2E_BINARY       Path to pre-built binary"
      echo "  TOKAMAK_E2E_CONFIG_DIR   Sandbox location (its parent becomes the sandbox HOME;"
      echo "                           default: a fresh temp dir). The suite never uses your real HOME."
      exit 0
      ;;
    *)
      echo "Unknown argument: $1"
      exit 1
      ;;
  esac
done

# Available test files
declare -A SUITES
SUITES[install]="$SCRIPT_DIR/install/install-test.sh"
SUITES[commands_version]="$SCRIPT_DIR/commands/version-test.sh"
SUITES[commands_config]="$SCRIPT_DIR/commands/config-test.sh"
SUITES[commands_auth]="$SCRIPT_DIR/commands/auth-test.sh"
SUITES[commands_auth_mock]="$SCRIPT_DIR/commands/auth-mock-test.sh"
SUITES[commands_launch]="$SCRIPT_DIR/commands/run-test.sh"
SUITES[commands_orchestrate]="$SCRIPT_DIR/commands/orchestrate-test.sh"
SUITES[commands_usage]="$SCRIPT_DIR/commands/usage-test.sh"
SUITES[commands_log_toggle]="$SCRIPT_DIR/commands/log-toggle-test.sh"
SUITES[commands_update]="$SCRIPT_DIR/commands/update-test.sh"
SUITES[setup]="$SCRIPT_DIR/setup/setup-test.sh"

if $LIST_ONLY; then
  echo -e "${BOLD}Available Test Suites:${NC}"
  echo ""
    echo "  install     — Install flow (binary, paths, upgrades)"
  echo "  commands    — All command tests (version, config, auth, launch, usage, log, update)"
  echo "  setup       — Full setup journey (install → auth → config → launch)"
  echo ""
  echo "Individual command tests:"
  for key in "${!SUITES[@]}"; do
    if [[ "$key" == commands_* ]]; then
      echo "  $key"
    fi
  done
  exit 0
fi

run_suite() {
  local name="$1"
  local script="$2"

  # Record a missing suite as a failure and keep going. Returning non-zero here
  # would abort the whole runner under `set -e` at the unguarded call sites
  # below, silently skipping every remaining suite *and* the results summary —
  # so a renamed or deleted script would look like a clean short run.
  if [[ ! -f "$script" ]]; then
    echo -e "${RED}Suite script not found: ${script}${NC}"
    TOTAL_SUITES=$((TOTAL_SUITES + 1))
    TOTAL_FAIL=$((TOTAL_FAIL + 1))
    FAILED_SUITES+=("$name (script not found)")
    return 0
  fi

  chmod +x "$script"

  echo -e "\n${BOLD}${CYAN}╔══════════════════════════════════════════════╗${NC}"
  echo -e "${BOLD}${CYAN}║  Running: ${name}${NC}"
  echo -e "${BOLD}${CYAN}╚══════════════════════════════════════════════╝${NC}"

  TOTAL_SUITES=$((TOTAL_SUITES + 1))

  if bash "$script"; then
    TOTAL_PASS=$((TOTAL_PASS + 1))
  else
    TOTAL_FAIL=$((TOTAL_FAIL + 1))
    FAILED_SUITES+=("$name")
  fi
}

echo -e "${BOLD}${CYAN}"
echo "╔═══════════════════════════════════════════════════════╗"
echo "║          Tokamak CLI E2E Test Suite                   ║"
echo "║          Platform: $(uname -s) $(uname -m)                       ║"
echo "╚═══════════════════════════════════════════════════════╝"
echo -e "${NC}"

START_TIME=$(date +%s)

if [[ -n "$SUITE" ]]; then
  case "$SUITE" in
    install)
      run_suite "Install" "${SUITES[install]}"
      ;;
    commands)
      for key in "${!SUITES[@]}"; do
        if [[ "$key" == commands_* ]]; then
          run_suite "$key" "${SUITES[$key]}"
        fi
      done
      ;;
    setup)
      run_suite "Setup" "${SUITES[setup]}"
      ;;
    commands_*)
      if [[ -n "${SUITES[$SUITE]:-}" ]]; then
        run_suite "$SUITE" "${SUITES[$SUITE]}"
      else
        echo -e "${RED}Unknown suite: $SUITE${NC}"
        exit 1
      fi
      ;;
    *)
      echo -e "${RED}Unknown suite: $SUITE${NC}"
      echo "Available: install, commands, setup"
      exit 1
      ;;
  esac
else
  # Run all suites in order
  run_suite "Install" "${SUITES[install]}"
  run_suite "Version" "${SUITES[commands_version]}"
  run_suite "Config" "${SUITES[commands_config]}"
  run_suite "Auth" "${SUITES[commands_auth]}"
  run_suite "Auth (mock API)" "${SUITES[commands_auth_mock]}"
  run_suite "Launch" "${SUITES[commands_launch]}"
  run_suite "Orchestrate" "${SUITES[commands_orchestrate]}"
  run_suite "Usage" "${SUITES[commands_usage]}"
  run_suite "Log Toggle" "${SUITES[commands_log_toggle]}"
  run_suite "Update" "${SUITES[commands_update]}"
  run_suite "Setup Flow" "${SUITES[setup]}"
fi

END_TIME=$(date +%s)
DURATION=$((END_TIME - START_TIME))

echo ""
echo -e "${BOLD}═══════════════════════════════════════════════════════${NC}"
echo -e "${BOLD}  FINAL RESULTS${NC}"
echo -e "${BOLD}═══════════════════════════════════════════════════════${NC}"
echo -e "  Suites: ${GREEN}${TOTAL_PASS} passed${NC}, ${RED}${TOTAL_FAIL} failed${NC} (${TOTAL_SUITES} total)"
echo -e "  Duration: ${DURATION}s"

if [[ ${#FAILED_SUITES[@]} -gt 0 ]]; then
  echo ""
  echo -e "  ${RED}Failed suites:${NC}"
  for f in "${FAILED_SUITES[@]}"; do
    echo -e "    ${RED}✗${NC} $f"
  done
fi

echo -e "${BOLD}═══════════════════════════════════════════════════════${NC}"

if [[ $TOTAL_FAIL -gt 0 ]]; then
  exit 1
fi
exit 0
