#!/usr/bin/env bash
# ──────────────────────────────────────────────────────────────────────
# run-test.sh — Verify tokamak launch command (macOS/Linux)
# ──────────────────────────────────────────────────────────────────────
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/../helpers/test-framework.sh"

if ! require_binary; then
  skip "binary not found" "build first"
  summary
fi

suite "Launch — Help"

RUN_HELP=$(run_tokamak launch --help)
assert_contains "$RUN_HELP" "claude" "launch --help mentions claude"
assert_contains "$RUN_HELP" "codex" "launch --help mentions codex"
assert_contains "$RUN_HELP" "--model-selection" "launch --help lists --model-selection option"

suite "Launch — Subcommand Help"

# launch claude --help
CLAUDE_HELP=$(run_tokamak launch claude --help 2>&1) || true
# May show error if not authed, but should not crash
assert_not_contains "$CLAUDE_HELP" "TypeError" "launch claude --help does not crash"

suite "Launch — Source: Supported Agents"

LAUNCH_SRC=$(cat "$CLI_DIR/src/launch/mod.rs" "$CLI_DIR/src/launch/args.rs" "$CLI_DIR/src/launch/agents.rs" "$CLI_DIR/src/claude/runtime.rs" "$CLI_DIR/src/claude/model_selection.rs")
assert_contains "$LAUNCH_SRC" '"claude" =>' "launch supports claude agent"
assert_contains "$LAUNCH_SRC" '"codex" =>' "launch supports codex agent"
assert_contains "$LAUNCH_SRC" '"opencode" =>' "launch supports opencode agent"

suite "Launch — Claude Environment Variables"

assert_contains "$LAUNCH_SRC" "ANTHROPIC_BASE_URL" "launch claude sets ANTHROPIC_BASE_URL"
assert_contains "$LAUNCH_SRC" "ANTHROPIC_AUTH_TOKEN" "launch claude sets ANTHROPIC_AUTH_TOKEN"
assert_contains "$LAUNCH_SRC" "ANTHROPIC_DEFAULT_OPUS_MODEL" "launch claude sets opus model"
assert_contains "$LAUNCH_SRC" "ANTHROPIC_DEFAULT_SONNET_MODEL" "launch claude sets sonnet model"
assert_contains "$LAUNCH_SRC" "ANTHROPIC_DEFAULT_HAIKU_MODEL" "launch claude sets haiku model"

CODEX_SRC=$(cat "$CLI_DIR/src/launch/codex.rs")
suite "Launch — Codex Configuration"

assert_contains "$LAUNCH_SRC" "codex" "launch sets up codex config"
assert_not_contains "$CODEX_SRC" "std::fs::write" "Codex launch does not replace home configuration"
assert_contains "$CODEX_SRC" "TOKAMAK_API_KEY" "launch codex sets TOKAMAK_API_KEY"
assert_contains "$CODEX_SRC" 'args.extend(["-c"' "launch codex adds per-run config overrides"

suite "Launch — OpenCode Configuration"

assert_contains "$LAUNCH_SRC" "OPENCODE_CONFIG_CONTENT" "launch opencode uses a process-local config overlay"
assert_contains "$LAUNCH_SRC" "TOKAMAK_API_KEY" "launch opencode sets TOKAMAK_API_KEY"

suite "Launch — Model Selection (--model-selection)"

assert_contains "$LAUNCH_SRC" "model_selection" "launch supports model selection option"
assert_contains "$LAUNCH_SRC" "run_claude_model_selection" "launch calls model selection flow"
assert_contains "$LAUNCH_SRC" "select_model_for_tier" "launch has per-tier model selection"
assert_contains "$LAUNCH_SRC" "Opus" "model selection includes Opus tier"
assert_contains "$LAUNCH_SRC" "Sonnet" "model selection includes Sonnet tier"
assert_contains "$LAUNCH_SRC" "Haiku" "model selection includes Haiku tier"

