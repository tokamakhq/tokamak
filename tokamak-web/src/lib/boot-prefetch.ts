import { decodeJWT } from "@/lib/oauth";
import { useAuth } from "@/stores/auth-store";
import { useOrganizationStore } from "@/stores/organization-store";
import { useOrgFeaturesStore } from "@/stores/org-features-store";
import { usePlatformRbacStore } from "@/stores/platform-rbac-store";

// Workspace pages read the organization list, the RBAC snapshot and the active
// organization's feature switches before they can render anything scoped.
// Left to the components, those reads start only once the route's code has
// downloaded and rendered, and the organization list waited for the profile
// read as well: three round trips in a row before Home could show its first
// organization-scoped block. Started here — while the route chunks download —
// they are in flight a round trip or more earlier, and the stores' own
// single-flighting makes the components' later calls join them.
//
// Nothing here decides access. Every read is the same request the page would
// make, under the same session, authorized by the gateway as before; the
// root's profile check and the post-login bootstrap are untouched.

const WORKSPACE_PREFIXES = ["/analytics", "/insights", "/activities", "/people", "/agents", "/settings", "/account", "/admin/organization"];

// A token this close to expiry is refreshed at boot (auth-store), so a read
// started now would race the refresh; the components' own reads follow it.
const EXPIRY_MARGIN_MS = 2 * 60 * 1000;

export function wantsWorkspacePrefetch(pathname: string): boolean {
  const path = pathname.replace(/\/+$/, "") || "/";
  return path === "/" || WORKSPACE_PREFIXES.some((prefix) => path === prefix || path.startsWith(`${prefix}/`));
}

function freshToken(token: string, now: number): boolean {
  try {
    const exp = decodeJWT(token).exp;
    return typeof exp === "number" && exp * 1000 - now > EXPIRY_MARGIN_MS;
  } catch {
    return false;
  }
}

/** Starts the signed-in workspace's first reads; returns whether it did. */
export function prefetchSignedInWorkspace(pathname: string, now: number = Date.now()): boolean {
  const auth = useAuth.getState();
  if (!useAuth.persist.hasHydrated() || !auth.isAuthenticated || !auth.accessToken || !auth.user) return false;
  if (!wantsWorkspacePrefetch(pathname) || !freshToken(auth.accessToken, now)) return false;
  void useOrganizationStore.getState().fetchOrganizations();
  void usePlatformRbacStore.getState().loadPlatformAccess();
  void useOrgFeaturesStore.getState().prefetchActive();
  return true;
}
