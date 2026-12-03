import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { getPasswordEmail, resetPasswordEmailCache } from "./auth-config-service";

// The password-email capability is read apart from the cached auth config:
// a confirmed answer (or a backend without the endpoint) is kept, a failed
// read stays unknown (null) and is asked again on the next sign-in render.

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

describe("getPasswordEmail", () => {
  const fetchMock = vi.fn();
  beforeEach(() => {
    resetPasswordEmailCache();
    fetchMock.mockReset();
    vi.stubGlobal("fetch", fetchMock);
  });
  afterEach(() => vi.unstubAllGlobals());

  it("returns the server's answer and keeps it", async () => {
    fetchMock.mockResolvedValueOnce(json({ email: false }));
    expect(await getPasswordEmail()).toBe(false);
    expect(await getPasswordEmail()).toBe(false);
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("reads a backend without the endpoint as email on", async () => {
    fetchMock.mockResolvedValueOnce(new Response("", { status: 404 }));
    expect(await getPasswordEmail()).toBe(true);
  });

  it("keeps a failed read unknown, uncached, and settles on the next read", async () => {
    fetchMock.mockRejectedValueOnce(new TypeError("network"));
    expect(await getPasswordEmail()).toBeNull();
    fetchMock.mockResolvedValueOnce(new Response("", { status: 503 }));
    expect(await getPasswordEmail()).toBeNull();
    fetchMock.mockResolvedValueOnce(json({ unexpected: true }));
    expect(await getPasswordEmail()).toBeNull();
    fetchMock.mockResolvedValueOnce(json({ email: false }));
    expect(await getPasswordEmail()).toBe(false);
    expect(fetchMock).toHaveBeenCalledTimes(4);
  });
});