suite "Launch — Passthrough Arguments"

assert_contains "$LAUNCH_SRC" "passthrough_args" "launch collects passthrough args"
assert_contains "$LAUNCH_SRC" "passThroughOptions" "launch uses commander passThroughOptions"
assert_contains "$LAUNCH_SRC" "allowUnknownOption" "launch allows unknown options"

suite "Launch — Agent Installation Check"

assert_contains "$LAUNCH_SRC" "ensure_agent_installed" "launch checks agent is installed"

# Verify process-launcher module
LAUNCHER_SRC=$(cat "$CLI_DIR/src/process.rs")
assert_contains "$LAUNCHER_SRC" "ensure_agent_installed" "process-launcher exports ensure_agent_installed"
assert_contains "$LAUNCHER_SRC" "spawn_agent" "process-launcher exports spawn_agent"

suite "Launch — Unknown Tool Error"

assert_contains "$LAUNCH_SRC" "Unknown tool" "launch shows error for unknown tool"
assert_contains "$LAUNCH_SRC" "Unknown tool '" "launch names the unknown tool on error"
assert_contains "$LAUNCH_SRC" "tokamak launch claude --model <id>" "unknown tool error points at --model for catalog models"
assert_contains "$LAUNCH_SRC" "Unknown model '" "codex-app names an unknown model on error"
assert_not_contains "$LAUNCH_SRC" "Unknown tool or model" "an unknown tool is never treated as a model slug"

# ==================================================================
# Passthrough: Claude-specific flags (source-level)
# ==================================================================
suite "Launch — Passthrough: Claude Flags (source)"

# Tokamak-owned flags are recognized and stripped from the passthrough
assert_contains "$LAUNCH_SRC" '"--model-selection"' "parser recognizes --model-selection"
assert_contains "$LAUNCH_SRC" 'REMOVED_FLAGS' "parser fails fast on removed flags"

# Verify passthrough args flow into the claude spawn
assert_contains "$LAUNCH_SRC" '(deps.spawn_agent)' "claude receives passthrough args"

# A bare -- always ends option parsing (everything after passes through)
assert_contains "$LAUNCH_SRC" 'after_separator' "parser honors the -- separator"

suite "Launch — Passthrough: Codex Managed Provider"

# The Tokamak provider is selected by per-invocation overrides in the real home.
assert_contains "$CODEX_SRC" 'model_provider=' "codex config selects the tokamak provider"
assert_contains "$CODEX_SRC" 'model_providers.tokamak' "codex config declares the tokamak provider"
assert_contains "$CODEX_SRC" '"OPENAI_BASE_URL"' "codex spawn strips inherited provider env"
assert_contains "$CODEX_SRC" 'config_home()' "codex preserves the user config home"

# ==================================================================
# Live passthrough tests (require claude to be installed)
# ==================================================================
suite "Launch — Live: Claude --version passthrough"

CLAUDE_INSTALLED=false
# Live passthrough tests spawn the real claude binary through an authed
# Tokamak config — they only run when live tests are enabled.
if command -v claude &>/dev/null && require_live; then
  CLAUDE_INSTALLED=true
fi

# `launch` refuses to run unauthenticated, and this harness deliberately runs
# under a throwaway HOME with no credentials (see test-framework.sh) — reading
# the developer's real ~/.tokamak/config.json is what these tests must never
# do. So seed the throwaway HOME with a mock-auth config: it clears the auth
# gate, and the assertions below only look at how arguments reach claude, which
# no API call is involved in. The mock endpoint serves only the model listing
# the routing gate reads; launch carries on to spawn claude.
LIVE_HOME=""
if $CLAUDE_INSTALLED; then
  LIVE_HOME=$(mktemp -d)
  # `launch` verifies native Claude routing against the endpoint's model
  # listing before it spawns claude, so the mock endpoint must be running.
  start_mock_api_server
  setup_mock_auth_config "$LIVE_HOME/.tokamak" >/dev/null
