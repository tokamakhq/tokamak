import { ApiError, fetchJsonWithAuth } from "@/lib/api-client";

declare const TOKAMAK_API_BASE_URL: string;

// Redeeming an organization invitation.
//
// Both endpoints are authenticated but NOT org-scoped: the recipient is by
// definition not yet a member of the organization they are joining, so an
// org-scoped gate would refuse exactly the people this exists for. The
// single-use token plus the recipient's own address is the authorization.

const INVITES = `${TOKAMAK_API_BASE_URL}v1/invites`;

export interface InvitePreview {
  email: string;
  role: "admin" | "billing_admin" | "member";
  organization_id: number;
  organization_name: string;
  expires_at?: string;
  teams: { id: number; name: string }[];
  unavailable_team_ids: number[];
  completed: boolean;
}

export interface InviteAcceptance {
  organization_id: number;
  role: string;
  user_id: number;
  unavailable_team_ids: number[];
  completed: boolean;
}

export const inviteService = {
  // preview resolves what the invitation offers without consuming it, so the
  // page can name the organization before the recipient commits.
  preview: async (token: string): Promise<InvitePreview> => {
    try {
      const resp = await fetchJsonWithAuth<{ data: InvitePreview }>(
        `${INVITES}/${encodeURIComponent(token)}`,
      );
      return resp.data;
    } catch (error) {
      if (error instanceof ApiError && error.status === 404) {
        throw new ApiError(404, "This invitation link is unavailable. It may have been revoked. Ask an organization administrator for a new invitation.", error.code);
      }
      throw error;
    }
  },

  accept: async (token: string): Promise<InviteAcceptance> => {
    const resp = await fetchJsonWithAuth<{ data: InviteAcceptance }>(
      `${INVITES}/${encodeURIComponent(token)}/accept`,
      { method: "POST" },
    );
    return resp.data;
  },
};
