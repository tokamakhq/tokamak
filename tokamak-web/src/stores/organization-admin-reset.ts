// Identity-change hook for the organization store.
//
// Impersonation swaps who the caller IS without a page load, so every cache
// keyed to the previous identity has to be dropped or the new session reads
// the old person's data: the org switcher would list the impersonator's
// organizations, and the Members page would decide "can I edit this" from
// their role rather than the owner's. The admin-status and RBAC caches are
// invalidated the same way.
//
// It lives in its own module because the auth store cannot import the
// organization store directly — the organization service reads the access
// token from the auth store, so the dependency would be circular.
import { useAdminStore } from "@/stores/admin-store";
import { useOrganizationStore } from "@/stores/organization-store";
import { usePlatformRbacStore } from "@/stores/platform-rbac-store";
import { useMcpStore } from "@/stores/mcp-store";
import { useMcpOrganizationStore } from "@/stores/mcp-organization-store";
import { useMcpActivityStore } from "@/stores/mcp-activity-store";
import { forgetBootstrap } from "@/lib/post-login";

export function resetIdentityScopedStores(): void {
	useMcpActivityStore.getState().reset();
  useMcpStore.getState().reset();
  useMcpOrganizationStore.getState().reset();
  useOrganizationStore.getState().reset();
  useAdminStore.getState().clearAdminStatus();
  usePlatformRbacStore.getState().reset();
  // The remembered post-login bootstrap belongs to the previous identity.
  forgetBootstrap();
}
