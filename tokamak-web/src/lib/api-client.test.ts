import { afterEach, beforeEach, expect, it, vi } from "vitest";

const auth = vi.hoisted(() => ({
  accessToken: "session",
  refreshAccessToken: vi.fn(),
  logout: vi.fn(),
}));

vi.mock("@/stores/auth-store", () => ({ useAuth: { getState: () => auth } }));

const request = vi.fn();

beforeEach(() => {
  vi.resetModules();
  request.mockReset();
  auth.accessToken = "session";
  auth.refreshAccessToken.mockReset();
  auth.logout.mockReset();
  vi.stubGlobal("fetch", request);
});

afterEach(() => vi.unstubAllGlobals());

it("cancels an organization request waiting for a refresh without signing out", async () => {
  let finishRefresh!: () => void;
  auth.refreshAccessToken.mockImplementation(() => new Promise<void>((resolve) => { finishRefresh = resolve; }));
  request.mockResolvedValue(new Response(null, { status: 401 }));
  const { fetchWithAuth } = await import("./api-client");
  const controller = new AbortController();
  const pending = fetchWithAuth("/v1/me/organizations", { signal: controller.signal });
  const rejection = expect(pending).rejects.toMatchObject({ name: "AbortError" });
  await vi.waitFor(() => expect(auth.refreshAccessToken).toHaveBeenCalledOnce());
  controller.abort();
  await rejection;
  expect(auth.logout).not.toHaveBeenCalled();
  finishRefresh();
  await Promise.resolve();
  expect(request).toHaveBeenCalledOnce();
});

it("cancels a second caller sharing a refresh without cancelling other callers", async () => {
  let finishRefresh!: () => void;
  auth.refreshAccessToken.mockImplementation(() => new Promise<void>((resolve) => { finishRefresh = resolve; }));
  request.mockResolvedValueOnce(new Response(null, { status: 401 }))
    .mockResolvedValueOnce(new Response(null, { status: 401 }))
    .mockResolvedValueOnce(new Response(null, { status: 200 }));
  const { fetchWithAuth } = await import("./api-client");
  const first = fetchWithAuth("/v1/first");
  await vi.waitFor(() => expect(auth.refreshAccessToken).toHaveBeenCalledOnce());
  const controller = new AbortController();
  const second = fetchWithAuth("/v1/second", { signal: controller.signal });
  const rejection = expect(second).rejects.toMatchObject({ name: "AbortError" });
  await vi.waitFor(() => expect(request).toHaveBeenCalledTimes(2));
  controller.abort();
  await rejection;
  expect(auth.logout).not.toHaveBeenCalled();
  auth.accessToken = "refreshed";
  finishRefresh();
  expect((await first).status).toBe(200);
  expect(auth.refreshAccessToken).toHaveBeenCalledOnce();
  expect(request.mock.calls.at(-1)).toEqual(["/v1/first", expect.objectContaining({
    headers: expect.objectContaining({ Authorization: "Bearer refreshed" }),
  })]);
});

it("keeps the cancellation signal on a refreshed request", async () => {
  auth.refreshAccessToken.mockImplementation(async () => { auth.accessToken = "refreshed"; });
  request.mockResolvedValueOnce(new Response(null, { status: 401 }))
    .mockResolvedValueOnce(new Response(null, { status: 200 }));
  const { fetchWithAuth } = await import("./api-client");
  const controller = new AbortController();
  await fetchWithAuth("/v1/me/organizations", { signal: controller.signal });
  expect(request.mock.calls[1][1]).toMatchObject({ signal: controller.signal });
});

it("shares one in-flight GET between overlapping callers of the same session only", async () => {
  let finish!: (value: Response) => void;
  request.mockImplementation(() => new Promise<Response>((resolve) => { finish = resolve; }));
  const { fetchJsonWithAuthShared } = await import("./api-client");
  const first = fetchJsonWithAuthShared<{ id: string }>("/auth/me");
  await vi.waitFor(() => expect(request).toHaveBeenCalledTimes(1));
  const second = fetchJsonWithAuthShared<{ id: string }>("/auth/me");
  await new Promise((resolve) => setTimeout(resolve, 10));
  expect(request).toHaveBeenCalledTimes(1);
  finish(new Response(JSON.stringify({ id: "42" }), { status: 200 }));
  await expect(first).resolves.toEqual({ id: "42" });
  await expect(second).resolves.toEqual({ id: "42" });

  // Settled requests are not cached, and another session never shares one.
  request.mockImplementation(async () => new Response(JSON.stringify({ id: "42" }), { status: 200 }));
  await fetchJsonWithAuthShared("/auth/me");
  auth.accessToken = "other-session";
  await fetchJsonWithAuthShared("/auth/me");
  expect(request).toHaveBeenCalledTimes(3);
  expect(request.mock.calls[2][1].headers.Authorization).toBe("Bearer other-session");
});

it("reads the session from the registered auth store, without the lazy import", async () => {
  request.mockResolvedValue(new Response(null, { status: 200 }));
  const { fetchWithAuth, registerAuthStore } = await import("./api-client");
  const registered = { accessToken: "registered" };
  registerAuthStore({ getState: () => registered } as unknown as Parameters<typeof registerAuthStore>[0]);
  await fetchWithAuth("/v1/me/permissions");
  expect(request.mock.calls[0][1].headers.Authorization).toBe("Bearer registered");
});
