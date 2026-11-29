"""Offline P1 manifest writer/validator. No runner, network client or SQL path."""

import argparse
from datetime import datetime, timezone
import ipaddress
import json
import math
from pathlib import Path
import re
import subprocess
from urllib.parse import urlsplit

from source_identity import HASH, digest, reject_inherited_settings, snapshot_source, validate_source


SCHEMA = "tokamak.performance.manifest.v1"
IDENTIFIER = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_.:/+@-]{0,159}$")
MAX_INPUT_BYTES = 64 * 1024 * 1024


def fields(value, required, location):
    if not isinstance(value, dict) or set(value) != set(required.split()):
        raise ValueError(location + ": fields are missing or unknown")


def label(value, location):
    if not isinstance(value, str) or not IDENTIFIER.fullmatch(value) or value.startswith(("sk-", "sk_", "eyJ")):
        raise ValueError(location + ": expected a nonsecret profile/version label")


def number(value, location, integer=False, minimum=0):
    if type(value) not in ({int} if integer else {int, float}) or not math.isfinite(value) or value < minimum:
        raise ValueError(location + ": expected a finite nonnegative " + ("integer" if integer else "number"))


def sha(value, location):
    if not isinstance(value, str) or not HASH.fullmatch(value):
        raise ValueError(location + ": expected SHA-256")


def utc(value, location):
    if not isinstance(value, str) or not value.endswith("Z"):
        raise ValueError(location + ": explicit UTC timestamp required")
    try:
        parsed = datetime.fromisoformat(value[:-1] + "+00:00")
    except ValueError as error:
        raise ValueError(location + ": invalid timestamp") from error
    if parsed.utcoffset().total_seconds() != 0:
        raise ValueError(location + ": timestamp must be UTC")
    return parsed


def validate_execution(execution):
    fields(execution, "mode upstream endpoints", "execution")
    if execution["mode"] != "local_stub" or execution["upstream"] != "usagestub":
        raise ValueError("only local_stub/usagestub execution metadata is accepted")
    endpoints = execution["endpoints"]
    if not isinstance(endpoints, list) or not endpoints:
        raise ValueError("execution requires explicit loopback endpoints")
    roles = set()
    for endpoint in endpoints:
        fields(endpoint, "role url", "endpoint")
        if endpoint["role"] not in {"stub", "gateway", "core", "metrics", "database"} or endpoint["role"] in roles:
            raise ValueError("invalid/duplicate endpoint role")
        roles.add(endpoint["role"])
        if not isinstance(endpoint["url"], str):
            raise ValueError("endpoint URL required")
        try:
            parsed = urlsplit(endpoint["url"])
            host = ipaddress.ip_address(parsed.hostname or "")
            port = parsed.port
        except ValueError as error:
            raise ValueError("endpoint must use a literal loopback address and explicit port") from error
        if parsed.scheme != "http" or not host.is_loopback or port is None or port < 1:
            raise ValueError("deployed/nonloopback/TLS endpoints are forbidden")
        if parsed.username is not None or parsed.password is not None or parsed.query or parsed.fragment or parsed.path not in {"", "/", "/v1", "/v1/", "/metrics"}:
            raise ValueError("endpoint credentials, queries and arbitrary paths are forbidden")
    if "stub" not in roles:
        raise ValueError("explicit local usage-stub endpoint required")


