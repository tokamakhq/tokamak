// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const { fetchAuth } = vi.hoisted(() => ({ fetchAuth: vi.fn() }));
vi.mock("@/lib/api-client", () => ({
  fetchJsonWithAuth: vi.fn(),
  fetchWithAuth: (...args: unknown[]) => fetchAuth(...args),
}));

import { downloadName, downloadServedFile, fetchServedFile, isServedLink } from "./capture-service";

describe("isServedLink", () => {
  it("accepts API-relative paths only", () => {
    expect(isServedLink("v1/admin/active-org/captures/exports/cex_a/files/data/part-00000.jsonl.gz")).toBe(true);
    expect(isServedLink("v1/me/captures/exports/cex_a/files/manifest.json")).toBe(true);
    expect(isServedLink("https://bucket.s3.amazonaws.com/x?X-Amz-Signature=abc")).toBe(false);
    expect(isServedLink("//evil.example/v1/x")).toBe(false);
    expect(isServedLink("/v1/x")).toBe(false);
    expect(isServedLink("v1/../../x")).toBe(false);
    expect(isServedLink("")).toBe(false);
    expect(isServedLink(undefined)).toBe(false);
  });

  it("names the saved file after the last segment", () => {
    expect(downloadName("data/part-00000.jsonl.gz")).toBe("part-00000.jsonl.gz");
    expect(downloadName("manifest.json")).toBe("manifest.json");
    expect(downloadName("")).toBe("download");
  });
});

describe("served downloads", () => {
  beforeEach(() => fetchAuth.mockReset());
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it("fetches with the auth helper under the API base and saves the blob", async () => {
    fetchAuth.mockResolvedValue(new Response("part", { status: 200 }));
    const createObjectURL = vi.fn(() => "blob:x");
    const revokeObjectURL = vi.fn();
    Object.assign(URL, { createObjectURL, revokeObjectURL });
    const anchor = { href: "", download: "", click: vi.fn(), remove: vi.fn() };
    const appendChild = vi.fn();
    vi.stubGlobal("document", { createElement: vi.fn(() => anchor), body: { appendChild } });

    await downloadServedFile("v1/admin/active-org/captures/exports/cex_a/files/data/part-00000.jsonl.gz", "data/part-00000.jsonl.gz");

    const url = fetchAuth.mock.calls[0][0] as string;
    expect(url.endsWith("v1/admin/active-org/captures/exports/cex_a/files/data/part-00000.jsonl.gz")).toBe(true);
    expect(createObjectURL).toHaveBeenCalledOnce();
    expect(anchor.click).toHaveBeenCalledOnce();
    expect(anchor.href).toBe("blob:x");
    expect(anchor.download).toBe("part-00000.jsonl.gz");
  });

  it("refuses absolute URLs without fetching", async () => {
    await expect(fetchServedFile("https://bucket.example/x")).rejects.toThrow();
    expect(fetchAuth).not.toHaveBeenCalled();
  });

  it("surfaces the server's error", async () => {
    fetchAuth.mockResolvedValue(new Response(JSON.stringify({ error: "not found" }), { status: 404 }));
    await expect(fetchServedFile("v1/me/captures/exports/cex_a/files/x")).rejects.toThrow("not found");
  });
});
