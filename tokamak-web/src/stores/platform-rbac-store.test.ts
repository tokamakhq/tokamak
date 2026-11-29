import { beforeEach, describe, expect, it, vi } from "vitest";

// Mock the service the store depends on so importing the store does not pull
// the real rbac-service (and its transitive graph) into the test.
const myPermissions = vi.fn();
vi.mock("@/services/rbac-service", () => ({
  rbacService: {
    myPermissions: () => myPermissions(),
  },
}));

import {
  PlatformPermissions,
  orgPermissionOf,
  usePlatformRbacStore,
} from "./platform-rbac-store";

// snapshot builds the /v1/me/permissions payload shape the store reads: one
// assignment per (scope, role) and a permission bucket keyed "scopeKind:id".
function snapshot(
  role: string | null,
  permissions: string[],
  scopeKind: "platform" | "org" = "org",
) {
  return {
    user_id: 1,
    is_api_key: false,
    assignments: role
      ? [{ ScopeKind: scopeKind, ScopeID: 1, RoleName: role }]
      : [],
    permissions: {
      [`${scopeKind}:1`]: Object.fromEntries(permissions.map((p) => [p, true])),
    },
    loaded_at: "2026-01-01T00:00:00Z",
    version: 1,
  };
}

beforeEach(() => {
  myPermissions.mockReset();
  usePlatformRbacStore.getState().reset();
});

describe("PlatformPermissions constants", () => {
  it("exposes the org-scoped management permissions as org.*.manage", () => {
    expect(PlatformPermissions.OrgModels).toBe("org.models.manage");
  });

  it("keeps the matching platform admin.* permissions", () => {
    expect(PlatformPermissions.AdminModels).toBe("admin.models.manage");
  });

  it("carries no team-scoped permission after the team tier was removed", () => {
    for (const value of Object.values(PlatformPermissions)) {
      expect(value).not.toMatch(/team/);
    }
  });
});

describe("usePlatformRbacStore.loadPlatformAccess", () => {
  it("populates role + permissions from the RBAC snapshot", async () => {
    myPermissions.mockResolvedValue(
      snapshot("admin", ["org.models.manage", "admin.users.manage"]),
    );

    await usePlatformRbacStore.getState().loadPlatformAccess(true);

    const state = usePlatformRbacStore.getState();
    expect(state.role).toBe("admin");
    expect(state.hasPermission("org.models.manage")).toBe(true);
    expect(state.hasPermission("admin.users.manage")).toBe(true);
    expect(state.hasPermission("org.billing.manage")).toBe(false);
    expect(state.lastError).toBeNull();
  });

  it("maps an org owner onto the admin role", async () => {
    myPermissions.mockResolvedValue(snapshot("owner", []));

    await usePlatformRbacStore.getState().loadPlatformAccess(true);

    expect(usePlatformRbacStore.getState().role).toBe("admin");
  });

  it("keeps the strongest role when several are assigned", async () => {
    myPermissions.mockResolvedValue({
      ...snapshot("member", []),
      assignments: [
        { ScopeKind: "org", ScopeID: 1, RoleName: "member" },
        { ScopeKind: "platform", ScopeID: null, RoleName: "admin" },
      ],
    });

    await usePlatformRbacStore.getState().loadPlatformAccess(true);

    expect(usePlatformRbacStore.getState().role).toBe("admin");
  });

  // manager was retired at every scope by the schema. A snapshot
  // cannot contain it any more, but a stale client or a replayed fixture can,
  // and the store must not resolve a role it no longer models. Unranked names
  // contribute nothing rather than being mapped to their nearest neighbour.
  it("ignores the retired manager role rather than ranking it", async () => {
    myPermissions.mockResolvedValue({
      ...snapshot("member", []),
      assignments: [
        { ScopeKind: "platform", ScopeID: null, RoleName: "manager" },
      ],
    });

    await usePlatformRbacStore.getState().loadPlatformAccess(true);

    expect(usePlatformRbacStore.getState().role).toBeNull();
  });

  it("clears role + records the error when the request fails", async () => {
    myPermissions.mockRejectedValue(new Error("boom"));

    await usePlatformRbacStore.getState().loadPlatformAccess(true);

    const state = usePlatformRbacStore.getState();
    expect(state.role).toBeNull();
    expect(state.permissions.size).toBe(0);
    expect(state.lastError).toBe("boom");
  });

  it("caches within the TTL: a second non-forced call does not refetch", async () => {
    myPermissions.mockResolvedValue(snapshot("member", []));

    await usePlatformRbacStore.getState().loadPlatformAccess(true);
    await usePlatformRbacStore.getState().loadPlatformAccess(); // within TTL, not forced

    expect(myPermissions).toHaveBeenCalledTimes(1);
  });

  it("force=true refetches even within the TTL", async () => {
    myPermissions.mockResolvedValue(snapshot("admin", []));

    await usePlatformRbacStore.getState().loadPlatformAccess(true);
    await usePlatformRbacStore.getState().loadPlatformAccess(true);

    expect(myPermissions).toHaveBeenCalledTimes(2);
  });

  it("tolerates a snapshot with no permission buckets", async () => {
    myPermissions.mockResolvedValue({
      user_id: 1,
      is_api_key: false,
      assignments: [{ ScopeKind: "org", ScopeID: 1, RoleName: "member" }],
      loaded_at: "2026-01-01T00:00:00Z",
      version: 1,
    });

    await usePlatformRbacStore.getState().loadPlatformAccess(true);

    const state = usePlatformRbacStore.getState();
    expect(state.role).toBe("member");
    expect(state.permissions.size).toBe(0);
  });
});