def validate_workload(workload):
    fields(workload, "fixtures counts window scope planner cache features resources runtime sample cohorts", "workload")
    fixture = workload["fixtures"]
    fields(fixture, "profile kind content_sha256 seed", "fixtures")
    label(fixture["profile"], "fixtures.profile")
    if fixture["kind"] not in {"synthetic", "sanitized_local_restore"}:
        raise ValueError("fixture kind must explicitly distinguish synthetic/locally sanitized data")
    sha(fixture["content_sha256"], "fixtures.content_sha256")
    number(fixture["seed"], "fixtures.seed", integer=True)
    counts = workload["counts"]
    fields(counts, "token_usage client_sessions client_events", "counts")
    for key, value in counts.items():
        label(key, "count table")
        number(value, "count", integer=True)
    window = workload["window"]
    fields(window, "start_utc end_utc timezone", "window")
    if utc(window["end_utc"], "window.end") <= utc(window["start_utc"], "window.start"):
        raise ValueError("window must be nonempty and increasing")
    label(window["timezone"], "window.timezone")
    scope = workload["scope"]
    fields(scope, "profile kind organizations members", "scope")
    label(scope["profile"], "scope.profile")
    if scope["kind"] not in {"caller", "organization", "platform", "stub"}:
        raise ValueError("explicit authorization scope required")
    for key in ("organizations", "members"):
        number(scope[key], "scope." + key, integer=True)
    planner = workload["planner"]
    fields(planner, "mode statistics_profile settings", "planner")
    if planner["mode"] not in {"normal", "forced_diagnostic", "not_applicable"}:
        raise ValueError("invalid planner mode")
    label(planner["statistics_profile"], "planner.statistics_profile")
    settings = planner["settings"]
    if not isinstance(settings, dict) or not settings:
        raise ValueError("planner settings must be explicitly recorded")
    for key, value in settings.items():
        label(key, "planner setting")
        if type(value) not in {str, bool, int, float}:
            raise ValueError("invalid planner setting")
        if isinstance(value, str):
            label(value, "planner setting value")
        elif type(value) is not bool:
            number(value, "planner setting value")
    cache = workload["cache"]
    fields(cache, "mode reset_profile", "cache")
    if cache["mode"] not in {"cold", "warm", "mixed", "not_applicable"}:
        raise ValueError("explicit cache mode required")
    label(cache["reset_profile"], "cache.reset_profile")
    features = workload["features"]
    fields(features, "billing_mode capture guardrails summaries auto_router", "features")
    if features["billing_mode"] not in {"DISABLED", "SHADOW", "AUTHORITY"}:
        raise ValueError("explicit billing mode required")
    if any(type(features[key]) is not bool for key in ("capture", "guardrails", "summaries", "auto_router")):
        raise ValueError("feature flags must be explicit booleans")
    resources = workload["resources"]
    fields(resources, "profile runner_cpu runner_memory_mb service_cpu service_memory_mb service_replicas database_cpu database_memory_mb", "resources")
    label(resources["profile"], "resources.profile")
    for key in set(resources) - {"profile"}:
        number(resources[key], "resources." + key, integer=key.endswith(("_mb", "_replicas")), minimum=1)
    runtime = workload["runtime"]
    fields(runtime, "os arch go python postgres gomaxprocs build_profile image_digest", "runtime")
    for key in ("os", "arch", "go", "python", "postgres", "build_profile"):
        label(runtime[key], "runtime." + key)
    number(runtime["gomaxprocs"], "runtime.gomaxprocs", integer=True, minimum=1)
    if runtime["image_digest"] is not None:
        sha(runtime["image_digest"], "runtime.image_digest")
    sample = workload["sample"]
    fields(sample, "per_run independent_runs warmups_per_run concurrency order", "sample")
    for key in ("per_run", "independent_runs", "concurrency", "warmups_per_run"):
        number(sample[key], "sample." + key, integer=True, minimum=0 if key == "warmups_per_run" else 1)
    if sample["order"] not in {"fixed", "seeded_interleaved"}:
        raise ValueError("explicit sample ordering required")
    cohorts = workload["cohorts"]
    if not isinstance(cohorts, list) or not cohorts:
        raise ValueError("cohorts required")
    ids = set()
    for cohort in cohorts:
        fields(cohort, "id kind stream case timing expected_outcome request_sha256 configuration_sha256", "cohort")
        label(cohort["id"], "cohort.id")
        label(cohort["case"], "cohort.case")
        if cohort["id"] in ids:
            raise ValueError("duplicate cohort")
        ids.add(cohort["id"])
        if cohort["kind"] not in {"repository", "chat", "messages", "responses", "images"} or type(cohort["stream"]) is not bool:
            raise ValueError("invalid cohort dialect/stream")
        if cohort["timing"] not in {"query_complete", "handler_complete", "request_complete", "first_event", "first_content"}:
            raise ValueError("explicit, compatible timing definition required")
        if cohort["expected_outcome"] not in {"ok", "error", "cancelled"}:
            raise ValueError("invalid expected outcome")
        for key in ("request_sha256", "configuration_sha256"):
            sha(cohort[key], "cohort." + key)


