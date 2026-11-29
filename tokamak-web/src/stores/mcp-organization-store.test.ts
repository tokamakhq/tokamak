import { beforeEach, expect, it, vi } from "vitest";
const service = vi.hoisted(() => ({ organizationSettings: vi.fn(), setOrganizationSettings: vi.fn() }));
vi.mock("@/services/mcp-service", () => ({ mcpService: service }));
import { useMcpOrganizationStore } from "./mcp-organization-store";

beforeEach(() => { useMcpOrganizationStore.getState().reset(); vi.resetAllMocks(); });

it("discards a late load after switching organization", async () => {
  let resolve!: (value: { organization_id: number; enabled: boolean }) => void;
  service.organizationSettings.mockImplementationOnce(() => new Promise((r) => { resolve = r; }));
  const old = useMcpOrganizationStore.getState().load("user", 1);
  service.organizationSettings.mockResolvedValueOnce({ organization_id: 2, enabled: false });
  await useMcpOrganizationStore.getState().load("user", 2);
  resolve({ organization_id: 1, enabled: true }); await old;
  expect(useMcpOrganizationStore.getState().settings).toEqual({ organization_id: 2, enabled: false });
});

it("discards a late save after identity changes and never writes a different selection", async () => {
  service.organizationSettings.mockResolvedValue({ organization_id: 1, enabled: false });
  await useMcpOrganizationStore.getState().load("first", 1);
  await useMcpOrganizationStore.getState().save("other", 1, true);
  expect(service.setOrganizationSettings).not.toHaveBeenCalled();
  let resolve!: (value: { organization_id: number; enabled: boolean }) => void;
  service.setOrganizationSettings.mockImplementationOnce(() => new Promise((r) => { resolve = r; }));
  const save = useMcpOrganizationStore.getState().save("first", 1, true);
  await useMcpOrganizationStore.getState().load("second", 1);
  resolve({ organization_id: 1, enabled: true }); await save;
  expect(useMcpOrganizationStore.getState().settings?.enabled).toBe(false);
});

it("retains the saved state when the backend rejects a change", async () => {
  service.organizationSettings.mockResolvedValue({ organization_id: 1, enabled: false });
  await useMcpOrganizationStore.getState().load("user", 1);
  service.setOrganizationSettings.mockRejectedValue(new Error("Access denied"));
  await useMcpOrganizationStore.getState().save("user", 1, true);
  expect(useMcpOrganizationStore.getState()).toMatchObject({ settings: { enabled: false }, saving: false, error: "Access denied" });
});
