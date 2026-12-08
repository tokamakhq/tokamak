import { fetchJsonWithAuth } from "@/lib/api-client";

declare const TOKAMAK_API_BASE_URL: string;

// UserOrganization is one organization the signed-in user belongs to, as
// returned by GET /v1/me/organizations. `active` marks the org the gateway
// currently resolves the caller into (users.active_organization_id).
export interface UserOrganization {
  id: number;
  public_id: string;
  name: string;
  slug?: string;
  role?: string;
  active: boolean;
  // True for the organization core provisions for a self-serve personal
  // account (one per user). Every surface that talks about "your
  // organization" says "your account" instead when the active org is one, and
  // the switcher stays hidden while it is the caller's only org. Optional
  // because a gateway that predates personal accounts does not send it.
  is_personal?: boolean;
}

// PersonalOrgBootstrap is what POST /v1/me/bootstrap may say about the
// caller's personal organization: provisioned already, or still being set up.
export interface PersonalOrgBootstrap {
  state: "pending" | "active" | "failed" | "unavailable";
  organization_id?: number;
}

export interface LoginBootstrap {
  onboarding_eligible?: boolean;
  personal_org?: PersonalOrgBootstrap;
}

// CreatedOrganization is the shape POST /v1/organizations returns — the
// caller is granted the new org's owner role as part of creation.
export interface CreatedOrganization {
  id: number;
  public_id: string;
  name: string;
  slug: string;
}

const ME_ORGANIZATIONS = `${TOKAMAK_API_BASE_URL}v1/me/organizations`;
const ME_ACTIVE_ORGANIZATION = `${TOKAMAK_API_BASE_URL}v1/me/active-organization`;
const ORGANIZATIONS = `${TOKAMAK_API_BASE_URL}v1/organizations`;
const ORGANIZATION_LIST_TIMEOUT_MS = 10_000;

function organizationListSignal(signal?: AbortSignal): AbortSignal {
  return AbortSignal.any([AbortSignal.timeout(ORGANIZATION_LIST_TIMEOUT_MS), ...(signal ? [signal] : [])]);
}

export type OrganizationList = { data: UserOrganization[]; workspace_only?: boolean };

export const organizationService = {
  // listMine returns the organizations the caller belongs to.
  listMine: async (signal?: AbortSignal): Promise<OrganizationList> =>
    fetchJsonWithAuth<OrganizationList>(ME_ORGANIZATIONS, { signal: organizationListSignal(signal) }),

  // setActive points the caller's active organization at organizationId. The
  // backend validates membership (403 if not a member).
  setActive: async (
    organizationId: number,
  ): Promise<{ active_organization_id: number }> =>
    fetchJsonWithAuth<{ active_organization_id: number }>(
      ME_ACTIVE_ORGANIZATION,
      {
        method: "PUT",
        body: JSON.stringify({ organization_id: organizationId }),
      },
    ),

  // create lets any authenticated user create a brand-new organization
  // (POST /v1/organizations, no admin permission required). template
  // selects the built-in feature preset; omit for the "full_workspace"
  // default.
  create: async (
    name: string,
    template?: "full_workspace" | "api_only",
  ): Promise<CreatedOrganization> => {
    const resp = await fetchJsonWithAuth<{ data: CreatedOrganization }>(
      ORGANIZATIONS,
      {
        method: "POST",
        body: JSON.stringify({ name, template }),
      },
    );
    return resp.data;
  },
};
