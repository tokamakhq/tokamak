"""Tests for sync-model-pricing.py's write loop.

    python3 tokamak-services/scripts/ops/test_sync_model_pricing.py

Only the stale-version 409 (expected_open_version_id no longer the open sell
version, matched on its error code) is skipped as a concurrent edit; any
other 409, such as the routed-billability refusal, is reported with the API's
message and makes the run exit 1.
"""
from __future__ import annotations

import contextlib
import importlib.util
import io
import pathlib
import types
import unittest
import urllib.parse

SCRIPT = pathlib.Path(__file__).with_name("sync-model-pricing.py")
spec = importlib.util.spec_from_file_location("sync_model_pricing", SCRIPT)
smp = importlib.util.module_from_spec(spec)
spec.loader.exec_module(smp)

ARGS = types.SimpleNamespace(api_base="https://admin.example.test", insecure=False)

STALE = {"code": smp.STALE_SELL_VERSION_CODE,
         "error": "the sell price changed since it was read; reload and try again"}
ROUTED = {"code": "3c9a7e15-d0b4-4a62-8f17-6e2b5d9c04a8",
          "error": 'this price would route "acme/m" on the live model to offering 10 (m), '
                   "which then has no billing price for every unit admission requires"}


def write(label: str, conditional: bool = True) -> dict:
    return {"label": label, "method": "POST", "path": "/models/1/prices",
            "body": {"price": {"lines": []}, "reason": "sync-model-pricing"}, "conditional": conditional}


class ApplyWritesTest(unittest.TestCase):
    def run_writes(self, responses: list[tuple[int, dict]], writes: list[dict]) -> tuple[int, str, int]:
        calls = []

        def fake_fetch(url, token=None, method="GET", payload=None, insecure=False):
            calls.append(url)
            return responses[len(calls) - 1]

        original = smp.fetch_json
        smp.fetch_json = fake_fetch
        err = io.StringIO()
        try:
            with contextlib.redirect_stderr(err):
                code = smp.apply_writes(ARGS, "token", writes)
        finally:
            smp.fetch_json = original
        return code, err.getvalue(), len(calls)

    def test_stale_version_conflict_is_skipped(self):
        code, out, calls = self.run_writes([(409, STALE), (201, {})], [write("a"), write("b")])
        self.assertEqual(code, 0)
        self.assertEqual(calls, 2, "the rest of the run continues")
        self.assertIn("skip a: changed concurrently", out)
        self.assertIn("skipped 1 changed concurrently", out)

    def test_other_conflict_fails_with_its_message(self):
        code, out, calls = self.run_writes([(409, ROUTED), (201, {})], [write("a"), write("b")])
        self.assertEqual(code, 1)
        self.assertEqual(calls, 1, "the run stops at the refusal")
        self.assertIn("FAIL a: HTTP 409", out)
        self.assertIn("no billing price for every unit admission requires", out)
        self.assertIn(ROUTED["code"], out)
        self.assertNotIn("changed concurrently", out)

    def test_conflict_without_a_code_fails(self):
        code, out, _ = self.run_writes([(409, {"raw": "conflict"})], [write("a")])
        self.assertEqual(code, 1)
        self.assertIn("FAIL a: HTTP 409: conflict", out)

    def test_stale_code_on_an_unconditional_write_fails(self):
        code, out, _ = self.run_writes([(409, STALE)], [write("a", conditional=False)])
        self.assertEqual(code, 1)
        self.assertIn("FAIL a", out)

    def test_is_stale_version_conflict_needs_the_status_and_the_code(self):
        self.assertTrue(smp.is_stale_version_conflict(409, STALE))
        self.assertFalse(smp.is_stale_version_conflict(409, ROUTED))
        self.assertFalse(smp.is_stale_version_conflict(400, STALE))
        self.assertFalse(smp.is_stale_version_conflict(409, {}))


def offering(oid: int, public_id: str, source: str = "default", lines=None) -> dict:
    return {"id": oid, "public_id": public_id, "upstream_model_id": public_id,
            "sell": {"source": source, "price": {"lines": lines or []}}}


def entry(public_id: str, key: str, catalog: str | None, lines=None) -> dict:
    """A plan entry from a listing row that forwards to the upstream id its key
    names, as every row the current listing returns says."""
    return {"public_id": public_id, "model_public_id": key, "catalog_public_id": catalog,
            "upstream_model_id": key, "upstream_model_key": key,
            "lines": lines if lines is not None else [{"unit": "per_1k_prompt_tokens", "amount_micro_usd": 5}],
            "current": [{"unit": "per_1k_prompt_tokens", "amount_micro_usd": 1}]}


