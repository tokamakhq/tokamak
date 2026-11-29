import { beforeEach, describe, expect, it, vi } from "vitest";

const fetchJsonWithAuth = vi.fn();
vi.mock("@/lib/api-client", () => ({ fetchJsonWithAuth: (...args: unknown[]) => fetchJsonWithAuth(...args) }));
vi.mock("@/stores/admin-store", () => ({ notifyAdminWriteOccurred: vi.fn() }));

import { billingAdminService } from "./billing-admin-service";

describe("billingAdminService", () => {
  beforeEach(() => {
    fetchJsonWithAuth.mockReset();
    fetchJsonWithAuth.mockResolvedValue({});
  });

  it("builds read URLs under the core relay and drops empty filters", async () => {
    await billingAdminService.wallets({ activation_state: "SHADOW", frozen: false, q: "", limit: 25 });
    const [url] = fetchJsonWithAuth.mock.calls[0] as [string];
    expect(url.endsWith("v1/admin/billing/ops/wallets?activation_state=SHADOW&limit=25")).toBe(true);
    // A false flag is a filter that is off, not "frozen=false".
    expect(url).not.toContain("frozen");
    expect(url).not.toContain("q=");
  });

  it("escapes a subject id in the path", async () => {
    await billingAdminService.wallet("org 1/x");
    const [url] = fetchJsonWithAuth.mock.calls[0] as [string];
    expect(url.endsWith("/wallets/org%201%2Fx")).toBe(true);
  });

  it("refuses a mutation without a reason before any request is made", async () => {
    await expect(billingAdminService.closeDeposit("dep_1", { reason: "   " })).rejects.toThrow(/reason/i);
    expect(fetchJsonWithAuth).not.toHaveBeenCalled();
  });

  it("posts mutations as JSON with the trimmed reason and never an actor", async () => {
    await billingAdminService.setActivation("org_1", { state: "SHADOW", reason: "  runbook step 5  " });
    const [url, init] = fetchJsonWithAuth.mock.calls[0] as [string, RequestInit];
    expect(url.endsWith("/wallets/org_1/activation")).toBe(true);
    expect(init.method).toBe("POST");
    const body = JSON.parse(String(init.body));
    expect(body).toEqual({ state: "SHADOW", reason: "runbook step 5" });
    expect(body).not.toHaveProperty("on_behalf_of");
    expect(body).not.toHaveProperty("actor");
  });
});
