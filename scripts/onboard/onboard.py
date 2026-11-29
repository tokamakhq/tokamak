#!/usr/bin/env python3
"""Tokamak first-run onboarding and doctor (stdlib only, Python 3.10+).

After `make tokamak-start` the stack is up but empty: no organization, no
provider, no priced model, no API key. This script closes that gap over the
public HTTP API, idempotently, and proves one metered request:

    sign in -> organization -> provider (tested before saving) -> models and
    prices -> API key -> chat + stream smoke test -> usage assertion -> summary

    make tokamak-onboard                         # interactive
    make tokamak-onboard ARGS="--preset demo --yes"
    make tokamak-doctor                          # read-only diagnosis

The preview sign-in and the dev service token it relies on are for a
development machine only. Secrets never reach argv or logs: provider keys come
from an environment variable, stdin or a no-echo prompt, and every printed line
passes through a redactor. Docs: docs/onboarding.md.
"""
from __future__ import annotations

import argparse
import base64
import datetime as dt
import getpass
import json
import os
import re
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass, field
from decimal import Decimal, InvalidOperation
from pathlib import Path
from typing import Any, Callable

HERE = Path(__file__).resolve().parent
REPO = HERE.parent.parent
COMPOSE_DIR = REPO / "infra" / "docker" / "tokamak"
DEFAULT_ENV_FILE = REPO / "tokamak-services" / ".env"
PRESETS_FILE = HERE / "presets.json"
DEFAULT_ORG = "Tokamak Local"
KEY_NAME = "onboard"
LOOPBACK = {"localhost", "127.0.0.1", "::1", "[::1]"}
REQUIRED_SECRETS = (
    "TOKAMAK_BILLING_INTERNAL_TOKENS",
    "TOKAMAK_BILLING_STRIPE_WEBHOOK_SECRET",
    "TOKAMAK_BILLING_DEPOSIT_BINDING_SECRETS",
    "TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY",
)


# ---------------------------------------------------------------------------
# Errors, output and redaction
# ---------------------------------------------------------------------------
class OnboardError(Exception):
    """A failure with the next action for the operator."""

    def __init__(self, message: str, hint: str = "", code: int = 1):
        super().__init__(message)
        self.message, self.hint, self.code = message, hint, code


class Out:
    """All human output. Registered secrets are masked in every line."""

    def __init__(self, stream=None, quiet: bool = False):
        self.stream = stream or sys.stdout
        self.quiet = quiet
        self.secrets: set[str] = set()
        self.color = bool(getattr(self.stream, "isatty", lambda: False)()) and "NO_COLOR" not in os.environ

    def register(self, secret: str | None) -> None:
        if secret and len(secret) >= 6:
            self.secrets.add(secret)

    def redact(self, text: str) -> str:
        return redact(text, self.secrets)

    def _paint(self, code: str, text: str) -> str:
        return f"\033[{code}m{text}\033[0m" if self.color else text

    def say(self, text: str = "") -> None:
        if not self.quiet:
            print(self.redact(text), file=self.stream, flush=True)

    def step(self, status: str, name: str, detail: str = "") -> None:
        colors = {"ok": "32", "skip": "36", "warn": "33", "fail": "31"}
        tag = self._paint(colors.get(status, "0"), f"[{status}]".ljust(7))
        self.say(f"{tag} {name}" + (f"  {detail}" if detail else ""))


def redact(text: str, secrets) -> str:
    for secret in sorted(secrets, key=len, reverse=True):
        text = text.replace(secret, "[redacted]")
    # Bearer values and Tokamak keys that were never registered.
    text = re.sub(r"(Bearer\s+)[A-Za-z0-9._~+/=-]{8,}", r"\1[redacted]", text)
    text = re.sub(r"\bsk_(live|test)_[A-Za-z0-9]{8,}", "sk_\\1_[redacted]", text)
    return text


# ---------------------------------------------------------------------------
# Pure helpers (unit tested)
# ---------------------------------------------------------------------------
def parse_env_file(path: Path | str) -> dict[str, str]:
    """Parse KEY=VALUE lines. Never sourced, so a value cannot execute."""
    values: dict[str, str] = {}
    try:
        text = Path(path).read_text(encoding="utf-8")
    except OSError:
        return values
    for raw in text.splitlines():
        line = raw.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        if line.startswith("export "):
            line = line[len("export "):].lstrip()
        key, _, value = line.partition("=")
        key, value = key.strip(), value.strip()
        if len(value) >= 2 and value[0] == value[-1] and value[0] in "\"'":
            value = value[1:-1]
        elif " #" in value:
            value = value.split(" #", 1)[0].rstrip()
        values[key] = value
    return values


# Variables Compose also reads from the process environment, where they win over
# the --env-file. The preflight and the URLs must see the same effective values.
ENV_OVERLAY_KEYS = (
    "GATEWAY_HTTP_PORT", "TOKAMAK_GATEWAY_HTTP_PORT", "GATEWAY_METRICS_PORT", "TOKAMAK_GATEWAY_METRICS_PORT",
    "WEB_PORT", "ADMIN_PORT", "DOCS_PORT", "POSTGRES_PORT", "POSTGRES_HOST_PORT", "REDIS_PORT",
    "API_PUBLIC_URL", "TOKAMAK_DELEGATION_JWKS_URL", "ADMIN_BACKEND_URL", "CORS_ALLOWED_ORIGINS",
    "TOKAMAK_AUTH_BROWSER_ORIGINS", "PREVIEW_AUTH_MODE",
)


def effective_env(file_values: dict[str, str], environ: dict[str, str]) -> dict[str, str]:
    merged = dict(file_values)
    merged.update({k: environ[k] for k in ENV_OVERLAY_KEYS if environ.get(k)})
    return merged


def load_presets(path: Path | str = PRESETS_FILE) -> dict[str, dict]:
    data = json.loads(Path(path).read_text(encoding="utf-8"))
    return {k: v for k, v in data.items() if not k.startswith("_")}


def usd_per_million_to_micro_per_1k(value: str | int | float | Decimal) -> int:
    """USD per million tokens -> micro-USD per 1K tokens (x1000), exactly."""
    try:
        amount = Decimal(str(value).strip())
    except InvalidOperation:
        raise OnboardError(f"'{value}' is not a number", "Prices are USD per 1M tokens, e.g. 2.5") from None
    if amount < 0 or not amount.is_finite():
        raise OnboardError(f"price {value} must be zero or positive")
    micro = amount * 1000
    if micro != micro.to_integral_value():
        raise OnboardError(
            f"price {value} USD per 1M tokens is finer than the catalog stores",
            "The catalog keeps whole micro-USD per 1K tokens (USD per 1M x 1000); round to 3 decimals.",
        )
    return int(micro)


def price_lines(usd_in: str, usd_out: str) -> dict:
    return {
        "lines": [
            {"unit": "per_1k_prompt_tokens", "amount_micro_usd": usd_per_million_to_micro_per_1k(usd_in), "currency": "USD"},
            {"unit": "per_1k_completion_tokens", "amount_micro_usd": usd_per_million_to_micro_per_1k(usd_out), "currency": "USD"},
        ]
    }


def price_units(price: dict | None) -> list[tuple[str, int]]:
    return sorted((l["unit"], l["amount_micro_usd"]) for l in ((price or {}).get("lines") or []))


def host_port(url: str, default: int | None = None) -> tuple[str, int | None]:
    parts = urllib.parse.urlsplit(url if "//" in url else "//" + url)
    port = parts.port
    if port is None and parts.scheme:
        port = {"http": 80, "https": 443}.get(parts.scheme, default)
    return (parts.hostname or ""), (port if port is not None else default)


def is_loopback(url: str) -> bool:
    return host_port(url)[0].lower() in LOOPBACK


def gateway_port(env: dict[str, str]) -> int:
    return int(env.get("TOKAMAK_GATEWAY_HTTP_PORT") or env.get("GATEWAY_HTTP_PORT") or 8080)


def published_ports(env: dict[str, str]) -> list[tuple[int, str, str]]:
    """(host port, what, variable that moves it) for every port the stack publishes."""
    gw = gateway_port(env)
    return [
        (gw, "gateway", "GATEWAY_HTTP_PORT"),
        (int(env.get("TOKAMAK_GATEWAY_METRICS_PORT") or env.get("GATEWAY_METRICS_PORT") or 9092), "gateway metrics", "GATEWAY_METRICS_PORT"),
        (int(env.get("WEB_PORT") or 3001), "customer app", "WEB_PORT"),
        (int(env.get("ADMIN_PORT") or 3003), "admin console", "ADMIN_PORT"),
        (int(env.get("DOCS_PORT") or 3000), "docs site", "DOCS_PORT"),
        (int(env.get("POSTGRES_HOST_PORT") or env.get("POSTGRES_PORT") or 5432), "Postgres", "POSTGRES_HOST_PORT"),
        (int(env.get("REDIS_PORT") or 6379), "Redis", "REDIS_PORT"),
    ]