class LocateOfferingsTest(unittest.TestCase):
    """The owning model comes from the provider model's link, never a text
    search on the routing key, and anything unresolved stops the run."""

    def run_locate(self, models: list[dict], details: dict, entries: list[dict], paths: list | None = None):
        def fake_fetch(url, token=None, method="GET", payload=None, insecure=False):
            path = url.split("/manage", 1)[1]
            if paths is not None:
                paths.append(path)
            if path.startswith("/models?"):
                q = urllib.parse.parse_qs(path.split("?", 1)[1])["q"][0].lower()
                return 200, {"data": [m for m in models if q in m["public_id"].lower()]}
            if path == "/models":
                return 200, {"data": models}
            if path.endswith("/prices"):
                return 200, {"default": [], "overrides": []}
            return 200, details[int(path.rsplit("/", 1)[1])]

        original = smp.fetch_json
        smp.fetch_json = fake_fetch
        err = io.StringIO()
        try:
            with contextlib.redirect_stderr(err):
                try:
                    return smp.locate_offerings(ARGS, "token", entries), None, err.getvalue()
                except SystemExit as exit_:
                    return None, exit_.code, err.getvalue()
        finally:
            smp.fetch_json = original

    def test_offering_of_a_model_whose_id_does_not_contain_the_key_is_resolved(self):
        models = [{"id": 7, "public_id": "acme/house-model"}]
        details = {7: {"model": {"id": 7, "public_id": "acme/house-model"},
                       "offerings": [offering(70, "pmdl_a"), offering(71, "pmdl_b")]}}
        # Two routing keys, neither contained in the model's public id or name.
        located, code, _ = self.run_locate(models, details, [
            entry("pmdl_a", "vendor/key-one", "acme/house-model"),
            entry("pmdl_b", "vendor/key-two", "acme/house-model")])
        self.assertIsNone(code)
        self.assertEqual({k: v[1]["id"] for k, v in located.items()}, {"pmdl_a": 70, "pmdl_b": 71})

    def test_a_similar_model_found_by_text_is_not_taken(self):
        models = [{"id": 8, "public_id": "acme/m-preview"}, {"id": 9, "public_id": "acme/m"}]
        details = {8: {"model": {"id": 8, "public_id": "acme/m-preview"}, "offerings": [offering(80, "pmdl_x")]},
                   9: {"model": {"id": 9, "public_id": "acme/m"}, "offerings": [offering(90, "pmdl_y")]}}
        located, code, _ = self.run_locate(models, details, [entry("pmdl_y", "acme/m", "acme/m")])
        self.assertIsNone(code)
        self.assertEqual(located["pmdl_y"][0]["id"], 9)

    def test_the_model_list_is_read_once_per_run(self):
        models = [{"id": 8, "public_id": "acme/m-preview"}, {"id": 9, "public_id": "acme/m"}]
        details = {8: {"model": {"id": 8, "public_id": "acme/m-preview"}, "offerings": [offering(80, "pmdl_x")]},
                   9: {"model": {"id": 9, "public_id": "acme/m"}, "offerings": [offering(90, "pmdl_y")]}}
        paths: list[str] = []
        located, code, _ = self.run_locate(models, details, [entry("pmdl_x", "acme/m-preview", "acme/m-preview"),
                                                             entry("pmdl_y", "acme/m", "acme/m")], paths)
        self.assertIsNone(code)
        self.assertEqual({k: v[0]["id"] for k, v in located.items()}, {"pmdl_x": 8, "pmdl_y": 9})
        lists = [p for p in paths if p == "/models" or p.startswith("/models?")]
        self.assertEqual(lists, ["/models"], "one list read per run, then detail and history per model")
        self.assertEqual(sorted(p for p in paths if p not in lists),
                         ["/models/8", "/models/8/prices", "/models/9", "/models/9/prices"])

    def test_unlinked_row_without_an_offering_id_fails_the_run(self):
        _, code, out = self.run_locate([], {}, [entry("pmdl_a", "vendor/key", None)])
        self.assertEqual(code, 1)
        self.assertIn("pmdl_a", out)
        self.assertIn("listing gives no offering_id", out)

    def test_missing_model_fails_the_run(self):
        _, code, out = self.run_locate([], {}, [entry("pmdl_a", "vendor/key", "acme/gone")])
        self.assertEqual(code, 1)
        self.assertIn("catalog model acme/gone not found", out)

    def test_offering_missing_from_its_model_fails_the_run(self):
        models = [{"id": 7, "public_id": "acme/m"}]
        details = {7: {"model": {"id": 7, "public_id": "acme/m"}, "offerings": [offering(70, "pmdl_a")]}}
        _, code, out = self.run_locate(models, details, [entry("pmdl_a", "k", "acme/m"),
                                                         entry("pmdl_b", "k", "acme/m")])
        self.assertEqual(code, 1)
        self.assertIn("pmdl_b: not an offering of catalog model acme/m", out)


