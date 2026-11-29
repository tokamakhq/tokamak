"""Unit tests for scripts/onboard/onboard.py. No network, no Docker.

Run: python3 -m unittest discover -s scripts/onboard/tests -p 'test_*.py'
"""
import io
import json
import os
import stat
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from fakegateway import FakeGateway  # noqa: E402
import onboard  # noqa: E402

PROVIDER_KEY = "pk-PROVIDER-SECRET-123456"


def make(argv, gw, *, environ=None, tty=False, runner=None, tmp=None):
    tmp = tmp or Path(tempfile.mkdtemp())
    env = {"TOKAMAK_ONBOARD_DIR": str(tmp / "state"), "COMPOSE_ENV_FILE": str(tmp / "env")}
    env.update(environ or {})
    cfg = onboard.resolve_settings(argv, env, tty)
    stream = io.StringIO()
    out = onboard.Out(stream)
    ob = onboard.Onboarder(cfg, out, http=gw, runner=runner or (lambda *a, **k: (0, "")), environ=env, sleep=lambda s: None,
                           prompt=lambda t, d: d or "", secret_prompt=lambda t: "")
    return ob, stream, tmp


class Quiet:
    """Silence the one place the freshly minted key is printed."""
    def __enter__(self):
        self.old, sys.stdout = sys.stdout, io.StringIO()
        return sys.stdout

    def __exit__(self, *a):
        sys.stdout = self.old


class HelpersTest(unittest.TestCase):
    def test_env_parser(self):
        with tempfile.TemporaryDirectory() as d:
            f = Path(d) / "env"
            f.write_text('# c\nA=1\nB="two words"\nexport C=x=y\nD=val # trailing\n\nBAD\nE=\'q\'\n')
            self.assertEqual(onboard.parse_env_file(f), {"A": "1", "B": "two words", "C": "x=y", "D": "val", "E": "q"})
        self.assertEqual(onboard.parse_env_file("/nonexistent/env"), {})

    def test_presets_load(self):
        p = onboard.load_presets()
        self.assertEqual(set(p), {"demo", "openai", "anthropic", "compatible"})
        self.assertEqual(p["demo"]["vendor"], "custom")  # `openai` would block a later real OpenAI provider
        self.assertTrue(p["demo"]["synthetic"])
        self.assertNotIn("models", p["openai"])  # no hardcoded model ids or prices for real providers

    def test_price_conversion(self):
        f = onboard.usd_per_million_to_micro_per_1k
        self.assertEqual(f("1000"), 1_000_000)
        self.assertEqual(f("2.5"), 2500)
        self.assertEqual(f("0.015"), 15)
        self.assertEqual(f("0"), 0)
        self.assertEqual(f("3.3"), 3300)  # Decimal: no float drift
        with self.assertRaises(onboard.OnboardError):
            f("0.0001")
        with self.assertRaises(onboard.OnboardError):
            f("-1")
        with self.assertRaises(onboard.OnboardError):
            f("abc")
        self.assertEqual(onboard.price_lines("1", "2")["lines"][1]["amount_micro_usd"], 2000)

    def test_redact(self):
        minted = "sk_" + "live_" + "abcdefgh1234"
        out = onboard.redact(f"key=SECRETVALUE and Bearer abcdefghijkl and {minted}", {"SECRETVALUE"})
        for leaked in ("SECRETVALUE", "abcdefghijkl", "abcdefgh1234"):
            self.assertNotIn(leaked, out)

    def test_error_mapping(self):
        for status in (401, 402, 403, 404, 409, 429, 503):
            e = onboard.explain_http(status, "body", "step")
            self.assertTrue(e.hint, status)
            self.assertIn(str(status), e.message)
        self.assertIn("billing", onboard.explain_http(402).hint)
        self.assertIn("billing_unavailable", onboard.explain_http(503, '{"error":"billing_unavailable"}').message)
        self.assertIn("cooldown", onboard.explain_http(429).hint)
        self.assertIn("server error", onboard.explain_http(500).message)
        e = onboard.explain_http(403, "Error 1010", "chat completion", inference=True)
        self.assertIn("upstream", e.hint)
        self.assertNotIn("platform admin", e.hint)


