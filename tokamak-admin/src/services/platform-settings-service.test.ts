import { beforeEach, describe, expect, it, vi } from "vitest";

const fetchJsonWithAuth = vi.fn();
vi.mock("@/lib/api-client", () => ({
  fetchJsonWithAuth: (...args: unknown[]) => fetchJsonWithAuth(...args),
}));

import { platformSettingsService } from "./platform-settings-service";

describe("platformSettingsService", () => {
  beforeEach(() => {
    fetchJsonWithAuth.mockReset();
    fetchJsonWithAuth.mockResolvedValue({});
  });

  it("lists settings from the admin config surface", async () => {
    await platformSettingsService.list();
    const [url] = fetchJsonWithAuth.mock.calls[0] as [string];
    expect(url.endsWith("v1/admin/config")).toBe(true);
  });

  it("patches a setting with a JSON value body", async () => {
    await platformSettingsService.update("MODEL_SYNC_ENABLED", "false");
    const [url, opts] = fetchJsonWithAuth.mock.calls[0] as [
      string,
      { method: string; body: string },
    ];
    expect(url.endsWith("v1/admin/config/MODEL_SYNC_ENABLED")).toBe(true);
    expect(opts.method).toBe("PATCH");
    expect(JSON.parse(opts.body)).toEqual({ value: "false" });
  });

  it("URL-encodes setting keys", async () => {
    await platformSettingsService.update("WEIRD/KEY", "x");
    const [url] = fetchJsonWithAuth.mock.calls[0] as [string];
    expect(url.endsWith("v1/admin/config/WEIRD%2FKEY")).toBe(true);
  });

  it("resets one override via the override subresource", async () => {
    await platformSettingsService.resetKey("MODEL_SYNC_ENABLED");
    const [url, opts] = fetchJsonWithAuth.mock.calls[0] as [
      string,
      { method: string },
    ];
    expect(
      url.endsWith("v1/admin/config/MODEL_SYNC_ENABLED/override"),
    ).toBe(true);
    expect(opts.method).toBe("DELETE");
  });

  it("reloads all settings from the environment", async () => {
    await platformSettingsService.reloadFromEnv();
    const [url, opts] = fetchJsonWithAuth.mock.calls[0] as [
      string,
      { method: string },
    ];
    expect(url.endsWith("v1/admin/config/reload-env")).toBe(true);
    expect(opts.method).toBe("POST");
  });
});
