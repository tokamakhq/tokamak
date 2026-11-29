import { beforeEach, describe, expect, it, vi } from "vitest";

const { fetchWithAuth, notify } = vi.hoisted(() => ({ fetchWithAuth: vi.fn(), notify: vi.fn() }));
vi.mock("@/lib/api-client", () => ({ fetchWithAuth: (...args: unknown[]) => fetchWithAuth(...args) }));
vi.mock("@/stores/admin-store", () => ({ notifyAdminWriteOccurred: () => notify() }));

import { ByokError, byokService, isByokDisabled, isForbidden } from "./byok-service";

function respond(status: number, body?: unknown, raw?: string) {
  const text = raw ?? (body === undefined ? "" : JSON.stringify(body));
  return {
    ok: status >= 200 && status < 300,
    status,
    text: async () => text,
    json: async () => JSON.parse(text),
  };
}

const call = (i = -1) => {
  const c = fetchWithAuth.mock.calls.at(i)!;
  return { url: c[0] as string, init: c[1] as { method: string; body?: string } };
};

beforeEach(() => {
  fetchWithAuth.mockReset();
  notify.mockReset();
});

describe("byok service requests", () => {
  it("lists keys under the active organization and normalizes a null list", async () => {
    fetchWithAuth.mockResolvedValue(respond(200, { settings: { precedence: "org_first" }, credentials: null, kpis: {} }));
    const res = await byokService.listCredentials();
    expect(call().url).toBe("/v1/admin/active-org/provider-credentials");
    expect(call().init.method).toBe("GET");
    expect(res.credentials).toEqual([]);
    expect(notify).not.toHaveBeenCalled();
  });

  it("sends a pasted key only in the request body, never the URL", async () => {
    fetchWithAuth.mockResolvedValue(respond(200, { probe: { ok: true, latency_ms: 412 }, template_version: "anthropic-2026-09-27", models: null }));
    const res = await byokService.discover("anthropic", "sk-ant-secret-value");
    expect(call().url).toBe("/v1/admin/active-org/provider-credentials/discover");
    expect(call().url).not.toContain("sk-ant");
    expect(JSON.parse(call().init.body!)).toEqual({ kind: "anthropic", api_key: "sk-ant-secret-value" });
    expect(res.models).toEqual([]);
    expect(res.client_defaults).toEqual({});
    // A probe writes nothing, so the admin cache is not invalidated.
    expect(notify).not.toHaveBeenCalled();
  });

  it("creates a key with the chosen mappings and invalidates cached admin state", async () => {
    fetchWithAuth.mockResolvedValue(respond(201, { id: "cred_1", models: [], events: [] }));
    await byokService.createCredential({
      kind: "openai",
      alias: "Acme OpenAI",
      api_key: "sk-proj-x",
      pinned: false,
      sort_order: 2,
      models: [{ model_public_id: "openai/gpt-6-sol", upstream_model_id: "gpt-6-sol", enabled: true }],
    });
    expect(call().init.method).toBe("POST");
    expect(JSON.parse(call().init.body!)).toMatchObject({ kind: "openai", sort_order: 2, models: [{ enabled: true }] });
    expect(notify).toHaveBeenCalledTimes(1);
  });

  it("addresses one key by an encoded id for every key operation", async () => {
    fetchWithAuth.mockResolvedValue(respond(200, { id: "a/b", models: null, events: null }));
    const detail = await byokService.getCredential("a/b");
    expect(call().url).toBe("/v1/admin/active-org/provider-credentials/a%2Fb");
    expect(detail.models).toEqual([]);
    expect(detail.events).toEqual([]);
    await byokService.rotateCredential("a/b", "sk-new");
    expect(call().url).toBe("/v1/admin/active-org/provider-credentials/a%2Fb/rotate");
    expect(JSON.parse(call().init.body!)).toEqual({ api_key: "sk-new" });
    await byokService.updateCredential("a/b", { status: "disabled" });
    expect(call().init).toMatchObject({ method: "PATCH" });
    await byokService.setCredentialModels("a/b", []);
    expect(call().init.method).toBe("PUT");
    expect(call().url).toMatch(/\/models$/);
    fetchWithAuth.mockResolvedValue(respond(200, { ok: false, latency_ms: 90, reason: "401" }));
    expect(await byokService.testCredential("a/b")).toMatchObject({ ok: false, reason: "401" });
  });

  it("treats 204 as success", async () => {
    fetchWithAuth.mockResolvedValue(respond(204));
    await expect(byokService.deleteCredential("cred_1")).resolves.toBeUndefined();
    expect(call().init.method).toBe("DELETE");
    expect(notify).toHaveBeenCalledTimes(1);
  });

  it("builds the price preview and revert queries from their parameters", async () => {
    fetchWithAuth.mockResolvedValue(respond(200, { requests_7d: 3047, list_value_usd: "196.53", at_price_usd: "157.22", price: {} }));
    await byokService.previewPrice({ model: "anthropic/claude-opus-5-5", source: "discount", discount_bps: 2000 });
    const url = new URL(call().url, "http://x");
    expect(url.pathname).toBe("/v1/admin/active-org/model-prices/preview");
    expect(Object.fromEntries(url.searchParams)).toEqual({ model: "anthropic/claude-opus-5-5", source: "discount", discount_bps: "2000" });
    fetchWithAuth.mockResolvedValue(respond(204));
    await byokService.revertModelPrice("anthropic/claude-opus-5-5");
    expect(call().init.method).toBe("DELETE");
    expect(new URL(call().url, "http://x").searchParams.get("model")).toBe("anthropic/claude-opus-5-5");
  });

  it("keeps custom rates as decimal strings and omits an unset bulk kind", async () => {
    fetchWithAuth.mockResolvedValue(respond(200, {}));
    await byokService.setModelPrice({ model_public_id: "openai/gpt-6-sol", source: "custom", input_per_m: "4.25", output_per_m: "12.75", cache_write_per_m: "2.55", cache_read_per_m: "0.17" });
    expect(JSON.parse(call().init.body!)).toEqual({ model_public_id: "openai/gpt-6-sol", source: "custom", input_per_m: "4.25", output_per_m: "12.75", cache_write_per_m: "2.55", cache_read_per_m: "0.17" });
    await byokService.bulkDiscount(2000);
    expect(JSON.parse(call().init.body!)).toEqual({ discount_bps: 2000 });
    await byokService.bulkDiscount(1500, "anthropic");
    expect(JSON.parse(call().init.body!)).toEqual({ kind: "anthropic", discount_bps: 1500 });
  });

  it("reads the usage split for a window and the member model list", async () => {
    fetchWithAuth.mockResolvedValue(respond(200, { window: { days: 30 }, totals: {}, by_source: null, daily: null, top_models: null }));
    const usage = await byokService.getUsage(30);
    expect(call().url).toBe("/v1/admin/active-org/byok/usage?days=30");
    expect(usage).toMatchObject({ by_source: [], daily: [], top_models: [] });
    fetchWithAuth.mockResolvedValue(respond(200, { byok_enabled: true, precedence: "org_first", models: null }));
    expect((await byokService.memberModels()).models).toEqual([]);
    expect(call().url).toBe("/v1/me/org-provider-models");
  });
});

