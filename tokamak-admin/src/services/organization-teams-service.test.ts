import { beforeEach, describe, expect, it, vi } from "vitest";

const fetchJson = vi.hoisted(() => vi.fn());
vi.mock("@/lib/api-client", () => ({ fetchJsonWithAuth: fetchJson }));
import { loadOrganizationTeams } from "./organization-teams-service";

const signal = new AbortController().signal;
function access(grants: Record<string, Record<string, boolean>>, active = 42) {
  fetchJson.mockResolvedValueOnce({ data: [{ id: active, active: true }] });
  fetchJson.mockResolvedValueOnce({ data: { permissions: grants } });
}

describe("console team boundary", () => {
  beforeEach(() => fetchJson.mockReset());
  it("never treats platform or foreign-org grants as tenant authority", async () => {
    access({ "platform:": { "org.members.view": true, "admin.workspace.manage": true }, "org:99": { "org.members.view": true } });
    await expect(loadOrganizationTeams(42, signal)).rejects.toThrow("org.members.view");
    expect(fetchJson).toHaveBeenCalledTimes(2);
  });
  it("requires the selected organization to be active", async () => {
    access({ "org:42": { "org.members.view": true } }, 99);
    await expect(loadOrganizationTeams(42, signal)).rejects.toThrow("Select this organization");
    expect(fetchJson).toHaveBeenCalledTimes(2);
  });
  it("reads directories without silently granting spend access", async () => {
    access({ "org:42": { "org.members.view": true } });
    fetchJson.mockResolvedValueOnce({ organization_id: 42, data: [] });
    expect(await loadOrganizationTeams(42, signal)).toEqual({ teams: [], spend: null, spendTotal: 0 });
    expect(fetchJson).toHaveBeenCalledTimes(3);
  });
  it.each([undefined, 99])("refuses absent or mismatched directory scope %s", async (organization_id) => {
    access({ "org:42": { "org.members.view": true } });
    fetchJson.mockResolvedValueOnce({ organization_id, data: [] });
    await expect(loadOrganizationTeams(42, signal)).rejects.toThrow("scope confirmation");
  });
  it("preserves exact costs and requires scoped spending permission", async () => {
    access({ "org:42": { "org.members.view": true, "org.usage_limits.manage": true } });
    fetchJson.mockResolvedValueOnce({ organization_id: 42, data: [] });
    fetchJson.mockResolvedValueOnce({ organization_id: 42, rows: [{ key: "7", estimated_cost_usd: "0.000000000001" }], total: 1 });
    expect((await loadOrganizationTeams(42, signal)).spend?.[0].estimated_cost_usd).toBe("0.000000000001");
    expect(fetchJson.mock.calls[3][0]).toContain("/v1/admin/active-org/usage/analytics/breakdown?by=team");
  });
  it("refuses a late breakdown from another active organization", async () => {
    access({ "org:42": { "org.members.view": true, "org.usage_limits.manage": true } });
    fetchJson.mockResolvedValueOnce({ organization_id: 42, data: [] });
    fetchJson.mockResolvedValueOnce({ organization_id: 99, rows: [], total: 0 });
    const result = await loadOrganizationTeams(42, signal);
    expect(result.spend).toBeNull();
    expect(result.spendError).toContain("context changed");
  });
  it("retains confirmed teams when spending fails without inventing zero cost", async () => {
    access({ "org:42": { "org.members.view": true, "org.usage_limits.manage": true } });
    const teams = [{ internal_id: 7, organization_id: 42, name: "Fixture" }];
    fetchJson.mockResolvedValueOnce({ organization_id: 42, data: teams });
    fetchJson.mockRejectedValueOnce(new Error("503"));
    const result = await loadOrganizationTeams(42, signal);
    expect(result.teams).toEqual(teams);
    expect(result.spend).toBeNull();
    expect(result.spendError).toContain("Spend unavailable");
  });
});
