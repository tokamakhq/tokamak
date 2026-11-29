"""Offline, workload-bound repeated-baseline noise floors, not product SLOs."""

import argparse
import json
from pathlib import Path

from manifest import fields, label, load_json, number, sha, validate_manifest
from source_identity import digest, reject_inherited_settings


SCHEMA = "tokamak.performance.thresholds.v1"
METHOD = "twice_observed_independent_run_range"


def noise_floor(runs, metric):
    values = [run[metric + "_ms"] for run in runs]
    for value in values:
        number(value, "calibration quantile", minimum=0)
    minimum, maximum = min(values), max(values)
    if minimum == 0 or maximum == minimum:
        raise ValueError("zero baseline/zero observed noise cannot calibrate a relative regression gate")
    spread = 2 * (maximum - minimum)
    return {"absolute_ms": spread, "relative_percent": spread / minimum * 100}


def validate_calibration(thresholds, workload):
    fields(thresholds, "schema workload_sha256 calibration cohorts", "thresholds")
    if thresholds["schema"] != SCHEMA or thresholds["workload_sha256"] != digest(workload):
        raise ValueError("threshold schema/workload is incompatible")
    calibration = thresholds["calibration"]
    fields(calibration, "id method source_content_sha256 manifest_sha256 independent_runs samples_per_run_per_cohort runs", "calibration")
    label(calibration["id"], "calibration.id")
    if calibration["method"] != METHOD:
        raise ValueError("unsupported empirical noise calibration method")
    for key in ("source_content_sha256", "manifest_sha256"):
        sha(calibration[key], "calibration." + key)
    number(calibration["independent_runs"], "calibration.independent_runs", integer=True, minimum=3)
    number(calibration["samples_per_run_per_cohort"], "calibration.samples", integer=True, minimum=10000)
    expected = {cohort["id"] for cohort in workload["cohorts"]}
    cohorts, evidence = thresholds["cohorts"], calibration["runs"]
    if not isinstance(cohorts, dict) or not isinstance(evidence, dict) or set(cohorts) != expected or set(evidence) != expected:
        raise ValueError("calibration requires complete cohort evidence and thresholds")
    if workload["planner"]["mode"] == "forced_diagnostic":
        raise ValueError("forced planner diagnostics cannot calibrate a stable gate")
    for cohort in expected:
        runs = evidence[cohort]
        if not isinstance(runs, list) or len(runs) != calibration["independent_runs"]:
            raise ValueError("calibration run evidence count disagrees")
        run_ids, independent_ids = set(), set()
        for run in runs:
            fields(run, "run_id independence_id n median_ms p95_ms p99_ms", "calibration run")
            for key, ids in (("run_id", run_ids), ("independence_id", independent_ids)):
                label(run[key], "calibration." + key)
                if run[key] in ids:
                    raise ValueError("calibration runs must be independently identified")
                ids.add(run[key])
            if type(run["n"]) is not int or run["n"] != calibration["samples_per_run_per_cohort"]:
                raise ValueError("calibration run sample count disagrees")
            for metric in ("median", "p95", "p99"):
                number(run[metric + "_ms"], "calibration." + metric)
            if not run["median_ms"] <= run["p95_ms"] <= run["p99_ms"]:
                raise ValueError("calibration quantiles are inconsistent")
        fields(cohorts[cohort], "median p95 p99", "calibrated metrics")
        for metric in ("median", "p95", "p99"):
            fields(cohorts[cohort][metric], "absolute_ms relative_percent", "noise floor")
            if cohorts[cohort][metric] != noise_floor(runs, metric):
                raise ValueError("thresholds disagree with empirical run-range evidence")
    return thresholds


def calibrate(document):
    # Import here to keep comparator validation usable without an import cycle.
    from compare import stable_reasons, summaries
    validate_manifest(document)
    evidence, cohorts = {}, {}
    measurements = {measurement["cohort"]: measurement for measurement in document["measurements"]}
    for cohort in document["workload"]["cohorts"]:
        runs = summaries(measurements[cohort["id"]])
        if stable_reasons(document, cohort, runs):
            raise ValueError("calibration requires 3 independent successful runs and 10000 observed samples each/cohort")
        evidence[cohort["id"]] = [{key: run[key] for key in ("run_id", "independence_id", "n", "median_ms", "p95_ms", "p99_ms")} for run in runs]
        cohorts[cohort["id"]] = {metric: noise_floor(runs, metric) for metric in ("median", "p95", "p99")}
    threshold = {"schema": SCHEMA, "workload_sha256": digest(document["workload"]),
                 "calibration": {"id": document["run_group_id"], "method": METHOD,
                                 "source_content_sha256": document["source"]["content_sha256"], "manifest_sha256": digest(document),
                                 "independent_runs": document["workload"]["sample"]["independent_runs"],
                                 "samples_per_run_per_cohort": document["workload"]["sample"]["per_run"], "runs": evidence},
                 "cohorts": cohorts}
    return validate_calibration(threshold, document["workload"])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("baseline", type=Path, help="validated independent-run baseline manifest; raw files/SQL are never accepted")
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    try:
        reject_inherited_settings()
        if args.output.exists():
            raise ValueError("output already exists; evidence is immutable")
        result = calibrate(load_json(args.baseline))
        with args.output.open("x", encoding="utf-8") as output:
            json.dump(result, output, sort_keys=True, indent=2, allow_nan=False)
            output.write("\n")
    except (OSError, ValueError, TypeError) as error:
        parser.exit(2, "error: " + str(error) + "\n")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