class SettingsTest(unittest.TestCase):
    def test_flag_over_env_and_defaults(self):
        with tempfile.TemporaryDirectory() as d:
            envf = Path(d) / "env"
            envf.write_text("GATEWAY_HTTP_PORT=49080\nWEB_PORT=49001\n")
            base = {"COMPOSE_ENV_FILE": str(envf)}
            c = onboard.resolve_settings([], base)
            self.assertEqual(c.gateway, "http://localhost:49080")  # derived from the .env
            self.assertEqual(c.web_url, "http://localhost:49001")
            self.assertEqual(c.org, "Tokamak Local")
            c = onboard.resolve_settings([], {**base, "GATEWAY_URL": "http://gw:1", "ONBOARD_PRESET": "openai", "ONBOARD_ORG": "E"})
            self.assertEqual((c.gateway, c.preset, c.org, c.org_explicit), ("http://gw:1", "openai", "E", True))
            c = onboard.resolve_settings(["--gateway", "http://flag:2", "--preset", "demo"], {**base, "GATEWAY_URL": "http://gw:1", "ONBOARD_PRESET": "openai"})
            self.assertEqual((c.gateway, c.preset), ("http://flag:2", "demo"))

    def test_process_environment_overrides_the_env_file(self):
        with tempfile.TemporaryDirectory() as d:
            envf = Path(d) / "env"
            envf.write_text("GATEWAY_HTTP_PORT=8080\nWEB_PORT=3001\n")
            c = onboard.resolve_settings([], {"COMPOSE_ENV_FILE": str(envf), "GATEWAY_HTTP_PORT": "49080"})
            self.assertEqual(c.gateway, "http://localhost:49080")
            self.assertEqual(c.env["WEB_PORT"], "3001")

    def test_non_interactive_rules(self):
        self.assertTrue(onboard.resolve_settings([], {}, is_tty=True).interactive)
        self.assertFalse(onboard.resolve_settings(["--yes"], {}, is_tty=True).interactive)
        self.assertFalse(onboard.resolve_settings([], {"CI": "1"}, is_tty=True).interactive)
        self.assertFalse(onboard.resolve_settings([], {}, is_tty=False).interactive)
        self.assertFalse(onboard.resolve_settings(["--json"], {}, is_tty=True).interactive)

    def test_models_and_prices_from_env(self):
        c = onboard.resolve_settings([], {"ONBOARD_MODELS": "a, b", "ONBOARD_PRICE_IN": "1", "TOKAMAK_ADMIN_TOKEN": "tok"})
        self.assertEqual((c.models, c.price_in, c.token), (["a", "b"], "1", "tok"))