ONE = [{"unit": "per_1k_prompt_tokens", "amount_micro_usd": 1000}]
TWO = [{"unit": "per_1k_prompt_tokens", "amount_micro_usd": 2000}]


class HistorySnapshotTest(unittest.TestCase):
    """Override existence, price, provenance and the expected version id all
    come from the one price-history read."""

    def classify(self, hist: dict, offerings: list[dict], model: dict) -> None:
        def fake_fetch(url, token=None, method="GET", payload=None, insecure=False):
            return 200, hist
        original = smp.fetch_json
        smp.fetch_json = fake_fetch
        try:
            smp.classify_sell_prices(ARGS, "token", model["id"], offerings)
        finally:
            smp.fetch_json = original

    def test_an_override_opened_after_the_detail_read_is_kept(self):
        # The detail read showed an inherited price; an administrator opened
        # an override before the history read.
        model = {"id": 7, "public_id": "acme/m"}
        o = offering(70, "pmdl_a", source="default", lines=ONE)
        hist = {"default": [{"id": 1, "open": True, "price": {"lines": ONE}, "created_by": None, "reason": "backfill"}],
                "overrides": [{"offering_id": 70, "versions": [
                    {"id": 9, "open": True, "price": {"lines": TWO}, "created_by": 3, "reason": "customer deal"}]}]}
        self.classify(hist, [o], model)
        self.assertEqual(o["sell"], {"source": "override", "price": {"lines": TWO}})
        self.assertEqual(o["open_override_version_id"], 9)
        e = entry("pmdl_a", "acme/m", "acme/m", lines=[{"unit": "per_1k_prompt_tokens", "amount_micro_usd": 5}])
        writes, notes = smp.plan_writes([e], {"pmdl_a": (model, o)}, "sync-model-pricing")
        self.assertEqual(writes, [], "the administrator's override is not replaced")
        self.assertTrue(any("skipped (open override)" in n for n in notes), notes)

    def test_a_closed_override_inherits_the_default_of_the_same_read(self):
        model = {"id": 7, "public_id": "acme/m"}
        o = offering(70, "pmdl_a", source="override", lines=TWO)
        hist = {"default": [{"id": 1, "open": True, "price": {"lines": ONE}, "created_by": 3, "reason": "launch"}],
                "overrides": [{"offering_id": 70, "versions": [
                    {"id": 9, "open": False, "price": {"lines": TWO}, "created_by": 3, "reason": "deal"}]}]}
        self.classify(hist, [o], model)
        self.assertEqual(o["sell"], {"source": "default", "price": {"lines": ONE}})
        self.assertEqual(o["open_override_version_id"], 0)


class LegacyBillingLinesTest(unittest.TestCase):
    """A computed rate that the offering's resolved sell price matches but its
    legacy billing lines (provider_models.pricing, what is charged) do not is
    written, an administrator override aside."""

    def plan(self, o: dict) -> tuple[list[dict], list[str]]:
        model = {"id": 7, "public_id": "acme/m"}
        e = entry("pmdl_a", "acme/m", "acme/m", lines=ONE)
        e["current"] = TWO
        return smp.plan_writes([e], {"pmdl_a": (model, o)}, "sync-model-pricing")

    def test_an_inheriting_offering_billed_at_another_rate_gets_an_override(self):
        o = offering(70, "pmdl_a", source="default", lines=ONE)
        o["open_override_version_id"] = 0
        writes, _ = self.plan(o)
        self.assertEqual([w["body"].get("offering_id") for w in writes], [70])
        self.assertEqual(writes[0]["body"]["price"]["lines"], ONE)
        self.assertEqual(writes[0]["body"]["expected_open_version_id"], 0)

    def test_an_administrator_override_is_kept(self):
        o = offering(70, "pmdl_a", source="override", lines=ONE)
        writes, notes = self.plan(o)
        self.assertEqual(writes, [])
        self.assertTrue(any("skipped (open override)" in n for n in notes), notes)

    def test_matching_legacy_lines_need_nothing(self):
        model = {"id": 7, "public_id": "acme/m"}
        o = offering(70, "pmdl_a", source="default", lines=ONE)
        e = entry("pmdl_a", "acme/m", "acme/m", lines=ONE)
        e["current"] = ONE
        writes, _ = smp.plan_writes([e], {"pmdl_a": (model, o)}, "sync-model-pricing")
        self.assertEqual(writes, [])


