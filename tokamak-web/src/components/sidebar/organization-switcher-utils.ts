import type { UserOrganization } from "@/services/organization-service";

// resolveSelectedOrgId returns the org id (stringified for the Select `value`)
// that should display as selected: the active org when it's present and still
// in the list, otherwise the first org. Returns null when there are no orgs.
// Kept pure (no React/UI imports) so it can be unit-tested without rendering.
export function resolveSelectedOrgId(
  organizations: UserOrganization[],
  activeOrganizationId: number | null,
): string | null {
  if (organizations.length === 0) {
    return null;
  }
  if (
    activeOrganizationId != null &&
    organizations.some((org) => org.id === activeOrganizationId)
  ) {
    return String(activeOrganizationId);
  }
  return String(organizations[0].id);
}

// The context menu also owns Create organization, including personal accounts.
export function showOrganizationSwitcher(_organizations: UserOrganization[]): boolean {
  return true;
}