Finding = tuple[str, str, str]  # (level, message, fix)


def check_env_consistency(env: dict[str, str]) -> list[Finding]:
    """The port/origin rules that fail silently: the stack boots, a browser or a
    peer service then talks to the wrong place."""
    out: list[Finding] = []
    for key in REQUIRED_SECRETS:
        if not env.get(key):
            out.append(("FAIL", f"{key} is empty", "run: make tokamak-setup (generates it once per checkout)"))
    if env.get("POSTGRES_PORT") not in (None, "", "5432"):
        out.append((
            "FAIL",
            f"POSTGRES_PORT={env['POSTGRES_PORT']}, but it is also the port inside every service DSN",
            "keep POSTGRES_PORT=5432 and move only the published side with POSTGRES_HOST_PORT",
        ))
    gw = gateway_port(env)
    api = env.get("API_PUBLIC_URL", "")
    if api:
        host, port = host_port(api)
        if host.lower() in LOOPBACK and port != gw:
            out.append((
                "FAIL",
                f"API_PUBLIC_URL={api} but the gateway is published on {gw}; the web bundle bakes this at build time",
                f"set API_PUBLIC_URL=http://localhost:{gw}/ and rebuild the web image (make tokamak-reload-web)",
            ))
        elif host.lower() not in LOOPBACK:
            out.append((
                "WARN",
                f"API_PUBLIC_URL={api} is not local: the customer app will call that host, not this stack",
                f"for a local stack set API_PUBLIC_URL=http://localhost:{gw}/ and rebuild the web image",
            ))
    jwks = env.get("TOKAMAK_DELEGATION_JWKS_URL", "")
    if jwks and host_port(jwks)[1] != gw:
        out.append((
            "FAIL",
            f"TOKAMAK_DELEGATION_JWKS_URL names port {host_port(jwks)[1]} but the gateway listens on {gw}",
            f"set it to http://tokamak-gateway:{gw}/.well-known/tokamak-authz-jwks.json (billing logs connection refused otherwise)",
        ))
    admin_backend = env.get("ADMIN_BACKEND_URL", "")
    if gw != 8080 and (not admin_backend or host_port(admin_backend)[1] != gw):
        out.append((
            "FAIL",
            f"the admin console proxies to tokamak-gateway:8080 but the gateway listens on {gw}",
            f"set ADMIN_BACKEND_URL=http://tokamak-gateway:{gw} and recreate the admin container",
        ))
    web, admin = int(env.get("WEB_PORT") or 3001), int(env.get("ADMIN_PORT") or 3003)
    for var, current_default in (("CORS_ALLOWED_ORIGINS", ""), ("TOKAMAK_AUTH_BROWSER_ORIGINS", "http://localhost:3001,http://localhost:3003")):
        listed = [o.strip().rstrip("/") for o in (env.get(var) or current_default).split(",") if o.strip()]
        for label, port in (("customer app", web), ("admin console", admin)):
            origin = f"http://localhost:{port}"
            if port not in (3001, 3003) and origin not in listed:
                out.append((
                    "FAIL",
                    f"{var} does not list {origin} ({label}); the browser would be blocked",
                    f"add {origin} to {var} and recreate the stack",
                ))
    if env.get("PREVIEW_AUTH_MODE", "local") != "local":
        out.append((
            "WARN",
            f"PREVIEW_AUTH_MODE={env['PREVIEW_AUTH_MODE']}: preview sign-in is off",
            "onboarding then needs --token (an admin JWT) or TOKAMAK_ADMIN_TOKEN",
        ))
    return out


# Status -> (message, fix) for the failure modes the onboarding hits.
ERROR_HINTS: dict[int, tuple[str, str]] = {
    401: ("the gateway rejected the credentials (401)", "the token expired or belongs to another stack; rerun without --token for preview sign-in"),
    402: ("the request needs credit (402): billing is enforced for this organization",
          "billing is not disabled here. Top up the organization's wallet (customer app > Billing), or run with TOKAMAK_BILLING_MODE=DISABLED; see docs/onboarding.md"),
    403: ("permission denied (403)", "the signed-in user needs platform admin; see docs/onboarding.md (preview sign-in) or pass an admin --token"),
    404: ("not found (404)", "the model is unpriced, its offering is inactive, or the route is missing; run: make tokamak-doctor"),
    409: ("conflict (409)", "the object exists already; rerun to reuse it"),
    429: ("the upstream rate-limited the request (429)",
          "the provider is reachable but refused. A probe can arm a per-model cooldown for minutes: wait, do not loop"),
    503: ("service unavailable (503)",
          "if the body says billing_unavailable, billing is enforced and the organization has no wallet yet: see docs/onboarding.md; otherwise run: make tokamak-doctor"),
}


def explain_http(status: int, body: str = "", what: str = "", inference: bool = False) -> OnboardError:
    message, hint = ERROR_HINTS.get(status, (f"unexpected HTTP {status}", "run: make tokamak-doctor"))
    if inference and status in (403, 404, 400, 401, 502, 504):
        # A key-authenticated call that fails with one of these usually carries the
        # upstream's answer: the admin hints above would mislead.
        message = f"the request was refused ({status})"
        hint = ("see the body: it is usually the upstream provider's answer (a 404 means it lists the model but does not serve it: try another model id). "
                "Check the provider key; an upstream behind a WAF (Cloudflare error 1010) can refuse core's non-browser client, in which case register an endpoint it accepts")
    if status >= 500 and status not in ERROR_HINTS:
        message, hint = f"server error ({status})", "check the service logs: make tokamak-logs; then make tokamak-doctor"
    if status == 503 and "billing_unavailable" in body:
        message = "billing is enforced and this organization has no usable wallet (503 billing_unavailable)"
    detail = body.strip().replace("\n", " ")[:300]
    prefix = f"{what}: " if what else ""
    return OnboardError(f"{prefix}{message}" + (f" - {detail}" if detail else ""), hint)


# ---------------------------------------------------------------------------
# HTTP and process plumbing (injectable for tests)
# ---------------------------------------------------------------------------
@dataclass
class Response:
    status: int
    text: str = ""
    headers: dict[str, str] = field(default_factory=dict)

    @property
    def json(self) -> Any:
        try:
            return json.loads(self.text)
        except ValueError:
            return None

    @property
    def ok(self) -> bool:
        return 200 <= self.status < 300


class Http:
    def __init__(self, base: str, timeout: float = 60.0):
        self.base = base.rstrip("/")
        self.timeout = timeout

    def request(self, method: str, path: str, body: Any = None, token: str | None = None,
                headers: dict[str, str] | None = None, timeout: float | None = None) -> Response:
        hdrs = {"Content-Type": "application/json", "Accept": "application/json"}
        if token:
            hdrs["Authorization"] = "Bearer " + token
        hdrs.update(headers or {})
        data = None if body is None else json.dumps(body).encode()
        req = urllib.request.Request(self.base + path, method=method, data=data, headers=hdrs)
        try:
            with urllib.request.urlopen(req, timeout=timeout or self.timeout) as r:
                return Response(r.status, r.read().decode(errors="replace"), dict(r.headers))
        except urllib.error.HTTPError as e:
            return Response(e.code, e.read().decode(errors="replace"), dict(e.headers or {}))
        except (urllib.error.URLError, socket.timeout, ConnectionError, OSError) as e:
            raise OnboardError(
                f"cannot reach {self.base}{path}: {getattr(e, 'reason', e)}",
                "is the stack running? make tokamak-start (or make tokamak-doctor)",
            ) from None

    def stream_lines(self, path: str, body: Any, token: str, timeout: float = 90.0) -> tuple[int, list[str]]:
        req = urllib.request.Request(
            self.base + path, method="POST", data=json.dumps(body).encode(),
            headers={"Content-Type": "application/json", "Authorization": "Bearer " + token, "Accept": "text/event-stream"},
        )
        try:
            with urllib.request.urlopen(req, timeout=timeout) as r:
                return r.status, [l.decode(errors="replace").rstrip("\r\n") for l in r]
        except urllib.error.HTTPError as e:
            return e.code, [e.read().decode(errors="replace")]
        except (urllib.error.URLError, socket.timeout, OSError) as e:
            raise OnboardError(f"stream to {self.base}{path} failed: {getattr(e, 'reason', e)}") from None


