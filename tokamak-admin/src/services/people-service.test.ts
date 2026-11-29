import { beforeEach, describe, expect, it, vi } from "vitest";

const fetchJsonWithAuth = vi.fn(async (..._args: unknown[]) => ({ data: [], total: 0 }));
vi.mock("@/lib/api-client", () => ({ fetchJsonWithAuth: (...a: unknown[]) => fetchJsonWithAuth(...a) }));
vi.mock("@/stores/admin-store", () => ({ notifyAdminWriteOccurred: vi.fn() }));

import { peopleService } from "./people-service";

function lastQuery(): URLSearchParams {
  const url = String(fetchJsonWithAuth.mock.calls.at(-1)?.[0]);
  return new URL(url, "http://x").searchParams;
}

describe("peopleService.list filters", () => {
  beforeEach(() => fetchJsonWithAuth.mockClear());

  it("passes org, team, sub-teams and both role lists", async () => {
    await peopleService.list({
      orgId: "org_acme",
      teamId: "team_eng",
      includeDescendants: true,
      orgRoles: ["owner", "admin"],
      platformRoles: ["admin", "none"],
    });
    const q = lastQuery();
    expect(q.get("org_id")).toBe("org_acme");
    expect(q.get("team_id")).toBe("team_eng");
    expect(q.get("include_descendants")).toBe("true");
    expect(q.get("org_role")).toBe("owner,admin");
    expect(q.get("platform_role")).toBe("admin,none");
  });

  it("never sends a team without its organization", async () => {
    await peopleService.list({ teamId: "team_eng", includeDescendants: true, orgRoles: [], platformRoles: [] });
    const q = lastQuery();
    expect(q.has("team_id")).toBe(false);
    expect(q.has("include_descendants")).toBe(false);
    expect(q.has("org_role")).toBe(false);
    expect(q.has("platform_role")).toBe(false);
  });

  it("reads an organization's teams by public id", async () => {
    await peopleService.orgTeams("org_a/b");
    expect(String(fetchJsonWithAuth.mock.calls.at(-1)?.[0])).toBe("/v1/admin/organizations/org_a%2Fb/teams");
  });
});
