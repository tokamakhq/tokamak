import { beforeEach, describe, expect, it, vi } from "vitest";

const getAuthConfig = vi.fn();
vi.mock("@/services/auth-config-service", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/services/auth-config-service")>()),
  getAuthConfig: () => getAuthConfig(),
}));
const fetchJsonWithAuth = vi.fn();
vi.mock("@/lib/api-client", () => ({ fetchJsonWithAuth: (...args: unknown[]) => fetchJsonWithAuth(...args) }));
vi.mock("@/stores/admin-store", () => ({ notifyAdminWriteOccurred: vi.fn() }));

import { billingKnownDisabled, useDeploymentStore } from "./deployment-store";
import { billingEnabledOf } from "@/services/auth-config-service";
import { BillingUnavailableError, billingAdminService } from "@/services/billing-admin-service";

describe("billing_enabled", () => {
  beforeEach(() => {
    getAuthConfig.mockReset();
    fetchJsonWithAuth.mockReset();
    useDeploymentStore.setState({ billingEnabled: null });
  });

  it("reads an absent field as on and only an explicit false as off", () => {
    expect(billingEnabledOf(undefined)).toBe(true);
    expect(billingEnabledOf({})).toBe(true);
    expect(billingEnabledOf({ billing_enabled: true })).toBe(true);
    expect(billingEnabledOf({ billing_enabled: false })).toBe(false);
  });

  it("resolves from the auth config; an older backend or a failed read keeps billing on", async () => {
    getAuthConfig.mockResolvedValueOnce({ auth_mode: "oauth" });
    await useDeploymentStore.getState().loadCapabilities();
    expect(useDeploymentStore.getState().billingEnabled).toBe(true);

    useDeploymentStore.setState({ billingEnabled: null });
    getAuthConfig.mockRejectedValueOnce(new Error("down"));
    await useDeploymentStore.getState().loadCapabilities();
    expect(useDeploymentStore.getState().billingEnabled).toBe(true);

    useDeploymentStore.setState({ billingEnabled: null });
    getAuthConfig.mockResolvedValueOnce({ auth_mode: "oauth", billing_enabled: false });
    await useDeploymentStore.getState().loadCapabilities();
    expect(billingKnownDisabled()).toBe(true);
  });

  it("sends no billing ops request once billing is known to be absent", async () => {
    useDeploymentStore.setState({ billingEnabled: false });
    await expect(billingAdminService.report(7)).rejects.toBeInstanceOf(BillingUnavailableError);
    await expect(billingAdminService.closeDispute("d1", { reason: "x" })).rejects.toBeInstanceOf(BillingUnavailableError);
    expect(fetchJsonWithAuth).not.toHaveBeenCalled();
  });
});
