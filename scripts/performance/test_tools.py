"""Offline tests: synthetic values, mocked Git inventory, no service or DB."""

import copy
import hashlib
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import calibration
import compare
import manifest
import source_identity as source


H = "1" * 64


def source_fixture(content="dummy"):
    tracked = [{"path": "dummy.py", "head_blob": "a" * 40, "index_blob": "a" * 40,
                "head_mode": "100644", "index_mode": "100644", "working_mode": "100644",
                "working_sha256": hashlib.sha256(content.encode()).hexdigest(), "dirty": True}]
    return {"commit": "a" * 40, "branch": "dummy-local", "complete": True,
            "policy": "nonignored-source-v1", "tracked": tracked, "untracked": [],
            **source._hashes(tracked, [])}


def document(group="dummy-before", samples=3, runs=1, value=50):
    workload = {
        "fixtures": {"profile": "dummy-v1", "kind": "synthetic", "content_sha256": H, "seed": 7},
        "counts": {"token_usage": 0, "client_sessions": 0, "client_events": 0},
        "window": {"start_utc": "2026-10-01T00:00:00Z", "end_utc": "2026-10-02T00:00:00Z", "timezone": "UTC"},
        "scope": {"profile": "dummy-stub", "kind": "stub", "organizations": 0, "members": 0},
        "planner": {"mode": "not_applicable", "statistics_profile": "none", "settings": {"applicable": False}},
        "cache": {"mode": "not_applicable", "reset_profile": "none"},
        "features": {"billing_mode": "DISABLED", "capture": False, "guardrails": False, "summaries": False, "auto_router": False},
        "resources": {"profile": "dummy-fixed", "runner_cpu": 2, "runner_memory_mb": 512,
                      "service_cpu": 2, "service_memory_mb": 512, "service_replicas": 1, "database_cpu": 1, "database_memory_mb": 256},
        "runtime": {"os": "linux", "arch": "amd64", "go": "1.24.7", "python": "3.11", "postgres": "not_applicable",
                    "gomaxprocs": 2, "build_profile": "dummy", "image_digest": None},
        "sample": {"per_run": samples, "independent_runs": runs, "warmups_per_run": 1, "concurrency": 1, "order": "fixed"},
        "cohorts": [{"id": "dummy-chat", "kind": "chat", "stream": True, "case": "success", "timing": "handler_complete",
                     "expected_outcome": "ok", "request_sha256": H, "configuration_sha256": H}],
    }
    return {"schema": manifest.SCHEMA, "run_group_id": group, "created_utc": "2026-10-14T00:00:00Z",
            "source": source_fixture(), "execution": {"mode": "local_stub", "upstream": "usagestub",
                                                       "endpoints": [{"role": "stub", "url": "http://127.0.0.1:9876/v1"}]},
            "workload": workload, "measurements": [{"cohort": "dummy-chat", "metric": "latency", "unit": "ms", "runs": [
                {"run_id": f"{group}-{index}", "independence_id": f"dummy-process-{index}", "warmups": 1,
                 "samples_ms": [value] * samples, "outcomes": {"ok": samples, "error": 0, "cancelled": 0, "unobserved": 0}}
                for index in range(runs)]}]}


def thresholds(workload, source_sha=None):
    evidence = [{"run_id": f"dummy-calibration-{index}", "independence_id": f"dummy-calibration-process-{index}",
                 "n": 10000, "median_ms": 50 + index, "p95_ms": 60 + index, "p99_ms": 70 + index} for index in range(3)]
    return {"schema": calibration.SCHEMA, "workload_sha256": source.digest(workload),
            "calibration": {"id": "dummy-noise-only", "method": calibration.METHOD, "source_content_sha256": source_sha or source_fixture()["content_sha256"],
                            "manifest_sha256": H, "independent_runs": 3, "samples_per_run_per_cohort": 10000,
                            "runs": {"dummy-chat": evidence}},
            "cohorts": {"dummy-chat": {name: calibration.noise_floor(evidence, name) for name in ("median", "p95", "p99")}}}