def run_cmd(args: list[str], cwd: Path | None = None, timeout: float = 120) -> tuple[int, str]:
    try:
        p = subprocess.run(args, cwd=cwd, capture_output=True, text=True, timeout=timeout)
        return p.returncode, (p.stdout or "") + (p.stderr or "")
    except FileNotFoundError:
        return 127, f"{args[0]}: not found"
    except subprocess.TimeoutExpired:
        return 124, "timed out"


# ---------------------------------------------------------------------------
# Settings
# ---------------------------------------------------------------------------
@dataclass
class Settings:
    gateway: str = "http://localhost:8080"
    preset: str | None = None
    base_url: str | None = None
    api_key_env: str | None = None
    api_key_stdin: bool = False
    models: list[str] = field(default_factory=list)
    price_in: str | None = None
    price_out: str | None = None
    org: str = DEFAULT_ORG
    org_explicit: bool = False
    token: str | None = None
    yes: bool = False
    json_out: bool = False
    doctor: bool = False
    prepare: bool = False
    only: set[str] = field(default_factory=set)
    reset_key: bool = False
    show_key: bool = False
    key_name: str = KEY_NAME
    provider_name: str | None = None
    insecure: bool = False
    env_file: Path = DEFAULT_ENV_FILE
    project: str = "tokamak"
    state_dir: Path = REPO / ".tokamak-onboard"
    interactive: bool = False
    env: dict[str, str] = field(default_factory=dict)

    @property
    def web_url(self) -> str:
        return f"http://localhost:{int(self.env.get('WEB_PORT') or 3001)}"

    @property
    def admin_url(self) -> str:
        return f"http://localhost:{int(self.env.get('ADMIN_PORT') or 3003)}"

    @property
    def credentials_file(self) -> Path:
        return self.state_dir / "credentials.env"


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        prog="onboard.py",
        description="Register a provider, price its models, mint an API key and prove one metered request.",
        epilog="Every flag has an environment variable (see docs/onboarding.md). Flags win over the environment.",
    )
    p.add_argument("--preset", choices=["demo", "openai", "anthropic", "compatible"], help="provider preset [env ONBOARD_PRESET]")
    p.add_argument("--base-url", help="provider base URL, required for 'compatible' [env ONBOARD_BASE_URL]")
    p.add_argument("--api-key-env", metavar="NAME", help="name of the environment variable that holds the provider key (default: the preset's, then ONBOARD_PROVIDER_KEY)")
    p.add_argument("--api-key-stdin", action="store_true", help="read the provider key from stdin (one line)")
    p.add_argument("--models", help="comma-separated upstream model ids to expose [env ONBOARD_MODELS]")
    p.add_argument("--price-in", help="USD per 1M input tokens for every selected model [env ONBOARD_PRICE_IN]")
    p.add_argument("--price-out", help="USD per 1M output tokens for every selected model [env ONBOARD_PRICE_OUT]")
    p.add_argument("--gateway", help="gateway origin [env GATEWAY_URL; default from the .env gateway port]")
    p.add_argument("--token", help="admin JWT instead of preview sign-in (prefer env TOKAMAK_ADMIN_TOKEN: argv is visible in ps)")
    p.add_argument("--org", help=f"organization name to reuse or create [env ONBOARD_ORG; default '{DEFAULT_ORG}']")
    p.add_argument("--provider-name", help="provider name (default: 'Tokamak onboarding - <preset>'); use another to register a second endpoint")
    p.add_argument("--key-name", default=KEY_NAME, help="API key name (default: onboard)")
    p.add_argument("--reset-key", action="store_true", help="mint a new key even if the saved one still works")
    p.add_argument("--show-key", action="store_true", help="print a freshly minted key even when stdout is not a terminal")
    p.add_argument("--yes", "-y", action="store_true", help="never prompt; use flags, env and defaults (also set by CI=1)")
    p.add_argument("--json", dest="json_out", action="store_true", help="print one machine-readable JSON document (the key is omitted)")
    p.add_argument("--doctor", action="store_true", help="read-only diagnosis; non-zero exit on any FAIL")
    p.add_argument("--prepare", action="store_true", help="sign in once and make sure the preview user holds platform admin (used by make tokamak-start)")
    p.add_argument("--only", help="with --doctor: comma-separated checks to run")
    p.add_argument("--insecure-preview", dest="insecure", action="store_true", help="allow preview sign-in against a non-loopback gateway")
    p.add_argument("--env-file", help="the stack .env [env COMPOSE_ENV_FILE; default tokamak-services/.env]")
    p.add_argument("--project", help="compose project name [env COMPOSE_PROJECT_NAME; default tokamak]")
    return p


def resolve_settings(argv: list[str], environ: dict[str, str], is_tty: bool = False) -> Settings:
    a = build_parser().parse_args(argv)
    env_file = Path(a.env_file or environ.get("COMPOSE_ENV_FILE") or DEFAULT_ENV_FILE)
    env = effective_env(parse_env_file(env_file), environ)
    gateway = a.gateway or environ.get("GATEWAY_URL") or f"http://localhost:{gateway_port(env)}"
    models_raw = a.models if a.models is not None else environ.get("ONBOARD_MODELS", "")
    yes = bool(a.yes or environ.get("CI") in ("1", "true", "yes"))
    state_dir = Path(environ.get("TOKAMAK_ONBOARD_DIR") or REPO / ".tokamak-onboard")
    org = a.org or environ.get("ONBOARD_ORG")
    return Settings(
        gateway=gateway.rstrip("/"),
        preset=a.preset or environ.get("ONBOARD_PRESET") or None,
        base_url=a.base_url or environ.get("ONBOARD_BASE_URL") or None,
        api_key_env=a.api_key_env,
        api_key_stdin=a.api_key_stdin,
        models=[m.strip() for m in models_raw.split(",") if m.strip()],
        price_in=a.price_in if a.price_in is not None else environ.get("ONBOARD_PRICE_IN"),
        price_out=a.price_out if a.price_out is not None else environ.get("ONBOARD_PRICE_OUT"),
        org=org or DEFAULT_ORG,
        org_explicit=bool(org),
        token=a.token or environ.get("TOKAMAK_ADMIN_TOKEN") or None,
        yes=yes,
        json_out=a.json_out,
        doctor=a.doctor,
        prepare=a.prepare,
        only={x.strip() for x in (a.only or "").split(",") if x.strip()},
        reset_key=a.reset_key,
        show_key=a.show_key,
        key_name=a.key_name,
        provider_name=a.provider_name or environ.get("ONBOARD_PROVIDER_NAME") or None,
        insecure=a.insecure,
        env_file=env_file,
        project=a.project or environ.get("COMPOSE_PROJECT_NAME") or "tokamak",
        state_dir=state_dir,
        interactive=bool(is_tty and not yes and not a.json_out),
        env=env,
    )


