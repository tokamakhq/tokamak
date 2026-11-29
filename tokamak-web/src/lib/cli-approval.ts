/** A browser's active organization is deliberately not an approval input. */
export function approvalOrganization(
  organizations: readonly { id: number }[],
  requested?: number,
): number | undefined {
  if (requested) {
    if (!organizations.some((org) => org.id === requested)) {
      throw new Error("This account does not belong to the requested organization. Sign in with the correct account.");
    }
    return requested;
  }
  return organizations.length === 1 ? organizations[0].id : undefined;
}

export function installationKey(
  keys: readonly ApiKey[],
  installationId?: string,
  organizationId?: number,
  now = Date.now(),
): ApiKey | undefined {
  if (!installationId || !organizationId) return undefined;
  return keys.find((key) => key.source === "cli"
    && key.installation_id === installationId
    && key.organization_id === organizationId
    && !key.revoked_at
    && (!key.expires_at || new Date(key.expires_at).getTime() > now));
}
