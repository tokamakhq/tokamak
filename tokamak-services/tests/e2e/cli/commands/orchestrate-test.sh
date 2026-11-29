#!/usr/bin/env bash
# ──────────────────────────────────────────────────────────────────────
# orchestrate-test.sh — Verify `tokamak orchestrate` end to end
#
# The pipeline suite runs the real binary against a scripted fake `claude`
# that answers as planner / phase planner / worker / conflict resolver /
# validator, in a throwaway git repo and sandbox HOME. That exercises the
# engine for real: checklist creation, parallel worktrees, merges with a
# forced conflict, a failing shell check that spawns a fix task, validator
# verdict parsing, checkpointing and resume.
# ──────────────────────────────────────────────────────────────────────
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
source "$SCRIPT_DIR/../helpers/test-framework.sh"

suite "Orchestrate — Command Surface"

if ! require_binary; then
  skip "orchestrate surface" "no binary at $TOKAMAK_BIN — run build tests first"
  summary
fi

HELP_OUT=$(run_tokamak orchestrate --help)
assert_contains "$HELP_OUT" "phase-based parallel execution" "orchestrate --help describes the command"
assert_contains "$HELP_OUT" "--plan" "orchestrate --help lists --plan"
assert_contains "$HELP_OUT" "--session" "orchestrate --help lists --session"
assert_contains "$HELP_OUT" "--default-claude" "orchestrate --help lists --default-claude"
assert_contains "$HELP_OUT" "status" "orchestrate --help lists the status subcommand"

ALIAS_OUT=$(run_tokamak orch --help)
assert_contains "$ALIAS_OUT" "phase-based parallel execution" "orch alias resolves to orchestrate"

STATUS_ERR=$(run_tokamak orchestrate status --session /nonexistent-session-dir 2>&1) || true
assert_contains "$STATUS_ERR" "No runs directory found" "status without runs explains itself"

suite "Orchestrate — Source: engine invariants"

ORCH_SRC=$(cat "$CLI_DIR/src/orchestrator/mod.rs" "$CLI_DIR/src/orchestrator/runner.rs" "$CLI_DIR/src/orchestrator/git.rs")
assert_contains "$ORCH_SRC" "cleanup_orphaned_worktrees" "orphaned worktrees are swept on start"
assert_contains "$ORCH_SRC" "build_failure_fingerprint" "repeat failures bail out via fingerprints"
assert_contains "$ORCH_SRC" "--dangerously-skip-permissions" "workers run claude non-interactively"
assert_contains "$ORCH_SRC" "is_sensitive" "fallback commits filter sensitive files"

suite "Orchestrate — Pipeline (fake claude, real engine)"

if ! command -v python3 >/dev/null 2>&1; then
  skip "orchestrate pipeline" "python3 needed for the scripted fake claude"
elif ! command -v git >/dev/null 2>&1; then
  skip "orchestrate pipeline" "git not available"
else
  ORCH_TMP=$(mktemp -d)
  mkdir -p "$ORCH_TMP/bin" "$ORCH_TMP/home/.tokamak" "$ORCH_TMP/repo"

  # A Tokamak config so the env bridge has something to bridge.
  cat > "$ORCH_TMP/home/.tokamak/config.json" <<'EOF'
{"config_version":5,"api_endpoint":"http://127.0.0.1:1","api_key":"tok_e2e_orch","default_model":"mock-sonnet","email":"e2e@test","logging_enabled":true,"created_at":"2025-01-01T00:00:00.000Z"}
EOF

  # The scripted claude: answers by role, forces one merge conflict (both
  # tasks own the same line of shared.txt) and one failing shell check
  # (check.sh fails until fixed.txt exists). It takes its input the way
  # Claude Code's `-p` does: a positional prompt when one is given, else
  # stdin, where the orchestrator writes it. `--session-id` saves the
  # conversation; `--resume` continues a saved one, or fails with Claude
  # Code's "No conversation found" error when there is none.
  cat > "$ORCH_TMP/bin/claude" <<'FAKE'
#!/usr/bin/env python3
import json, os, re, sys
VALUE_FLAGS = {"--output-format", "--model", "--session-id", "--resume", "-r"}
flags, positional, args = {}, [], iter(sys.argv[1:])
for arg in args:
    if arg in VALUE_FLAGS:
        flags[arg] = next(args, "")
    elif arg.startswith("-"):
        flags[arg] = True
    else:
        positional.append(arg)
message = positional[-1] if positional else sys.stdin.read()

sessions = os.environ["FAKE_CLAUDE_LOG"] + ".sessions"
os.makedirs(sessions, exist_ok=True)
resume_id = flags.get("--resume") or flags.get("-r")
if resume_id:
    try:
        prompt = open(os.path.join(sessions, resume_id)).read() + "\n\n" + message
    except FileNotFoundError:
        print(f"No conversation found with session ID: {resume_id}", file=sys.stderr)
        sys.exit(1)
else:
    prompt = message
session_id = resume_id or flags.get("--session-id")
if session_id:
    open(os.path.join(sessions, session_id), "w").write(prompt)

