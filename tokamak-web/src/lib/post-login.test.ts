import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { bootstrapLogin, bootstrapWarning, hasCompletedBootstrap, isExcludedBootstrap, isSafeInviteDestination, SSOLoginRefused } from "./post-login";

const request = vi.fn();
const response = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
const personal = { id: 7, is_personal: true, active: true };
const shared = { id: 9, active: true };
const active = { personal_org: { state: "active", organization_id: 7 } };

beforeEach(() => {
  vi.useFakeTimers();
  request.mockReset();
  vi.stubGlobal("fetch", request);
});
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); vi.restoreAllMocks(); });

it("waits for provisioning and the membership mirror", async () => {
  request.mockResolvedValueOnce(response({ data: [] }))
    .mockResolvedValueOnce(response({ personal_org: { state: "pending" } }))
    .mockResolvedValueOnce(response(active))
    .mockResolvedValueOnce(response({ data: [] }))
    .mockResolvedValueOnce(response({ data: [personal] }));
  let ready = false;
  const result = bootstrapLogin("session").then(() => { ready = true; });
  await vi.advanceTimersByTimeAsync(1500);
  expect(ready).toBe(false);
  await vi.runAllTimersAsync();
  await result;
  expect(ready).toBe(true);
  expect(request.mock.calls.map(([url]) => url)).toEqual([
    "/v1/me/organizations", "/v1/me/bootstrap", "/v1/me/bootstrap", "/v1/me/organizations", "/v1/me/organizations",
  ]);
});

it("pins an implicit shared default before minting personal, preserving scope", async () => {
  request.mockResolvedValueOnce(response({ data: [shared] }))
    .mockResolvedValueOnce(response({ active_organization_id: 9 }))
    .mockResolvedValueOnce(response(active))
    .mockResolvedValueOnce(response({ data: [{ ...personal, active: false }, shared] }));
  await expect(bootstrapLogin("implicit-shared", { previousOrganizationId: 9 })).resolves.toEqual({ activeOrganizationChanged: false });
  expect(request.mock.calls[1]).toEqual(["/v1/me/active-organization", expect.objectContaining({
    method: "PUT", body: JSON.stringify({ organization_id: 9 }),
  })]);
  expect(request.mock.calls[2][0]).toBe("/v1/me/bootstrap");
});

it("restores a valid prior shared org and invalidates even when backend silently reports personal active", async () => {
  request.mockResolvedValueOnce(response({ data: [shared] }))
    .mockResolvedValueOnce(response({ active_organization_id: 9 }))
    .mockResolvedValueOnce(response(active))
    .mockResolvedValueOnce(response({ data: [personal, { ...shared, active: false }] }))
    .mockResolvedValueOnce(response({ active_organization_id: 9 }));
  await expect(bootstrapLogin("drift", { previousOrganizationId: 9 })).resolves.toEqual({ activeOrganizationChanged: true });
  expect(JSON.parse(request.mock.calls.at(-1)![1].body).organization_id).toBe(9);
});

it("detects a changed effective org when the previous membership disappears", async () => {
  request.mockResolvedValueOnce(response({ data: [shared] }))
    .mockResolvedValueOnce(response({ active_organization_id: 9 }))
    .mockResolvedValueOnce(response(active))
    .mockResolvedValueOnce(response({ data: [personal] }));
  await expect(bootstrapLogin("revoked")).resolves.toEqual({ activeOrganizationChanged: true });
});

it("does not mint when persisting the prior shared selection fails", async () => {
  request.mockResolvedValueOnce(response({ data: [shared] }))
    .mockResolvedValueOnce(response({}, 403));
  await expect(bootstrapLogin("pin-refused")).rejects.toThrow("preserve");
  expect(request.mock.calls.some(([url]) => url === "/v1/me/bootstrap")).toBe(false);
});

it("selects personal only when no prior or active membership exists", async () => {
  request.mockResolvedValueOnce(response({ data: [] }))
    .mockResolvedValueOnce(response(active))
    .mockResolvedValueOnce(response({ data: [{ ...personal, active: false }] }))
    .mockResolvedValueOnce(response({ active_organization_id: 7 }));
  await expect(bootstrapLogin("new")).resolves.toEqual({ activeOrganizationChanged: true });
  expect(request.mock.calls[3]).toEqual(["/v1/me/active-organization", expect.objectContaining({
    method: "PUT", body: JSON.stringify({ organization_id: 7 }),
    headers: expect.objectContaining({ Authorization: "Bearer new" }),
  })]);
});

