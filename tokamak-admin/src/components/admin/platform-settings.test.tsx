import { afterEach, describe, expect, it, vi } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";
import { rbacService, type RBACSnapshot } from "@/services/rbac-service";
import { settingsAccess, usePlatformRbacStore } from "@/stores/platform-rbac-store";
import { PlatformSettings } from "./platform-settings";

const ownerSnapshot: RBACSnapshot = {
  user_id: 23,
  is_api_key: false,
  assignments: [],
  permissions: { "platform:": { "admin.settings.manage": true } },
  loaded_at: "2026-10-13T00:00:00Z",
  version: 1,
};

afterEach(() => {
  vi.restoreAllMocks();
  usePlatformRbacStore.getState().reset();
});

describe("platform settings access gate", () => {
  it("loads platform access so a platform owner holds admin.settings.manage", async () => {
    const fetch = vi.spyOn(rbacService, "myPermissions").mockResolvedValue(ownerSnapshot);
    await usePlatformRbacStore.getState().loadPlatformAccess();
    expect(fetch).toHaveBeenCalledOnce();
    expect(usePlatformRbacStore.getState().hasPermission("admin.settings.manage")).toBe(true);
  });

  it("shows a loading state, not a refusal, before access has been checked", () => {
    const html = renderToStaticMarkup(<PlatformSettings />);
    expect(html).toContain("Loading permissions");
    expect(html).not.toContain("permission is required");
  });

  it("allows a caller whose loaded access holds the permission", () => {
    expect(
      settingsAccess({
        permissions: new Set(["admin.settings.manage"]),
        lastCheckedAt: Date.now(),
        lastError: null,
      }),
    ).toBe("allowed");
  });

  it("refuses only when loaded access lacks the permission", () => {
    expect(
      settingsAccess({ permissions: new Set(), lastCheckedAt: Date.now(), lastError: null }),
    ).toBe("denied");
    expect(settingsAccess({ permissions: new Set(), lastCheckedAt: null, lastError: null })).toBe(
      "loading",
    );
  });

  it("reports a failed permission load instead of a refusal", () => {
    expect(
      settingsAccess({ permissions: new Set(), lastCheckedAt: Date.now(), lastError: "HTTP 503" }),
    ).toBe("error");
  });
});