def emit(result):
    print(json.dumps({"result": result, "is_error": False,
                      "usage": {"input_tokens": 10, "output_tokens": 5}}))

if "phase outlines only" in prompt:
    role = "planner"
elif "CONFLICT" in prompt.upper() and "resolver" in prompt.lower():
    role = "resolver"
elif re.search(r"phase.planner", prompt, re.I):
    role = "phase_planner"
elif "VERDICT" in prompt and "READ-ONLY" in prompt:
    role = "validator"
else:
    role = "worker"

with open(os.environ["FAKE_CLAUDE_LOG"], "a") as fh:
    fh.write(role + "\n")

m = re.search(r"`([^`]*?/CHECKLIST\.json)`", prompt)
checklist_path = m.group(1) if m else None

if role == "planner":
    data = {
        "project_name": "e2e orchestration",
        "cycle_config": {
            "validators": [{"template": "reviewer", "frequency": "end_of_phase"}],
            "shell_checks": [{"command": "sh ./check.sh", "frequency": "every_batch", "name": "check"}],
            "commit_format": "feat(<scope>): <description>",
        },
        "phases": [{"id": "phase-1", "name": "Clash", "description": "d", "status": "pending", "tasks": []}],
    }
    json.dump(data, open(checklist_path, "w"), indent=2)
    emit("Planned.\n\n## Summary\n1 phase.")
elif role == "phase_planner":
    data = json.load(open(checklist_path))
    data["phases"][0]["tasks"] = [
        {"id": "1.1", "description": "claim shared.txt as alpha", "status": "pending", "acceptance_criteria": [], "batch": 1},
        {"id": "1.2", "description": "claim shared.txt as beta", "status": "pending", "acceptance_criteria": [], "batch": 1},
    ]
    json.dump(data, open(checklist_path, "w"), indent=2)
    emit("Tasks.\n\n## Summary\n2 clashing tasks.")
elif role == "worker":
    m = re.search(r"## Task (\S+): claim shared\.txt as (\w+)", prompt)
    if m:
        open("shared.txt", "w").write(f"owner: {m.group(2)}\n")
        os.system("git add shared.txt >/dev/null 2>&1 && git commit -qm claim >/dev/null 2>&1")
        emit(f"Claimed {m.group(2)}.\n\n## Summary\nWrote shared.txt.")
    elif "Fix shell check failures" in prompt:
        open("fixed.txt", "w").write("fixed\n")
        os.system("git add fixed.txt >/dev/null 2>&1 && git commit -qm fix >/dev/null 2>&1")
        emit("Fixed.\n\n## Summary\nCreated fixed.txt.")
    else:
        emit("No-op.\n\n## Summary\nNothing matched.")
elif role == "resolver":
    open("shared.txt", "w").write("owner: both\n")
    os.system("git add shared.txt >/dev/null 2>&1")
    emit("Resolved.\n\n## Summary\nMerged both claims.")
else:
    emit("## Verdict\n**VERDICT: PASS**\n**CONFIDENCE: HIGH**\n**REASON:** All good\n\n## Issues Found\nNone")
FAKE
  chmod +x "$ORCH_TMP/bin/claude"

  (
    cd "$ORCH_TMP/repo"
    git init -q -b main
    git config user.email e2e@test && git config user.name e2e
    printf '#!/bin/sh\ntest -f shared.txt || exit 0\ntest -f fixed.txt || { echo "fixed.txt missing"; exit 1; }\nexit 0\n' > check.sh
    printf '# Conflict exercise\n' > PLAN.md
    git add . && git commit -qm init
  )

  # Ordinary profiles must stop at the unreachable routing gate without
  # invoking Claude. This also initializes the stock orchestrator config.
  GATE_OUT=$(cd "$ORCH_TMP/repo" && \
    HOME="$ORCH_TMP/home" PATH="$ORCH_TMP/bin:$PATH" FAKE_CLAUDE_LOG="$ORCH_TMP/roles.log" \
    timeout 30 "$TOKAMAK_BIN" orchestrate --plan ./PLAN.md </dev/null 2>&1) || true
  assert_contains "$GATE_OUT" "Could not verify native Claude routing" "ordinary profiles fail clearly when routing cannot be verified"
  if [[ ! -e "$ORCH_TMP/roles.log" ]]; then
    pass "routing refusal did not start Claude"
  else
    fail "routing refusal did not start Claude" "fake Claude was invoked"
  fi

  # Economic run tracking uses the local API fixture after the refusal test.
  start_mock_api_server
  trap stop_mock_api_server EXIT
  python3 - "$ORCH_TMP/home/.tokamak/config.json" "$MOCK_API_PORT" "$MOCK_API_KEY" <<'PY'
import json, sys
from pathlib import Path
path = Path(sys.argv[1])
config = json.loads(path.read_text())
config.update(api_endpoint=f"http://127.0.0.1:{sys.argv[2]}", api_key=sys.argv[3])
path.write_text(json.dumps(config))
PY

  # The pipeline uses a scripted catalog model, not a live Claude Pool.
  # Choose it explicitly so the pipeline stays offline without bypass flags.
  python3 - "$ORCH_TMP/home/.tokamak/orchestrator/config.yaml" <<'PY'
