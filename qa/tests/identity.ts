import type { Identity } from './fixtures';

/** A key's nonzero binding wins; sessions can resolve only an active default. */
export function effectiveOrganizationID(identity: Identity | undefined): number | undefined {
  if (identity?.organization_id && identity.organization_id > 0) return identity.organization_id;
  if (identity?.active_organization_id && identity.active_organization_id > 0) return identity.active_organization_id;
  return undefined;
}