describe("byok service: budgets, members and key detail", () => {
  it("reads the budget split and tolerates an empty body", async () => {
    fetchWithAuth.mockResolvedValue(respond(200, { data: { budgets: [{ policy_id: 3, used_cost_usd: "10.000000", org_key_cost_usd: "4.000000", tokamak_cost_usd: "6.000000" }] } }));
    const rows = await byokService.budgetUsage();
    expect(call().url).toBe("/v1/admin/active-org/byok/budget-usage");
    expect(rows[0]).toMatchObject({ policy_id: 3, org_key_cost_usd: "4.000000" });
    fetchWithAuth.mockResolvedValue(respond(200, { data: {} }));
    expect(await byokService.budgetUsage()).toEqual([]);
  });

  it("defaults the member split and the key detail's newer fields", async () => {
    fetchWithAuth.mockResolvedValue(respond(200, { data: { totals: {}, by_source: null } }));
    expect((await byokService.getUsage(7)).by_member).toEqual([]);
    fetchWithAuth.mockResolvedValue(respond(200, { data: { id: "opc_1", models: null, events: null } }));
    const detail = await byokService.getCredential("opc_1");
    expect(detail.new_template_models).toEqual([]);
    expect(detail.rotated_at).toBeNull();
    expect(detail.key_fingerprint).toBe("");
  });
});

