import { beforeEach, describe, expect, it, vi } from "vitest";

const getAuthConfig = vi.fn();
vi.mock("@/services/auth-config-service", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/services/auth-config-service")>()),
  getAuthConfig: () => getAuthConfig(),
}));

import { billingKnownDisabled, useDeploymentStore } from "./deployment-store";
import { BillingUnavailableError, billingService } from "@/services/billing-service";

describe("deployment store: billing_enabled", () => {
  beforeEach(() => {
    getAuthConfig.mockReset();
    useDeploymentStore.setState({ billingEnabled: null, billingProbeFailed: false, billingProbeFailures: 0 });
  });

  it("is unknown until read, and an absent field resolves to on", async () => {
    expect(useDeploymentStore.getState().billingEnabled).toBeNull();
    expect(billingKnownDisabled()).toBe(false);
    getAuthConfig.mockResolvedValue({ auth_mode: "oauth" });
    await useDeploymentStore.getState().loadCapabilities();
    expect(useDeploymentStore.getState().billingEnabled).toBe(true);
  });

  it("turns billing off when the server says false", async () => {
    getAuthConfig.mockResolvedValue({ auth_mode: "oauth", billing_enabled: false });
    await useDeploymentStore.getState().loadCapabilities();
    expect(useDeploymentStore.getState().billingEnabled).toBe(false);
    expect(billingKnownDisabled()).toBe(true);
  });

  it("keeps a failed read unknown, not on, and re-reads on retry", async () => {
    getAuthConfig.mockRejectedValueOnce(new Error("down"));
    await useDeploymentStore.getState().loadCapabilities();
    expect(useDeploymentStore.getState().billingEnabled).toBeNull();
    expect(useDeploymentStore.getState().billingProbeFailed).toBe(true);
    expect(billingKnownDisabled()).toBe(false);

    getAuthConfig.mockResolvedValueOnce({ auth_mode: "oauth", billing_enabled: false });
    await useDeploymentStore.getState().loadCapabilities();
    expect(getAuthConfig).toHaveBeenCalledTimes(2);
    expect(useDeploymentStore.getState().billingEnabled).toBe(false);
    expect(useDeploymentStore.getState().billingProbeFailed).toBe(false);
  });

  it("sends no billing request once billing is known to be absent", async () => {
    const fetchSpy = vi.spyOn(globalThis, "fetch");
    useDeploymentStore.setState({ billingEnabled: false });
    await expect(billingService.getConfig(1)).rejects.toBeInstanceOf(BillingUnavailableError);
    await expect(billingService.getCredits(1)).rejects.toBeInstanceOf(BillingUnavailableError);
    expect(fetchSpy).not.toHaveBeenCalled();
    fetchSpy.mockRestore();
  });
});
