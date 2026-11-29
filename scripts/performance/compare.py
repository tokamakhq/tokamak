"""Strict offline comparisons; diagnostic medians are never a stable-tail gate."""

import argparse
import json
import math
from pathlib import Path
import statistics

from calibration import SCHEMA as THRESHOLD_SCHEMA, validate_calibration
from manifest import load_json, validate_manifest
from source_identity import digest, reject_inherited_settings


MIN_SAMPLES_PER_RUN = 10_000
MIN_INDEPENDENT_RUNS = 3


def quantile(values, probability):
    """Nearest rank, not an interpolated/extrapolated tail estimate."""
    ordered = sorted(values)
    return ordered[max(0, math.ceil(len(ordered) * probability) - 1)] if ordered else None


def summaries(measurement):
    result = []
    for run in measurement["runs"]:
        observed = [value for value in run["samples_ms"] if value is not None]
        result.append({"run_id": run["run_id"], "independence_id": run["independence_id"],
                       "n": len(run["samples_ms"]), "observed_n": len(observed),
                       "unobserved_n": len(run["samples_ms"]) - len(observed),
                       "median_ms": statistics.median(observed) if observed else None,
                       "p95_ms": quantile(observed, .95), "p99_ms": quantile(observed, .99),
                       "outcomes": run["outcomes"]})
    return result


def aggregate(runs, metric):
    values = [run[metric] for run in runs]
    # An unobserved independent run is not zero and must not disappear.
    return statistics.median(values) if all(value is not None for value in values) else None


def stable_reasons(document, cohort, runs):
    reasons = []
    if len(runs) < MIN_INDEPENDENT_RUNS:
        reasons.append("fewer_than_3_independent_runs")
    if any(run["observed_n"] < MIN_SAMPLES_PER_RUN for run in runs):
        reasons.append("fewer_than_10000_observed_samples_per_run_per_cohort")
    if any(run["unobserved_n"] for run in runs):
        reasons.append("unobserved_samples")
    if any(run["outcomes"][cohort["expected_outcome"]] != run["n"] for run in runs):
        reasons.append("unexpected_outcomes")
    if document["workload"]["planner"]["mode"] == "forced_diagnostic":
        reasons.append("forced_planner_diagnostic")
    return reasons


def validate_thresholds(thresholds, workload):
    return validate_calibration(thresholds, workload)


def delta(before, after):
    if before is None or after is None:
        return {"baseline_ms": before, "candidate_ms": after, "delta_ms": None, "delta_percent": None}
    difference = after - before
    return {"baseline_ms": before, "candidate_ms": after, "delta_ms": difference,
            "delta_percent": difference / before * 100 if before != 0 else None}


def compare(baseline, candidate, thresholds=None):
    validate_manifest(baseline)
    validate_manifest(candidate)
    if baseline["workload"] != candidate["workload"]:
        changed = sorted(key for key in baseline["workload"] if baseline["workload"][key] != candidate["workload"][key])
        raise ValueError("incompatible workload metadata: " + ", ".join(changed))
    # Exact endpoint strings may differ across local stacks; endpoint roles must not.
    if {endpoint["role"] for endpoint in baseline["execution"]["endpoints"]} != {endpoint["role"] for endpoint in candidate["execution"]["endpoints"]}:
        raise ValueError("incompatible execution endpoint roles")
    if baseline["run_group_id"] == candidate["run_group_id"]:
        raise ValueError("baseline/candidate must be distinct measurement groups")
    if thresholds is not None:
        validate_thresholds(thresholds, baseline["workload"])
        if thresholds["calibration"]["source_content_sha256"] != baseline["source"]["content_sha256"]:
            raise ValueError("calibration source identity does not match baseline")
    before = {measurement["cohort"]: measurement for measurement in baseline["measurements"]}
    after = {measurement["cohort"]: measurement for measurement in candidate["measurements"]}
    rows = []
    for cohort in baseline["workload"]["cohorts"]:
        name = cohort["id"]
        old, new = summaries(before[name]), summaries(after[name])
        reasons = sorted(set(stable_reasons(baseline, cohort, old) + stable_reasons(candidate, cohort, new)))
        median = delta(aggregate(old, "median_ms"), aggregate(new, "median_ms"))
        tail = {metric: delta(aggregate(old, metric + "_ms"), aggregate(new, metric + "_ms")) for metric in ("p95", "p99")} if not reasons else None
        decisions = None
        if thresholds is not None and not reasons:
            decisions = {}
            for metric, values in {"median": median, **tail}.items():
                tolerance = thresholds["cohorts"][name][metric]
                if values["delta_percent"] is None:
                    decisions[metric] = "undefined_relative_change"
                elif values["delta_ms"] > tolerance["absolute_ms"] and values["delta_percent"] > tolerance["relative_percent"]:
                    decisions[metric] = "regression"
                else:
                    decisions[metric] = "within_calibrated_threshold"
        rows.append({"cohort": name, "timing": cohort["timing"], "diagnostic_median": median,
                     "baseline_runs": old, "candidate_runs": new,
                     "stable_tail_eligible": not reasons, "stable_tail": tail,
                     "ineligibility_reasons": reasons, "calibrated_decisions": decisions})
    eligible = all(row["stable_tail_eligible"] for row in rows)
    undefined = any("undefined_relative_change" in (row["calibrated_decisions"] or {}).values() for row in rows)
    gated = eligible and thresholds is not None and not undefined
    regressed = any("regression" in (row["calibrated_decisions"] or {}).values() for row in rows)
    return {"schema": "tokamak.performance.comparison.v1",
            "qualification": "calibrated_comparison" if gated else "stable_tail_observation" if eligible else "diagnostic_only",
            "statistical_significance": "not_established",
            "threshold_status": "empirical_run_range_noise_floor_not_slo" if thresholds is not None else "uncalibrated_no_gate",
            "source_identity_changed": baseline["source"]["content_sha256"] != candidate["source"]["content_sha256"],
            "baseline_source_sha256": baseline["source"]["content_sha256"],
            "candidate_source_sha256": candidate["source"]["content_sha256"],
            "workload_sha256": digest(baseline["workload"]), "rows": rows,
            "verdict": "regression" if gated and regressed else "within_calibrated_thresholds" if gated else "not_gated",
            "exit_code": 1 if gated and regressed else 0 if gated else 2}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("baseline", type=Path)
    parser.add_argument("candidate", type=Path)
    parser.add_argument("--thresholds", type=Path, help="optional, workload-bound calibrated tolerance declaration; no defaults")
    args = parser.parse_args()
    try:
        reject_inherited_settings()
        report = compare(load_json(args.baseline), load_json(args.candidate), load_json(args.thresholds) if args.thresholds else None)
    except (OSError, ValueError, TypeError) as error:
        parser.exit(2, "error: " + str(error) + "\n")
    print(json.dumps(report, sort_keys=True, indent=2, allow_nan=False))
    return report["exit_code"]


if __name__ == "__main__":
    raise SystemExit(main())