# ---------------------------------------------------------------------------
# Onboarding
# ---------------------------------------------------------------------------
class Onboarder:
    def __init__(self, cfg: Settings, out: Out, http: Http | None = None,
                 runner: Callable[..., tuple[int, str]] = run_cmd,
                 prompt: Callable[[str, str | None], str] | None = None,
                 secret_prompt: Callable[[str], str] | None = None,
                 environ: dict[str, str] | None = None, sleep: Callable[[float], None] = time.sleep):
        self.cfg, self.out = cfg, out
        self.http = http or Http(cfg.gateway)
        self.run = runner
        self._prompt = prompt or self._default_prompt
        self._secret_prompt = secret_prompt or (lambda text: getpass.getpass(text))
        self.environ = os.environ if environ is None else environ
        self.sleep = sleep
        self.token: str | None = cfg.token
        self.result: dict[str, Any] = {"steps": []}
        self.requests: list[str] = []

    # -- plumbing ----------------------------------------------------------
    def _default_prompt(self, text: str, default: str | None) -> str:
        suffix = f" [{default}]" if default else ""
        try:
            answer = input(f"{text}{suffix}: ").strip()
        except EOFError:
            answer = ""
        return answer or (default or "")

    def ask(self, text: str, default: str | None = None) -> str:
        return self._prompt(text, default)

    def record(self, status: str, name: str, detail: str = "") -> None:
        self.result["steps"].append({"step": name, "status": status, "detail": self.out.redact(detail)})
        self.out.step(status, name, detail)

    def call(self, method: str, path: str, body: Any = None, token: str | None = None, **kw) -> Response:
        self.requests.append(f"{method} {path}")
        return self.http.request(method, path, body, token if token is not None else self.token, **kw)

    def need(self, resp: Response, what: str) -> Response:
        if not resp.ok:
            raise explain_http(resp.status, resp.text, what)
        return resp

    @staticmethod
    def items(resp: Response, key: str = "data") -> list[dict]:
        data = resp.json
        if isinstance(data, list):
            return data
        if isinstance(data, dict):
            for k in (key, "items", "data"):
                if isinstance(data.get(k), list):
                    return data[k]
        return []

    # -- steps -------------------------------------------------------------
    def wait_gateway(self, timeout: float = 120.0) -> None:
        deadline = time.monotonic() + timeout
        last = ""
        while True:
            try:
                r = self.http.request("GET", "/healthz", timeout=5)
                if r.ok:
                    self.record("ok", "gateway", f"{self.cfg.gateway} answers /healthz")
                    return
                last = f"HTTP {r.status}"
            except OnboardError as e:
                last = e.message
            if time.monotonic() > deadline:
                raise OnboardError(f"the gateway did not become healthy in {int(timeout)}s ({last})",
                                   "make tokamak-doctor names the container that is down; start the stack with make tokamak-start")
            self.sleep(2)

    def sign_in(self) -> None:
        if self.token:
            self.out.register(self.token)
            r = self.call("GET", "/v1/me/organizations")
            if r.status == 401:
                raise explain_http(401, r.text, "the supplied token")
            self.record("ok", "sign in", "using the supplied admin token")
            return
        if not is_loopback(self.cfg.gateway) and not self.cfg.insecure:
            raise OnboardError(
                f"refusing preview sign-in against a non-local gateway ({self.cfg.gateway})",
                "preview sign-in is a development bypass. Pass an admin --token (or TOKAMAK_ADMIN_TOKEN), or --insecure-preview if you really mean it",
            )
        self.token = self.preview_login()
        self.record("ok", "sign in", "preview sign-in as the local platform admin (development only)")

    def preview_login(self) -> str:
        r = self.http.request("POST", "/auth/preview-login")
        if r.status == 404:
            raise OnboardError("preview sign-in is off on this stack (404)",
                               "set PREVIEW_AUTH_MODE=local in the .env and recreate core and auth, or pass an admin --token")
        if r.status == 403:
            raise OnboardError("preview sign-in refused the account (403: internal-domain only)",
                               "set INTERNAL_EMAIL=tokamak.local in the .env (core and auth) and recreate them")
        if not r.ok or not isinstance(r.json, dict) or not r.json.get("access_token"):
            raise explain_http(r.status, "", "preview sign-in")
        tok = r.json["access_token"]
        self.out.register(tok)
        return tok

    def compose(self, *args: str) -> tuple[int, str]:
        cmd = ["docker", "compose", "--env-file", str(self.cfg.env_file), "-p", self.cfg.project, "-f", "compose.yml", *args]
        return self.run(cmd, cwd=COMPOSE_DIR)

    def ensure_platform_admin(self) -> None:
        """A fresh database grants platform standing only to users that already
        exist when auth boots (its SYSTEM_ADMIN_EMAIL seed). The preview user is
        created by the first sign-in, so restart auth once after it."""
        r = self.call("GET", "/v1/admin/status")
        if r.status != 403:
            if not r.ok:
                raise explain_http(r.status, r.text, "platform status")
            self.record("ok", "platform admin", "the signed-in user holds platform standing")
            return
        if self.cfg.token or not is_loopback(self.cfg.gateway):
            raise OnboardError("the token's user is not a platform admin (403 on /v1/admin/status)",
                               "use an admin account's token; provider and pricing calls need platform standing")
        self.out.say("        a fresh database grants platform admin at auth startup: restarting tokamak-auth once...")
        rc, text = self.compose("restart", "tokamak-auth")
        if rc != 0:
            raise OnboardError(f"could not restart tokamak-auth ({text.strip()[:200]})",
                               f"run: docker compose -p {self.cfg.project} restart tokamak-auth   (then rerun)")
        deadline = time.monotonic() + 90
        while True:
            self.sleep(2)
            try:
                login = self.http.request("POST", "/auth/preview-login")
                if login.ok and isinstance(login.json, dict) and login.json.get("access_token"):
                    self.token = login.json["access_token"]
                    self.out.register(self.token)
                    if self.call("GET", "/v1/admin/status").status == 200:
                        break
            except OnboardError:
                pass
            if time.monotonic() > deadline:
                raise OnboardError("the preview user is still not a platform admin after restarting auth",
                                   "check SYSTEM_ADMIN_EMAIL equals PREVIEW_AUTH_EMAIL (both dev@tokamak.local) in the .env")
        self.record("ok", "platform admin", "granted after one tokamak-auth restart (fresh-database seed)")

    def bootstrap_user(self) -> None:
        r = self.call("POST", "/v1/me/bootstrap", {})
        if r.ok:
            self.record("ok", "user", "mirrored into core (idempotent)")
        else:
            self.record("warn", "user", f"bootstrap returned {r.status}; continuing")

    def ensure_org(self) -> dict:
        def listing() -> list[dict]:
            return self.items(self.need(self.call("GET", "/v1/me/organizations"), "organization list"))

        orgs = listing()
        chosen = next((o for o in orgs if o.get("name") == self.cfg.org), None)
        if chosen is None and not self.cfg.org_explicit and len(orgs) == 1:
            chosen = orgs[0]
        if chosen:
            self.record("skip", "organization", f'"{chosen["name"]}" already exists (id {chosen["id"]})')
        else:
            created = self.need(self.call("POST", "/v1/organizations", {"name": self.cfg.org, "template": "api_only"}), "create organization")
            public_id = ((created.json or {}).get("data") or {}).get("public_id")
            # The auth-side directory is filled asynchronously from core.
            for _ in range(30):
                chosen = next((o for o in listing() if o.get("public_id") == public_id or o.get("name") == self.cfg.org), None)
                if chosen:
                    break
                self.sleep(1)
            if not chosen:
                raise OnboardError("the new organization did not appear in the auth directory within 30s",
                                   "rerun in a minute; if it persists: make tokamak-doctor")
            self.record("ok", "organization", f'created "{chosen["name"]}" (id {chosen["id"]})')
        self.call("PUT", "/v1/me/active-organization", {"organization_id": chosen["id"]})
        self.result["organization"] = {"id": chosen["id"], "public_id": chosen.get("public_id"), "name": chosen["name"]}
        return chosen

    # -- preset and provider -----------------------------------------------
    def choose_preset(self, presets: dict[str, dict]) -> tuple[str, dict]:
        name = self.cfg.preset
        if not name:
            if not self.cfg.interactive:
                name = "demo"
            else:
                self.out.say("Provider preset:")
                for key, p in presets.items():
                    self.out.say(f"  {key:<11} {p['label']}")
                name = self.ask("Preset", "demo")
        if name not in presets:
            raise OnboardError(f"unknown preset '{name}'", "choose one of: " + ", ".join(presets))
        return name, dict(presets[name])

    def provider_key(self, preset: dict) -> str:
        if preset.get("api_key"):
            return preset["api_key"]
        var = self.cfg.api_key_env or preset.get("key_env") or "ONBOARD_PROVIDER_KEY"
        key = self.environ.get(var, "")
        if not key and self.cfg.api_key_stdin:
            key = sys.stdin.readline().strip()
        if not key and self.cfg.interactive:
            key = self._secret_prompt(f"{preset['label']} API key (input hidden; or set {var}): ").strip()
        if not key and preset.get("key_required"):
            raise OnboardError(f"no provider key for the {preset['label']} preset",
                               f"export {var}=... and rerun with --api-key-env {var}, or use --api-key-stdin")
        self.out.register(key)
        return key

    def ensure_provider(self, pname: str, preset: dict) -> tuple[dict, list[str]]:
        cfg = self.cfg
        base_url = cfg.base_url or preset.get("base_url")
        if pname == "compatible" and not base_url:
            if cfg.interactive:
                base_url = self.ask("Provider base URL (OpenAI-compatible, ending in /v1)")
            if not base_url:
                raise OnboardError("the 'compatible' preset needs a base URL", "pass --base-url https://host/v1 (or ONBOARD_BASE_URL)")
        base_url = base_url.rstrip("/")
        if preset.get("requires_service"):
            self.ensure_service(preset["requires_service"])
        key = self.provider_key(preset)
        name = cfg.provider_name or f"Tokamak onboarding - {pname}"
        wanted = list(cfg.models) or [m["id"] for m in preset.get("models", [])]
        body = {"name": name, "vendor": preset["vendor"], "base_url": base_url, "api_key": key, "active": True,
                "category": "llm", "auto_enable_new_models": True, "selected_model_ids": wanted}

        existing = self.items(self.need(self.call("GET", "/v1/admin/providers"), "provider list"), "providers")
        found = next((p for p in existing if p.get("name") == name), None)
        if found:
            if found.get("base_url", base_url).rstrip("/") != base_url:
                raise OnboardError(
                    f'provider "{name}" already points at {found.get("base_url")}, not {base_url}',
                    "pass --provider-name to register this endpoint as a second provider (vendor custom allows several), or delete the old one in the admin console (Models > Providers)")
            if not wanted:
                wanted = self.discover_models(body, pname)
                body["selected_model_ids"] = wanted
            self.need(self.call("POST", f"/v1/admin/providers/{found['id']}/sync",
                                {"auto_enable_new_models": True, "selected_model_ids": wanted}), "sync provider models")
            self.record("skip", "provider", f'"{name}" already registered ({found["id"]}); models re-synced')
            return found, wanted

        discovered = self.test_connect(body, pname)
        ids = {m.get("provider_original_model_id") or m.get("model_public_id") for m in discovered}
        if not wanted:
            wanted = self.choose_models(sorted(i for i in ids if i), preset)
            body["selected_model_ids"] = wanted
        missing = [m for m in wanted if m not in ids]
        if missing:
            raise OnboardError(f"the provider does not list: {', '.join(missing)}",
                               "it offers: " + ", ".join(sorted(i for i in ids if i)[:15]) + (" ..." if len(ids) > 15 else ""))
        r = self.call("POST", "/v1/admin/providers", body)
        if r.status in (400, 409) and "vendor already exists" in r.text:
            same = next((p for p in existing if p.get("vendor") == preset["vendor"]), None)
            raise OnboardError(
                f"a provider with vendor '{preset['vendor']}' already exists ({same['name'] if same else 'unknown'}): one per vendor",
                "register this endpoint with the 'compatible' preset (vendor custom allows several), or delete the existing provider in the admin console")
        self.need(r, "register provider")
        data = r.json if isinstance(r.json, dict) else {}
        provider = {"id": data.get("id") or (data.get("data") or {}).get("id"), "name": name}
        if not provider["id"]:
            raise OnboardError("provider registration returned no id", "check the core logs: make tokamak-logs")
        self.record("ok", "provider", f'registered "{name}" -> {base_url}')
        return provider, wanted

    def test_connect(self, body: dict, pname: str) -> list[dict]:
        r = self.call("POST", "/v1/admin/providers/preview-models", body)
        if not r.ok:
            raise OnboardError(
                f"could not reach the provider ({r.status}): {self.out.redact(r.text.strip()[:240])}",
                "check the base URL (it must serve GET /models), the key, and that core can reach it from inside the compose network "
                "(localhost there is the container, not your machine: use host.docker.internal or a service name). Nothing was saved.")
        found = self.items(r)
        self.record("ok", "test connect", f"provider answered; {len(found)} model(s) discovered, nothing saved yet")
        return found

    def discover_models(self, body: dict, pname: str) -> list[str]:
        found = self.test_connect(body, pname)
        return self.choose_models(sorted({m.get("provider_original_model_id") or m.get("model_public_id") for m in found} - {None}), {})

    def choose_models(self, ids: list[str], preset: dict) -> list[str]:
        if not ids:
            raise OnboardError("the provider lists no models", "check the base URL and key")
        if not self.cfg.interactive:
            raise OnboardError("no models selected", "pass --models id1,id2 (ids as the provider lists them): " + ", ".join(ids[:12]))
        self.out.say("Models the provider offers:")
        for i, m in enumerate(ids[:40], 1):
            self.out.say(f"  {i:>2}. {m}")
        pick = self.ask("Expose which (comma-separated numbers or ids)", "1")
        chosen: list[str] = []
        for part in [p.strip() for p in pick.split(",") if p.strip()]:
            chosen.append(ids[int(part) - 1] if part.isdigit() and 0 < int(part) <= len(ids) else part)
        return chosen

    def ensure_service(self, service: str) -> None:
        rc, text = self.compose("ps", "--format", "json", service)
        running = False
        for line in text.splitlines():
            try:
                row = json.loads(line)
            except ValueError:
                continue
            running = running or (row.get("State") == "running" and row.get("Health", "healthy") in ("healthy", ""))
        if running:
            return
        self.out.say(f"        starting the bundled {service} (demo upstream)...")
        rc, text = self.compose("up", "-d", "--build", "--wait", service)
        if rc != 0:
            raise OnboardError(f"the demo upstream '{service}' is not running and could not be started",
                               "run: make tokamak-start (it builds and starts it), or choose another preset")

    # -- prices ------------------------------------------------------------
    def model_prices(self, pname: str, preset: dict, wanted: list[str]) -> dict[str, tuple[str, str]]:
        presets_models = {m["id"]: (m["price_in_per_million"], m["price_out_per_million"]) for m in preset.get("models", [])}
        out: dict[str, tuple[str, str]] = {}
        shared_in, shared_out = self.cfg.price_in, self.cfg.price_out
        for model in wanted:
            if model in presets_models and shared_in is None and shared_out is None:
                out[model] = presets_models[model]
                continue
            p_in, p_out = shared_in, shared_out
            if (p_in is None or p_out is None) and self.cfg.interactive:
                hint = preset.get("price_help", "the provider's pricing page")
                self.out.say(f"Price for {model} (USD per 1M tokens; see {hint})")
                p_in = p_in if p_in is not None else self.ask("  input price", None)
                p_out = p_out if p_out is not None else self.ask("  output price", None)
            if p_in in (None, "") or p_out in (None, ""):
                raise OnboardError(
                    f"no price for {model}",
                    "pass --price-in and --price-out (USD per 1M tokens; 0 is allowed for a self-hosted model). Unpriced models would be costed at an invented fallback rate, so onboarding refuses to leave one.")
            out[model] = (str(p_in), str(p_out))
        return out

    def manage(self, method: str, path: str, body: Any = None) -> Response:
        return self.need(self.call(method, "/v1/admin/models/manage" + path, body), f"catalog {method} {path}")

    def price_and_activate(self, provider_id: str, wanted: list[str], prices: dict[str, tuple[str, str]], reason: str) -> list[dict]:
        rows_resp = self.need(self.call("GET", "/v1/admin/models/provider-models"), "provider model list")
        rows = [r for r in self.items(rows_resp) if r.get("provider_id") == provider_id and r.get("provider_original_model_id") in wanted]
        by_orig = {r["provider_original_model_id"]: r for r in rows}
        missing = [m for m in wanted if m not in by_orig]
        if missing:
            raise OnboardError(f"after the sync the catalog has no row for: {', '.join(missing)}", "run: make tokamak-doctor; check the core logs")
        done: list[dict] = []
        for model in wanted:
            row = by_orig[model]
            target = price_lines(*prices[model])
            public = row["model_public_id"]
            found = None
            listing = self.manage("GET", "/models?" + urllib.parse.urlencode({"q": public}))
            for m in sorted(self.items(listing), key=lambda m: m.get("public_id") != public):
                detail = (self.manage("GET", f"/models/{m['id']}").json) or {}
                found = next(((detail["model"], o) for o in detail.get("offerings", []) if o.get("public_id") == row["id"]), None)
                if found:
                    break
            if not found:
                raise OnboardError(f"offering {row['id']} is not in the catalog admin API", "run: make tokamak-doctor")
            mdl, off = found
            history = (self.manage("GET", f"/models/{mdl['id']}/prices").json) or {}
            group = next((g for g in history.get("overrides") or [] if g.get("offering_id") == off["id"]), None)
            current = next((v for v in (group or {}).get("versions") or [] if v.get("open")), None)

            def billing_price() -> dict | None:
                rs = self.items(self.need(self.call("GET", "/v1/admin/models/provider-models"), "provider model list"))
                return next((r.get("pricing") for r in rs if r["id"] == row["id"]), None)

            # An override ON THE OFFERING (not a model default): only an edit that
            # targets the offering fills provider_models.pricing while it is empty.
            # Same flow as tokamak-services/scripts/dev/seed-usagestub-provider.sh,
            # which the billing e2e exercises; keep the two in step.
            if current and price_units(current.get("price")) == price_units(target) and price_units(billing_price()) == price_units(target):
                state = "skip"
            else:
                self.manage("POST", f"/models/{mdl['id']}/prices", {"offering_id": off["id"], "price": target, "reason": reason})
                state = "ok"
            if not off.get("active"):
                self.manage("PATCH", f"/offerings/{off['id']}", {"active": True, "reason": reason})
                state = "ok"
            if price_units(billing_price()) != price_units(target):
                raise OnboardError(f"{public} has no billing price after pricing it",
                                   "the offering would be costed at the fallback rate; run: make tokamak-doctor and check the core logs")
            p_in, p_out = prices[model]
            self.record(state, f"price {public}", f"${p_in} in / ${p_out} out per 1M tokens, offering active")
            done.append({"model": public, "upstream_id": model, "price_in_per_million": p_in, "price_out_per_million": p_out})
        return done

    # -- key ---------------------------------------------------------------
    def read_credentials(self) -> dict[str, str]:
        return parse_env_file(self.cfg.credentials_file)

    def write_credentials(self, key: str, org: dict) -> None:
        d = self.cfg.state_dir
        old = os.umask(0o077)
        try:
            d.mkdir(parents=True, exist_ok=True)
            os.chmod(d, 0o700)
            tmp = d / "credentials.env.tmp"
            fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
            with os.fdopen(fd, "w") as f:
                f.write("# Written by scripts/onboard/onboard.py. Secret, git-ignored.\n")
                f.write(f"TOKAMAK_API_KEY={key}\nTOKAMAK_BASE_URL={self.cfg.gateway}\nTOKAMAK_ORG={org.get('public_id') or org['id']}\n")
            os.chmod(tmp, 0o600)
            os.replace(tmp, self.cfg.credentials_file)
        finally:
            os.umask(old)

    def ensure_key(self, org: dict) -> tuple[str, bool]:
        saved = self.read_credentials()
        key = saved.get("TOKAMAK_API_KEY", "")
        if key and not self.cfg.reset_key and saved.get("TOKAMAK_BASE_URL", "").rstrip("/") == self.cfg.gateway:
            self.out.register(key)
            if self.http.request("GET", "/v1/models", token=key).ok:
                self.record("skip", "api key", f"saved key still works ({self.cfg.credentials_file})")
                return key, False
        name = self.cfg.key_name
        listing = self.call("GET", "/auth/api-keys")
        taken = {k.get("name") for k in self.items(listing, "items")} if listing.ok else set()
        if name in taken:
            name = f"{name}-{dt.datetime.now().strftime('%Y%m%d%H%M%S')}"
        r = self.need(self.call("POST", "/auth/api-keys", {"name": name, "organization_id": org["id"], "kind": "inference"}), "create API key")
        key = (r.json or {}).get("key", "")
        if not key:
            raise OnboardError("key creation returned no secret", "check the auth logs: make tokamak-logs")
        self.out.register(key)
        self.write_credentials(key, org)
        self.record("ok", "api key", f'minted "{name}"; saved to {self.cfg.credentials_file} (0600)')
        return key, True

    # -- smoke test and metering -------------------------------------------
    def usage_total(self) -> dict:
        today = dt.datetime.now(dt.timezone.utc).date()
        qs = urllib.parse.urlencode({"start_date": (today - dt.timedelta(days=1)).isoformat(), "end_date": (today + dt.timedelta(days=1)).isoformat()})
        r = self.call("GET", "/v1/usage/me?" + qs)
        if not r.ok:
            return {}
        return (r.json or {}).get("total_usage") or {}

    def smoke_test(self, key: str, model: str, org: dict, preset: dict, synthetic: bool) -> dict:
        listing = self.http.request("GET", "/v1/models", token=key)
        if not listing.ok:
            raise explain_http(listing.status, listing.text, "listing models with the new key")
        ids = [m.get("id") for m in self.items(listing)]
        if model not in ids:
            raise OnboardError(f"/v1/models does not list {model}", "the model id differs from the upstream id: " + ", ".join(i for i in ids if i)[:200])
        self.record("ok", "models", f"/v1/models lists {model}")
        before = self.usage_total()
        body = {"model": model, "messages": [{"role": "user", "content": "Say hello in five words."}], "max_tokens": 16}
        r = self.http.request("POST", "/v1/chat/completions", body, token=key, timeout=90)
        if not r.ok:
            raise explain_http(r.status, r.text, "chat completion", inference=True)
        usage = ((r.json or {}).get("usage") or {})
        self.record("ok", "chat", f"200 OK, {usage.get('total_tokens', '?')} tokens reported")
        status, lines = self.http.stream_lines("/v1/chat/completions", {**body, "stream": True}, key)
        if status != 200:
            raise explain_http(status, "\n".join(lines), "streaming chat completion", inference=True)
        data = [l for l in lines if l.startswith("data:")]
        if not data or not any(l.strip() == "data: [DONE]" for l in data):
            raise OnboardError("the streamed reply did not end with [DONE]", "run: make tokamak-doctor")
        self.record("ok", "stream", f"{len(data) - 1} chunk(s) then [DONE]")
        expect = 2
        for _ in range(20):
            now = self.usage_total()
            if int(now.get("request_count", 0)) - int(before.get("request_count", 0)) >= expect:
                break
            self.sleep(2)
        else:
            self.record("warn", "metering", "both requests succeeded but usage is not visible yet (it is ingested asynchronously)")
            return {"requests": None}
        delta = {
            "requests": int(now.get("request_count", 0)) - int(before.get("request_count", 0)),
            "prompt_tokens": int(now.get("total_prompt_tokens", 0)) - int(before.get("total_prompt_tokens", 0)),
            "completion_tokens": int(now.get("total_completion_tokens", 0)) - int(before.get("total_completion_tokens", 0)),
            "cache_read_tokens": int(now.get("cache_read_tokens") or 0) - int(before.get("cache_read_tokens") or 0),
            "cost_usd": str(Decimal(str(now.get("estimated_cost_usd") or "0")) - Decimal(str(before.get("estimated_cost_usd") or "0"))),
        }
        if synthetic and preset.get("expect"):
            exp = preset["expect"]
            n = delta["requests"]
            ok = (delta["prompt_tokens"] == n * exp["prompt_tokens"] and delta["completion_tokens"] == n * exp["completion_tokens"]
                  and delta["cache_read_tokens"] == n * exp["cache_read_tokens"]
                  and Decimal(delta["cost_usd"]) == n * Decimal(exp["cost_usd"]))
            if not ok:
                raise OnboardError(
                    f"metering mismatch: expected per request {exp['prompt_tokens']}+{exp['cache_read_tokens']} cached+{exp['completion_tokens']} tokens and ${exp['cost_usd']}, saw {delta}",
                    "run: make tokamak-doctor; pricing or ingestion is off")
        self.record("ok", "metering", f"{delta['requests']} request(s), {delta['prompt_tokens']} prompt + {delta['cache_read_tokens']} cached + {delta['completion_tokens']} completion tokens, ${delta['cost_usd']}")
        return delta

    # -- orchestration -----------------------------------------------------
    def run_onboarding(self) -> int:
        presets = load_presets()
        cfg = self.cfg
        self.warn_banner()
        self.wait_gateway()
        self.sign_in()
        self.ensure_platform_admin()
        self.bootstrap_user()
        org = self.ensure_org()
        pname, preset = self.choose_preset(presets)
        provider, wanted = self.ensure_provider(pname, preset)
        prices = self.model_prices(pname, preset, wanted)
        priced = self.price_and_activate(provider["id"], wanted, prices, f"onboard.py preset {pname}")
        key, fresh = self.ensure_key(org)
        model = priced[0]["model"]
        delta = self.smoke_test(key, model, org, preset, bool(preset.get("synthetic")))
        self.result.update({"preset": pname, "provider": provider, "models": priced, "metering": delta,
                            "urls": {"gateway": cfg.gateway, "api": cfg.gateway + "/v1", "web": cfg.web_url, "admin": cfg.admin_url},
                            "credentials_file": str(cfg.credentials_file), "key_is_new": fresh, "ok": True})
        self.summary(key, fresh, model, pname, preset, delta)
        if cfg.json_out:
            print(json.dumps(self.result, indent=2))
        return 0

    def warn_banner(self) -> None:
        self.out.say("Tokamak onboarding. Preview sign-in and the dev service token are for a development machine only.")

    def summary(self, key: str, fresh: bool, model: str, pname: str, preset: dict, delta: dict) -> None:
        cfg = self.cfg
        shown = key if (fresh and (cfg.show_key or sys.stdout.isatty())) else None
        masked = (shown or (key[:8] + "..." + key[-4:] if len(key) > 12 else "sk_live_..."))
        note = "shown once, here" if shown else "saved in the credentials file"
        org = self.result["organization"]["name"]
        lines = [
            "", "Tokamak is ready",
            f"  Customer app   {cfg.web_url}   (sign in is automatic in preview mode; organization \"{org}\")",
            f"  Admin console  {cfg.admin_url}   (Models > Providers, Status)",
            f"  API            {cfg.gateway}/v1",
            f"  API key        {masked}   {note}: {cfg.credentials_file} (0600)",
            f"  Model          {model}" + ("   (demo upstream: synthetic replies, not a model)" if preset.get("synthetic") else ""),
            "",
            f"  curl {cfg.gateway}/v1/chat/completions \\",
            "    -H \"Authorization: Bearer $TOKAMAK_API_KEY\" -H 'Content-Type: application/json' \\",
            f"    -d '{{\"model\":\"{model}\",\"messages\":[{{\"role\":\"user\",\"content\":\"Hello\"}}]}}'",
            "",
            f"  OpenAI SDK   OpenAI(base_url=\"{cfg.gateway}/v1\", api_key=os.environ[\"TOKAMAK_API_KEY\"])",
            f"  tokamak CLI  set -a; . {cfg.credentials_file}; set +a      # TOKAMAK_API_KEY + TOKAMAK_BASE_URL",
            "               tokamak launch claude                          # the env pair replaces `tokamak auth`",
        ]
        if delta.get("requests"):
            lines.append(f"  Usage        {cfg.web_url}/analytics   {delta['requests']} request(s), ${delta['cost_usd']} from the smoke test")
        lines += ["", "  Next: a real provider:  make tokamak-onboard ARGS=\"--preset openai --models <id> --price-in <usd> --price-out <usd>\"", "  Trouble: make tokamak-doctor"]
        if cfg.json_out:
            lines = [self.out.redact(l) for l in lines]
        for line in ([] if cfg.json_out else lines):
            if shown and shown in line:
                print(line, flush=True)  # the one place the new key is printed
            else:
                self.out.say(line)
        cfg.state_dir.mkdir(parents=True, exist_ok=True)
        (cfg.state_dir / "summary.txt").write_text(self.out.redact("\n".join(lines)) + "\n", encoding="utf-8")


