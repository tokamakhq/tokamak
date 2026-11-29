"""In-memory stand-in for the Tokamak gateway: just the routes onboard.py uses."""
import json
import re
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import onboard  # noqa: E402

Response = onboard.Response


class FakeGateway:
    def __init__(self, *, platform_admin=True, preview=True, upstream_ok=True, chat_status=200,
                 usage_visible=True, per_request=(10, 3, 7, "0.024"), upstream_models=("usagestub-mini", "other-model")):
        self.platform_admin, self.preview, self.upstream_ok = platform_admin, preview, upstream_ok
        self.chat_status, self.usage_visible, self.per_request = chat_status, usage_visible, per_request
        self.upstream_models = list(upstream_models)
        self.log: list[str] = []
        self.bodies: list[tuple[str, str, object]] = []
        self.orgs: list[dict] = []
        self.providers: list[dict] = []
        self.rows: list[dict] = []
        self.prices: dict[int, dict] = {}   # offering id -> {"open": price}
        self.active: dict[int, bool] = {}
        self.keys: list[dict] = []
        self.valid_keys: set[str] = set()
        self.requests_seen = 0
        self.admin_restarted = False
        self.base = "http://fake"

    # Http interface ---------------------------------------------------------
    def request(self, method, path, body=None, token=None, headers=None, timeout=None):
        self.log.append(f"{method} {path.split('?')[0]}")
        self.bodies.append((method, path, body))
        status, data = self.route(method, path, body or {}, token)
        return Response(status, data if isinstance(data, str) else json.dumps(data), {})

    def stream_lines(self, path, body, token, timeout=90.0):
        self.log.append(f"POST {path} (stream)")
        if token not in self.valid_keys:
            return 401, ["unauthorized"]
        if self.chat_status != 200:
            return self.chat_status, ['{"error":"x"}']
        self.requests_seen += 1
        return 200, ['data: {"x":1}', "", 'data: {"usage":{}}', "", "data: [DONE]"]

    # routing ----------------------------------------------------------------
    def route(self, m, path, body, token):
        p, _, q = path.partition("?")
        if p == "/healthz":
            return 200, {"status": "ok"}
        if p == "/auth/preview-login":
            return (200, {"access_token": "jwt-preview-token-value"}) if self.preview else (404, "not enabled")
        if token in self.valid_keys:
            return self.key_route(m, p, body)
        if token is None:
            return 401, "no token"
        if p == "/v1/me/organizations":
            return 200, {"data": self.orgs}
        if p == "/v1/admin/status":
            return (200, {"status": "ok", "services": [], "features": []}) if self.platform_admin else (403, "rbac: platform access denied")
        if p == "/v1/me/bootstrap":
            return 200, {"ok": True}
        if p == "/v1/organizations" and m == "POST":
            org = {"id": len(self.orgs) + 1, "public_id": f"org_{len(self.orgs) + 1}", "name": body["name"]}
            self.orgs.append(org)
            return 201, {"data": org}
        if p == "/v1/me/active-organization":
            return 200, {}
        if p == "/v1/admin/providers" and m == "GET":
            return 200, self.providers
        if p == "/v1/admin/providers/preview-models":
            if not self.upstream_ok:
                return 500, {"error": "Failed to preview provider models"}
            return 200, {"data": [{"model_public_id": x, "provider_original_model_id": x} for x in self.upstream_models]}
        if p == "/v1/admin/providers" and m == "POST":
            if any(x["vendor"] == body["vendor"] and body["vendor"] != "custom" for x in self.providers):
                return 400, "provider with vendor already exists"
            pid = f"prov_{len(self.providers) + 1}"
            self.providers.append({"id": pid, "name": body["name"], "vendor": body["vendor"], "base_url": body["base_url"]})
            self.sync(pid, body["selected_model_ids"])
            return 200, {"id": pid}
        mt = re.fullmatch(r"/v1/admin/providers/(\w+)/sync", p)
        if mt:
            self.sync(mt.group(1), body["selected_model_ids"])
            return 200, {}
        if p == "/v1/admin/models/provider-models":
            return 200, {"data": [dict(r, pricing=self.prices.get(r["offering_id"])) for r in self.rows]}
        if p == "/v1/admin/models/manage/models":
            return 200, {"data": [{"id": r["offering_id"], "public_id": r["model_public_id"]} for r in self.rows]}
        mt = re.fullmatch(r"/v1/admin/models/manage/models/(\d+)", p)
        if mt:
            r = next(r for r in self.rows if r["offering_id"] == int(mt.group(1)))
            return 200, {"model": {"id": r["offering_id"], "public_id": r["model_public_id"]},
                         "offerings": [{"id": r["offering_id"], "public_id": r["id"], "active": self.active.get(r["offering_id"], False)}]}
        mt = re.fullmatch(r"/v1/admin/models/manage/models/(\d+)/prices", p)
        if mt:
            oid = int(mt.group(1))
            if m == "POST":
                self.prices[body["offering_id"]] = body["price"]
                return 200, {"id": 1}
            cur = self.prices.get(oid)
            versions = [{"open": True, "price": cur}] if cur else []
            return 200, {"overrides": [{"offering_id": oid, "versions": versions}]}
        mt = re.fullmatch(r"/v1/admin/models/manage/offerings/(\d+)", p)
        if mt:
            self.active[int(mt.group(1))] = body["active"]
            return 200, {}
        if p == "/auth/api-keys" and m == "GET":
            return 200, {"items": [{"name": k["name"]} for k in self.keys]}
        if p == "/auth/api-keys" and m == "POST":
            key = f"sk_live_{'abcdef0123456789'[:8]}{len(self.keys):04d}SECRETTAIL"
            self.keys.append({"name": body["name"], "org": body["organization_id"]})
            self.valid_keys.add(key)
            return 201, {"key": key, "name": body["name"]}
        if p == "/v1/usage/me":
            n = self.requests_seen if self.usage_visible else 0
            pr, cr, co, cost = self.per_request
            from decimal import Decimal
            return 200, {"total_usage": {"request_count": n, "total_prompt_tokens": n * pr, "total_completion_tokens": n * co,
                                         "cache_read_tokens": n * cr, "estimated_cost_usd": str(Decimal(cost) * n)}}
        return 404, "not found"

    def key_route(self, m, p, body):
        if p == "/v1/models":
            ids = [r["model_public_id"] for r in self.rows if self.active.get(r["offering_id"])]
            return 200, {"data": [{"id": i} for i in ids]}
        if p == "/v1/chat/completions":
            if self.chat_status != 200:
                return self.chat_status, "upstream said no"
            self.requests_seen += 1
            return 200, {"usage": {"total_tokens": 20}}
        return 404, "nf"

    def sync(self, pid, ids):
        for orig in ids:
            if not any(r["provider_id"] == pid and r["provider_original_model_id"] == orig for r in self.rows):
                n = len(self.rows) + 1
                self.rows.append({"id": f"pmdl_{n}", "offering_id": n, "provider_id": pid, "model_public_id": orig,
                                  "provider_original_model_id": orig})

    def posts(self):
        return [l for l in self.log if l.startswith(("POST", "PUT", "PATCH")) and "preview-login" not in l and "bootstrap" not in l
                and "active-organization" not in l and "(stream)" not in l and "chat/completions" not in l
                and "preview-models" not in l and "/sync" not in l]