class OverridesOnlyTest(unittest.TestCase):
    """Automated runs write one override per offering they price, never a
    model default: a default write is conditional on the default's version
    only, so an offering mapped onto the model (or whose override is closed)
    after the run read it would inherit the new price unreported."""

    def test_every_offering_priced_alike_still_gets_its_own_override(self):
        model = {"id": 7, "public_id": "acme/m"}
        a, b = offering(70, "pmdl_a"), offering(71, "pmdl_b")
        a["open_override_version_id"] = 0
        b["open_override_version_id"] = 0
        entries = [entry("pmdl_a", "acme/m", "acme/m"), entry("pmdl_b", "acme/m", "acme/m")]
        writes, _ = smp.plan_writes(entries, {"pmdl_a": (model, a), "pmdl_b": (model, b)}, "sync-model-pricing")
        self.assertEqual([w["body"].get("offering_id") for w in writes], [70, 71], [w["label"] for w in writes])
        for w in writes:
            self.assertEqual(w["path"], "/models/7/prices")
            self.assertEqual(w["body"]["expected_open_version_id"], 0)
            self.assertTrue(w["conditional"])

    def test_an_open_override_is_never_replaced_whatever_its_reason(self):
        # D-B2: no provenance is inferred
        # from a version's free-text reason. An open override is skipped and
        # reported whoever wrote it, this script's own reason included; an
        # offering of the same run with no open override (inheriting the
        # default) is still written, conditional on no override being open.
        model = {"id": 7, "public_id": "acme/m"}
        reasons = [("sync-model-pricing: OpenRouter rates, margin=1.0", None), ("sync-model-pricing", None),
                   ("backfill", None), ("reconcile", None), ("customer deal", 3)]
        for reason, created_by in reasons:
            with self.subTest(reason=reason):
                a = offering(70, "pmdl_a", source="default", lines=ONE)
                b = offering(71, "pmdl_b", source="default", lines=ONE)
                hist = {"default": [{"id": 1, "open": True, "price": {"lines": ONE}, "created_by": None,
                                     "reason": "backfill"}],
                        "overrides": [{"offering_id": 70, "versions": [
                            {"id": 12, "open": True, "price": {"lines": ONE}, "created_by": created_by,
                             "reason": reason}]}]}
                HistorySnapshotTest.classify(self, hist, [a, b], model)
                entries = [entry("pmdl_a", "acme/m", "acme/m"), entry("pmdl_b", "acme/m", "acme/m")]
                writes, notes = smp.plan_writes(entries, {"pmdl_a": (model, a), "pmdl_b": (model, b)},
                                                "sync-model-pricing")
                self.assertEqual([(w["body"]["offering_id"], w["body"]["expected_open_version_id"]) for w in writes],
                                 [(71, 0)], "only the offering with no open override is written")
                self.assertTrue(any("offering 70" in n and "skipped (open override)" in n for n in notes), notes)

    def test_cmd_apply_never_writes_a_default(self):
        orig = (smp.plan, smp.read_token, smp.locate_offerings)
        model = {"id": 7, "public_id": "acme/m"}
        a = offering(70, "pmdl_a")
        a["open_override_version_id"] = 0
        smp.plan = lambda args: [entry("pmdl_a", "acme/m", "acme/m")]
        smp.read_token = lambda args: "token"
        smp.locate_offerings = lambda args, token, entries: {"pmdl_a": (model, a)}
        sent = []
        apply_orig = smp.apply_writes
        smp.apply_writes = lambda args, token, writes: sent.extend(writes) or 0
        try:
            with contextlib.redirect_stderr(io.StringIO()):
                for only in ("acme/m", None):
                    sent.clear()
                    smp.cmd_apply(types.SimpleNamespace(reason=None, margin="1.0", only=only, confirm=True,
                                                        api_base="x"))
                    self.assertEqual([w["body"].get("offering_id") for w in sent], [70], only)
        finally:
            smp.plan, smp.read_token, smp.locate_offerings = orig
            smp.apply_writes = apply_orig


