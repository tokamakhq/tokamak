import type { OrganizationDomain, SSOConnection, SSOInput, SSOProtocol } from "@/services/admin-service";

// Pure helpers for the single sign-on panel, unit tested without rendering.

export interface SSODraft {
  protocol: SSOProtocol;
  displayName: string;
  metadataUrl: string;
  clientId: string;
  clientSecret: string;
  domains: string[];
  enabled: boolean;
  enforced: boolean;
}

export function draftFrom(connection: SSOConnection | null, verified: string[]): SSODraft {
  if (!connection) {
    return { protocol: "oidc", displayName: "", metadataUrl: "", clientId: "", clientSecret: "", domains: verified.slice(0, 1), enabled: true, enforced: false };
  }
  return {
    protocol: connection.protocol,
    displayName: connection.display_name,
    metadataUrl: connection.metadata_url,
    clientId: connection.client_id ?? "",
    clientSecret: "",
    domains: connection.domains,
    enabled: connection.enabled,
    enforced: connection.enforced,
  };
}

export function verifiedDomainNames(domains: OrganizationDomain[]): string[] {
  return domains.filter((d) => d.status === "verified").map((d) => d.domain).sort();
}

// validateDraft returns the first problem an admin must fix, or null. The
// server checks the same things; this keeps obvious mistakes off the wire.
export function validateDraft(draft: SSODraft, existing: SSOConnection | null): string | null {
  if (!/^https?:\/\/[^\s/]+/i.test(draft.metadataUrl.trim())) {
    return draft.protocol === "oidc" ? "Enter the provider's OpenID discovery URL." : "Enter the provider's SAML metadata URL.";
  }
  if (draft.protocol === "oidc") {
    if (!draft.clientId.trim()) return "Enter the client ID from your identity provider.";
    const keepsSecret = existing?.protocol === "oidc";
    if (!draft.clientSecret && !keepsSecret) return "Enter the client secret from your identity provider.";
  }
  if (draft.domains.length === 0) return "Choose at least one verified domain.";
  return null;
}

export function toInput(draft: SSODraft): SSOInput {
  const input: SSOInput = {
    protocol: draft.protocol,
    display_name: draft.displayName.trim(),
    metadata_url: draft.metadataUrl.trim(),
    domains: draft.domains,
    enabled: draft.enabled,
    enforced: draft.enforced,
  };
  if (draft.protocol === "oidc") {
    input.client_id = draft.clientId.trim();
    if (draft.clientSecret) input.client_secret = draft.clientSecret;
  }
  return input;
}
