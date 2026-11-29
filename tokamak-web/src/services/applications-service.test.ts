import { beforeEach, expect, it, vi } from "vitest";

const fetchJsonWithAuth = vi.hoisted(() => vi.fn());
vi.mock("@/lib/api-client", async () => {
  const actual = await vi.importActual<typeof import("@/lib/api-client")>("@/lib/api-client");
  return { ApiError: actual.ApiError, fetchJsonWithAuth };
});
import { ApiError } from "@/lib/api-client";
import { applicationsErrorMessage, applicationsService } from "./applications-service";

beforeEach(() => { fetchJsonWithAuth.mockReset(); });

it("pins organization responses to the requested organization", async () => {
  fetchJsonWithAuth.mockResolvedValue({ organization_id: 43, applications: [], directory_tokens: [] });
  await expect(applicationsService.organization(42)).rejects.toThrow("different organization");
  await expect(applicationsService.setEnabled(42, "example-app", true)).rejects.toThrow("different organization");
  fetchJsonWithAuth.mockResolvedValue({ organization_id: 42, applications: [{ id: "example-app", name: "Example app", client_id: "example-app", enabled: true }] });
  const result = await applicationsService.setEnabled(42, "example-app", true);
  expect(result.directory_tokens).toEqual([]);
  expect(fetchJsonWithAuth).toHaveBeenLastCalledWith("/auth/apps/organization", { method: "PUT", body: '{"organization_id":42,"application_id":"example-app","enabled":true}' });
});

it("refuses to act without an organization", async () => {
  await expect(applicationsService.organization(0)).rejects.toThrow("Select an organization");
  expect(() => applicationsService.createDirectoryToken(Number.NaN, { application_id: "example-app", name: "x", expires_in_days: 90 })).toThrow("Select an organization");
  expect(fetchJsonWithAuth).not.toHaveBeenCalled();
});

it("sends delegations by organization public id and encodes ids in paths", async () => {
  fetchJsonWithAuth.mockResolvedValue({});
  await applicationsService.createDelegation({ organization_id: "org_acme", application_id: "example-app", scopes: ["tokamak.usage.read"], expires_in_days: 30 });
  expect(fetchJsonWithAuth).toHaveBeenLastCalledWith("/auth/apps/delegations", { method: "POST", body: '{"organization_id":"org_acme","application_id":"example-app","scopes":["tokamak.usage.read"],"expires_in_days":30}' });
  await applicationsService.revokeDelegation("a/b");
  expect(fetchJsonWithAuth).toHaveBeenLastCalledWith("/auth/apps/delegations/a%2Fb", { method: "DELETE" });
});

it.each([403, 404, 503])("propagates an application-list %s failure instead of treating it as an empty list", async (status) => {
  const error = new ApiError(status, "Synthetic application load failure", "");
  fetchJsonWithAuth.mockRejectedValue(error);
  await expect(applicationsService.organization(42)).rejects.toBe(error);
});

it("explains refusals by code", () => {
  expect(applicationsErrorMessage(new ApiError(409, "x", "application_not_enabled"))).toMatch(/not enabled/);
  expect(applicationsErrorMessage(new ApiError(403, "x", "permission_denied"))).toMatch(/organization admin/);
  expect(applicationsErrorMessage(new ApiError(503, "boom", ""))).toBe("boom");
});
