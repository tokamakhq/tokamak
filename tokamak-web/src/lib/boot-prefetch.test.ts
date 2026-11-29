import { beforeEach, expect, it, vi } from "vitest";

const fetchOrganizations = vi.fn();
const loadPlatformAccess = vi.fn();
const prefetchActive = vi.fn();
let authState: Record<string, unknown> = {};
let hydrated = true;

vi.mock("@/stores/auth-store", () => ({
  useAuth: Object.assign(() => undefined, {
    getState: () => authState,
    persist: { hasHydrated: () => hydrated },
  }),
}));
vi.mock("@/stores/organization-store", () => ({ useOrganizationStore: { getState: () => ({ fetchOrganizations }) } }));
vi.mock("@/stores/platform-rbac-store", () => ({ usePlatformRbacStore: { getState: () => ({ loadPlatformAccess }) } }));
vi.mock("@/stores/org-features-store", () => ({ useOrgFeaturesStore: { getState: () => ({ prefetchActive }) } }));

import { prefetchSignedInWorkspace, wantsWorkspacePrefetch } from "./boot-prefetch";

const NOW = 1_800_000_000_000;
const b64 = (o: unknown) => btoa(JSON.stringify(o)).replace(/=+$/, "").replace(/\+/g, "-").replace(/\//g, "_");
const token = (expSeconds: number) => `${b64({ alg: "RS256" })}.${b64({ sub: "42", exp: expSeconds })}.sig`;

beforeEach(() => {
  vi.clearAllMocks();
  hydrated = true;
  authState = { isAuthenticated: true, accessToken: token(NOW / 1000 + 3600), user: { id: "42" } };
});

it("starts the workspace reads for a signed-in session on a workspace page", () => {
  expect(prefetchSignedInWorkspace("/", NOW)).toBe(true);
  expect(fetchOrganizations).toHaveBeenCalledTimes(1);
  expect(loadPlatformAccess).toHaveBeenCalledTimes(1);
  expect(prefetchActive).toHaveBeenCalledTimes(1);
});

it("does nothing when signed out, unhydrated or on a page that is not the workspace", () => {
  authState = { isAuthenticated: false, accessToken: null, user: null };
  expect(prefetchSignedInWorkspace("/", NOW)).toBe(false);
  authState = { isAuthenticated: true, accessToken: token(NOW / 1000 + 3600), user: { id: "42" } };
  hydrated = false;
  expect(prefetchSignedInWorkspace("/", NOW)).toBe(false);
  hydrated = true;
  for (const path of ["/login", "/auth/callback", "/invites/abc", "/cli/authorize", "/organizations/create", "/admin/platform"]) {
    expect(prefetchSignedInWorkspace(path, NOW)).toBe(false);
  }
  expect(fetchOrganizations).not.toHaveBeenCalled();
});

it("leaves an expiring or unreadable token to the refresh path", () => {
  authState = { ...authState, accessToken: token(NOW / 1000 + 60) };
  expect(prefetchSignedInWorkspace("/", NOW)).toBe(false);
  authState = { ...authState, accessToken: "opaque" };
  expect(prefetchSignedInWorkspace("/", NOW)).toBe(false);
  expect(fetchOrganizations).not.toHaveBeenCalled();
});

it("covers the workspace pages and nothing that merely shares a prefix", () => {
  for (const path of ["/", "/people", "/people/teams", "/settings/billing", "/analytics", "/insights", "/admin/organization/limits", "/account/api-keys/"]) {
    expect(wantsWorkspacePrefetch(path)).toBe(true);
  }
  for (const path of ["/peoples", "/login", "/admin", "/admin/platform/x", "/design-system"]) {
    expect(wantsWorkspacePrefetch(path)).toBe(false);
  }
});
