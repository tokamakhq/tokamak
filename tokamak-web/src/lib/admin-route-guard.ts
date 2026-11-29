import { redirect } from "@tanstack/react-router";
import { resolveActiveOrganization, useOrganizationStore } from "@/stores/organization-store";
import { orgPermissionOf, PlatformPermissions, usePlatformRbacStore } from "@/stores/platform-rbac-store";
import { useAuth } from "@/stores/auth-store";
import { URL_PARAM } from "@/constants";

/** Where the guard was asked to go: the router's location for the route. */
type GuardLocation = { pathname: string; href?: string };

export async function requireOrgPermissionBeforeLoad(permission: string, location?: GuardLocation): Promise<void> {
  // A signed-out visitor has no permissions to judge: send them to sign in,
  // as every other protected route does, rather than to a permission notice
  // on the landing page — carrying the page they asked for, so signing in
  // returns them to it.
  if (!useAuth.getState().isAuthenticated) {
    const target = location ? (location.href ?? location.pathname) : null;
    if (!target) throw redirect({ to: "/login" as const });
    throw redirect({ href: `/login?${new URLSearchParams({ [URL_PARAM.REDIRECT]: target })}` });
  }
  // Independent reads, so in parallel: awaiting one before starting the other
  // put a full round trip in front of every guarded page's first render.
  await Promise.all([
    useOrganizationStore.getState().fetchOrganizations(),
    usePlatformRbacStore.getState().loadPlatformAccess(),
  ]);
  const { organizations, activeOrganizationId } = useOrganizationStore.getState();
  const active = resolveActiveOrganization(organizations, activeOrganizationId);
  if (active && orgPermissionOf(usePlatformRbacStore.getState(), permission, active.id)) return;
  throw redirect({ to: "/", search: { notice: "permission-required" } });
}

export async function requireOrgAdminBeforeLoad(ctx?: { location?: GuardLocation }): Promise<void> {
  return requireOrgPermissionBeforeLoad(PlatformPermissions.OrgAdmin, ctx?.location);
}

// People (teams, members, invitations) is the member-readable directory. The
// same permission the legacy /admin/organization/members|teams hosts used;
// usage columns and administration are gated separately inside the page.
export async function requirePeopleBeforeLoad(ctx?: { location?: GuardLocation }): Promise<void> {
  return requireOrgPermissionBeforeLoad(PlatformPermissions.OrgMembersView, ctx?.location);
}

// Legacy URL layouts contain both personal and delegated organization pages.
// Authorize the destination, rather than requiring org administration everywhere.
export async function requireCustomerRouteBeforeLoad({ location }: { location: GuardLocation }): Promise<void> {
  const path = location.pathname.replace(/\/+$/, "");
  if (["/admin", "/admin/organization", "/admin/organization/overview", "/admin/organization/api-keys"].includes(path)) return;
  // Providers (BYOK) is readable by every member: without
  // org.providers.manage the page shows which models the organization's keys
  // serve and nothing else, and the gateway authorizes each management call.
  if (path === "/admin/organization/providers") return;
  // MCP is every member's: their own connections (an old consent link
  // forwards to the standalone /mcp/authorize). The organization switch,
  // organization tokens and organization activity show only for org.admin,
  // and auth authorizes each call.
  if (path === "/admin/organization/mcp") return;
  if (["members", "teams"].some((name) => path === `/admin/organization/${name}`)) {
    return requireOrgPermissionBeforeLoad(PlatformPermissions.OrgMembersView, location);
  }
  if (["limits", "analytics", "usage", "activity"].some((name) => path === `/admin/organization/${name}`)) {
    return requireOrgPermissionBeforeLoad(PlatformPermissions.OrgUsageLimits, location);
  }
  if (["general", "settings", "access-control", "reports"].some((name) => path === `/admin/organization/${name}`)) {
    return requireOrgAdminBeforeLoad({ location });
  }
  // Guardrails (/admin/organization/guardrails and its policy editor) gate in
  // the page, like data capture: the page's access check fails closed against
  // the active organization's org.admin and the feature switch, and a cold
  // deep link is not bounced before the permission store has loaded.
  if (path === "/admin/organization/guardrails" || path.startsWith("/admin/organization/guardrails/")) return;
  // Anything else under /admin is not a page of this application: the
  // platform console lives at its own origin and the legacy /admin/members,
  // /admin/models and /admin/platform trees are gone. Let the router answer
  // not-found for every caller rather than sending a member to a permission
  // notice about a page that does not exist while an admin sees "Not Found".
}

export function isPlatformAdminPath(path: string): boolean {
  const normalized = path.replace(/\/+$/, "") || "/";
  return normalized === "/admin" || normalized.startsWith("/admin/platform");
}
