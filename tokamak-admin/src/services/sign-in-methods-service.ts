import { fetchJsonWithAuth } from "@/lib/api-client";
import { notifyAdminWriteOccurred } from "@/stores/admin-store";

// Sign-in methods — the typed surface at /v1/admin/sign-in-methods, gated by
// admin.settings.manage.
//
// How people sign in is held in two services: core owns which provider buttons
// (Google, Microsoft) are drawn, and tokamak-auth owns the email methods and
// self sign-up and enforces them on every request. This endpoint hides that
// split: one read returns every method with whether it is on, whether the
// deployment can serve it, and why not; one write changes any subset of them.
//
// Env stays the default and the deployment's configuration stays the ceiling,
// so a method whose Keycloak client, SMTP or secret is missing comes back
// `available: false` and cannot be turned on here.

declare const TOKAMAK_API_BASE_URL: string;

const BASE = `${TOKAMAK_API_BASE_URL}v1/admin/sign-in-methods`;

export type SignInMethodId = "google" | "microsoft" | "password" | "email_code" | "self_signup";

export interface SignInMethod {
  id: SignInMethodId;
  label: string;
  /** "identity_provider" is a Keycloak-brokered button; "tokamak" is served by
   * tokamak-auth itself. */
  kind: "identity_provider" | "tokamak";
  enabled: boolean;
  /** Whether the switch can be turned on here. */
  available: boolean;
  /** What is missing, when it is not available. */
  reason?: string;
  /** "console" when an admin override is in force, "env" when the deployment's
   * own setting is. */
  source: "console" | "env";
  default_enabled: boolean;
  note?: string;
}

export interface SignInMethodsResponse {
  methods: SignInMethod[];
  self_signup: SignInMethod;
  /** False when the auth service did not answer; its methods are then shown
   * as unavailable rather than guessed. */
  auth_reachable: boolean;
  /** A save applies without a restart. */
  hot: boolean;
}

/** A partial update: only the named switches change. */
export type SignInMethodsPatch = Partial<Record<SignInMethodId, boolean>>;

export const signInMethodsService = {
  get: () => fetchJsonWithAuth<SignInMethodsResponse>(BASE),

  async update(patch: SignInMethodsPatch): Promise<SignInMethodsResponse> {
    const result = await fetchJsonWithAuth<SignInMethodsResponse>(BASE, {
      method: "PUT",
      body: JSON.stringify(patch),
    });
    notifyAdminWriteOccurred();
    return result;
  },

  /** Removes every override, so each switch returns to the deployment's own
   * setting. */
  async reset(): Promise<SignInMethodsResponse> {
    const result = await fetchJsonWithAuth<SignInMethodsResponse>(`${BASE}/override`, {
      method: "DELETE",
    });
    notifyAdminWriteOccurred();
    return result;
  },
};