class EnvConsistencyTest(unittest.TestCase):
    GOOD = {k: "x" for k in onboard.REQUIRED_SECRETS}

    def levels(self, extra):
        return [(l, m) for l, m, _ in onboard.check_env_consistency({**self.GOOD, **extra})]

    def test_default_is_clean(self):
        self.assertEqual(self.levels({"API_PUBLIC_URL": "http://localhost:8080/"}), [])

    def test_missing_secret(self):
        env = dict(self.GOOD)
        env["TOKAMAK_BILLING_INTERNAL_TOKENS"] = ""
        self.assertTrue(any("TOKAMAK_BILLING_INTERNAL_TOKENS" in m for _, m, _ in onboard.check_env_consistency(env)))

    def test_postgres_port(self):
        self.assertTrue(any("POSTGRES_HOST_PORT" in f for _, _, f in onboard.check_env_consistency({**self.GOOD, "POSTGRES_PORT": "5433"})))

    def test_gateway_port_rules(self):
        env = {"GATEWAY_HTTP_PORT": "49080", "API_PUBLIC_URL": "http://localhost:8080/",
               "TOKAMAK_DELEGATION_JWKS_URL": "http://tokamak-gateway:8080/.well-known/x"}
        msgs = " | ".join(m for _, m, _ in onboard.check_env_consistency({**self.GOOD, **env}))
        self.assertIn("API_PUBLIC_URL", msgs)
        self.assertIn("TOKAMAK_DELEGATION_JWKS_URL", msgs)
        self.assertIn("admin console proxies", msgs)
        fixed = {"GATEWAY_HTTP_PORT": "49080", "API_PUBLIC_URL": "http://localhost:49080/", "ADMIN_BACKEND_URL": "http://tokamak-gateway:49080",
                 "TOKAMAK_DELEGATION_JWKS_URL": "http://tokamak-gateway:49080/.well-known/x"}
        self.assertEqual(self.levels(fixed), [])

    def test_remote_api_url_warns(self):
        self.assertEqual(self.levels({"API_PUBLIC_URL": "https://api-dev.example.com/"})[0][0], "WARN")

    def test_cors_origins(self):
        env = {"WEB_PORT": "49001", "ADMIN_PORT": "49003"}
        self.assertEqual(sum(1 for l, m in self.levels(env) if "CORS_ALLOWED_ORIGINS" in m), 2)
        self.assertEqual(sum(1 for l, m in self.levels(env) if "TOKAMAK_AUTH_BROWSER_ORIGINS" in m), 2)
        listed = ",".join(["http://localhost:49001", "http://localhost:49003"])
        self.assertEqual(self.levels({**env, "CORS_ALLOWED_ORIGINS": listed, "TOKAMAK_AUTH_BROWSER_ORIGINS": listed}), [])

    def test_preview_off_warns(self):
        self.assertEqual(self.levels({"PREVIEW_AUTH_MODE": "oauth"})[0][0], "WARN")