class ManifestTests(unittest.TestCase):
    def test_valid_explicit_schema(self):
        value = document()
        self.assertIs(manifest.validate_manifest(value), value)

    def test_all_workload_metadata_required(self):
        for key in document()["workload"]:
            with self.subTest(key=key):
                changed = document()
                del changed["workload"][key]
                with self.assertRaisesRegex(ValueError, "fields"):
                    manifest.validate_manifest(changed)

    def test_unknown_fields_rejected_not_hidden_as_profiles(self):
        changed = document()
        changed["workload"]["command"] = "dummy"
        with self.assertRaises(ValueError):
            manifest.validate_manifest(changed)
        changed = document()
        changed["source"]["raw_sql"] = "dummy"
        with self.assertRaises(ValueError):
            manifest.validate_manifest(changed)

    def test_null_and_explicit_zero_differ(self):
        changed = document(value=0)
        manifest.validate_manifest(changed)
        changed["measurements"][0]["runs"][0]["samples_ms"][0] = None
        with self.assertRaisesRegex(ValueError, "outcome/null"):
            manifest.validate_manifest(changed)
        changed["measurements"][0]["runs"][0]["outcomes"].update(ok=2, unobserved=1)
        manifest.validate_manifest(changed)

    def test_endpoint_and_environment_safety(self):
        for url in ("https://api.example.invalid", "http://192.0.2.1:9876", "http://localhost:9876", "http://127.0.0.1:9876?key=dummy",
                    "http://dummy:dummy@127.0.0.1:9876", "http://127.0.0.1", "http://127.0.0.1:9876/arbitrary"):
            with self.subTest(url=url), self.assertRaises(ValueError):
                changed = document()
                changed["execution"]["endpoints"][0]["url"] = url
                manifest.validate_manifest(changed)
        changed = document()
        changed["execution"]["endpoints"][0]["url"] = "http://[::1]:9876"
        manifest.validate_manifest(changed)
        for name in ("TOKAMAK_API_KEY", "TEST_ACCESS_TOKEN", "DATABASE_URL", "PGPASSWORD", "OPENAI_BASE_URL", "HTTPS_PROXY"):
            with self.subTest(name=name), self.assertRaises(ValueError) as error:
                source.reject_inherited_settings({name: "dummy-private-value"})
            self.assertNotIn("dummy-private-value", str(error.exception))
        source.reject_inherited_settings({"PATH": "/dummy", "HOME": "/dummy", "TOKAMAK_API_KEY": ""})

    def test_boolean_count_nonfinite_negative_and_duplicate_runs(self):
        for value in (True, -1, float("nan"), float("inf"), "0"):
            with self.subTest(value=value), self.assertRaises(ValueError):
                changed = document()
                changed["measurements"][0]["runs"][0]["samples_ms"][0] = value
                manifest.validate_manifest(changed)
        changed = document(runs=3)
        changed["measurements"][0]["runs"][1]["independence_id"] = "dummy-process-0"
        with self.assertRaisesRegex(ValueError, "unique"):
            manifest.validate_manifest(changed)
        changed = document()
        changed["measurements"][0]["runs"][0]["warmups"] = 0
        with self.assertRaisesRegex(ValueError, "warmup"):
            manifest.validate_manifest(changed)

    def test_strict_json_loader(self):
        with tempfile.TemporaryDirectory() as folder:
            file = Path(folder) / "dummy.json"
            for text in ('{"x":1,"x":2}', '{"x":NaN}'):
                file.write_text(text)
                with self.assertRaises(ValueError):
                    manifest.load_json(file)


