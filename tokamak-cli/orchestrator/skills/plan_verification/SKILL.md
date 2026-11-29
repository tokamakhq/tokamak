# Plan Verification

## Purpose

Self-validate your CHECKLIST.json before finishing. This ensures structural correctness and catches common issues early.

## How to Validate

Run the validation script on your CHECKLIST.json:

```bash
python3 .tokamak/skills/plan_verification/validate_checklist.py /path/to/CHECKLIST.json
```

The script checks:
- Valid JSON structure
- Required fields present (project_name, phases, cycle_config)
- Unique task IDs across all phases
- Valid `batch` field (positive integer) on each task
- Non-empty guidelines and acceptance_criteria for each task
- Non-empty shell check commands
- Known validator template names (warning for unknown)
- At least one validator or shell check in cycle_config

## Output Format

The script outputs structured JSON:

```json
{
  "status": "PASS" | "FAIL",
  "errors": ["list of hard errors"],
  "warnings": ["list of soft warnings"]
}
```

## What to Do on FAIL

1. Read the specific errors reported
2. Fix each issue in your CHECKLIST.json
3. Re-run the validator to confirm fixes
4. Repeat until PASS

## Validation Criteria Checklist

Before running the script, mentally verify:
- [ ] Every phase has an `id`, `name`, and `tasks` array
- [ ] Every task has `id`, `description`, `guidelines`, `acceptance_criteria`, `batch`
- [ ] Task IDs are unique across the entire checklist
- [ ] `batch` is a positive integer (1 = first, 2 = after batch 1, etc.)
- [ ] `cycle_config` has at least one validator or shell check
- [ ] Shell check commands reference tools that exist
- [ ] Acceptance criteria are specific and testable (not vague like "works correctly")