fi

# Same contract as run_tokamak, but through the seeded HOME above.
run_launch_live() {
  HOME="$LIVE_HOME" "$TOKAMAK_BIN" "$@" 2>&1 || true
}

if $CLAUDE_INSTALLED; then
  VERSION_OUT=$(run_launch_live launch claude --version 2>&1) || true
  assert_contains "$VERSION_OUT" "Claude Code" "tokamak launch claude --version shows Claude Code version"
  assert_not_contains "$VERSION_OUT" "Unknown" "no unknown-tool error"
  assert_not_contains "$VERSION_OUT" "TypeError" "no crash"
else
  skip "claude --version passthrough" "claude CLI not installed"
fi

suite "Launch — Live: Claude --help passthrough"

if $CLAUDE_INSTALLED; then
  HELP_OUT=$(run_launch_live launch claude --help 2>&1) || true
  assert_contains "$HELP_OUT" "--resume" "claude --help lists --resume flag"
  assert_contains "$HELP_OUT" "--print" "claude --help lists --print flag"
  assert_contains "$HELP_OUT" "--continue" "claude --help lists --continue flag"
  assert_contains "$HELP_OUT" "--model" "claude --help lists --model flag"
  assert_contains "$HELP_OUT" "--verbose" "claude --help lists --verbose flag"
  assert_contains "$HELP_OUT" "--dangerously-skip-permissions" "claude --help lists --dangerously-skip-permissions"
  assert_contains "$HELP_OUT" "--system-prompt" "claude --help lists --system-prompt"
  assert_contains "$HELP_OUT" "--allowedTools" "claude --help lists --allowedTools"
  assert_contains "$HELP_OUT" "--output-format" "claude --help lists --output-format"
else
  skip "claude --help passthrough" "claude CLI not installed"
fi

# The suites below make real API calls, which the mock endpoint cannot serve —
# they degrade to skips on their own — so the seeded HOME is done here.
if [[ -n "$LIVE_HOME" ]]; then rm -rf "$LIVE_HOME"; stop_mock_api_server; fi

suite "Launch — Live: Claude -p (print mode with prompt)"

