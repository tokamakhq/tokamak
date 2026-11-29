import { beforeEach, describe, expect, it, vi } from "vitest";

const fetchJsonWithAuth = vi.fn();
vi.mock("@/lib/api-client", async (importActual) => ({
  ...(await importActual<typeof import("@/lib/api-client")>()),
  fetchJsonWithAuth: (...args: unknown[]) => fetchJsonWithAuth(...args),
}));

import { catalogAdminService } from "./admin-service";

describe("catalogAdminService.decideCost", () => {
  beforeEach(() => {
    fetchJsonWithAuth.mockReset();
    fetchJsonWithAuth.mockResolvedValue({});
  });

  it("sends the cost versions the admin was shown with the decision", async () => {
    await catalogAdminService.decideCost(4, false, "keep it", {
      seen_synced_cost_id: 9,
      seen_effective_cost_id: 7,
    });
    const [url, init] = fetchJsonWithAuth.mock.calls[0] as [string, { method: string; body: string }];
    expect(url).toContain("/discovery/4/cost-decision");
    expect(init.method).toBe("POST");
    expect(JSON.parse(init.body)).toEqual({
      accept: false,
      reason: "keep it",
      seen_synced_cost_id: 9,
      seen_effective_cost_id: 7,
    });
  });
});