class UnlinkedOfferingTest(unittest.TestCase):
    """An offering with no model is priced through the guarded
    PUT /offerings/{offering_id}/price, conditional on the legacy price the
    listing showed, instead of stopping the run."""

    def unlinked(self, current, lines=ONE) -> dict:
        e = entry("pmdl_u", "vendor/very-long-routing-name", None, lines=lines)
        e["offering_id"] = 55
        e["current"] = current
        return e

    def test_an_unlinked_offering_is_priced_through_the_guarded_route(self):
        writes, _ = smp.plan_writes([self.unlinked(TWO)], {}, "sync-model-pricing")
        self.assertEqual(len(writes), 1)
        w = writes[0]
        self.assertEqual((w["method"], w["path"]), ("PUT", "/offerings/55/price"))
        self.assertEqual(w["body"]["expected_price"], {"lines": TWO})
        self.assertEqual(w["body"]["price"], {"lines": ONE})
        self.assertTrue(w["conditional"], "a stale expected_price is skipped like a stale version")

    def test_an_unpriced_unlinked_offering_expects_empty_lines(self):
        writes, _ = smp.plan_writes([self.unlinked([])], {}, "sync-model-pricing")
        self.assertEqual(writes[0]["body"]["expected_price"], {"lines": []})

    def test_an_unlinked_offering_at_its_price_needs_nothing(self):
        writes, _ = smp.plan_writes([self.unlinked(ONE)], {}, "sync-model-pricing")
        self.assertEqual(writes, [])

    def test_an_unlinked_row_does_not_stop_linked_ones(self):
        models = [{"id": 7, "public_id": "acme/m"}]
        details = {7: {"model": {"id": 7, "public_id": "acme/m"}, "offerings": [offering(70, "pmdl_a")]}}
        u = self.unlinked(TWO)
        located, code, _ = LocateOfferingsTest.run_locate(None, models, details,
                                                          [u, entry("pmdl_a", "acme/m", "acme/m")])
        self.assertIsNone(code)
        writes, _ = smp.plan_writes([u, entry("pmdl_a", "acme/m", "acme/m")], located, "sync-model-pricing")
        self.assertEqual([w["path"] for w in writes], ["/offerings/55/price", "/models/7/prices"])

    def test_plan_carries_the_listing_offering_id(self):
        import json, os, tempfile
        d = tempfile.mkdtemp(dir=os.environ.get("TMPDIR"))
        mf, of = os.path.join(d, "m.json"), os.path.join(d, "o.json")
        with open(mf, "w") as fh:
            json.dump({"data": [{"id": "pmdl_u", "offering_id": 55, "model_public_id": "acme/m",
                                 "pricing": {"lines": None}}]}, fh)
        with open(of, "w") as fh:
            json.dump({"data": [{"id": "acme/m", "pricing": {"prompt": "0.000001"}}]}, fh)
        args = types.SimpleNamespace(openrouter_file=of, models_file=mf, only=None, margin="1.0",
                                     web_search=False, image_tokens=0, with_limits=False)
        [e] = smp.plan(args)
        self.assertEqual(e["offering_id"], 55)
        self.assertIsNone(e["catalog_public_id"])



