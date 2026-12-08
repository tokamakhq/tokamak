import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const request = vi.fn();
const response = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
const personal = { id: 7, is_personal: true, active: true };
let store: Record<string, string>;

async function load() {
  vi.resetModules();
  return import("./post-login");
}

beforeEach(() => {
  store = {};
  request.mockReset();
  vi.stubGlobal("fetch", request);
  vi.stubGlobal("localStorage", {
    getItem: (key: string) => store[key] ?? null,
    setItem: (key: string, value: string) => { store[key] = value; },
    removeItem: (key: string) => { delete store[key]; },
  });
});
afterEach(() => { vi.unstubAllGlobals(); vi.restoreAllMocks(); });

describe("bootstrap memory", () => {
  it("completes a workspace-only sign-in when domain enrollment adds the workspace", async () => {
    const memory = await load();
    const workspace = { id: 1, active: true, is_personal: false };
    request.mockResolvedValueOnce(response({ data: [], workspace_only: true }))
      .mockResolvedValueOnce(response({ onboarding_eligible: true, personal_org: { state: "pending" } }))
      .mockResolvedValueOnce(response({ data: [workspace], workspace_only: true }));
    await expect(memory.bootstrapLogin("new-workspace-member"))
      .resolves.toEqual({ activeOrganizationChanged: true });
    expect(request.mock.calls.map(([url]) => url)).toEqual([
      "/v1/me/organizations", "/v1/me/bootstrap", "/v1/me/organizations",
    ]);
  });

  it("remembers a clean bootstrap for its identity and adopts it for a refreshed token", async () => {
    const memory = await load();
    request.mockResolvedValueOnce(response({ data: [personal] }))
      .mockResolvedValueOnce(response({ personal_org: { state: "active", organization_id: 7 } }))
      .mockResolvedValueOnce(response({ data: [personal] }));
    await memory.bootstrapLogin("first");
    memory.rememberBootstrap("42", "first", 1_000);

    const reloaded = await load();
    expect(reloaded.hasCompletedBootstrap("refreshed")).toBe(false);
    const recalled = reloaded.recallBootstrap("42", 1_000 + 60_000);
    expect(recalled).toEqual({ warning: null, excluded: false });
    reloaded.adoptBootstrap("refreshed", recalled!);
    expect(reloaded.hasCompletedBootstrap("refreshed")).toBe(true);
    expect(reloaded.bootstrapWarning("refreshed")).toBeNull();
    expect(reloaded.isExcludedBootstrap("refreshed")).toBe(false);
  });

  it("never answers for another identity, after the window, or after being forgotten", async () => {
    const memory = await load();
    request.mockResolvedValueOnce(response({ data: [personal] }))
      .mockResolvedValueOnce(response({ personal_org: { state: "active", organization_id: 7 } }))
      .mockResolvedValueOnce(response({ data: [personal] }));
    await memory.bootstrapLogin("session");
    memory.rememberBootstrap("42", "session", 1_000);
    expect(memory.recallBootstrap("43", 2_000)).toBeNull();
    expect(memory.recallBootstrap("42", 1_000 + memory.BOOTSTRAP_MEMORY_TTL_MS)).toBeNull();
    expect(memory.recallBootstrap("42", 500)).toBeNull();
    expect(memory.recallBootstrap("42", 2_000)).not.toBeNull();
    memory.forgetBootstrap();
    expect(memory.recallBootstrap("42", 2_000)).toBeNull();
  });

  it("keeps the stable not-eligible answer but not a recovery warning", async () => {
    const memory = await load();
    request.mockResolvedValueOnce(response({ data: [] }))
      .mockResolvedValueOnce(response({ onboarding_eligible: false }));
    await memory.bootstrapLogin("excluded");
    memory.rememberBootstrap("42", "excluded", 1_000);
    expect(memory.recallBootstrap("42", 2_000)).toEqual({ warning: expect.stringContaining("not eligible"), excluded: true });

    memory.forgetBootstrap();
    request.mockReset()
      .mockResolvedValueOnce(response({ data: [personal] }))
      .mockResolvedValueOnce(response({ personal_org: { state: "failed" } }))
      .mockResolvedValueOnce(response({ data: [personal] }));
    const result = await memory.bootstrapLogin("failed");
    expect(result.warning).toBeTruthy();
    memory.rememberBootstrap("42", "failed", 1_000);
    expect(memory.recallBootstrap("42", 2_000)).toBeNull();
  });

  it("does not slide the window forward for an adopted outcome", async () => {
    const memory = await load();
    request.mockResolvedValueOnce(response({ data: [personal] }))
      .mockResolvedValueOnce(response({ personal_org: { state: "active", organization_id: 7 } }))
      .mockResolvedValueOnce(response({ data: [personal] }));
    await memory.bootstrapLogin("ran");
    memory.rememberBootstrap("42", "ran", 1_000);
    const later = await load();
    later.adoptBootstrap("adopted", later.recallBootstrap("42", 2_000)!);
    later.rememberBootstrap("42", "adopted", 1_000 + memory.BOOTSTRAP_MEMORY_TTL_MS - 1);
    expect(later.recallBootstrap("42", 1_000 + memory.BOOTSTRAP_MEMORY_TTL_MS)).toBeNull();
  });

  it("does not remember a token whose bootstrap never completed", async () => {
    const memory = await load();
    memory.rememberBootstrap("42", "never-ran", 1_000);
    expect(memory.recallBootstrap("42", 2_000)).toBeNull();
  });

  it("uses known memberships instead of re-reading them and hands them back", async () => {
    const memory = await load();
    request.mockResolvedValueOnce(response({ personal_org: { state: "active", organization_id: 7 } }));
    await expect(memory.bootstrapLogin("known", { knownOrganizations: [personal as never], previousOrganizationId: 7 }))
      .resolves.toEqual({ activeOrganizationChanged: false, organizations: [personal] });
    expect(request.mock.calls.map(([url]) => url)).toEqual(["/v1/me/bootstrap"]);
  });

  it("re-reads memberships the known list cannot vouch for", async () => {
    const memory = await load();
    const shared = { id: 9, active: true };
    // Provisioning just finished after a pending answer: the known list predates it.
    request.mockResolvedValueOnce(response({ active_organization_id: 9 }))
      .mockResolvedValueOnce(response({ personal_org: { state: "pending" } }))
      .mockResolvedValueOnce(response({ personal_org: { state: "active", organization_id: 7 } }))
      .mockResolvedValueOnce(response({ data: [{ ...personal, active: false }, shared] }));
    vi.useFakeTimers();
    const pending = memory.bootstrapLogin("pending", { knownOrganizations: [shared as never] });
    await vi.runAllTimersAsync();
    await expect(pending).resolves.toEqual({ activeOrganizationChanged: false, organizations: [{ ...personal, active: false }, shared] });
    vi.useRealTimers();
    expect(request.mock.calls.map(([url]) => url)).toEqual(["/v1/me/active-organization", "/v1/me/bootstrap", "/v1/me/bootstrap", "/v1/me/organizations"]);
  });

  it("re-reads after a pending answer even when the known list has the personal organization", async () => {
    const memory = await load();
    const enrolled = { id: 11, active: false };
    request.mockResolvedValueOnce(response({ personal_org: { state: "pending" } }))
      .mockResolvedValueOnce(response({ personal_org: { state: "active", organization_id: 7 } }))
      .mockResolvedValueOnce(response({ data: [personal, enrolled] }));
    vi.useFakeTimers();
    const pending = memory.bootstrapLogin("enrolled", { knownOrganizations: [personal as never] });
    await vi.runAllTimersAsync();
    await expect(pending).resolves.toMatchObject({ organizations: [personal, enrolled] });
    vi.useRealTimers();
    expect(request.mock.calls.map(([url]) => url)).toEqual(["/v1/me/bootstrap", "/v1/me/bootstrap", "/v1/me/organizations"]);
  });

  it("hands nothing back when it changed the selection", async () => {
    const memory = await load();
    const inactivePersonal = { ...personal, active: false };
    request.mockResolvedValueOnce(response({ active_organization_id: 7 }))
      .mockResolvedValueOnce(response({ personal_org: { state: "active", organization_id: 7 } }))
      .mockResolvedValueOnce(response({ data: [inactivePersonal] }))
      .mockResolvedValueOnce(response({ active_organization_id: 7 }));
    const result = await memory.bootstrapLogin("selects", { knownOrganizations: [inactivePersonal as never] });
    expect(result.organizations).toBeUndefined();
    expect(request.mock.calls.map(([url]) => url)).toEqual(["/v1/me/active-organization", "/v1/me/bootstrap", "/v1/me/organizations", "/v1/me/active-organization"]);
  });

  it("still pins an implicit default from known memberships", async () => {
    const memory = await load();
    const shared = { id: 9, active: false };
    request.mockResolvedValueOnce(response({ active_organization_id: 9 }))
      .mockResolvedValueOnce(response({ onboarding_eligible: false }));
    await memory.bootstrapLogin("implicit", { knownOrganizations: [shared as never] });
    expect(request.mock.calls[0]).toEqual(["/v1/me/active-organization", expect.objectContaining({
      method: "PUT", body: JSON.stringify({ organization_id: 9 }),
    })]);
  });
});
