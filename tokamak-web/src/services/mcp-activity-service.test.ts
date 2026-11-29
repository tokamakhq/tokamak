import { beforeEach, expect, it, vi } from "vitest";
const fetchJsonWithAuth = vi.hoisted(() => vi.fn());
vi.mock("@/lib/api-client", () => ({ fetchJsonWithAuth }));
import { mcpActivityService } from "./mcp-activity-service";
beforeEach(() => fetchJsonWithAuth.mockReset());

it("uses separate self and org-authorized endpoints and pins the response", async () => {
  fetchJsonWithAuth.mockResolvedValue({ organization_id: 42, scope: "self", records: [] });
  await mcpActivityService.read(42, "self", { hours: 24, outcome: "" });
  expect(fetchJsonWithAuth).toHaveBeenLastCalledWith("/v1/me/mcp-activity?organization_id=42&hours=24");
  fetchJsonWithAuth.mockResolvedValue({ organization_id: 42, scope: "organization", records: [] });
  await mcpActivityService.read(42, "organization", { hours: 168, outcome: "denied", cursor: "123" });
  expect(fetchJsonWithAuth).toHaveBeenLastCalledWith("/v1/admin/active-org/mcp-activity?organization_id=42&hours=168&outcome=denied&cursor=123");
  fetchJsonWithAuth.mockResolvedValue({ organization_id: 43, scope: "self", records: [] });
  await expect(mcpActivityService.read(42, "self", { hours: 24, outcome: "" })).rejects.toThrow("different organization");
  fetchJsonWithAuth.mockResolvedValue({ organization_id: 42, scope: "organization", records: [] });
  await expect(mcpActivityService.read(42, "self", { hours: 24, outcome: "" })).rejects.toThrow("different organization");
});