it("surfaces failed provisioning without memberships", async () => {
  request.mockResolvedValueOnce(response({ data: [] }))
    .mockResolvedValueOnce(response({ personal_org: { state: "failed" } }))
    .mockResolvedValueOnce(response({ data: [] }));
  await expect(bootstrapLogin("no-orgs")).rejects.toThrow("failed");
});

it("completes authentication with a warning when provisioning is unavailable without memberships", async () => {
  request.mockResolvedValueOnce(response({ data: [] }))
    .mockResolvedValueOnce(response({ onboarding_eligible: true, personal_org: { state: "unavailable" } }))
    .mockResolvedValueOnce(response({ data: [] }));
  await expect(bootstrapLogin("disabled-provisioning")).resolves.toEqual({
    activeOrganizationChanged: false, warning: expect.stringContaining("unavailable"),
  });
  expect(bootstrapWarning("disabled-provisioning")).toContain("unavailable");
  expect(hasCompletedBootstrap("disabled-provisioning")).toBe(true);
});

it.each(["failed", "unavailable"])("allows zero-org invitation return with a visible %s warning", async (state) => {
  request.mockResolvedValueOnce(response({ data: [] }))
    .mockResolvedValueOnce(response({ personal_org: { state } }))
    .mockResolvedValueOnce(response({ data: [] }));
  await expect(bootstrapLogin("invitee", { returnTo: "/invites/synthetic-token?from=email" })).resolves.toEqual({
    activeOrganizationChanged: false, warning: expect.stringContaining(state),
  });
  expect(bootstrapWarning("invitee")).toContain(state);
});

it.each(["https://outside.invalid/invites/token", "//outside.invalid/invites/token", "/invites/../account", "/invites/token/extra", "/account", "/invites/\\\\outside", "/invites/token\u0000", "/invites/token\n", "/invites/token with spaces"])("does not allow invite recovery for %s", (destination) => {
  expect(isSafeInviteDestination(destination)).toBe(false);
});

it("keeps shared access available with an explicit provisioning failure", async () => {
  request.mockResolvedValueOnce(response({ data: [shared] }))
    .mockResolvedValueOnce(response({ active_organization_id: 9 }))
    .mockResolvedValueOnce(response({ personal_org: { state: "failed" } }))
    .mockResolvedValueOnce(response({ data: [shared] }));
  await expect(bootstrapLogin("shared-session")).resolves.toEqual({
    activeOrganizationChanged: false, warning: expect.stringContaining("failed"),
  });
});

it("waits at least 90 seconds before reporting pending timeout", async () => {
  request.mockImplementation(async (url: string) => response(url.endsWith("/organizations")
    ? { data: [] } : { personal_org: { state: "pending" } }));
  let settled = false;
  const result = bootstrapLogin("slow-session").catch(() => { settled = true; });
  await vi.advanceTimersByTimeAsync(89_999);
  expect(settled).toBe(false);
  await vi.runAllTimersAsync();
  await result;
  expect(settled).toBe(true);
  expect(request).toHaveBeenCalledTimes(63);
});

it("stops at a single sign-on refusal and says why", async () => {
  request.mockResolvedValueOnce(response({ error: "x", code: "sso_domain_mismatch" }, 403));
  const failure = await bootstrapLogin("foreign-assertion").catch((error: unknown) => error);
  expect(failure).toBeInstanceOf(SSOLoginRefused);
  expect((failure as SSOLoginRefused).code).toBe("sso_domain_mismatch");
  expect(request).toHaveBeenCalledTimes(1);
  request.mockResolvedValueOnce(response({ code: "sso_required" }, 403));
  await expect(bootstrapLogin("enforced-domain")).rejects.toThrow(/requires single sign-on/);
});

