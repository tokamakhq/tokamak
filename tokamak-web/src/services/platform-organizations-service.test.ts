import { beforeEach, describe, expect, it, vi } from "vitest";

// Capture fetchJsonWithAuth calls so we can assert URL + method + body without
// a network. Mock before importing the service.
const fetchJsonWithAuth = vi.fn();
vi.mock("@/lib/api-client", () => ({
  fetchJsonWithAuth: (...args: unknown[]) => fetchJsonWithAuth(...args),
}));

import { platformOrganizationsService } from "./admin-service";

// The build-time global vite injects for the gateway base; vitest mirrors it as
// "/" via define. Every endpoint MUST be prefixed with it — a relative URL
// resolves against the SPA origin and returns index.html, not JSON. Reference
// the same global here so the assertions stay correct if the base changes.
declare const TOKAMAK_API_BASE_URL: string;
const ORGS = `${TOKAMAK_API_BASE_URL}v1/admin/organizations`;

beforeEach(() => {
  fetchJsonWithAuth.mockReset().mockResolvedValue({ data: {} });
});

describe("platformOrganizationsService", () => {
  it("list hits GET /v1/admin/organizations with include_archived", async () => {
    await platformOrganizationsService.list(true);
    expect(fetchJsonWithAuth).toHaveBeenCalledWith(
      `${ORGS}?include_archived=true`,
    );
  });

  it("create POSTs the name with the default full_workspace template", async () => {
    await platformOrganizationsService.create("Hansung University");
    expect(fetchJsonWithAuth).toHaveBeenCalledWith(ORGS, {
      method: "POST",
      body: JSON.stringify({
        name: "Hansung University",
        template: "full_workspace",
      }),
    });
  });

  it("create POSTs an explicit api_only template", async () => {
    await platformOrganizationsService.create("API Org", "api_only");
    expect(fetchJsonWithAuth).toHaveBeenCalledWith(ORGS, {
      method: "POST",
      body: JSON.stringify({ name: "API Org", template: "api_only" }),
    });
  });

  it("getFeatures hits GET /organizations/:id/features", async () => {
    await platformOrganizationsService.getFeatures(9);
    expect(fetchJsonWithAuth).toHaveBeenCalledWith(`${ORGS}/9/features`);
  });

  it("updateFeatures PATCHes a partial feature map", async () => {
    await platformOrganizationsService.updateFeatures(9, { analytics: false });
    expect(fetchJsonWithAuth).toHaveBeenCalledWith(`${ORGS}/9/features`, {
      method: "PATCH",
      body: JSON.stringify({ features: { analytics: false } }),
    });
  });

  it("updateName PATCHes the org id", async () => {
    await platformOrganizationsService.updateName(9, "Renamed");
    expect(fetchJsonWithAuth).toHaveBeenCalledWith(`${ORGS}/9`, {
      method: "PATCH",
      body: JSON.stringify({ name: "Renamed" }),
    });
  });

  it("addAdmin POSTs the email to the org's admins", async () => {
    await platformOrganizationsService.addAdmin(9, "a@example.com");
    expect(fetchJsonWithAuth).toHaveBeenCalledWith(`${ORGS}/9/admins`, {
      method: "POST",
      body: JSON.stringify({ email: "a@example.com" }),
    });
  });

  it("archive and unarchive POST to the right sub-paths", async () => {
    await platformOrganizationsService.archive(9);
    expect(fetchJsonWithAuth).toHaveBeenLastCalledWith(`${ORGS}/9/archive`, {
      method: "POST",
    });
    await platformOrganizationsService.unarchive(9);
    expect(fetchJsonWithAuth).toHaveBeenLastCalledWith(`${ORGS}/9/unarchive`, {
      method: "POST",
    });
  });

  it("every endpoint is prefixed with the gateway base (never relative)", async () => {
    await platformOrganizationsService.list(false);
    const url = fetchJsonWithAuth.mock.calls[0][0] as string;
    // A relative URL (missing the base) would resolve to the SPA origin and
    // return index.html — the bug this guards against.
    expect(url.startsWith(TOKAMAK_API_BASE_URL)).toBe(true);
    expect(url).not.toMatch(/^v1\//);
  });
});