class UpstreamIdentityTest(unittest.TestCase):
    """An offering is priced as the upstream model it forwards to, and every
    write is conditional on that upstream id, so a remap never receives a
    price or limits computed for another model."""

    def plan(self, rows: list[dict], with_limits: bool = True) -> list[dict]:
        import json, os, tempfile
        d = tempfile.mkdtemp(dir=os.environ.get("TMPDIR"))
        mf, of = os.path.join(d, "m.json"), os.path.join(d, "o.json")
        with open(mf, "w") as fh:
            json.dump({"data": rows}, fh)
        with open(of, "w") as fh:
            json.dump({"data": [
                {"id": "acme/a", "pricing": {"prompt": "0.000001", "completion": "0.000002"},
                 "context_length": 1000, "top_provider": {"context_length": 1000, "max_completion_tokens": 100}},
                {"id": "acme/b", "pricing": {"prompt": "0.000005", "completion": "0.000009"},
                 "context_length": 8000, "top_provider": {"context_length": 8000, "max_completion_tokens": 800}},
            ]}, fh)
        args = types.SimpleNamespace(openrouter_file=of, models_file=mf, only=None, margin="1.0",
                                     web_search=False, image_tokens=0, with_limits=with_limits)
        return smp.plan(args)

    def test_a_remapped_offering_is_priced_and_limited_as_its_upstream_model(self):
        [e] = self.plan([{"id": "pmdl_a", "offering_id": 5, "model_public_id": "acme/a",
                          "provider_original_model_id": "b", "upstream_model_key": "acme/b",
                          "model_catalog_id": "acme/a", "pricing": {"lines": None}}])
        self.assertEqual(e["openrouter_id"], "acme/b")
        self.assertEqual(smp.canonical(e["lines"]),
                         [("per_1k_completion_tokens", 9000), ("per_1k_prompt_tokens", 5000)])
        self.assertEqual(e["limits"], {"context_length": 8000, "max_completion_tokens": 800})
        self.assertEqual(e["upstream_model_id"], "b")
        self.assertIn("remapped: priced as its upstream model acme/b", e["notes"])

    def test_an_offering_forwarding_its_own_key_is_priced_as_before(self):
        [e] = self.plan([{"id": "pmdl_a", "model_public_id": "acme/a", "provider_original_model_id": "a",
                          "upstream_model_key": "acme/a", "pricing": {"lines": None}}])
        self.assertEqual(e["openrouter_id"], "acme/a")
        self.assertEqual(smp.canonical(e["lines"]),
                         [("per_1k_completion_tokens", 2000), ("per_1k_prompt_tokens", 1000)])

    def test_every_write_is_conditional_on_the_upstream_id_read(self):
        limits = {"context_length": 8000, "max_completion_tokens": 800}
        linked = entry("pmdl_a", "acme/a", "acme/a")
        linked["upstream_model_id"], linked["limits"] = "b", limits
        unlinked = entry("pmdl_u", "acme/u", None)
        unlinked["upstream_model_id"], unlinked["offering_id"], unlinked["limits"] = "u-up", 55, limits
        a = offering(70, "pmdl_a")
        a["open_override_version_id"] = 0
        writes, _ = smp.plan_writes([linked, unlinked], {"pmdl_a": ({"id": 7, "public_id": "acme/a"}, a)},
                                    "sync-model-pricing")
        self.assertEqual([(w["method"], w["path"], w["body"]["expected_upstream_model_id"], w["conditional"])
                          for w in writes],
                         [("POST", "/models/7/prices", "b", True), ("PATCH", "/offerings/70", "b", True),
                          ("PUT", "/offerings/55/price", "u-up", True), ("PATCH", "/offerings/55", "u-up", True)])

    def test_limits_sql_matches_the_upstream_id_the_limits_were_computed_for(self):
        rows = [{"id": "pmdl_a", "model_public_id": "acme/a", "provider_original_model_id": "b'x",
                 "upstream_model_key": "acme/b", "pricing": {"lines": None}},
                {"id": "pmdl_n", "model_public_id": "acme/a", "pricing": {"lines": None}}]
        entries = self.plan(rows)
        original = smp.plan
        smp.plan = lambda args: entries
        out, err = io.StringIO(), io.StringIO()
        try:
            with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
                code = smp.cmd_sql(types.SimpleNamespace(with_limits=True, schema="tokamak_core"))
        finally:
            smp.plan = original
        self.assertEqual(code, 0)
        sql = out.getvalue()
        self.assertIn('token_limits = \'{"context_length":8000,"max_completion_tokens":800}\'::jsonb', sql)
        self.assertIn(" WHERE public_id = 'pmdl_a' AND provider_original_model_id = 'b''x' AND deleted_at IS NULL;",
                      sql)
        self.assertNotIn("pmdl_n", sql, "a row naming no upstream id gets no unconditional UPDATE")
        self.assertIn("skip acme/a (pmdl_n)", err.getvalue())

    def test_a_row_naming_no_upstream_stops_the_run(self):
        e = entry("pmdl_a", "acme/a", "acme/a")
        del e["upstream_model_key"]
        _, code, out = LocateOfferingsTest.run_locate(None, [], {}, [e])
        self.assertEqual(code, 1)
        self.assertIn("does not name the upstream model", out)

    def test_a_remap_after_the_listing_is_skipped_as_a_concurrent_change(self):
        stale_upstream = {"code": smp.STALE_UPSTREAM_CODE,
                          "error": 'offering 70 now forwards to upstream model "c", not "b"'}
        code, out, calls = ApplyWritesTest.run_writes(self, [(409, stale_upstream), (201, {})],
                                                      [write("a"), write("b")])
        self.assertEqual((code, calls), (0, 2))
        self.assertIn("skip a: changed concurrently", out)

if __name__ == "__main__":
    unittest.main()