class OnboardFlowTest(unittest.TestCase):
    def run_flow(self, argv, gw, **kw):
        ob, stream, tmp = make(argv, gw, **kw)
        with Quiet():
            rc = ob.run_onboarding()
        return rc, ob, stream.getvalue(), tmp

    def test_demo_first_run_then_idempotent_rerun(self):
        gw = FakeGateway()
        tmp = Path(tempfile.mkdtemp())
        rc, ob, text, _ = self.run_flow(["--preset", "demo", "--yes"], gw, tmp=tmp)
        self.assertEqual(rc, 0)
        self.assertEqual(len(gw.orgs), 1)
        self.assertEqual(len(gw.providers), 1)
        self.assertEqual(len(gw.keys), 1)
        self.assertEqual(gw.prices[1]["lines"][0]["amount_micro_usd"], 1_000_000)
        self.assertTrue(gw.active[1])
        self.assertEqual(ob.result["metering"]["cost_usd"], "0.048")
        before = len(gw.posts())
        self.assertGreater(before, 0)
        gw.log.clear()
        rc, ob2, text2, _ = self.run_flow(["--preset", "demo", "--yes"], gw, tmp=tmp)
        self.assertEqual(rc, 0)
        self.assertEqual(gw.posts(), [], "a rerun must create nothing: " + str(gw.posts()))
        self.assertIn("[skip]  api key", text2)
        self.assertIn("[skip]  provider", text2)
        self.assertEqual(len(gw.keys), 1)

    def test_credentials_file_permissions(self):
        gw = FakeGateway()
        rc, ob, _, tmp = self.run_flow(["--preset", "demo", "--yes"], gw)
        f = tmp / "state" / "credentials.env"
        self.assertEqual(stat.S_IMODE(f.stat().st_mode), 0o600)
        self.assertEqual(stat.S_IMODE(f.parent.stat().st_mode), 0o700)
        self.assertIn("TOKAMAK_API_KEY=sk_live_", f.read_text())

    def test_lost_credentials_file_mints_a_second_named_key(self):
        gw = FakeGateway()
        rc, ob, _, tmp = self.run_flow(["--preset", "demo", "--yes"], gw)
        (tmp / "state" / "credentials.env").unlink()
        self.run_flow(["--preset", "demo", "--yes"], gw, tmp=tmp)
        names = [k["name"] for k in gw.keys]
        self.assertEqual(names[0], "onboard")
        self.assertRegex(names[1], r"^onboard-\d{14}$")

    def test_reset_key_forces_new(self):
        gw = FakeGateway()
        _, _, _, tmp = self.run_flow(["--preset", "demo", "--yes"], gw)
        self.run_flow(["--preset", "demo", "--yes", "--reset-key"], gw, tmp=tmp)
        self.assertEqual(len(gw.keys), 2)

    def test_provider_key_never_leaks(self):
        gw = FakeGateway(upstream_models=("m1",))
        argv = ["--preset", "compatible", "--base-url", "http://up:1/v1", "--models", "m1", "--price-in", "1", "--price-out", "2", "--yes",
                "--api-key-env", "MY_KEY"]
        rc, ob, text, tmp = self.run_flow(argv, gw, environ={"MY_KEY": PROVIDER_KEY})
        self.assertEqual(rc, 0)
        sent = [b for m, p, b in gw.bodies if p == "/v1/admin/providers" and m == "POST"]
        self.assertEqual(sent[0]["api_key"], PROVIDER_KEY)  # sent to core in the body only
        everything = text + (tmp / "state" / "summary.txt").read_text() + (tmp / "state" / "credentials.env").read_text() + json.dumps(ob.result)
        self.assertNotIn(PROVIDER_KEY, everything)
        self.assertNotIn(PROVIDER_KEY, " ".join(sys.argv))

    def test_provider_key_redacted_from_upstream_error(self):
        class Leaky(FakeGateway):
            def route(self, m, p, body, token):
                if p.endswith("preview-models"):
                    return 500, f"upstream said bad key {PROVIDER_KEY}"
                return super().route(m, p, body, token)
        gw = Leaky()
        ob, stream, _ = make(["--preset", "compatible", "--base-url", "http://up:1/v1", "--models", "m", "--price-in", "1", "--price-out", "1", "--yes"],
                             gw, environ={"ONBOARD_PROVIDER_KEY": PROVIDER_KEY})
        with self.assertRaises(onboard.OnboardError) as cm:
            ob.run_onboarding()
        self.assertNotIn(PROVIDER_KEY, cm.exception.message)
        self.assertEqual(gw.providers, [], "a failed test-connect must save nothing")

    def test_preview_refused_on_remote_gateway(self):
        gw = FakeGateway()
        ob, _, _ = make(["--yes", "--gateway", "https://api.example.com"], gw)
        with self.assertRaises(onboard.OnboardError) as cm:
            ob.sign_in()
        self.assertIn("non-local", cm.exception.message)
        self.assertNotIn("POST /auth/preview-login", gw.log)

    def test_preview_off_message(self):
        ob, _, _ = make(["--yes"], FakeGateway(preview=False))
        with self.assertRaises(onboard.OnboardError) as cm:
            ob.sign_in()
        self.assertIn("PREVIEW_AUTH_MODE=local", cm.exception.hint)

    def test_platform_admin_granted_by_restarting_auth(self):
        gw = FakeGateway(platform_admin=False)
        calls = []

        def runner(cmd, cwd=None, timeout=0):
            calls.append(cmd)
            gw.platform_admin = True
            return 0, ""
        ob, _, _ = make(["--yes"], gw, runner=runner)
        ob.sign_in()
        ob.ensure_platform_admin()
        self.assertEqual(len(calls), 1)
        self.assertEqual(calls[0][-2:], ["restart", "tokamak-auth"])

    def test_platform_admin_missing_with_token_is_an_error(self):
        ob, _, _ = make(["--yes", "--token", "tok-abcdefghij"], FakeGateway(platform_admin=False))
        # the fake accepts any token for /v1/me/organizations
        ob.sign_in()
        with self.assertRaises(onboard.OnboardError):
            ob.ensure_platform_admin()

    def test_429_is_not_retried(self):
        gw = FakeGateway(chat_status=429)
        ob, _, _ = make(["--preset", "demo", "--yes"], gw)
        with self.assertRaises(onboard.OnboardError) as cm, Quiet():
            ob.run_onboarding()
        self.assertIn("429", cm.exception.message)
        self.assertEqual(sum(1 for l in gw.log if l == "POST /v1/chat/completions"), 1)

    def test_402_gets_the_billing_hint(self):
        ob, _, _ = make(["--preset", "demo", "--yes"], FakeGateway(chat_status=402))
        with self.assertRaises(onboard.OnboardError) as cm, Quiet():
            ob.run_onboarding()
        self.assertIn("billing", cm.exception.hint)

    def test_metering_timeout_is_a_warning(self):
        gw = FakeGateway(usage_visible=False)
        rc, ob, text, _ = self.run_flow(["--preset", "demo", "--yes"], gw)
        self.assertEqual(rc, 0)
        self.assertIn("[warn]", text)

    def test_demo_metering_mismatch_fails(self):
        gw = FakeGateway(per_request=(13, 0, 7, "0.027"))
        ob, _, _ = make(["--preset", "demo", "--yes"], gw)
        with self.assertRaises(onboard.OnboardError) as cm, Quiet():
            ob.run_onboarding()
        self.assertIn("metering mismatch", cm.exception.message)

    def test_compatible_needs_base_url(self):
        ob, _, _ = make(["--preset", "compatible", "--yes"], FakeGateway())
        with self.assertRaises(onboard.OnboardError) as cm:
            ob.ensure_provider("compatible", onboard.load_presets()["compatible"])
        self.assertIn("--base-url", cm.exception.hint)

    def test_unpriced_models_are_refused(self):
        gw = FakeGateway(upstream_models=("m1",))
        ob, _, _ = make(["--preset", "compatible", "--base-url", "http://up/v1", "--models", "m1", "--yes"], gw)
        with self.assertRaises(onboard.OnboardError) as cm, Quiet():
            ob.run_onboarding()
        self.assertIn("--price-in", cm.exception.hint)

    def test_real_provider_needs_models_when_non_interactive(self):
        gw = FakeGateway()
        ob, _, _ = make(["--preset", "openai", "--yes"], gw, environ={"OPENAI_API_KEY": PROVIDER_KEY})
        with self.assertRaises(onboard.OnboardError) as cm, Quiet():
            ob.run_onboarding()
        self.assertIn("--models", cm.exception.hint)

    def test_missing_provider_key_for_real_preset(self):
        ob, _, _ = make(["--preset", "openai", "--yes"], FakeGateway())
        with self.assertRaises(onboard.OnboardError) as cm:
            ob.provider_key(onboard.load_presets()["openai"])
        self.assertIn("OPENAI_API_KEY", cm.exception.hint)

    def test_vendor_conflict_message(self):
        gw = FakeGateway(upstream_models=("m",))
        gw.providers.append({"id": "prov_x", "name": "Existing", "vendor": "openai", "base_url": "https://api.openai.com/v1"})
        ob, _, _ = make(["--preset", "openai", "--models", "m", "--price-in", "1", "--price-out", "1", "--yes"], gw, environ={"OPENAI_API_KEY": PROVIDER_KEY})
        with self.assertRaises(onboard.OnboardError) as cm, Quiet():
            ob.run_onboarding()
        self.assertIn("one per vendor", cm.exception.message)

    def test_existing_provider_with_another_url_is_not_silently_reused(self):
        gw = FakeGateway(upstream_models=("m",))
        gw.providers.append({"id": "prov_x", "name": "Tokamak onboarding - compatible", "vendor": "custom", "base_url": "http://old/v1"})
        ob, _, _ = make(["--preset", "compatible", "--base-url", "http://new/v1", "--models", "m", "--price-in", "1", "--price-out", "1", "--yes"], gw)
        with self.assertRaises(onboard.OnboardError) as cm, Quiet():
            ob.run_onboarding()
        self.assertIn("--provider-name", cm.exception.hint)