it("allows server-excluded identities to reach their access gate", async () => {
  request.mockResolvedValueOnce(response({}, 403)).mockResolvedValueOnce(response({ onboarding_eligible: false }));
  await bootstrapLogin("restricted-or-operator");
  expect(request).toHaveBeenCalledTimes(2);
  expect(isExcludedBootstrap("restricted-or-operator")).toBe(true);
  expect(bootstrapWarning("restricted-or-operator")).toContain("not eligible");
});

it("does not show an exclusion warning for an existing shared membership", async () => {
  request.mockResolvedValueOnce(response({ data: [shared] }))
    .mockResolvedValueOnce(response({ active_organization_id: 9 }))
    .mockResolvedValueOnce(response({ onboarding_eligible: false }));
  await expect(bootstrapLogin("excluded-member")).resolves.toEqual({ activeOrganizationChanged: false });
  expect(isExcludedBootstrap("excluded-member")).toBe(false);
  expect(bootstrapWarning("excluded-member")).toBeNull();
});

it("bounds the initial organization read to ten seconds", async () => {
  vi.spyOn(AbortSignal, "timeout").mockImplementation((delay) => {
    const controller = new AbortController();
    setTimeout(() => controller.abort(new DOMException("Organization read timed out", "TimeoutError")), delay);
    return controller.signal;
  });
  request.mockImplementation((_url: string, options: RequestInit) => new Promise<Response>((_resolve, reject) => {
    options.signal?.addEventListener("abort", () => reject(options.signal?.reason), { once: true });
  }));
  const result = bootstrapLogin("stalled-organizations");
  const rejection = expect(result).rejects.toMatchObject({ name: "TimeoutError" });
  await vi.advanceTimersByTimeAsync(10_000);
  await rejection;
  expect(hasCompletedBootstrap("stalled-organizations")).toBe(false);
  expect(request).toHaveBeenCalledOnce();
});

it("does not retry authentication refusals", async () => {
  request.mockResolvedValue(response({}, 401));
  await expect(bootstrapLogin("expired")).rejects.toThrow("401");
  expect(request).toHaveBeenCalledTimes(1);
});

it("cancels old-token polling and cannot publish its late failure over a refreshed session", async () => {
  let release!: (value: Response) => void;
  request.mockResolvedValueOnce(response({ data: [] }))
    .mockImplementationOnce(() => new Promise<Response>((resolve) => { release = resolve; }));
  const controller = new AbortController();
  const oldResult = bootstrapLogin("old-token", { signal: controller.signal }).catch((error: unknown) => error);
  await vi.advanceTimersByTimeAsync(0);
  controller.abort();
  request.mockResolvedValueOnce(response({ data: [] }))
    .mockResolvedValueOnce(response({ onboarding_eligible: false }));
  await bootstrapLogin("refreshed-token");
  release(response({}, 401));
  await oldResult;
  expect(hasCompletedBootstrap("old-token")).toBe(false);
  expect(hasCompletedBootstrap("refreshed-token")).toBe(true);
  expect(bootstrapWarning("refreshed-token")).toContain("not eligible");
});

it("aborts the poll delay immediately instead of using the expired token again", async () => {
  request.mockResolvedValueOnce(response({ data: [] }))
    .mockResolvedValue(response({ personal_org: { state: "pending" } }));
  const controller = new AbortController();
  const result = bootstrapLogin("cancel-delay", { signal: controller.signal }).catch((error: unknown) => error);
  await vi.advanceTimersByTimeAsync(0);
  controller.abort();
  await result;
  await vi.advanceTimersByTimeAsync(3000);
  expect(request).toHaveBeenCalledTimes(2);
});

it("never performs an active-org PUT from a membership response arriving after cancellation", async () => {
  let release!: (value: Response) => void;
  request.mockResolvedValueOnce(response({ data: [] }))
    .mockResolvedValueOnce(response(active))
    .mockImplementationOnce(() => new Promise<Response>((resolve) => { release = resolve; }));
  const controller = new AbortController();
  const result = bootstrapLogin("superseded-selection", { signal: controller.signal }).catch((error: unknown) => error);
  await vi.advanceTimersByTimeAsync(0);
  controller.abort();
  release(response({ data: [{ ...personal, active: false }] }));
  await result;
  expect(request.mock.calls.some(([url]) => url === "/v1/me/active-organization")).toBe(false);
  expect(hasCompletedBootstrap("superseded-selection")).toBe(false);
});
