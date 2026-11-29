import { beforeEach, describe, expect, it, vi } from "vitest";

const fetchJsonWithAuth = vi.fn();
vi.mock("@/lib/api-client", () => ({ fetchJsonWithAuth: (...args: unknown[]) => fetchJsonWithAuth(...args) }));

import { guardrailAdminService, overviewRows, parsePlatformOverview, totalMatches, type GuardrailOrgSummary } from "./guardrail-admin-service";

const call = (i = -1) => {
  const c = fetchJsonWithAuth.mock.calls.at(i)!;
  const init = (c[1] ?? {}) as { method?: string; body?: string };
  return { path: new URL(c[0] as string, "http://localhost").pathname, method: init.method ?? "GET", body: init.body ? JSON.parse(init.body) : undefined };
};

const summary = (over: Partial<GuardrailOrgSummary> = {}): GuardrailOrgSummary => ({
  organization_id: 1,
  feature_enabled: true,
  policies: 2,
  disabled_policies: 0,
  default_policy: "acme-default",
  default_version: 7,
  bound_keys: 2,
  fail_mode: "open",
  by_action: { block: 1, mask: 3 },
  by_stage: { input: { block: 1, mask: 2 }, output: { mask: 1 } },
  resolve_errors: 0,
  ...over,
});

beforeEach(() => fetchJsonWithAuth.mockReset());

describe("guardrail admin service", () => {
  it("reads one organization's summary and the platform enforcement", async () => {
    fetchJsonWithAuth.mockResolvedValue({ data: { organization_id: 12, feature_enabled: true, policies: 1 }, enforcement: "flag_only" });
    const detail = await guardrailAdminService.organization(12);
    expect(call().path).toBe("/v1/admin/organizations/12/guardrails");
    expect(detail.enforcement).toBe("flag_only");
    expect(detail.summary.by_action).toEqual({});
    expect(detail.summary.by_stage).toEqual({});
    expect(detail.summary.policies).toBe(1);
  });

  it("falls back to an empty summary and enforce for an unknown answer", async () => {
    fetchJsonWithAuth.mockResolvedValue({ data: null, enforcement: "bogus" });
    const detail = await guardrailAdminService.organization(3);
    expect(detail.summary.organization_id).toBe(3);
    expect(detail.summary.feature_enabled).toBe(false);
    expect(detail.enforcement).toBe("enforce");
  });

  it("puts the platform enforcement", async () => {
    fetchJsonWithAuth.mockResolvedValue({ data: { enforcement: "off", updated_by: "ops@example.com" } });
    const p = await guardrailAdminService.setEnforcement("off");
    expect(call().path).toBe("/v1/admin/guardrails/platform");
    expect(call().method).toBe("PUT");
    expect(call().body).toEqual({ enforcement: "off" });
    expect(p).toEqual({ enforcement: "off", updated_by: "ops@example.com" });
  });

  it("parses the platform overview with its ruleset counters", async () => {
    fetchJsonWithAuth.mockResolvedValue({
      data: [{ organization_id: 1, feature_enabled: true, by_action: { flag: 4 } }],
      platform: { enforcement: "enforce" },
      ruleset_version: "tokamak-2026.10.1",
      secret_rules: 222,
      entities: 14,
      cloak_available: true,
      events_dropped: 2,
    });
    const ov = await guardrailAdminService.overview();
    expect(call().path).toBe("/v1/admin/guardrails/organizations");
    expect(ov.organizations[0].by_action).toEqual({ flag: 4 });
    expect(ov.ruleset_version).toBe("tokamak-2026.10.1");
    expect(ov.secret_rules).toBe(222);
    expect(ov.events_dropped).toBe(2);
    expect(ov.resolve_errors).toBe(0);
    expect(parsePlatformOverview({}).organizations).toEqual([]);
  });
});

describe("overview rows", () => {
  it("names summaries, adds feature-on organizations without data and sorts busiest first", () => {
    const rows = overviewRows(
      [summary({ organization_id: 1, by_action: { flag: 2 } }), summary({ organization_id: 2, name: "Brightline", by_action: { block: 9 } }), summary({ organization_id: 4, feature_enabled: false, by_action: {} })],
      [
        { id: 1, name: "Acme", archived: false, enabled_features: { guardrails: true } },
        { id: 3, name: "Nordwind", archived: false, enabled_features: { guardrails: true } },
        { id: 4, name: "Acme", archived: false, enabled_features: { guardrails: false } },
        { id: 5, name: "Archived", archived: true, enabled_features: { guardrails: true } },
        { id: 6, name: "Never", archived: false, enabled_features: {} },
      ],
    );
    expect(rows.map((r) => r.name)).toEqual(["Brightline", "Acme", "Nordwind", "Acme"]);
    expect(rows.find((r) => r.name === "Nordwind")).toMatchObject({ feature_enabled: true, policies: 0, default_policy: "" });
  });

  it("totals a 7-day action map", () => {
    expect(totalMatches({ block: 1, mask: 3, cloak: 0 })).toBe(4);
    expect(totalMatches({})).toBe(0);
  });
});