class DoctorTest(unittest.TestCase):
    def doctor(self, env_text, *, ps_rows=None, port_busy=(), gw=None, only=None):
        tmp = Path(tempfile.mkdtemp())
        (tmp / "env").write_text(env_text)
        argv = ["--doctor"] + (["--only", only] if only else [])
        cfg = onboard.resolve_settings(argv, {"COMPOSE_ENV_FILE": str(tmp / "env"), "TOKAMAK_ONBOARD_DIR": str(tmp / "s")})
        rows = ps_rows if ps_rows is not None else []

        def runner(cmd, cwd=None, timeout=0):
            if "ps" in cmd and "--format" in cmd and "json" in cmd:
                return 0, "\n".join(json.dumps(r) for r in rows)
            return 0, ""
        stream = io.StringIO()
        d = onboard.Doctor(cfg, onboard.Out(stream), http=gw or FakeGateway(), runner=runner, port_probe=lambda p: p in port_busy)
        return d.run_checks(), stream.getvalue()

    SECRETS = "".join(f"{k}=x\n" for k in onboard.REQUIRED_SECRETS)

    def test_core_down_fails_and_names_it(self):
        rows = [{"Service": s, "State": "running", "Health": "healthy"} for s in ("api-db", "redis", "tokamak-auth", "tokamak-gateway")]
        rows.append({"Service": "tokamak-core", "State": "restarting", "Health": ""})
        rc, text = self.doctor(self.SECRETS, ps_rows=rows, only="containers")
        self.assertEqual(rc, 1)
        self.assertRegex(text, r"FAIL\s+tokamak-core")
        self.assertIn("fix:", text)

    def test_all_running_passes(self):
        rows = [{"Service": s, "State": "running", "Health": "healthy"} for s in onboard.Doctor.CORE_SERVICES + onboard.Doctor.OPTIONAL_SERVICES]
        rc, text = self.doctor(self.SECRETS, ps_rows=rows, only="containers")
        self.assertEqual(rc, 0)

    def test_port_collision_names_the_variable(self):
        rc, text = self.doctor(self.SECRETS + "GATEWAY_HTTP_PORT=8080\n", port_busy={8080}, only="ports")
        self.assertEqual(rc, 1)
        self.assertIn("GATEWAY_HTTP_PORT", text)

    def test_env_failure_is_nonzero(self):
        rc, text = self.doctor("POSTGRES_PORT=5433\n", only="env")
        self.assertEqual(rc, 1)
        self.assertIn("POSTGRES_HOST_PORT", text)

    def test_missing_env_file(self):
        cfg = onboard.resolve_settings(["--doctor"], {"COMPOSE_ENV_FILE": "/nonexistent/env"})
        stream = io.StringIO()
        d = onboard.Doctor(cfg, onboard.Out(stream), http=FakeGateway(), runner=lambda *a, **k: (0, ""), port_probe=lambda p: False)
        d.check_env()
        self.assertEqual(d.fails, 1)

    def test_status_403_explains_the_fresh_database_grant(self):
        rc, text = self.doctor(self.SECRETS, gw=FakeGateway(platform_admin=False), only="status")
        self.assertEqual(rc, 1)
        self.assertIn("tokamak-auth", text)


if __name__ == "__main__":
    unittest.main()
