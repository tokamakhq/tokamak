import { fetchJsonWithAuth } from "@/lib/api-client";

declare const TOKAMAK_API_BASE_URL: string;

export interface CliLoginSessionInfo {
  user_code: string;
  client_name: string;
  installation_id?: string;
  organization_id?: number;
  /** Team the CLI pre-declared with `--team`, if any. 0 means none. */
  default_team_id?: number;
  status: string;
  created_at: string;
  expires_at: string;
}

/**
 * Resolve the pending CLI login session behind a human approval code.
 * Settled or expired codes surface as a 404 ApiError.
 */
export async function lookupCliLoginSession(
  userCode: string,
): Promise<CliLoginSessionInfo> {
  const params = new URLSearchParams({ user_code: userCode });
  return fetchJsonWithAuth<CliLoginSessionInfo>(
    `${TOKAMAK_API_BASE_URL}auth/cli/sessions/lookup?${params.toString()}`,
  );
}

/**
 * Approve or deny a pending CLI login request as the signed-in user.
 * Approval lets the CLI's next poll mint an API key for this account.
 */
export async function decideCliLoginSession(
  userCode: string,
  approve: boolean,
  organizationId?: number,
  replaceKeyId?: string,
  defaultTeamId?: number,
): Promise<{ status: string }> {
  return fetchJsonWithAuth<{ status: string }>(
    `${TOKAMAK_API_BASE_URL}auth/cli/sessions/approve`,
    {
      method: "POST",
      body: JSON.stringify({ user_code: userCode, approve, organization_id: organizationId, replace_key_id: replaceKeyId, default_team_id: defaultTeamId }),
    },
  );
}