// ── Org-scoped checks ───────────────────────────────────────────────────────
//
// The flattened `permissions` set is right for nav visibility — the backend
// re-authorizes every call, so the worst case is a tab that answers 403 — and
// WRONG for a control claiming a capability in a specific organization.

describe("scopedPermissions", () => {
  // THE SHIPPED SELECTOR, not a copy of it. The hook cannot be called outside
  // React, so `useOrgPermission`'s rule is exported as a plain function and
  // called here — a test that reimplements the rule passes just as happily
  // against a regression to the flattened set, because it is testing itself.
  function orgHas(name: string, orgId: number | null): boolean {
    return orgPermissionOf(usePlatformRbacStore.getState(), name, orgId);
  }

  it("keeps each organization's grants apart", async () => {
    myPermissions.mockResolvedValue({
      user_id: 1,
      is_api_key: false,
      assignments: [],
      permissions: {
        "org:1": { "org.billing.manage": true },
        "org:2": { "org.billing.view": true },
      },
      loaded_at: "2026-01-01T00:00:00Z",
      version: 1,
    });
    await usePlatformRbacStore.getState().loadPlatformAccess();

    expect(orgHas("org.billing.manage", 1)).toBe(true);
    // The same grant must NOT enable the purchase control in another org,
    // where the gateway would refuse the write.
    expect(orgHas("org.billing.manage", 2)).toBe(false);
    // …while the flattened view still sees it, which is why the flattened view
    // is not what a write control asks.
    expect(usePlatformRbacStore.getState().permissions.has("org.billing.manage")).toBe(true);
  });

  it("does not count a platform grant as tenant authority", async () => {
    myPermissions.mockResolvedValue({
      user_id: 1,
      is_api_key: false,
      assignments: [],
      permissions: { "platform:": { "org.billing.manage": true } },
      loaded_at: "2026-01-01T00:00:00Z",
      version: 1,
    });
    await usePlatformRbacStore.getState().loadPlatformAccess();

    expect(orgHas("org.billing.manage", 99)).toBe(false);
  });

  it("fails closed before the snapshot has loaded", () => {
    // A button that appears a moment late is a far smaller problem than one
    // promising something the backend will refuse.
    expect(orgHas("org.billing.manage", 1)).toBe(false);
    expect(orgHas("org.billing.manage", null)).toBe(false);
  });

  it("is cleared when a load fails", async () => {
    myPermissions.mockResolvedValueOnce({
      user_id: 1,
      is_api_key: false,
      assignments: [],
      permissions: { "org:1": { "org.billing.manage": true } },
      loaded_at: "2026-01-01T00:00:00Z",
      version: 1,
    });
    await usePlatformRbacStore.getState().loadPlatformAccess();
    expect(orgHas("org.billing.manage", 1)).toBe(true);

    myPermissions.mockRejectedValueOnce(new Error("boom"));
    await usePlatformRbacStore.getState().loadPlatformAccess(true);
    expect(orgHas("org.billing.manage", 1)).toBe(false);
  });
});

describe("usePlatformRbacStore.reset", () => {
  it("returns the store to its empty state", async () => {
    myPermissions.mockResolvedValue(snapshot("admin", ["org.models.manage"]));
    await usePlatformRbacStore.getState().loadPlatformAccess(true);

    usePlatformRbacStore.getState().reset();

    const state = usePlatformRbacStore.getState();
    expect(state.role).toBeNull();
    expect(state.permissions.size).toBe(0);
    expect(state.lastCheckedAt).toBeNull();
  });
});


describe("permission request lifecycle", () => {
  it("waits for the same in-flight snapshot for concurrent route loaders", async () => {
    let resolve!: (value: ReturnType<typeof snapshot>) => void;
    myPermissions.mockReturnValue(new Promise((r) => { resolve = r; }));
    const first = usePlatformRbacStore.getState().loadPlatformAccess();
    let done = false;
    const second = usePlatformRbacStore.getState().loadPlatformAccess().then(() => { done = true; });
    await Promise.resolve();
    expect(done).toBe(false);
    resolve(snapshot("admin", ["org.admin"]));
    await Promise.all([first, second]);
    expect(myPermissions).toHaveBeenCalledTimes(1);
    expect(orgPermissionOf(usePlatformRbacStore.getState(), "org.admin", 1)).toBe(true);
  });
  it("discards an old identity's late snapshot after reset", async () => {
    let resolve!: (value: ReturnType<typeof snapshot>) => void;
    myPermissions.mockReturnValueOnce(new Promise((r) => { resolve = r; }));
    const old = usePlatformRbacStore.getState().loadPlatformAccess();
    usePlatformRbacStore.getState().reset();
    myPermissions.mockResolvedValueOnce(snapshot("member", []));
    await usePlatformRbacStore.getState().loadPlatformAccess();
    resolve(snapshot("admin", ["org.admin"]));
    await old;
    expect(orgPermissionOf(usePlatformRbacStore.getState(), "org.admin", 1)).toBe(false);
    expect(usePlatformRbacStore.getState().role).toBe("member");
  });
});
