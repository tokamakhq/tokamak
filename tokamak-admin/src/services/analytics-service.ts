import { type AnalyticsSource, createHttpAnalyticsSource } from "@tokamak/analytics";

import { fetchJsonWithAuth, fetchWithAuth } from "@/lib/api-client";

declare const TOKAMAK_API_BASE_URL: string;

// Where the analytics Value tab sends a reader who has no outcomes yet.
const VALUE_DOCS =
  "https://github.com/tokamakhq/tokamak/blob/main/tokamak-services/docs/reference/value-outcomes.md";
// The FOCUS export is a file, not JSON: fetch it with the app's credentials and
// hand the body back as a blob for the browser to save.
async function fetchBlobWithAuth(url: string, init?: RequestInit): Promise<Blob> {
  const res = await fetchWithAuth(url, { ...init });
  if (!res.ok) {
    throw new Error(`Export failed (${res.status})`);
  }
  return res.blob();
}

// The platform level of the usage analytics API: every organization, for
// platform operators. This is the only cross-organization surface, and it is
// why the analytics page lives in this console rather than the customer app —
// the Platform -> Organization wall keeps platform standing out of one org's
// internals, but reading across all of them is exactly the platform's job.
//
// Gate: gateway /v1/admin/analytics -> admin.workspace.manage (platform).
// AGGREGATES ONLY: the organization_id filter narrows to one tenant's totals
// and model/provider mix — one row of the by-organization directory with a
// trend — and the surface offers no member dimension and no raw requests.
// Those are a tenant's internals; an operator who needs them impersonates
// that organization's owner and reads its own analytics page.
//
// The cache key carries the operator's identity so a later sign-in as
// somebody else on the same SPA never sees this principal's answers.
export function platformAnalyticsSource(identity: { userId: string | number }): AnalyticsSource {
  return createHttpAnalyticsSource({
    key: `platform:u${identity.userId}`,
    title: "Platform",
    description: "Every organization on this deployment.",
    base: `${TOKAMAK_API_BASE_URL}v1/admin/analytics`,
    fetchJson: fetchJsonWithAuth,
    valueDocsHref: VALUE_DOCS,
    fetchBlob: fetchBlobWithAuth,
    dimensions: ["workload_class", "tag", "organization", "model", "provider"],
    filterKeys: ["organizationId", "model", "provider", "tag"],
    supportsRequests: false,
    supportsCostToServe: true,
  });
}