def validate_manifest(document):
    fields(document, "schema run_group_id created_utc source execution workload measurements", "manifest")
    if document["schema"] != SCHEMA:
        raise ValueError("unsupported manifest schema")
    label(document["run_group_id"], "run_group_id")
    utc(document["created_utc"], "created_utc")
    validate_source(document["source"])
    validate_execution(document["execution"])
    validate_workload(document["workload"])
    cohorts = {cohort["id"]: cohort for cohort in document["workload"]["cohorts"]}
    sample = document["workload"]["sample"]
    measurements = document["measurements"]
    if not isinstance(measurements, list) or len(measurements) != len(cohorts):
        raise ValueError("complete measurement coverage required")
    seen = set()
    for measurement in measurements:
        fields(measurement, "cohort metric unit runs", "measurement")
        cohort = measurement["cohort"]
        if not isinstance(cohort, str) or cohort not in cohorts or cohort in seen:
            raise ValueError("missing/duplicate/unknown measurement cohort")
        seen.add(cohort)
        if measurement["metric"] != "latency" or measurement["unit"] != "ms":
            raise ValueError("v1 measures latency in ms only; do not equate different timing definitions")
        runs = measurement["runs"]
        if not isinstance(runs, list) or len(runs) != sample["independent_runs"]:
            raise ValueError("run count disagrees with sample plan")
        run_ids, independence_ids = set(), set()
        for run in runs:
            fields(run, "run_id independence_id warmups samples_ms outcomes", "run")
            for key, ids in (("run_id", run_ids), ("independence_id", independence_ids)):
                label(run[key], key)
                if run[key] in ids:
                    raise ValueError("runs require unique identities and independent-run declarations")
                ids.add(run[key])
            if type(run["warmups"]) is not int or run["warmups"] != sample["warmups_per_run"]:
                raise ValueError("warmup count differs from plan; warmup values must be excluded from samples")
            values = run["samples_ms"]
            if not isinstance(values, list) or len(values) != sample["per_run"]:
                raise ValueError("sample count differs from plan")
            for value in values:
                if value is not None:
                    number(value, "samples_ms")
            outcomes = run["outcomes"]
            fields(outcomes, "ok error cancelled unobserved", "outcomes")
            for value in outcomes.values():
                number(value, "outcome count", integer=True)
            if sum(outcomes.values()) != len(values) or outcomes["unobserved"] != values.count(None):
                raise ValueError("outcome/null counts disagree with samples")
    return document


def load_json(path):
    path = Path(path)
    if path.stat().st_size > MAX_INPUT_BYTES:
        raise ValueError("input exceeds bounded 64 MiB limit")
    def pairs(items):
        value = {}
        for key, item in items:
            if key in value:
                raise ValueError("duplicate JSON field")
            value[key] = item
        return value
    def invalid_constant(_):
        raise ValueError("nonfinite JSON number")
    return json.loads(path.read_text(encoding="utf-8"), object_pairs_hook=pairs, parse_constant=invalid_constant)


def create_manifest(repo, input_document, run_group_id):
    fields(input_document, "execution workload measurements", "measurement input")
    # Validate local-only metadata before reading source. No input is executed.
    validate_execution(input_document["execution"])
    validate_workload(input_document["workload"])
    label(run_group_id, "run_group_id")
    document = {"schema": SCHEMA, "run_group_id": run_group_id,
                "created_utc": datetime.now(timezone.utc).isoformat().replace("+00:00", "Z"),
                "source": snapshot_source(repo), **input_document}
    return validate_manifest(document)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    subparsers = parser.add_subparsers(dest="action", required=True)
    create = subparsers.add_parser("create", help="wrap already-collected synthetic/local measurements; never run a workload")
    create.add_argument("--repo", type=Path, required=True)
    create.add_argument("--input", type=Path, required=True)
    create.add_argument("--run-group-id", required=True)
    create.add_argument("--output", type=Path, required=True)
    check = subparsers.add_parser("validate")
    check.add_argument("manifest", type=Path)
    args = parser.parse_args()
    try:
        reject_inherited_settings()
        if args.action == "validate":
            validate_manifest(load_json(args.manifest))
            print("valid local/stub manifest; declarations are not deployment verification")
        else:
            if args.output.exists():
                raise ValueError("output already exists; evidence is immutable")
            document = create_manifest(args.repo, load_json(args.input), args.run_group_id)
            with args.output.open("x", encoding="utf-8") as output:
                json.dump(document, output, sort_keys=True, indent=2, allow_nan=False)
                output.write("\n")
            print("manifest written; source snapshot must be captured with concurrent writers stopped")
    except (OSError, ValueError, TypeError, subprocess.SubprocessError) as error:
        parser.exit(2, "error: " + str(error) + "\n")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
