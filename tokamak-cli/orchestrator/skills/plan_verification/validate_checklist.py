#!/usr/bin/env python3
"""
Validate CHECKLIST.json structure and integrity.

Usage:
    python3 validate_checklist.py /path/to/CHECKLIST.json

Outputs JSON with status (PASS/FAIL), errors, and warnings.
"""

import json
import sys


def validate(data: dict) -> dict:
    errors = []
    warnings = []

    # Top-level fields
    if not isinstance(data, dict):
        return {"status": "FAIL", "errors": ["Root must be a JSON object"], "warnings": []}

    if not data.get("project_name") and not data.get("projectName"):
        warnings.append("Missing project_name")

    # Phases
    phases = data.get("phases", [])
    if not isinstance(phases, list):
        errors.append("'phases' must be an array")
        return {"status": "FAIL", "errors": errors, "warnings": warnings}

    if len(phases) == 0:
        errors.append("Must have at least 1 phase")
        return {"status": "FAIL", "errors": errors, "warnings": warnings}

    all_task_ids = set()
    duplicate_ids = []

    for pi, phase in enumerate(phases):
        if not isinstance(phase, dict):
            errors.append(f"Phase {pi}: must be an object")
            continue

        if not phase.get("id"):
            errors.append(f"Phase {pi}: missing 'id'")
        if not phase.get("name"):
            errors.append(f"Phase {pi}: missing 'name'")

        tasks = phase.get("tasks", [])
        if not isinstance(tasks, list):
            errors.append(f"Phase {pi}: 'tasks' must be an array")
            continue

        for ti, task in enumerate(tasks):
            if not isinstance(task, dict):
                errors.append(f"Phase {pi}, task {ti}: must be an object")
                continue

            tid = task.get("id", "")
            if not tid:
                errors.append(f"Phase {pi}, task {ti}: missing 'id'")
            else:
                if tid in all_task_ids:
                    duplicate_ids.append(tid)
                all_task_ids.add(tid)

            if not task.get("description"):
                errors.append(f"Task {tid or f'{pi}.{ti}'}: missing 'description'")

            # Guidelines
            guidelines = task.get("guidelines", "")
            if not guidelines or (isinstance(guidelines, str) and not guidelines.strip()):
                warnings.append(f"Task {tid or f'{pi}.{ti}'}: note — guidelines are empty (consider adding implementation details)")

            # Acceptance criteria
            ac = task.get("acceptance_criteria", task.get("acceptanceCriteria", []))
            if not isinstance(ac, list) or len(ac) == 0:
                warnings.append(f"Task {tid or f'{pi}.{ti}'}: note — acceptance_criteria are empty (consider adding testable criteria)")

            # Validate batch field
            batch = task.get("batch")
            if batch is not None:
                if not isinstance(batch, int) or batch < 1:
                    errors.append(
                        f"Task {tid or f'{pi}.{ti}'}: batch must be a positive integer (got {batch!r})"
                    )
            else:
                errors.append(f"Task {tid or f'{pi}.{ti}'}: missing required field 'batch' (positive integer)")

    if duplicate_ids:
        for did in duplicate_ids:
            errors.append(f"Duplicate task ID: {did}")

    # Cycle config
    cc = data.get("cycle_config", data.get("cycleConfig", {}))
    if not isinstance(cc, dict):
        warnings.append("Missing or invalid cycle_config")
    else:
        validators = cc.get("validators", [])
        shell_checks = cc.get("shell_checks", cc.get("shellChecks", []))
        has_validators = isinstance(validators, list) and len(validators) > 0
        has_shell = isinstance(shell_checks, list) and len(shell_checks) > 0
        if not has_validators and not has_shell:
            warnings.append("cycle_config has no validators or shell_checks")

        # Validate shell check commands are non-empty
        if isinstance(shell_checks, list):
            for si, sc in enumerate(shell_checks):
                if isinstance(sc, dict):
                    cmd = sc.get("command", "")
                    if not cmd or (isinstance(cmd, str) and not cmd.strip()):
                        errors.append(f"shell_check[{si}]: empty command")

        # Validate validator template names (warning only)
        known_templates = {"reviewer", "build_check", "security_auditor"}
        if isinstance(validators, list):
            for vi, v in enumerate(validators):
                if isinstance(v, dict):
                    tmpl = v.get("template", "")
                    if tmpl and tmpl not in known_templates:
                        warnings.append(
                            f"validator[{vi}]: template '{tmpl}' is not a known built-in template"
                        )

    status = "PASS" if len(errors) == 0 else "FAIL"
    return {"status": status, "errors": errors, "warnings": warnings}


def main():
    if len(sys.argv) < 2:
        print(json.dumps({"status": "FAIL", "errors": ["Usage: validate_checklist.py <path>"], "warnings": []}))
        sys.exit(1)

    filepath = sys.argv[1]
    try:
        with open(filepath, "r") as f:
            data = json.load(f)
    except FileNotFoundError:
        print(json.dumps({"status": "FAIL", "errors": [f"File not found: {filepath}"], "warnings": []}))
        sys.exit(1)
    except json.JSONDecodeError as e:
        print(json.dumps({"status": "FAIL", "errors": [f"Invalid JSON: {e}"], "warnings": []}))
        sys.exit(1)

    result = validate(data)
    print(json.dumps(result, indent=2))
    sys.exit(0 if result["status"] == "PASS" else 1)


if __name__ == "__main__":
    main()