class ComparatorTests(unittest.TestCase):
    def test_small_runs_are_diagnostic_not_stable(self):
        report = compare.compare(document(), document("dummy-after", value=60))
        self.assertEqual(report["qualification"], "diagnostic_only")
        self.assertEqual(report["exit_code"], 2)
        self.assertEqual(report["rows"][0]["diagnostic_median"]["delta_ms"], 10)
        self.assertIsNone(report["rows"][0]["stable_tail"])
        self.assertEqual(report["statistical_significance"], "not_established")

    def test_incompatible_metadata_rejected(self):
        alterations = {"fixtures": ("seed", 8), "counts": ("token_usage", 1), "window": ("timezone", "Asia/Saigon"),
                       "scope": ("profile", "dummy-other"), "planner": ("statistics_profile", "other"), "cache": ("mode", "warm"),
                       "features": ("capture", True), "resources": ("runner_cpu", 3), "runtime": ("gomaxprocs", 3),
                       "sample": ("concurrency", 2)}
        for key, (field, value) in alterations.items():
            with self.subTest(key=key), self.assertRaisesRegex(ValueError, "incompatible workload"):
                changed = document("dummy-after")
                changed["workload"][key][field] = value
                compare.compare(document(), changed)
        changed = document("dummy-after")
        changed["workload"]["cohorts"][0]["timing"] = "first_content"
        with self.assertRaisesRegex(ValueError, "incompatible workload"):
            compare.compare(document(), changed)

    def test_source_identity_may_intentionally_differ(self):
        changed = document("dummy-after")
        changed["source"] = source_fixture("candidate-dummy")
        report = compare.compare(document(), changed)
        self.assertTrue(report["source_identity_changed"])
        self.assertEqual(report["workload_sha256"], source.digest(changed["workload"]))

    def test_all_null_run_not_treated_as_zero_or_dropped(self):
        changed = document("dummy-after", value=None)
        changed["measurements"][0]["runs"][0]["outcomes"].update(ok=0, unobserved=3)
        report = compare.compare(document(value=0), changed)
        median = report["rows"][0]["diagnostic_median"]
        self.assertEqual(median["baseline_ms"], 0)
        self.assertIsNone(median["candidate_ms"])
        self.assertIsNone(median["delta_ms"])
        self.assertIsNone(compare.quantile([], .99))

    def test_stable_tails_require_10000_each_run_and_3_runs(self):
        for samples, runs in ((9999, 3), (10000, 2), (30000, 1)):
            with self.subTest(samples=samples, runs=runs):
                report = compare.compare(document(samples=samples, runs=runs), document("dummy-after", samples=samples, runs=runs))
                self.assertFalse(report["rows"][0]["stable_tail_eligible"])
        report = compare.compare(document(samples=10000, runs=3), document("dummy-after", samples=10000, runs=3))
        self.assertEqual(report["qualification"], "stable_tail_observation")
        self.assertEqual(report["verdict"], "not_gated")
        self.assertEqual(report["exit_code"], 2)

    def test_calibrated_gate_and_forced_planner(self):
        before, after = document(samples=10000, runs=3), document("dummy-after", samples=10000, runs=3, value=60)
        tolerance = thresholds(before["workload"])
        self.assertEqual(compare.compare(before, after, tolerance)["exit_code"], 1)
        after = document("dummy-after", samples=10000, runs=3, value=52)
        self.assertEqual(compare.compare(before, after, tolerance)["exit_code"], 0)
        for item in (before, after):
            item["workload"]["planner"]["mode"] = "forced_diagnostic"
        with self.assertRaisesRegex(ValueError, "forced planner diagnostics cannot calibrate"):
            compare.compare(before, after, thresholds(before["workload"]))
        report = compare.compare(before, after)
        self.assertEqual(report["qualification"], "diagnostic_only")
        self.assertEqual(report["exit_code"], 2)

    def test_threshold_metadata_required_and_workload_bound(self):
        before, after = document(samples=10000, runs=3), document("dummy-after", samples=10000, runs=3)
        for mutate in (lambda t: t.update(workload_sha256="0" * 64), lambda t: t["calibration"].update(independent_runs=2),
                       lambda t: t["cohorts"].clear(), lambda t: t["cohorts"]["dummy-chat"]["p99"].update(relative_percent=float("nan"))):
            with self.assertRaises(ValueError):
                tolerance = thresholds(before["workload"])
                mutate(tolerance)
                compare.compare(before, after, tolerance)
        zero, new = document(samples=10000, runs=3, value=0), document("dummy-after", samples=10000, runs=3, value=1)
        self.assertEqual(compare.compare(zero, new, thresholds(zero["workload"]))["exit_code"], 2)
        changed_thresholds = thresholds(before["workload"], source_sha="2" * 64)
        with self.assertRaisesRegex(ValueError, "calibration source identity"):
            compare.compare(before, after, changed_thresholds)