describe("byok service envelope", () => {
  it("unwraps the {data} envelope and tolerates a bare body", async () => {
    fetchWithAuth.mockResolvedValue(respond(200, { data: { settings: { precedence: "org_only" }, credentials: [{ id: "c1" }], kpis: { window_days: 7 } } }));
    const wrapped = await byokService.listCredentials();
    expect(wrapped.settings.precedence).toBe("org_only");
    expect(wrapped.credentials).toEqual([{ id: "c1" }]);
    fetchWithAuth.mockResolvedValue(respond(200, { data: { templates: [{ kind: "anthropic" }] } }));
    expect(await byokService.listTemplates()).toEqual([{ kind: "anthropic" }]);
    fetchWithAuth.mockResolvedValue(respond(200, { data: { byok_enabled: true, precedence: "org_first", models: null } }));
    expect((await byokService.memberModels()).models).toEqual([]);
    fetchWithAuth.mockResolvedValue(respond(200, { ok: true, latency_ms: 12, reason: null }));
    expect(await byokService.testCredential("c1")).toEqual({ ok: true, latency_ms: 12, reason: null });
  });
});

describe("byok service errors", () => {
  it("reads the documented {code, error} body, where error is the message", async () => {
    fetchWithAuth.mockResolvedValue(respond(422, { code: "key_rejected", error: "invalid x-api-key" }));
    await expect(byokService.discover("anthropic", "sk-ant-bad")).rejects.toMatchObject({ status: 422, code: "key_rejected", message: "invalid x-api-key" });
    fetchWithAuth.mockResolvedValue(respond(403, { code: "byok_kind_not_allowed", error: "openai keys are not allowed for this organization" }));
    const err = await byokService.createCredential({ kind: "openai", alias: "x", api_key: "sk" }).catch((e: unknown) => e);
    expect(err).toMatchObject({ code: "byok_kind_not_allowed", message: "openai keys are not allowed for this organization" });
    expect(isByokDisabled(err)).toBe(false);
  });

  it("surfaces the typed byok_disabled refusal", async () => {
    fetchWithAuth.mockResolvedValue(respond(403, { code: "byok_disabled", error: "forbidden", message: "BYOK is not enabled" }));
    const err = await byokService.listCredentials().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ByokError);
    expect(err).toMatchObject({ status: 403, code: "byok_disabled", message: "BYOK is not enabled" });
    expect(isByokDisabled(err)).toBe(true);
    expect(isForbidden(err)).toBe(true);
  });

  it("tells a permission refusal from byok being off", async () => {
    fetchWithAuth.mockResolvedValue(respond(403, { code: "forbidden", error: "forbidden" }));
    const err = await byokService.listModelPrices().catch((e: unknown) => e);
    expect(isByokDisabled(err)).toBe(false);
    expect(isForbidden(err)).toBe(true);
    expect((err as Error).message).toBe("forbidden");
  });

  it("falls back to the error string, then to the status, and never throws while parsing", async () => {
    fetchWithAuth.mockResolvedValue(respond(422, { error: "invalid_discount" }));
    await expect(byokService.bulkDiscount(0)).rejects.toMatchObject({ status: 422, code: "invalid_discount", message: "invalid_discount" });
    fetchWithAuth.mockResolvedValue(respond(502, undefined, "<html>bad gateway</html>"));
    await expect(byokService.getSettings()).rejects.toMatchObject({ status: 502, code: "", message: "Request failed (502)" });
    // The inference envelope's object form is read, not stringified.
    fetchWithAuth.mockResolvedValue(respond(503, { error: { type: "byok_key_unavailable", message: "no key" } }));
    await expect(byokService.getSettings()).rejects.toMatchObject({ code: "byok_key_unavailable", message: "no key" });
  });

  it("does not invalidate cached admin state when a write fails", async () => {
    fetchWithAuth.mockResolvedValue(respond(400, { code: "invalid_key", message: "Key rejected" }));
    await expect(byokService.rotateCredential("c", "bad")).rejects.toMatchObject({ message: "Key rejected" });
    expect(notify).not.toHaveBeenCalled();
  });
});