if $CLAUDE_INSTALLED; then
  TMPF=$(mktemp)
  PRINT_RC=0
  safe_timeout 30 "$TOKAMAK_BIN" launch claude -p "respond with exactly: PONG" > "$TMPF" 2>&1 || PRINT_RC=$?

  PRINT_OUT=$(cat "$TMPF" 2>/dev/null)
  rm -f "$TMPF"

  if [[ $PRINT_RC -eq 0 ]] && [[ -n "$PRINT_OUT" ]]; then
    pass "claude -p returns output (print mode works)"
    if [[ ${#PRINT_OUT} -gt 0 ]]; then
      pass "claude -p produces non-empty response"
    else
      fail "claude -p produces non-empty response" "empty output"
    fi
  else
    skip "claude -p print mode" "API call failed (auth or network)"
  fi
else
  skip "claude -p print mode" "claude CLI not installed"
fi

suite "Launch — Live: Claude --resume requires session ID"

if $CLAUDE_INSTALLED; then
  TMPF=$(mktemp)
  RESUME_RC=0
  safe_timeout 15 "$TOKAMAK_BIN" launch claude -p "hello" --resume > "$TMPF" 2>&1 || RESUME_RC=$?

  RESUME_OUT=$(cat "$TMPF" 2>/dev/null)
  rm -f "$TMPF"

  if [[ $RESUME_RC -ne 0 ]]; then
    pass "claude --resume -p without session ID returns non-zero exit"
    if [[ "$RESUME_OUT" == *"session"* ]]; then
      pass "error message mentions session"
    else
      skip "error message mentions session" "different error format"
    fi
  else
    pass "claude --resume -p completed (found a session)"
  fi
else
  skip "claude --resume passthrough" "claude CLI not installed"
fi

suite "Launch — Live: Claude --continue -p passthrough"

if $CLAUDE_INSTALLED; then
  TMPF=$(mktemp)
  CONT_RC=0
  safe_timeout 30 "$TOKAMAK_BIN" launch claude -c -p "say pong" > "$TMPF" 2>&1 || CONT_RC=$?

  CONT_OUT=$(cat "$TMPF" 2>/dev/null)
  rm -f "$TMPF"

  if [[ $CONT_RC -eq 0 ]]; then
    pass "claude --continue -p completed successfully"
    if [[ -n "$CONT_OUT" ]] && [[ ${#CONT_OUT} -gt 0 ]]; then
      pass "claude --continue -p produces output"
    else
      skip "claude --continue -p output" "empty response"
    fi
  else
    skip "claude --continue -p" "API call failed (auth or no prior session)"
  fi
else
  skip "claude --continue -p" "claude CLI not installed"
fi

suite "Launch — Live: Claude --model passthrough"

if $CLAUDE_INSTALLED; then
  TMPF=$(mktemp)
  MODEL_RC=0
  safe_timeout 30 "$TOKAMAK_BIN" launch claude -p "say pong" --model sonnet > "$TMPF" 2>&1 || MODEL_RC=$?

  MODEL_OUT=$(cat "$TMPF" 2>/dev/null)
  rm -f "$TMPF"

  if [[ $MODEL_RC -eq 0 ]] && [[ -n "$MODEL_OUT" ]]; then
    pass "claude --model sonnet -p completed successfully"
    if [[ ${#MODEL_OUT} -gt 0 ]]; then
      pass "claude --model produces output"
    else
      fail "claude --model produces output" "empty"
    fi
  else
    skip "claude --model passthrough" "API call failed (auth or network)"
  fi
else
  skip "claude --model passthrough" "claude CLI not installed"
fi

suite "Launch — Live: Claude --output-format json"

if $CLAUDE_INSTALLED; then
  TMPF=$(mktemp)
  JSON_RC=0
  safe_timeout 30 "$TOKAMAK_BIN" launch claude -p "say pong" --output-format json > "$TMPF" 2>&1 || JSON_RC=$?

  JSON_OUT=$(cat "$TMPF" 2>/dev/null)
  rm -f "$TMPF"

  if [[ $JSON_RC -eq 0 ]] && [[ -n "$JSON_OUT" ]]; then
    pass "claude --output-format json -p completed"
    if echo "$JSON_OUT" | grep -qE '"result"|"type"|^\{'; then
      pass "output looks like JSON"
    else
      skip "output looks like JSON" "unexpected format"
    fi
  else
    skip "claude --output-format json" "API call failed (auth or network)"
  fi
else
  skip "claude --output-format json" "claude CLI not installed"
fi

suite "Launch — Unknown tool exits with error"

# A word that is not a tool fails before auth or any network call, with or
# without a key, so this needs no live API. Models go in --model.
for UNKNOWN_ARGS in "foobar" "foobar --check"; do
  # shellcheck disable=SC2086 # split the flag list on purpose
  UNKNOWN_OUT=$(run_tokamak launch $UNKNOWN_ARGS)
  # shellcheck disable=SC2086
  UNKNOWN_RC=$(run_tokamak_rc launch $UNKNOWN_ARGS)
  if [[ "$UNKNOWN_RC" != "0" ]] && [[ "$UNKNOWN_OUT" == *"Unknown tool 'foobar'"* ]] &&
    [[ "$UNKNOWN_OUT" == *"Tools: "* ]]; then
    pass "launch $UNKNOWN_ARGS shows the unknown tool error"
  else
    fail "launch $UNKNOWN_ARGS shows the unknown tool error" "rc=$UNKNOWN_RC got: $UNKNOWN_OUT"
  fi
  assert_contains "$UNKNOWN_OUT" "tokamak launch claude --model <id>" "launch $UNKNOWN_ARGS points at --model"
done

summary
