import { beforeEach, describe, expect, it, vi } from "vitest";

const fetchJsonWithAuth = vi.fn();
vi.mock("@/lib/api-client", () => ({ fetchJsonWithAuth: (...args: unknown[]) => fetchJsonWithAuth(...args) }));

import {
  bpsToPercentInput,
  byokAdminService,
  formatFeeBps,
  parseOrganizationDetail,
  parseOverview,
  percentInputToBps,
} from "./byok-admin-service";

describe("fee_bps ↔ percent", () => {
  it("renders basis points as a percentage with at most two decimals", () => {
    expect(bpsToPercentInput(0)).toBe("0");
    expect(bpsToPercentInput(250)).toBe("2.5");
    expect(bpsToPercentInput(205)).toBe("2.05");
    expect(bpsToPercentInput(1234)).toBe("12.34");
    expect(bpsToPercentInput(1)).toBe("0.01");
    expect(bpsToPercentInput(10_000)).toBe("100");
    expect(formatFeeBps(250)).toBe("2.5%");
  });

  it("parses a percentage into integer basis points", () => {
    expect(percentInputToBps("0")).toBe(0);
    expect(percentInputToBps("2.5")).toBe(250);
    expect(percentInputToBps(" 2.50 % ")).toBe(250);
    expect(percentInputToBps("12.34")).toBe(1234);
    expect(percentInputToBps("0.07")).toBe(7);
    expect(percentInputToBps("100")).toBe(10_000);
    expect(percentInputToBps("3.")).toBe(300);
  });

  it("refuses out-of-range and over-precise input instead of rounding it", () => {
    expect(percentInputToBps("")).toBeNull();
    expect(percentInputToBps("100.01")).toBeNull();
    expect(percentInputToBps("-1")).toBeNull();
    expect(percentInputToBps("2.505")).toBeNull();
    expect(percentInputToBps("abc")).toBeNull();
    expect(percentInputToBps("1e2")).toBeNull();
  });

  it("round-trips every basis point", () => {
    for (let bps = 0; bps <= 10_000; bps += 1) {
      expect(percentInputToBps(bpsToPercentInput(bps))).toBe(bps);
    }
  });
});

describe("parsing", () => {
  const overview = {
    organizations: [
      {
        id: 7,
        name: "Acme",
        byok_enabled: true,
        keys: 2,
        invalid_keys: 1,
        requests_7d: 82113,
        internal_value_usd: "8930.100000",
        fee_bps: 0,
        fallback_usd: "38.2",
      },
      { id: 9, name: "Acme Labs", byok_enabled: false, keys: 0, invalid_keys: 0, requests_7d: 0 },
    ],
    kpis: { orgs_enabled: 1, orgs_total: 41, requests_7d: 82113, fallback_usd: "38.2" },
  };

  it("reads the overview bare or inside a data envelope, keeping money as strings", () => {
    for (const raw of [overview, { data: overview }]) {
      const out = parseOverview(raw);
      expect(out.kpis).toEqual({ orgs_enabled: 1, orgs_total: 41, requests_7d: 82113, fallback_usd: "38.2" });
      expect(out.organizations[0].internal_value_usd).toBe("8930.100000");
      // Missing counters and money read as zero, never undefined or NaN.
      expect(out.organizations[1]).toMatchObject({ keys: 0, internal_value_usd: "0", fallback_usd: "0", fee_bps: 0 });
    }
  });

  it("keeps a reported fee revenue and tolerates an empty body", () => {
    expect(parseOverview({ ...overview, kpis: { ...overview.kpis, fee_revenue_usd: "1.5" } }).kpis.fee_revenue_usd).toBe(
      "1.5",
    );
    expect(parseOverview({})).toEqual({
      organizations: [],
      kpis: { orgs_enabled: 0, orgs_total: 0, requests_7d: 0, fallback_usd: "0" },
    });
  });

  it("reads settings and credential metadata with safe defaults", () => {
    const out = parseOrganizationDetail({
      data: {
        settings: { byok_enabled: true, precedence: "org_only", fee_bps: 150, allowed_kinds: ["anthropic"] },
        credentials: [
          {
            id: "cred_1",
            kind: "anthropic",
            alias: "prod",
            secret_hint: "sk-ant-…4f2a",
            status: "invalid",
            models_enabled: 3,
            models_total: 5,
            last_error_code: "401",
          },
        ],
      },
    });
    expect(out.settings).toEqual({
      byok_enabled: true,
      precedence: "org_only",
      fee_bps: 150,
      // Absent means the platform default: fallback allowed.
      allow_fallback: true,
      allowed_kinds: ["anthropic"],
    });
    expect(out.credentials[0]).toMatchObject({
      id: "cred_1",
      secret_hint: "sk-ant-…4f2a",
      status: "invalid",
      models_enabled: 3,
      models_total: 5,
      pinned: false,
      requests_7d: 0,
    });
    expect(parseOrganizationDetail({ settings: { allow_fallback: false } }).settings.allow_fallback).toBe(false);
    expect(parseOrganizationDetail({}).credentials).toEqual([]);
  });
});

describe("byokAdminService", () => {
  beforeEach(() => {
    fetchJsonWithAuth.mockReset();
    fetchJsonWithAuth.mockResolvedValue({});
  });

  it("reads the platform overview and one org's detail", async () => {
    await byokAdminService.overview();
    await byokAdminService.getOrganization(12);
    const urls = fetchJsonWithAuth.mock.calls.map((c) => c[0] as string);
    expect(urls[0].endsWith("v1/admin/byok/organizations")).toBe(true);
    expect(urls[1].endsWith("v1/admin/organizations/12/byok")).toBe(true);
  });

  it("PUTs only the fields being changed", async () => {
    await byokAdminService.updateOrganization(12, { fee_bps: 250 });
    const [url, init] = fetchJsonWithAuth.mock.calls[0] as [string, RequestInit];
    expect(url.endsWith("v1/admin/organizations/12/byok")).toBe(true);
    expect(init.method).toBe("PUT");
    expect(JSON.parse(String(init.body))).toEqual({ fee_bps: 250 });
  });

  it("refuses a fee outside 0–10000 bp before any request is made", async () => {
    await expect(byokAdminService.updateOrganization(12, { fee_bps: 10_001 })).rejects.toThrow(/fee/i);
    await expect(byokAdminService.updateOrganization(12, { fee_bps: 2.5 })).rejects.toThrow(/fee/i);
    expect(fetchJsonWithAuth).not.toHaveBeenCalled();
  });

  it("DELETEs one key by its escaped public id", async () => {
    await byokAdminService.deleteCredential(12, "opc_a/b");
    const [url, init] = fetchJsonWithAuth.mock.calls[0] as [string, RequestInit];
    expect(url.endsWith("v1/admin/organizations/12/byok/credentials/opc_a%2Fb")).toBe(true);
    expect(init.method).toBe("DELETE");
  });
});
