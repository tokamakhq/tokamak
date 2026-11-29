import { beforeEach, describe, expect, it, vi } from "vitest";

const fetchJsonWithAuth = vi.fn();
vi.mock("@/lib/api-client", () => ({
  fetchJsonWithAuth: (...args: unknown[]) => fetchJsonWithAuth(...args),
}));
vi.mock("@/stores/admin-store", () => ({ notifyAdminWriteOccurred: vi.fn() }));

import { audioSettingsService } from "./audio-settings-service";

describe("audioSettingsService", () => {
  beforeEach(() => {
    fetchJsonWithAuth.mockReset();
    fetchJsonWithAuth.mockResolvedValue({});
  });

  it("reads the typed audio surface", async () => {
    await audioSettingsService.get();
    const [url] = fetchJsonWithAuth.mock.calls[0] as [string];
    expect(url.endsWith("v1/admin/audio-settings")).toBe(true);
  });

  it("sends only the changed fields, as typed JSON", async () => {
    await audioSettingsService.update({ speech_model: "openai/gpt-realtime-2.1-mini", speech_retries: 3 });
    const [url, opts] = fetchJsonWithAuth.mock.calls[0] as [string, { method: string; body: string }];
    expect(url.endsWith("v1/admin/audio-settings")).toBe(true);
    expect(opts.method).toBe("PUT");
    expect(JSON.parse(opts.body)).toEqual({ speech_model: "openai/gpt-realtime-2.1-mini", speech_retries: 3 });
  });

  it("resets every override through the override subresource", async () => {
    await audioSettingsService.reset();
    const [url, opts] = fetchJsonWithAuth.mock.calls[0] as [string, { method: string }];
    expect(url.endsWith("v1/admin/audio-settings/override")).toBe(true);
    expect(opts.method).toBe("DELETE");
  });
});