# ---------------------------------------------------------------------------
# Doctor
# ---------------------------------------------------------------------------
class Doctor:
    ORDER = ["python", "docker", "containers", "env", "ports", "gateway", "login", "status", "catalog", "provider", "billing", "credentials"]
    CORE_SERVICES = ("api-db", "redis", "tokamak-auth", "tokamak-core", "tokamak-gateway")
    OPTIONAL_SERVICES = ("tokamak-billing", "web", "admin", "usagestub")

    def __init__(self, cfg: Settings, out: Out, http: Http | None = None, runner: Callable[..., tuple[int, str]] = run_cmd,
                 port_probe: Callable[[int], bool] | None = None, environ: dict[str, str] | None = None):
        self.cfg, self.out = cfg, out
        self.http = http or Http(cfg.gateway, timeout=15)
        self.run = runner
        self.probe = port_probe or self._port_in_use
        self.environ = os.environ if environ is None else environ
        self.fails = self.warns = 0
        self.token: str | None = cfg.token
        self.status_doc: dict | None = None

    @staticmethod
    def _port_in_use(port: int) -> bool:
        with socket.socket() as s:
            s.settimeout(0.5)
            return s.connect_ex(("127.0.0.1", port)) == 0

    def report(self, level: str, name: str, msg: str, fix: str = "") -> None:
        if level == "FAIL":
            self.fails += 1
        elif level == "WARN":
            self.warns += 1
        colors = {"PASS": "32", "WARN": "33", "FAIL": "31"}
        tag = self.out._paint(colors[level], level)
        self.out.say(f"{tag}  {name:<15} {msg}")
        if fix and level != "PASS":
            self.out.say(f"      fix: {fix}")

    def compose_json(self, *args: str) -> tuple[int, list[dict]]:
        rc, text = self.run(["docker", "compose", "--env-file", str(self.cfg.env_file), "-p", self.cfg.project, "-f", "compose.yml", *args], cwd=COMPOSE_DIR)
        rows = []
        for line in text.splitlines():
            try:
                row = json.loads(line)
                rows.extend(row if isinstance(row, list) else [row])
            except ValueError:
                pass
        return rc, rows

    # checks ---------------------------------------------------------------
    def check_python(self):
        ok = sys.version_info >= (3, 10)
        self.report("PASS" if ok else "FAIL", "python", f"Python {sys.version_info.major}.{sys.version_info.minor}", "install Python 3.10 or newer")
        if os.name == "nt":
            self.report("WARN", "platform", "native Windows is not covered by these scripts", "use WSL or Git Bash")

    def check_docker(self):
        rc, text = self.run(["docker", "compose", "version", "--short"])
        self.report("PASS" if rc == 0 else "FAIL", "docker", f"compose {text.strip()}" if rc == 0 else "docker compose is not available",
                    "install Docker Engine 24+ with the Compose plugin")

    def check_containers(self):
        rc, rows = self.compose_json("ps", "-a", "--format", "json")
        if rc != 0:
            self.report("FAIL", "containers", "docker compose ps failed", f"is the Docker daemon running? project '{self.cfg.project}'")
            return
        by = {r.get("Service"): r for r in rows}
        for svc in self.CORE_SERVICES + self.OPTIONAL_SERVICES:
            row = by.get(svc)
            required = svc in self.CORE_SERVICES
            if row is None:
                self.report("FAIL" if required else "WARN", svc, "no container", "run: make tokamak-start" if required else "not started (its profile is off); make tokamak-start starts it")
                continue
            state, health = row.get("State", ""), row.get("Health", "")
            if state == "running" and health in ("", "healthy"):
                self.report("PASS", svc, f"running{' (healthy)' if health else ''}")
            else:
                self.report("FAIL" if required else "WARN", svc, f"{state or 'unknown'}{' / ' + health if health else ''}",
                            f"docker compose -p {self.cfg.project} logs --tail 40 {svc}   then: make tokamak-start")

    def check_env(self):
        if not self.cfg.env_file.exists():
            self.report("FAIL", "env", f"{self.cfg.env_file} does not exist", "run: make tokamak-setup")
            return
        findings = check_env_consistency(self.cfg.env)
        for level, msg, fix in findings:
            self.report(level, "env", msg, fix)
        if not findings:
            self.report("PASS", "env", f"{self.cfg.env_file.name}: secrets set; ports and origins consistent")

    def check_ports(self):
        rc, text = self.run(["docker", "ps", "--filter", f"label=com.docker.compose.project={self.cfg.project}", "--format", "{{.Ports}}"])
        ours = {int(m) for m in re.findall(r":(\d+)->", text)} if rc == 0 else set()
        bad = False
        for port, what, var in published_ports(self.cfg.env):
            if port in ours or not self.probe(port):
                continue
            bad = True
            owner = ""
            _, ss = self.run(["ss", "-ltnp", f"sport = :{port}"])
            m = re.search(r'users:\(\("([^"]+)"', ss)
            owner = f" (held by {m.group(1)})" if m else ""
            self.report("FAIL", "ports", f"host port {port} ({what}) is already in use{owner}", f"set {var} in {self.cfg.env_file.name} to a free port (see docs/onboarding.md, 'Moving a port')")
        if not bad:
            self.report("PASS", "ports", "no host port collisions")

    def check_gateway(self):
        try:
            r = self.http.request("GET", "/healthz")
        except OnboardError as e:
            self.report("FAIL", "gateway", e.message, "make tokamak-start")
            return
        if not r.ok:
            self.report("FAIL", "gateway", f"/healthz answered {r.status}", "docker compose logs tokamak-gateway")
            return
        self.report("PASS", "gateway", f"{self.cfg.gateway}/healthz ok")
        cfg = self.http.request("GET", "/v1/auth-config")
        mode = (cfg.json or {}).get("auth_mode") if cfg.ok else None
        if not cfg.ok:
            self.report("WARN", "auth", f"/v1/auth-config answered {cfg.status}: core is not serving", "make tokamak-doctor --only containers; docker compose logs tokamak-core")
        elif mode == "preview_local":
            self.report("PASS", "auth", "auth_mode preview_local (development sign-in)")
        else:
            self.report("WARN", "auth", f"auth_mode is {mode!r}, not preview_local", "preview onboarding needs PREVIEW_AUTH_MODE=local on core and auth, or pass --token")

    def login(self) -> str | None:
        if self.token:
            return self.token
        try:
            origin = self.cfg.web_url
            r = self.http.request("POST", "/auth/preview-login", headers={"Origin": origin})
        except OnboardError:
            return None
        if r.ok and isinstance(r.json, dict) and r.json.get("access_token"):
            self.token = r.json["access_token"]
            self.out.register(self.token)
            self._cors = (r.headers.get("Access-Control-Allow-Origin") or r.headers.get("access-control-allow-origin") or "", origin)
            return self.token
        self._login_status = r.status
        return None

    def check_login(self):
        tok = self.login()
        if tok:
            self.report("PASS", "login", "preview sign-in issues a token" if not self.cfg.token else "the supplied token is set")
            allow, origin = getattr(self, "_cors", ("", ""))
            if allow and allow != origin:
                self.report("WARN", "cors", f"the gateway did not reflect {origin} (got {allow})", "add the origin to CORS_ALLOWED_ORIGINS and TOKAMAK_AUTH_BROWSER_ORIGINS")
            return
        status = getattr(self, "_login_status", None)
        fixes = {404: "preview sign-in is off: PREVIEW_AUTH_MODE=local on core and auth, or pass --token", 403: "INTERNAL_EMAIL=tokamak.local must reach core and auth"}
        self.report("FAIL", "login", f"preview sign-in failed ({status or 'unreachable'})", fixes.get(status, "make tokamak-doctor --only containers,gateway"))

    def need_token(self, name: str) -> str | None:
        tok = self.login()
        if not tok:
            self.report("WARN", name, "skipped: no token (sign-in failed)", "fix login first")
        return tok

    def check_status(self):
        tok = self.need_token("status")
        if not tok:
            return
        r = self.http.request("GET", "/v1/admin/status", token=tok)
        if r.status == 403:
            self.report("FAIL", "status", "signed-in user is not a platform admin (403)",
                        "on a fresh database run: make tokamak-onboard (it restarts auth once to grant it), or: docker compose -p " + self.cfg.project + " restart tokamak-auth")
            return
        if not r.ok:
            self.report("FAIL", "status", f"/v1/admin/status answered {r.status}", "docker compose logs tokamak-core")
            return
        self.status_doc = r.json or {}
        bad_services = [s for s in self.status_doc.get("services", []) if s.get("service") in ("core", "auth") and s.get("status") in ("failing", "misconfigured")]
        for s in bad_services:
            self.report("FAIL", "status", f"{s['service']} reports {s['status']}", "docker compose logs " + "tokamak-" + s["service"])
        odd = [f for f in self.status_doc.get("features", []) if f.get("status") not in ("operational", "disabled")]
        catalog = [f for f in odd if f.get("id") == "model-catalog"]
        for f in catalog:
            self.report("WARN", "status", f"{f.get('name')}: {f.get('status')} - {str(f.get('summary', ''))[:160]}", "run: make tokamak-onboard")
        rest = [f for f in odd if f.get("id") != "model-catalog"]
        if rest:
            names = ", ".join(f"{f.get('name', f.get('id'))} ({f.get('status')})" for f in rest)
            self.report("WARN", "status", f"{len(rest)} feature(s) not operational: {names}",
                        "expected on a dev stack (no gateway/billing reports yet, no capture bucket or cloak secret); detail: admin console > Status")
        if not bad_services:
            self.report("PASS", "status", "core and auth are operational" if odd else "every feature is operational or disabled")

    def check_catalog(self):
        tok = self.need_token("catalog")
        if not tok:
            return
        r = self.http.request("GET", "/v1/admin/models/provider-models", token=tok)
        if not r.ok:
            self.report("WARN", "catalog", f"provider models unreadable ({r.status})", "sign in as a platform admin")
            return
        rows = Onboarder.items(r)
        active = [x for x in rows if x.get("active") and x.get("provider_id") != "prov_tokamakinhouse"]
        if not active:
            self.report("WARN", "catalog", "no active provider models yet", "run: make tokamak-onboard")
            return
        unpriced = [x["model_public_id"] for x in active if not (x.get("pricing") or {}).get("lines")]
        if unpriced:
            self.report("FAIL", "catalog", f"active but unpriced (costed at an invented fallback): {', '.join(unpriced[:6])}",
                        "price them in the admin console (Models) or rerun make tokamak-onboard with --price-in/--price-out")
        else:
            self.report("PASS", "catalog", f"{len(active)} active provider model(s), all priced")

    def check_provider(self):
        tok = self.need_token("provider")
        if not tok:
            return
        r = self.http.request("GET", "/v1/admin/providers", token=tok)
        providers = [p for p in Onboarder.items(r, "providers") if p.get("active") and p.get("base_url")]
        if not providers:
            self.report("WARN", "provider", "no active provider with an endpoint", "run: make tokamak-onboard")
            return
        for p in providers:
            pr = self.http.request("POST", f"/v1/admin/providers/{p['id']}/models/preview", {}, token=tok, timeout=30)
            if pr.ok:
                self.report("PASS", "provider", f"{p['name']}: core reaches {p['base_url']}")
            else:
                self.report("FAIL", "provider", f"{p['name']}: core cannot list models at {p['base_url']} ({pr.status})",
                            "core resolves the URL inside the compose network: localhost is the container; use a service name or host.docker.internal")

    def check_billing(self):
        if not self.status_doc:
            return
        for f in self.status_doc.get("features", []):
            if "billing" in str(f.get("id", "")).lower() or f.get("id") in ("wallet", "credits"):
                self.report("PASS" if f.get("status") in ("operational", "disabled") else "WARN", "billing", f"{f.get('name')}: {f.get('status')}",
                            "if billing is enforced for the organization, top up its wallet (customer app > Billing); see docs/onboarding.md")
                return
        self.report("PASS", "billing", "no billing enforcement reported (default: DISABLED)")

    def check_credentials(self):
        path = self.cfg.credentials_file
        if not path.exists():
            self.report("WARN", "credentials", f"{path} not found", "run: make tokamak-onboard")
            return
        mode = path.stat().st_mode & 0o777
        if mode & 0o077:
            self.report("WARN", "credentials", f"{path} is mode {oct(mode)}", f"chmod 600 {path}")
        creds = parse_env_file(path)
        key = creds.get("TOKAMAK_API_KEY", "")
        self.out.register(key)
        r = self.http.request("GET", "/v1/models", token=key) if key else None
        if r is not None and r.ok:
            self.report("PASS", "credentials", f"saved key works; /v1/models lists {len(Onboarder.items(r))} model(s)")
        else:
            self.report("FAIL", "credentials", "the saved key no longer works", "run: make tokamak-onboard ARGS=\"--reset-key\"")

    def run_checks(self) -> int:
        wanted = [c for c in self.ORDER if not self.cfg.only or c in self.cfg.only]
        for name in wanted:
            getattr(self, f"check_{name}")()
        self.out.say("")
        self.out.say(f"doctor: {self.fails} failure(s), {self.warns} warning(s)")
        return 1 if self.fails else 0


# ---------------------------------------------------------------------------
def main(argv: list[str] | None = None) -> int:
    argv = sys.argv[1:] if argv is None else argv
    cfg = resolve_settings(argv, dict(os.environ), sys.stdin.isatty() and sys.stdout.isatty())
    out = Out(quiet=cfg.json_out)
    try:
        if cfg.doctor:
            return Doctor(cfg, out).run_checks()
        if cfg.prepare:
            ob = Onboarder(cfg, out)
            ob.wait_gateway()
            ob.sign_in()
            ob.ensure_platform_admin()
            return 0
        return Onboarder(cfg, out).run_onboarding()
    except OnboardError as e:
        out.step("fail", "error", e.message)
        if e.hint:
            out.say(f"        fix: {e.hint}")
        if cfg.json_out:
            print(json.dumps({"ok": False, "error": out.redact(e.message), "fix": e.hint}))
        return e.code
    except KeyboardInterrupt:
        print("\ninterrupted; rerun is safe (every step is idempotent)", file=sys.stderr)
        return 130


if __name__ == "__main__":
    sys.exit(main())