class SourceTests(unittest.TestCase):
    def test_snapshot_tracks_dirty_and_untracked_content_without_contents(self):
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder).resolve()
            (root / "dummy.py").write_text("dummy source")
            (root / "new.py").write_text("dummy untracked")
            def git(_, *args):
                return {
                    ("rev-parse", "--show-toplevel"): str(root).encode() + b"\n",
                    ("rev-parse", "HEAD"): b"a" * 40 + b"\n",
                    ("rev-parse", "--abbrev-ref", "HEAD"): b"dummy-local\n",
                    ("rev-parse", "--show-object-format"): b"sha1\n",
                    ("ls-tree", "-r", "-z", "HEAD"): b"100644 blob " + b"b" * 40 + b"\tdummy.py\0",
                    ("ls-files", "--stage", "-z"): b"100644 " + b"b" * 40 + b" 0\tdummy.py\0",
                    ("ls-files", "--others", "--exclude-standard", "-z"): b"new.py\0",
                }[args]
            with patch.object(source, "_git", side_effect=git):
                snapshot = source.snapshot_source(root)
                source.validate_source(snapshot)
                self.assertTrue(snapshot["tracked"][0]["dirty"])
                self.assertEqual(len(snapshot["untracked"]), 1)
                self.assertNotIn("dummy source", json.dumps(snapshot))
                changed = copy.deepcopy(snapshot)
                changed["tracked"][0]["working_sha256"] = "0" * 64
                with self.assertRaisesRegex(ValueError, "hash mismatch"):
                    source.validate_source(changed)
                original_hash = snapshot["content_sha256"]
                (root / "new.py").write_text("changed dummy untracked")
                self.assertNotEqual(source.snapshot_source(root)["content_sha256"], original_hash)

    def test_committed_credential_named_source_round_trips(self):
        # A committed migration named after credentials is inventoried AND
        # survives validation; the same kind of name left untracked is refused.
        name = "migrations/000119_provider_credentials.up.sql"
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder).resolve()
            (root / "migrations").mkdir()
            (root / name).write_text("dummy migration")
            listings = {
                ("rev-parse", "--show-toplevel"): str(root).encode() + b"\n",
                ("rev-parse", "HEAD"): b"a" * 40 + b"\n",
                ("rev-parse", "--abbrev-ref", "HEAD"): b"dummy-local\n",
                ("rev-parse", "--show-object-format"): b"sha1\n",
                ("ls-tree", "-r", "-z", "HEAD"): b"100644 blob " + b"b" * 40 + b"\t" + name.encode() + b"\0",
                ("ls-files", "--stage", "-z"): b"100644 " + b"b" * 40 + b" 0\t" + name.encode() + b"\0",
                ("ls-files", "--others", "--exclude-standard", "-z"): b"",
            }
            with patch.object(source, "_git", side_effect=lambda _, *args: listings[args]):
                snapshot = source.snapshot_source(root)
                source.validate_source(snapshot)
                self.assertEqual(snapshot["tracked"][0]["path"], name)
                (root / "dummy_secret.yaml").write_text("dummy")
                listings[("ls-files", "--others", "--exclude-standard", "-z")] = b"dummy_secret.yaml\0"
                with self.assertRaisesRegex(ValueError, "sensitive"):
                    source.snapshot_source(root)

    def test_sensitive_path_and_symlink_rejected(self):
        for path in (".env", ".env.local", ".secrets/dummy.txt", "todos/restored.sql", "dummy.dump", "dummy.pem", "../dummy.py"):
            with self.subTest(path=path), self.assertRaises(ValueError):
                source.safe_path(path)
        # Committed source named after a credential domain is inventoried;
        # the same name uncommitted, or a committed data/secret directory, is not.
        for path in ("migrations/000119_byok_org_provider_credentials.up.sql", "platform/secret-store.yaml", "config/secrets.env.example"):
            with self.subTest(committed=path):
                self.assertEqual(source.safe_path(path, committed=True), path)
                with self.assertRaises(ValueError):
                    source.safe_path(path)
        for path in (".secrets/dummy.txt", "dummy.pem", ".env"):
            with self.subTest(committed=path), self.assertRaises(ValueError):
                source.safe_path(path, committed=True)
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            (root / "dummy.py").write_text("dummy")
            (root / "link.py").symlink_to(root / "dummy.py")
            with self.assertRaisesRegex(ValueError, "symlink"):
                source._working_file(root, "link.py", "sha1")


if __name__ == "__main__":
    unittest.main()