from pathlib import Path
import sys
path = Path(sys.argv[1])
text = path.read_text()
assert "  default: {}" in text, "stock default profile changed"
path.write_text(text.replace("  default: {}", '  default:\n    env:\n      ANTHROPIC_MODEL: "mock-sonnet"', 1))
PY

  ORCH_OUT=$(cd "$ORCH_TMP/repo" && \
    HOME="$ORCH_TMP/home" PATH="$ORCH_TMP/bin:$PATH" FAKE_CLAUDE_LOG="$ORCH_TMP/roles.log" \
    timeout 300 "$TOKAMAK_BIN" orchestrate --plan ./PLAN.md </dev/null 2>&1) || true

  assert_contains "$ORCH_OUT" "CHECKLIST.json created: 1 phases" "planner produced the checklist"
  assert_contains "$ORCH_OUT" "Phase planner created 2 tasks" "phase planner filled the phase"
  assert_contains "$ORCH_OUT" "Running 2 workers, 2 at a time" "batch of 2 ran in parallel worktrees"
  assert_contains "$ORCH_OUT" "Spawning fix task 1.1.1" "failing shell check spawned a fix task"
  assert_contains "$ORCH_OUT" "merge conflict on 1.2" "the forced conflict was detected"
  assert_contains "$ORCH_OUT" "Spawning conflict resolver" "the resolver was invoked"
  assert_contains "$ORCH_OUT" "Validator: reviewer" "the validator gate ran"
  # Fix tasks join the checklist, so the final count is tasks + fix tasks;
  # what matters is that verified == total and nothing was left behind.
  DONE_LINE=$(printf '%s\n' "$ORCH_OUT" | grep -oE 'Done: [0-9]+/[0-9]+ tasks verified' | tail -1)
  DONE_A=${DONE_LINE#Done: }; DONE_A=${DONE_A%%/*}
  DONE_B=${DONE_LINE#*/}; DONE_B=${DONE_B%% *}
  if [[ -n "$DONE_LINE" && "$DONE_A" == "$DONE_B" && "$DONE_A" -gt 0 ]]; then
    pass "every task ended verified ($DONE_LINE)"
  else
    fail "every task ended verified" "got: ${DONE_LINE:-no Done line}"
  fi
  assert_contains "$ORCH_OUT" "All phases completed" "the pipeline completed"

  ROLES=$(cat "$ORCH_TMP/roles.log" 2>/dev/null || true)
  assert_contains "$ROLES" "resolver" "conflict resolver actually executed"
  assert_contains "$ROLES" "validator" "validator actually executed"

  if [[ "$(cat "$ORCH_TMP/repo/shared.txt" 2>/dev/null)" == "owner: both" ]]; then
    pass "conflict resolution result survived the merge"
  else
    fail "conflict resolution result survived the merge" "shared.txt: $(cat "$ORCH_TMP/repo/shared.txt" 2>/dev/null)"
  fi
  assert_file_exists "$ORCH_TMP/repo/fixed.txt" "the fix task's file exists"

  # Worktrees are ephemeral: none may remain after the run.
  if [[ -z "$(find "$ORCH_TMP/repo/.tokamak/worktrees" -mindepth 1 2>/dev/null)" ]]; then
    pass "no worktrees left behind"
  else
    fail "no worktrees left behind" "$(ls "$ORCH_TMP/repo/.tokamak/worktrees")"
  fi

  # status + resume on the completed session.
  SESSION=$(ls -d "$ORCH_TMP"/home/.tokamak/orchestrator/sessions/*/ 2>/dev/null | head -1)
  RUN_MARKER=$(find "$SESSION" -name tokamak-run-id -type f | head -1)
  assert_file_exists "$RUN_MARKER" "orchestration persisted its economic run ID"
  RUN_ID=$(cat "$RUN_MARKER")
  RUN_REPORT=$(curl -fsS -H "Authorization: Bearer $MOCK_API_KEY" "http://127.0.0.1:$MOCK_API_PORT/v1/workload-runs/$RUN_ID")
  assert_contains "$RUN_REPORT" '"state":"completed"' "orchestration ended its economic run"

  STATUS_OUT=$(HOME="$ORCH_TMP/home" "$TOKAMAK_BIN" orchestrate status --session "$SESSION" 2>&1) || true
  assert_contains "$STATUS_OUT" "COMPLETE" "status reports the session complete"

  RESUME_OUT=$(cd "$ORCH_TMP/repo" && \
    HOME="$ORCH_TMP/home" PATH="$ORCH_TMP/bin:$PATH" FAKE_CLAUDE_LOG="$ORCH_TMP/roles.log" \
    timeout 60 "$TOKAMAK_BIN" orchestrate --session "$SESSION" </dev/null 2>&1) || true
  assert_contains "$RESUME_OUT" "already completed" "resuming a completed session is a no-op"

  rm -rf "$ORCH_TMP"
fi

summary
