import { fetchJsonWithAuth, fetchJsonWithAuthShared, fetchWithAuth } from "@/lib/api-client";
import { notifyAdminWriteOccurred } from "@/stores/admin-store";

declare const TOKAMAK_API_BASE_URL: string;

function buildQueryString(params: Record<string, unknown>): string {
  const query = new URLSearchParams();
  Object.entries(params).forEach(([key, value]) => {
    if (value !== undefined && value !== null && value !== "") {
      query.append(key, String(value));
    }
  });
  const queryString = query.toString();
  return queryString ? `?${queryString}` : "";
}

// ============================================================================
// User Management
// ============================================================================

export const userManagementService = {
  getMe: async (): Promise<UserProfile> => {
    // Shared: the shell's access check and the sidebar's admin/internal
    // checks all ask at boot; one request answers them.
    return fetchJsonWithAuthShared<UserProfile>(`${TOKAMAK_API_BASE_URL}auth/me`);
  },

  listUsers: async (params?: {
    limit?: number;
    offset?: number;
    search?: string;
    enabled?: boolean;
    ids?: number[];
  }): Promise<ListResponse<UserProfile>> => {
    const { ids, ...rest } = params ?? {};
    const baseQuery = Object.keys(rest).length ? buildQueryString(rest) : "";
    let query = baseQuery;
    if (ids && ids.length > 0) {
      const sep = query.startsWith("?") ? "&" : "?";
      query = `${query}${sep}ids=${ids.join(",")}`;
    }
    return fetchJsonWithAuth<ListResponse<UserProfile>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/users${query}`,
    );
  },

  createUser: async (data: {
    email: string;
    username: string;
    first_name?: string;
    last_name?: string;
    enabled?: boolean;
  }): Promise<UserProfile> => {
    return fetchJsonWithAuth<UserProfile>(`${TOKAMAK_API_BASE_URL}v1/admin/users`, {
      method: "POST",
      body: JSON.stringify(data),
    });
  },

  getUser: async (userId: string): Promise<UserProfile> => {
    return fetchJsonWithAuth<UserProfile>(
      `${TOKAMAK_API_BASE_URL}v1/admin/users/${userId}`,
    );
  },

  updateUser: async (
    userId: string,
    data: Partial<UserProfile>,
  ): Promise<UserProfile> => {
    return fetchJsonWithAuth<UserProfile>(
      `${TOKAMAK_API_BASE_URL}v1/admin/users/${userId}`,
      {
        method: "PATCH",
        body: JSON.stringify(data),
      },
    );
  },

  deactivateUser: async (userId: string): Promise<void> => {
    return fetchJsonWithAuth<void>(
      `${TOKAMAK_API_BASE_URL}v1/admin/users/${userId}/deactivate`,
      { method: "POST" },
    );
  },

  activateUser: async (userId: string): Promise<void> => {
    return fetchJsonWithAuth<void>(
      `${TOKAMAK_API_BASE_URL}v1/admin/users/${userId}/activate`,
      { method: "POST" },
    );
  },

  // Grant the user a platform-scope admin role through the centralized
  // RBAC engine. Replaces the legacy /v1/admin/users/:id/roles/admin
  // endpoint, which still works but writes through the same engine on
  // the server side. Doing the swap on the client too means the People
  // page is portable to multi-org installs where role ids differ per
  // organization.
  //
  // Side-effect: on success, notifyAdminWriteOccurred() invalidates the
  // admin-status Zustand store on this tab AND broadcasts to every
  // other open tab via the localStorage `storage` event so a freshly
  // demoted admin's UI catches up before the 15s cache TTL.
  assignAdminRole: async (userId: string): Promise<void> => {
    // GET /v1/admin/rbac/roles serializes core's rbac.Role struct, which has
    // no JSON tags, so the wire shape is PascalCase (Name/ScopeKind/ID) — the
    // same contract rbac-service.ts and the RBAC admin UI consume. Match it
    // here; reading r.name/r.scope_kind silently finds nothing.
    type RBACRole = { ID: number; Name: string; ScopeKind: string };
    const rolesResp = await fetchJsonWithAuth<{ data: RBACRole[] }>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/roles?scope_kind=platform`,
    );
    const role = rolesResp?.data?.find(
      (r) => r.Name === "admin" && r.ScopeKind === "platform",
    );
    if (!role) {
      throw new Error(
        "platform admin role not found in the RBAC catalog — ensure the tokamak-auth RBAC catalog seed has been applied",
      );
    }
    const principalId = Number.parseInt(userId, 10);
    if (!Number.isFinite(principalId) || principalId <= 0) {
      throw new Error(`invalid user id: ${userId}`);
    }
    await fetchJsonWithAuth<void>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/assignments`,
      {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          principal_kind: "user",
          principal_id: principalId,
          role_id: role.ID,
          scope_kind: "platform",
          reason: "people page: make platform admin",
        }),
      },
    );
    notifyAdminWriteOccurred();
  },

  // Revoke the user's platform-scope admin assignment by looking up the
  // existing assignment id, then DELETE-ing it. The principal-kind /
  // principal-id query params are required so the server can invalidate
  // the right cached snapshot.
  revokeAdminRole: async (userId: string): Promise<void> => {
    const principalId = Number.parseInt(userId, 10);
    if (!Number.isFinite(principalId) || principalId <= 0) {
      throw new Error(`invalid user id: ${userId}`);
    }
    // Same PascalCase wire contract as assignAdminRole: the assignments
    // endpoint serializes core's rbac.Assignment (no JSON tags), so match
    // ScopeKind/RoleName/ID rather than snake_case.
    type RBACAssignment = {
      ID: number;
      ScopeKind: string;
      RoleName: string;
    };
    const resp = await fetchJsonWithAuth<{ data: RBACAssignment[] }>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/principals/user/${principalId}/assignments`,
    );
    const assignment = resp?.data?.find(
      (a) => a.ScopeKind === "platform" && a.RoleName === "admin",
    );
    if (!assignment) {
      throw new Error("user is not a platform admin");
    }
    await fetchJsonWithAuth<void>(
      `${TOKAMAK_API_BASE_URL}v1/admin/rbac/assignments/${assignment.ID}` +
        `?principal_kind=user&principal_id=${principalId}`,
      { method: "DELETE" },
    );
    notifyAdminWriteOccurred();
  },

  impersonateUser: async (
    email: string,
  ): Promise<{
    access_token: string;
    refresh_token: string;
    expires_in: number;
    token_type: string;
    user: {
      id: string;
      email?: string;
      name?: string;
      username?: string;
      picture?: string;
    };
  }> => {
    return fetchJsonWithAuth(
      `${TOKAMAK_API_BASE_URL}v1/admin/users/impersonate`,
      {
        method: "POST",
        body: JSON.stringify({ email }),
      },
    );
  },

  // Feature flags
  listFeatureFlags: async (): Promise<ListResponse<FeatureFlag>> => {
    return fetchJsonWithAuth<ListResponse<FeatureFlag>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/feature-flags`,
    );
  },

  createFeatureFlag: async (data: {
    key: string;
    name: string;
    description?: string;
  }): Promise<FeatureFlag> => {
    return fetchJsonWithAuth<FeatureFlag>(
      `${TOKAMAK_API_BASE_URL}v1/admin/feature-flags`,
      {
        method: "POST",
        body: JSON.stringify(data),
      },
    );
  },

  updateFeatureFlag: async (
    flagId: string,
    data: Partial<FeatureFlag>,
  ): Promise<FeatureFlag> => {
    return fetchJsonWithAuth<FeatureFlag>(
      `${TOKAMAK_API_BASE_URL}v1/admin/feature-flags/${flagId}`,
      {
        method: "PATCH",
        body: JSON.stringify(data),
      },
    );
  },

  deleteFeatureFlag: async (flagId: string): Promise<void> => {
    return fetchJsonWithAuth<void>(
      `${TOKAMAK_API_BASE_URL}v1/admin/feature-flags/${flagId}`,
      { method: "DELETE" },
    );
  },
};

// ============================================================================
// Provider Management
// ============================================================================

export const providerManagementService = {
  listProviders: async (params?: {
    limit?: number;
    offset?: number;
    kind?: string;
    active?: boolean;
  }): Promise<ListResponse<Provider>> => {
    const query = params ? buildQueryString(params) : "";
    const response = await fetchJsonWithAuth<Provider[] | ListResponse<Provider>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/providers${query}`,
    );
    // Backend may return plain array, transform to ListResponse format
    if (Array.isArray(response)) {
      return { data: response, total: response.length };
    }
    return response;
  },

  getProvider: async (publicId: string): Promise<Provider> => {
    return fetchJsonWithAuth<Provider>(
      `${TOKAMAK_API_BASE_URL}v1/admin/providers/${publicId}`,
    );
  },

  createProvider: async (data: {
    name: string;
    vendor: string;
    category?: string;
    base_url?: string;
    url?: string;
    endpoints?: Endpoint[];
    api_key?: string;
    metadata?: Record<string, string>;
    active?: boolean;
    auto_enable_new_models?: boolean;
    selected_model_ids?: string[];
  }): Promise<Provider> => {
    return fetchJsonWithAuth<Provider>(
      `${TOKAMAK_API_BASE_URL}v1/admin/providers`,
      {
        method: "POST",
        body: JSON.stringify(data),
      },
    );
  },

  previewProviderModels: async (data: {
    name: string;
    vendor: string;
    category?: string;
    base_url?: string;
    url?: string;
    endpoints?: Endpoint[];
    api_key?: string;
    metadata?: Record<string, string>;
    active?: boolean;
  }): Promise<ListResponse<ProviderModelPreview>> => {
    return fetchJsonWithAuth<ListResponse<ProviderModelPreview>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/providers/preview-models`,
      {
        method: "POST",
        body: JSON.stringify(data),
      },
    );
  },

  previewExistingProviderModels: async (
    publicId: string,
  ): Promise<ListResponse<ProviderModelPreview>> => {
    return fetchJsonWithAuth<ListResponse<ProviderModelPreview>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/providers/${publicId}/models/preview`,
      { method: "POST" },
    );
  },

  updateProvider: async (
    publicId: string,
    data: Partial<Provider> & { url?: string; endpoints?: Endpoint[] },
  ): Promise<Provider> => {
    return fetchJsonWithAuth<Provider>(
      `${TOKAMAK_API_BASE_URL}v1/admin/providers/${publicId}`,
      {
        method: "PATCH",
        body: JSON.stringify(data),
      },
    );
  },

  deleteProvider: async (publicId: string): Promise<void> => {
    return fetchJsonWithAuth<void>(
      `${TOKAMAK_API_BASE_URL}v1/admin/providers/${publicId}`,
      { method: "DELETE" },
    );
  },

  syncProviderModels: async (
    publicId: string,
    options:
      | boolean
      | {
          auto_enable_new_models?: boolean;
          selected_model_ids?: string[];
        } = false,
  ): Promise<SyncProviderResponse> => {
    const payload =
      typeof options === "boolean"
        ? { auto_enable_new_models: options }
        : options;
    return fetchJsonWithAuth<SyncProviderResponse>(
      `${TOKAMAK_API_BASE_URL}v1/admin/providers/${publicId}/sync`,
      {
        method: "POST",
        body: JSON.stringify(payload),
      },
    );
  },
};

// ============================================================================
// API Key Management
// ============================================================================

export const apiKeyService = {
  // Without ids: the caller's inventory (system keys only when asked). With
  // ids: just the named keys, system keys included — so a page that needs a
  // few key NAMES never downloads the whole inventory (a production account can
  // hold thousands of expired CLI keys). At most 200 ids per request.
  listApiKeys: async (
    includeSystem = false,
    options: { ids?: string[] } = {},
  ): Promise<ListApiKeysResponse> => {
    const params = new URLSearchParams();
    if (includeSystem) params.set("include_system", "true");
    if (options.ids?.length) params.set("ids", options.ids.join(","));
    const query = params.toString();
    return fetchJsonWithAuth<ListApiKeysResponse>(
      `${TOKAMAK_API_BASE_URL}auth/api-keys${query ? `?${query}` : ""}`,
    );
  },

  createApiKey: async (
    data: CreateApiKeyRequest,
  ): Promise<CreateApiKeyResponse> => {
    return fetchJsonWithAuth<CreateApiKeyResponse>(
      `${TOKAMAK_API_BASE_URL}auth/api-keys`,
      {
        method: "POST",
        body: JSON.stringify(data),
      },
    );
  },

  // POST /auth/api-keys/{id}/bind — the A2b migration path for a key that has
  // no payer.
  //
  // The organization is OPTIONAL here and required by the backend only when it
  // cannot resolve one: omitting it binds to the caller's active org, which is
  // the binding the service would resolve for them anyway. It refuses to guess
  // when that is ambiguous (400 `organization_required`) rather than picking
  // one, because the binding is permanent and decides who pays.
  bindApiKey: async (
    keyId: string,
    organizationId?: number,
  ): Promise<ApiKey> => {
    return fetchJsonWithAuth<ApiKey>(
      // ESCAPED, not interpolated. A key id is server-issued, but building a
      // URL by concatenation makes that an assumption rather than a property —
      // and this one names an endpoint that changes who pays for a key.
      `${TOKAMAK_API_BASE_URL}auth/api-keys/${encodeURIComponent(keyId)}/bind`,
      {
        method: "POST",
        body: JSON.stringify(
          organizationId ? { organization_id: organizationId } : {},
        ),
      },
    );
  },

  deleteApiKey: async (keyId: string): Promise<void> => {
    const response = await fetchWithAuth(
      `${TOKAMAK_API_BASE_URL}auth/api-keys/${keyId}`,
      { method: "DELETE" },
    );
    if (!response.ok) {
      const errorJson = await response.json().catch(() => ({}));
      throw new Error(
        (errorJson as { message?: string }).message || "Failed to revoke API key",
      );
    }
  },

  permanentDeleteApiKey: async (keyId: string): Promise<void> => {
    const response = await fetchWithAuth(
      `${TOKAMAK_API_BASE_URL}auth/api-keys/${keyId}?permanent=true`,
      { method: "DELETE" },
    );
    if (!response.ok) {
      const errorJson = await response.json().catch(() => ({}));
      throw new Error(
        (errorJson as { message?: string }).message ||
          "Failed to delete API key",
      );
    }
  },

  // PUT /auth/api-keys/{id}/agent — the classification-only edit (auth
  // the schema). Owner-only on the server; it changes nothing but the
  // agent columns, and the new assignment applies to requests admitted after
  // the write. The server compares expected_revision and answers 409
  // agent_revision_stale when another client changed it first.
  setAgent: async (
    keyId: string,
    request: SetApiKeyAgentRequest,
  ): Promise<ApiKey> =>
    fetchJsonWithAuth<ApiKey>(
      `${TOKAMAK_API_BASE_URL}auth/api-keys/${encodeURIComponent(keyId)}/agent`,
      { method: "PUT", body: JSON.stringify(request) },
    ),

  // GET /auth/api-keys/agents — the sanitized key→agent projection the Agents
  // page joins to usage. scope=me is the caller's own keys; scope=org needs
  // organization usage authority and names foreign keys/owners only when the
  // caller holds org.admin (can_view_identities). No secrets travel.
  //
  // The default answer lists each group's ACTIVE keys (capped); pass
  // includeInactive to also receive the expired, disabled and revoked keys the
  // caller may see (capped separately). Counts are complete either way.
  listAgentAssignments: async (
    scope: "me" | "org",
    options: { includeInactive?: boolean } = {},
  ): Promise<AgentAssignments> =>
    fetchJsonWithAuth<AgentAssignments>(
      `${TOKAMAK_API_BASE_URL}auth/api-keys/agents?scope=${scope}${options.includeInactive ? "&include_inactive=true" : ""}`,
    ),
};

// AgentAssignments is the wire shape of GET /auth/api-keys/agents.
export interface AgentAssignmentKey {
  id: string;
  name: string;
  kind: "inference" | "management";
  is_system: boolean;
  status: string;
  own: boolean;
  owner_user_id?: number;
  owner_email?: string;
  owner_name?: string;
  default_team_id?: number;
  agent_revision: number;
}

export interface AgentAssignmentGroup {
  // Empty for the Unassigned group.
  agent_id: string;
  agent_type: AgentType | "";
  label: string;
  // Current facts, distinct from historical usage attribution. linked_keys
  // counts ACTIVE keys (able to call); expired, disabled and revoked keys are
  // counted separately, so the four sum to the whole assignment.
  linked_keys: number;
  expired_keys: number;
  disabled_keys: number;
  revoked_keys: number;
  // Distinct owners of the active keys.
  linked_owners: number;
  // The keys the caller may see: active first (at most 100, by name), then —
  // only when requested with includeInactive — inactive ones (at most 100,
  // most recently revoked / disabled / expired first).
  keys: AgentAssignmentKey[];
  // Active visible keys the cap left out.
  keys_omitted: number;
  // Inactive visible keys not in `keys`: all of them unless includeInactive.
  inactive_keys_omitted: number;
}

export interface AgentHistoricalIdentity {
  agent_id: string;
  agent_type: AgentType | "";
  label: string;
  last_assigned_at: string;
}

export interface AgentAssignments {
  scope: "me" | "org";
  organization_id: number;
  can_view_identities: boolean;
  agents: AgentAssignmentGroup[];
  unassigned: AgentAssignmentGroup;
  // Identities that were assigned in the organization at some point but
  // have no current key: a retired agent whose usage rows still exist.
  historical: AgentHistoricalIdentity[];
  catalog: string[];
}

// ============================================================================
// Admin Check
// ============================================================================

export const adminService = {
  // Single source of truth: profile.is_admin is computed server-side
  // by the GetMe handler from JWT realm-role + JWT custom claim +
  // SYSTEM_ADMIN_EMAIL list + the centralized RBAC engine. The legacy
  // `profile.role === "admin"` and `profile.roles.includes("admin")`
  // fallbacks were removed when users.is_admin was dropped — those
  // fields are no longer populated by /auth/me on the post-cutover
  // backend, so checking them lets a stale frontend grant admin to
  // someone the backend would 403.
  checkIsAdmin: async (): Promise<boolean> => {
    try {
      const profile = await userManagementService.getMe();
      return profile.is_admin === true;
    } catch {
      // Auth check failed - user is not admin
      return false;
    }
  },

  checkHasInternalAccess: async (): Promise<boolean> => {
    try {
      const profile = await userManagementService.getMe();
      return profile.has_internal_access === true;
    } catch {
      // Auth check failed - user does not have internal access
      return false;
    }
  },
};

// ============================================================================
// Usage Service
// ============================================================================

export const usageService = {
  getMyUsage: async (
    startDate: string,
    endDate: string,
  ): Promise<UsageResponse> => {
    return fetchJsonWithAuth<UsageResponse>(
      `${TOKAMAK_API_BASE_URL}v1/usage/me?start_date=${startDate}&end_date=${endDate}`,
    );
  },

  getMyDailyUsage: async (
    startDate: string,
    endDate: string,
  ): Promise<DailyAggregate[]> => {
    return fetchJsonWithAuth<DailyAggregate[]>(
      `${TOKAMAK_API_BASE_URL}v1/usage/me/daily?start_date=${startDate}&end_date=${endDate}`,
    );
  },

  // v2 activity: bucketed requests/tokens/cost from the rollups, filterable
  // by granularity, model, provider, and API key.
  getMyActivityUsage: async (query: ActivityQuery): Promise<ActivityPoint[]> => {
    const params = new URLSearchParams({
      start_date: query.startDate,
      end_date: query.endDate,
    });
    if (query.granularity) params.set("granularity", query.granularity);
    if (query.model) params.set("model", query.model);
    if (query.provider) params.set("provider", query.provider);
    if (query.apiKeyId) params.set("api_key_id", query.apiKeyId);
    return fetchJsonWithAuth<ActivityPoint[]>(
      `${TOKAMAK_API_BASE_URL}v1/usage/me/activity?${params.toString()}`,
    );
  },

  // Recent generations, cursor-paginated (newest first).
  listMyRequests: async (query: RequestsQuery): Promise<GenerationPage> => {
    const params = new URLSearchParams();
    if (query.startDate) params.set("start_date", query.startDate);
    if (query.endDate) params.set("end_date", query.endDate);
    if (query.model) params.set("model", query.model);
    if (query.provider) params.set("provider", query.provider);
    if (query.status) params.set("status", query.status);
    if (query.apiKeyId) params.set("api_key_id", query.apiKeyId);
    if (query.limit) params.set("limit", String(query.limit));
    if (query.cursor) params.set("cursor", query.cursor);
    return fetchJsonWithAuth<GenerationPage>(
      `${TOKAMAK_API_BASE_URL}v1/usage/me/requests?${params.toString()}`,
    );
  },

  // Single-generation detail (owner-scoped; 404 for unknown/foreign ids).
  getGeneration: async (requestId: string): Promise<GenerationRow> => {
    const response = await fetchJsonWithAuth<{ data: GenerationRow }>(
      `${TOKAMAK_API_BASE_URL}v1/generation?id=${encodeURIComponent(requestId)}`,
    );
    return response.data;
  },

  // Per-key aggregates for the caller's traffic.
  getMyKeyUsage: async (
    startDate: string,
    endDate: string,
  ): Promise<KeyUsageSummary[]> => {
    return fetchJsonWithAuth<KeyUsageSummary[]>(
      `${TOKAMAK_API_BASE_URL}v1/usage/me/keys?start_date=${startDate}&end_date=${endDate}`,
    );
  },
};
// The platform-wide usage service was removed with the cross-org /usage
// pages. Those answered across every organization — the Platform side of the
// wall — and the same surface ships in the tokamak-admin console. This
// application reads usage only through the org-scoped services in
// usage-limits-service.ts.

// ============================================================================
// Usage Limit Service
// ============================================================================

export const usageLimitService = {
  listPolicies: async (): Promise<UsageLimitPolicy[]> => {
    const response = await fetchJsonWithAuth<{ policies: UsageLimitPolicy[] }>(
      `${TOKAMAK_API_BASE_URL}v1/admin/usage-limits/policies`,
    );
    return response.policies ?? [];
  },

  createPolicy: async (
    data: UsageLimitPolicyPayload,
  ): Promise<UsageLimitPolicy> => {
    const policy = await fetchJsonWithAuth<UsageLimitPolicy>(
      `${TOKAMAK_API_BASE_URL}v1/admin/usage-limits/policies`,
      {
        method: "POST",
        body: JSON.stringify(data),
      },
    );
    notifyAdminWriteOccurred();
    return policy;
  },

  updatePolicy: async (
    id: number,
    data: Partial<UsageLimitPolicyPayload>,
  ): Promise<UsageLimitPolicy> => {
    const policy = await fetchJsonWithAuth<UsageLimitPolicy>(
      `${TOKAMAK_API_BASE_URL}v1/admin/usage-limits/policies/${id}`,
      {
        method: "PATCH",
        body: JSON.stringify(data),
      },
    );
    notifyAdminWriteOccurred();
    return policy;
  },

  deletePolicy: async (id: number): Promise<void> => {
    await fetchJsonWithAuth<void>(
      `${TOKAMAK_API_BASE_URL}v1/admin/usage-limits/policies/${id}`,
      { method: "DELETE" },
    );
    notifyAdminWriteOccurred();
  },

  resetWindow: async (id: number): Promise<UsageLimitWindow> => {
    const window = await fetchJsonWithAuth<UsageLimitWindow>(
      `${TOKAMAK_API_BASE_URL}v1/admin/usage-limits/windows/${id}/reset`,
      { method: "POST" },
    );
    notifyAdminWriteOccurred();
    return window;
  },

  getCurrentStatus: async (params?: {
    budget_team_id?: number;
    provider?: string;
    model?: string;
    source?: string;
  }): Promise<UsageLimitStatus> => {
    const query = params ? buildQueryString(params) : "";
    return fetchJsonWithAuth<UsageLimitStatus>(
      `${TOKAMAK_API_BASE_URL}v1/usage/limits/current${query}`,
    );
  },
};

// ============================================================================
// Invite Management
// ============================================================================

export interface InviteRequest {
  id: string;
  email: string;
  status: "pending" | "approved" | "rejected" | "used" | "expired";
  invite_token?: string;
  invite_url?: string;
  requested_at: string;
  reviewed_at?: string;
  reviewed_by?: string;
  expires_at?: string;
  used_at?: string;
  notes?: string;
  created_at: string;
  updated_at: string;
}

export interface InviteListResponse {
  invites: InviteRequest[];
  total: number;
}

export const inviteManagementService = {
  listInvites: async (params?: {
    limit?: number;
    offset?: number;
    search?: string;
    status?: string;
  }): Promise<InviteListResponse> => {
    const query = params ? buildQueryString(params) : "";
    return fetchJsonWithAuth<InviteListResponse>(
      `${TOKAMAK_API_BASE_URL}auth/admin/invites${query}`,
    );
  },

  getInvite: async (id: string): Promise<InviteRequest> => {
    return fetchJsonWithAuth<InviteRequest>(
      `${TOKAMAK_API_BASE_URL}auth/admin/invites/${id}`,
    );
  },

  approveInvite: async (id: string, notes?: string): Promise<InviteRequest> => {
    return fetchJsonWithAuth<InviteRequest>(
      `${TOKAMAK_API_BASE_URL}auth/admin/invites/${id}/approve`,
      {
        method: "POST",
        body: JSON.stringify({ notes }),
      },
    );
  },

  rejectInvite: async (id: string, notes?: string): Promise<InviteRequest> => {
    return fetchJsonWithAuth<InviteRequest>(
      `${TOKAMAK_API_BASE_URL}auth/admin/invites/${id}/reject`,
      {
        method: "POST",
        body: JSON.stringify({ notes }),
      },
    );
  },

  deleteInvite: async (id: string): Promise<void> => {
    return fetchJsonWithAuth<void>(
      `${TOKAMAK_API_BASE_URL}auth/admin/invites/${id}`,
      { method: "DELETE" },
    );
  },

  countPending: async (): Promise<{ count: number }> => {
    return fetchJsonWithAuth<{ count: number }>(
      `${TOKAMAK_API_BASE_URL}auth/admin/invites/pending-count`,
    );
  },

  // Upsert an approved invite for an email so a pre-assigned external user
  // passes the Access Denied gate. Idempotent.
  ensureApprovedInvite: async (
    email: string,
  ): Promise<{ id: string; email: string; status: string }> => {
    return fetchJsonWithAuth<{ id: string; email: string; status: string }>(
      `${TOKAMAK_API_BASE_URL}auth/admin/invites/ensure-approved`,
      { method: "POST", body: JSON.stringify({ email }) },
    );
  },
};

// ============================================================================
// Admin Config Service
// ============================================================================

// ============================================================================
// Domain Mapping Service
// ============================================================================

export interface DomainMapping {
  id: number;
  source_domain: string;
  target_domain: string;
  created_by_user_id: number | null;
  created_at: string;
  updated_at: string;
}

export const domainMappingService = {
  listMappings: async (): Promise<DomainMapping[]> => {
    const res = await fetchJsonWithAuth<{ data: DomainMapping[] }>(
      `${TOKAMAK_API_BASE_URL}v1/admin/domain-mappings`,
    );
    return res.data;
  },

  createMapping: async (data: {
    source_domain: string;
    target_domain: string;
  }): Promise<DomainMapping> => {
    return fetchJsonWithAuth<DomainMapping>(
      `${TOKAMAK_API_BASE_URL}v1/admin/domain-mappings`,
      {
        method: "POST",
        body: JSON.stringify(data),
      },
    );
  },

  deleteMapping: async (id: number): Promise<{ message: string }> => {
    return fetchJsonWithAuth<{ message: string }>(
      `${TOKAMAK_API_BASE_URL}v1/admin/domain-mappings/${id}`,
      { method: "DELETE" },
    );
  },
};

export const adminConfigService = {
  listConfigs: async (): Promise<{ data: AdminConfigEntry[] }> => {
    return fetchJsonWithAuth<{ data: AdminConfigEntry[] }>(
      `${TOKAMAK_API_BASE_URL}v1/admin/config`,
    );
  },

  updateConfig: async (
    key: string,
    value: string,
  ): Promise<AdminConfigEntry> => {
    return fetchJsonWithAuth<AdminConfigEntry>(
      `${TOKAMAK_API_BASE_URL}v1/admin/config/${encodeURIComponent(key)}`,
      {
        method: "PATCH",
        body: JSON.stringify({ value }),
      },
    );
  },

  reloadFromEnv: async (): Promise<{ message: string }> => {
    return fetchJsonWithAuth<{ message: string }>(
      `${TOKAMAK_API_BASE_URL}v1/admin/config/reload-env`,
      { method: "POST" },
    );
  },
};

// ============================================================================
// Organization Admin — active-org member & settings management.
//
// Targets /v1/admin/active-org/* (org.admin at org scope), which operates on
// the caller's ACTIVE organization. This is the ONLY member/settings surface:
// the platform-scoped singleton /v1/admin/organization/* that used to sit
// beside it was retired with the Platform -> Organization wall, because it let
// a platform grant read and write one org's internals. A platform operator
// reaches an org's members by impersonating its owner.
// ============================================================================

const ADMIN_ACTIVE_ORG = `${TOKAMAK_API_BASE_URL}v1/admin/active-org`;

// OrgInvite is an outstanding or consumed invitation into the active org.
export interface OrgInvite {
  id: string;
  email: string;
  status: string;
  // Org invite vocabulary, closed by auth's invite_requests CHECK:
  // admin | billing_admin | member. manager was retired there.
  role: "admin" | "billing_admin" | "member";
  expires_at?: string;
  used_at?: string;
  created_at: string;
  team_ids?: number[];
  delivery_status?: "not_configured" | "pending" | "delivered" | "failed";
  delivery_attempts?: number;
  delivery_error?: string;
  delivered_at?: string;
  acceptance_completed_at?: string;
  // Manual sharing fallback, present only on creation. Listings omit it.
  invite_token?: string;
  accept_url?: string;
}

// Teams — an organization's grouping of its own members. Backed by
// /v1/admin/active-org/teams;
// gated on org.admin at org scope like the rest of this surface.
export interface OrgTeam {
  id: string;
  internal_id: number;
  organization_id: number;
  name: string;
  slug: string;
  description: string;
  owner_id: number | null;
  member_count: number;
  archived: boolean;
  created_at: string;
  // Structure. parent_id null is a top-level team; depth is the
  // number of ancestors; path_* run from the root to this team inclusive.
  // descendant_member_count is distinct people on this team or beneath it.
  parent_id: number | null;
  kind_id: number;
  kind: OrgTeamKind | null;
  depth: number;
  path_ids: number[];
  path_names: string[];
  path_slug: string;
  children_count: number;
  descendant_member_count: number;
  /** Present only on the tree view. */
  children?: OrgTeam[];
}

// A table-driven team label. System kinds have no
// organization_id and cannot be edited; an organization adds its own.
export interface OrgTeamKind {
  id: number;
  organization_id: number | null;
  key: string;
  label: string;
  description: string;
  sort_order: number;
  system: boolean;
  archived: boolean;
}

export const SYSTEM_KIND_KEYS = { department: "department", subDepartment: "sub_department", team: "team" } as const;

export interface OrgTeamDeleteImpact {
  team_id: number;
  name: string;
  children: { internal_id: number; name: string; slug: string }[];
  direct_members: number;
  descendant_members: number;
  attributed_keys_unknown: boolean;
  blocked: boolean;
}

export interface OrgTeamMember {
  id: string;
  team_id: number;
  user_id: number;
  email: string;
  name: string;
  // TEAM roster, closed by core's team_members CHECK. No
  // billing_admin: spend delegation is an ORGANIZATION concern, and the team
  // CHECK does not admit it.
  role: "owner" | "admin" | "member";
  joined_at: string;
}

export const organizationTeamsService = {
  list: async (opts: { includeArchived?: boolean } = {}): Promise<{ data: OrgTeam[] }> =>
    fetchJsonWithAuth<{ data: OrgTeam[] }>(`${ADMIN_ACTIVE_ORG}/teams${opts.includeArchived ? "?include_archived=true" : ""}`),

  /** The organization's live teams nested by parent (`children[]`). */
  listTree: async (): Promise<{ data: OrgTeam[] }> =>
    fetchJsonWithAuth<{ data: OrgTeam[] }>(`${ADMIN_ACTIVE_ORG}/teams?view=tree`),

  create: async (
    name: string,
    description = "",
    structure: { parent_id?: number | null; kind_id?: number; owner_user_id?: number } = {},
  ): Promise<OrgTeam> =>
    fetchJsonWithAuth<OrgTeam>(`${ADMIN_ACTIVE_ORG}/teams`, {
      method: "POST",
      body: JSON.stringify({
        name,
        description,
        ...(structure.parent_id ? { parent_id: structure.parent_id } : {}),
        ...(structure.kind_id ? { kind_id: structure.kind_id } : {}),
        ...(structure.owner_user_id ? { owner_user_id: structure.owner_user_id } : {}),
      }),
    }),

  /** Re-parent a team and its whole subtree; null makes it top-level. */
  move: async (teamId: number, parentId: number | null): Promise<OrgTeam> =>
    fetchJsonWithAuth<OrgTeam>(`${ADMIN_ACTIVE_ORG}/teams/${teamId}/move`, {
      method: "POST",
      body: JSON.stringify({ parent_id: parentId }),
    }),

  archive: async (teamId: number): Promise<OrgTeam> =>
    fetchJsonWithAuth<OrgTeam>(`${ADMIN_ACTIVE_ORG}/teams/${teamId}/archive`, { method: "POST" }),

  unarchive: async (teamId: number): Promise<OrgTeam> =>
    fetchJsonWithAuth<OrgTeam>(`${ADMIN_ACTIVE_ORG}/teams/${teamId}/unarchive`, { method: "POST" }),

  deleteImpact: async (teamId: number): Promise<OrgTeamDeleteImpact> =>
    fetchJsonWithAuth<OrgTeamDeleteImpact>(`${ADMIN_ACTIVE_ORG}/teams/${teamId}/delete-impact`),

  listKinds: async (): Promise<{ data: OrgTeamKind[] }> =>
    fetchJsonWithAuth<{ data: OrgTeamKind[] }>(`${ADMIN_ACTIVE_ORG}/team-kinds`),

  createKind: async (kind: { key: string; label: string; description?: string; sort_order?: number }): Promise<OrgTeamKind> =>
    fetchJsonWithAuth<OrgTeamKind>(`${ADMIN_ACTIVE_ORG}/team-kinds`, { method: "POST", body: JSON.stringify(kind) }),

  updateKind: async (kindId: number, patch: { label?: string; description?: string; sort_order?: number }): Promise<OrgTeamKind> =>
    fetchJsonWithAuth<OrgTeamKind>(`${ADMIN_ACTIVE_ORG}/team-kinds/${kindId}`, { method: "PATCH", body: JSON.stringify(patch) }),

  archiveKind: async (kindId: number): Promise<void> => {
    await fetchJsonWithAuth<void>(`${ADMIN_ACTIVE_ORG}/team-kinds/${kindId}`, { method: "DELETE" });
  },

  update: async (
    teamId: number,
    patch: { name?: string; description?: string; kind_id?: number },
  ): Promise<OrgTeam> =>
    fetchJsonWithAuth<OrgTeam>(`${ADMIN_ACTIVE_ORG}/teams/${teamId}`, {
      method: "PATCH",
      body: JSON.stringify(patch),
    }),

  remove: async (teamId: number): Promise<void> => {
    await fetchJsonWithAuth<void>(`${ADMIN_ACTIVE_ORG}/teams/${teamId}`, {
      method: "DELETE",
    });
  },

  // include_descendants lists the rosters of the team AND every team beneath
  // it; each row's team_id says which team the person came through.
  listMembers: async (teamId: number, opts: { includeDescendants?: boolean } = {}): Promise<{ data: OrgTeamMember[] }> =>
    fetchJsonWithAuth<{ data: OrgTeamMember[] }>(
      `${ADMIN_ACTIVE_ORG}/teams/${teamId}/members${opts.includeDescendants ? "?include_descendants=true" : ""}`,
    ),

  // Owner is not assignable here — the backend refuses it. Ownership moves
  // through transferOwnership so core's owner_id and auth's owner assignment
  // change together.
  upsertMember: async (
    teamId: number,
    userId: number,
    role: "admin" | "member",
  ): Promise<OrgTeamMember> =>
    fetchJsonWithAuth<OrgTeamMember>(
      `${ADMIN_ACTIVE_ORG}/teams/${teamId}/members/${userId}`,
      { method: "PUT", body: JSON.stringify({ role }) },
    ),

  removeMember: async (teamId: number, userId: number): Promise<void> => {
    await fetchJsonWithAuth<void>(
      `${ADMIN_ACTIVE_ORG}/teams/${teamId}/members/${userId}`,
      { method: "DELETE" },
    );
  },

  transferOwnership: async (teamId: number, userId: number): Promise<OrgTeam> =>
    fetchJsonWithAuth<OrgTeam>(
      `${ADMIN_ACTIVE_ORG}/teams/${teamId}/transfer-ownership`,
      { method: "POST", body: JSON.stringify({ user_id: userId }) },
    ),
};

/** A People write's outcome: applied, or committed but not yet applied by auth. */
export interface MemberWriteResult {
  pending: boolean;
  member?: OrganizationMember;
}

/** Normalizes a People write's body: 202 {"state":"pending", member?} or the row (or nothing, 204). */
export function memberWriteResult(body: unknown): MemberWriteResult {
  if (body && typeof body === "object" && (body as { state?: unknown }).state === "pending") {
    return { pending: true, member: (body as { member?: OrganizationMember }).member };
  }
  return { pending: false, member: (body ?? undefined) as OrganizationMember | undefined };
}

export const organizationActiveService = {
  // The owner and admins also get the members disabled in this organization
  // (disabled_at set); pickers that offer people for new grants drop them
  // with activeMembersOnly. includeTeams adds each member's team places.
  listMembers: async (opts: { includeTeams?: boolean } = {}): Promise<{ data: OrganizationMember[] }> =>
    fetchJsonWithAuth<{ data: OrganizationMember[] }>(
      `${ADMIN_ACTIVE_ORG}/members${opts.includeTeams ? "?include=teams" : ""}`,
    ),

  // Members whose ACCOUNT the platform suspended (every organization). The
  // roster leaves them out; administrators see them read-only (org.admin).
  listSuspendedMembers: async (): Promise<{ data: OrganizationMember[] }> =>
    fetchJsonWithAuth<{ data: OrganizationMember[] }>(`${ADMIN_ACTIVE_ORG}/members/suspended`),

  // People settings writes. Core decides who may act on whom
  // (owner_required, self_member_mutation) and answers 200/204 once auth
  // applied the change, 202 {"state":"pending"} when auth did not acknowledge
  // it in time (committed; delivered later — the roster marks the row
  // sync_state "pending"), 409 with auth's code (last_team_owner) when auth
  // refused it.
  disableMember: async (userId: string | number): Promise<MemberWriteResult> =>
    memberWriteResult(await fetchJsonWithAuth<unknown>(
      `${ADMIN_ACTIVE_ORG}/members/${encodeURIComponent(String(userId))}/disable`,
      { method: "POST" },
    )),

  enableMember: async (userId: string | number): Promise<MemberWriteResult> =>
    memberWriteResult(await fetchJsonWithAuth<unknown>(
      `${ADMIN_ACTIVE_ORG}/members/${encodeURIComponent(String(userId))}/enable`,
      { method: "POST" },
    )),

  upsertMember: async (
    userId: string | number,
    role: "admin" | "billing_admin" | "member",
  ): Promise<MemberWriteResult> =>
    memberWriteResult(await fetchJsonWithAuth<unknown>(
      `${ADMIN_ACTIVE_ORG}/members/${encodeURIComponent(String(userId))}`,
      { method: "PUT", body: JSON.stringify({ role }) },
    )),

  removeMember: async (userId: string | number): Promise<MemberWriteResult> =>
    memberWriteResult(await fetchJsonWithAuth<unknown>(
      `${ADMIN_ACTIVE_ORG}/members/${encodeURIComponent(String(userId))}`,
      { method: "DELETE" },
    )),

  // ── Invitations ────────────────────────────────────────────────────────
  // The org's front door. Gated on org.admin at org scope like the rest of
  // this surface, so a platform admin with no standing here is refused.
  listInvites: async (): Promise<{ data: OrgInvite[] }> =>
    fetchJsonWithAuth<{ data: OrgInvite[] }>(`${ADMIN_ACTIVE_ORG}/invites`),

  createInvite: async (
    email: string,
    role: "admin" | "billing_admin" | "member",
    teamIds: number[] = [],
  ): Promise<OrgInvite> => {
    const resp = await fetchJsonWithAuth<{ data: OrgInvite }>(
      `${ADMIN_ACTIVE_ORG}/invites`,
      { method: "POST", body: JSON.stringify({ email, role, team_ids: teamIds }) },
    );
    return resp.data;
  },

  updateInviteTeams: async (id: string, teamIds: number[]): Promise<OrgInvite> => {
    const response = await fetchJsonWithAuth<{data: OrgInvite}>(`${ADMIN_ACTIVE_ORG}/invites/${encodeURIComponent(id)}/teams`, {
      method: "PATCH", body: JSON.stringify({team_ids: teamIds}),
    });
    return response.data;
  },
  deliverInvite: async (id: string): Promise<OrgInvite> => {
    const response = await fetchJsonWithAuth<{data: OrgInvite}>(`${ADMIN_ACTIVE_ORG}/invites/${encodeURIComponent(id)}/deliver`, { method: "POST" });
    return response.data;
  },

  revokeInvite: async (id: string): Promise<void> => {
    await fetchJsonWithAuth<void>(
      `${ADMIN_ACTIVE_ORG}/invites/${encodeURIComponent(id)}`,
      { method: "DELETE" },
    );
  },

  getSettings: async (): Promise<{
    allowed_email_domains: string[];
  }> =>
    fetchJsonWithAuth<{
      allowed_email_domains: string[];
    }>(`${ADMIN_ACTIVE_ORG}/settings`),

  // Partial update — omitted fields are left unchanged on the server.
  updateSettings: async (settings: {
    allowed_email_domains?: string[];
  }): Promise<{
    allowed_email_domains: string[];
  }> =>
    fetchJsonWithAuth<{
      allowed_email_domains: string[];
    }>(`${ADMIN_ACTIVE_ORG}/settings`, {
      method: "PUT",
      body: JSON.stringify(settings),
    }),

  backfillMembers: async (): Promise<{ created: number }> =>
    fetchJsonWithAuth<{ created: number }>(`${ADMIN_ACTIVE_ORG}/backfill`, {
      method: "POST",
    }),

  // Verified domains (/v1/admin/active-org/domains): proof by DNS TXT record
  // before email auto-join trusts a domain.
  listDomains: async (): Promise<OrganizationDomain[]> => {
    const response = await fetchJsonWithAuth<{ domains: OrganizationDomain[] }>(`${ADMIN_ACTIVE_ORG}/domains`);
    return response.domains ?? [];
  },

  addDomain: async (domain: string): Promise<OrganizationDomain> =>
    fetchJsonWithAuth<OrganizationDomain>(`${ADMIN_ACTIVE_ORG}/domains`, {
      method: "POST",
      body: JSON.stringify({ domain }),
    }),

  verifyDomain: async (id: string): Promise<OrganizationDomain> =>
    fetchJsonWithAuth<OrganizationDomain>(`${ADMIN_ACTIVE_ORG}/domains/${encodeURIComponent(id)}/verify`, {
      method: "POST",
    }),

  setDomainAutoJoin: async (id: string, autoJoin: boolean): Promise<OrganizationDomain> =>
    fetchJsonWithAuth<OrganizationDomain>(`${ADMIN_ACTIVE_ORG}/domains/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify({ auto_join: autoJoin }),
    }),

  removeDomain: async (id: string): Promise<void> => {
    await fetchJsonWithAuth<void>(`${ADMIN_ACTIVE_ORG}/domains/${encodeURIComponent(id)}`, {
      method: "DELETE",
    });
  },

  // Enterprise single sign-on (/v1/admin/active-org/sso): the organization's
  // own OIDC or SAML provider, limited to its verified domains.
  getSSO: async (): Promise<SSOState> => fetchJsonWithAuth<SSOState>(`${ADMIN_ACTIVE_ORG}/sso`),

  saveSSO: async (input: SSOInput): Promise<SSOState> =>
    fetchJsonWithAuth<SSOState>(`${ADMIN_ACTIVE_ORG}/sso`, {
      method: "PUT",
      body: JSON.stringify(input),
    }),

  deleteSSO: async (): Promise<void> => {
    await fetchJsonWithAuth<void>(`${ADMIN_ACTIVE_ORG}/sso`, { method: "DELETE" });
  },
};

export type SSOProtocol = "oidc" | "saml";

// What the organization registers at its identity provider.
export interface SSOServiceProvider {
  redirect_uri: string;
  entity_id: string;
  acs_url: string;
  metadata_url: string;
}

export interface SSOConnection {
  id: string;
  alias: string;
  protocol: SSOProtocol;
  display_name: string;
  metadata_url: string;
  client_id?: string;
  domains: string[];
  enabled: boolean;
  enforced: boolean;
  created_at: string;
  updated_at: string;
}

export interface SSOState {
  connection: SSOConnection | null;
  service_provider: SSOServiceProvider;
}

// The client secret is write-only: blank on an edit keeps the stored one.
export interface SSOInput {
  protocol: SSOProtocol;
  display_name: string;
  metadata_url: string;
  client_id?: string;
  client_secret?: string;
  domains: string[];
  enabled: boolean;
  enforced: boolean;
}

// One email domain an organization claims. `pending` until a DNS TXT record
// named record_name with value record_value proves control; only a `verified`
// domain with auto_join on enrolls people who sign in with it.
export interface OrganizationDomain {
  id: string;
  domain: string;
  status: "pending" | "verified";
  verification_method: "dns_txt" | "legacy";
  auto_join: boolean;
  record_name: string;
  record_value: string;
  verified_at?: string;
  last_checked_at?: string;
  last_check_error?: string;
  failing_since?: string;
  created_at: string;
}

// ============================================================================
// Platform Organization Management (multi-org, platform admins only)
// ============================================================================

const ADMIN_ORGS = `${TOKAMAK_API_BASE_URL}v1/admin/organizations`;

export interface PlatformOrganization {
  id: number;
  public_id: string;
  name: string;
  slug: string;
  is_default: boolean;
  archived: boolean;
  archived_at?: string;
  // Resolved per-org feature map (feature key -> enabled). Keys mirror the
  // backend catalog (e.g. analytics).
  enabled_features: Record<string, boolean>;
  // Per-org model for server-side "internal" (housekeeping) calls, e.g. the CLI
  // session summary. A ModelCatalog public_id; empty = platform env default.
  internal_model: string;
  // The org's owner. Absent means the org is ORPHANED — nobody can administer
  // it and "Impersonate owner" has no target until one is assigned.
  owner_id?: number;
  created_at: string;
  updated_at: string;
}

// The session an impersonation call hands back. Same shape for both doors
// (email-targeted and organization-owner).
export interface ImpersonationSession {
  access_token: string;
  refresh_token: string;
  expires_in: number;
  token_type: string;
  user: {
    id: string;
    email?: string;
    name?: string;
    username?: string;
    picture?: string;
  };
  // The organization this session was opened to act on. Present on the
  // organization-owner path only: impersonation mints a session for the target
  // USER, whose own active organization may be a different one entirely, so
  // the caller must switch to this org before acting.
  organization_id?: number;
}

// Built-in feature presets selectable at org creation.
export type OrganizationTemplate = "full_workspace" | "api_only";

export const platformOrganizationsService = {
  list: async (
    includeArchived = true,
  ): Promise<{ data: PlatformOrganization[] }> =>
    fetchJsonWithAuth<{ data: PlatformOrganization[] }>(
      `${ADMIN_ORGS}?include_archived=${includeArchived}`,
    ),

  create: async (
    name: string,
    template: OrganizationTemplate = "full_workspace",
    ownerEmail?: string,
  ): Promise<{ data: PlatformOrganization }> =>
    fetchJsonWithAuth<{ data: PlatformOrganization }>(ADMIN_ORGS, {
      method: "POST",
      body: JSON.stringify({
        name,
        template,
        ...(ownerEmail ? { owner_email: ownerEmail } : {}),
      }),
    }),

  // Assign, transfer or recover an org's owner. The previous owner keeps their
  // membership as an admin.
  setOwner: async (
    id: number,
    email: string,
  ): Promise<{ data: { user_id: number; role: string } }> =>
    fetchJsonWithAuth<{ data: { user_id: number; role: string } }>(
      `${ADMIN_ORGS}/${id}/owner`,
      { method: "POST", body: JSON.stringify({ email }) },
    ),

  // Act as this org's owner. The one sanctioned way into an org's internals
  // from the platform side — audited server-side, and refused with `no_owner`
  // when the org has no owner to become.
  impersonateOwner: async (id: number): Promise<ImpersonationSession> =>
    fetchJsonWithAuth<ImpersonationSession>(
      `${ADMIN_ORGS}/${id}/impersonate-owner`,
      { method: "POST" },
    ),

  getFeatures: async (
    id: number,
  ): Promise<{ data: { features: Record<string, boolean> } }> =>
    fetchJsonWithAuth<{ data: { features: Record<string, boolean> } }>(
      `${ADMIN_ORGS}/${id}/features`,
    ),

  updateFeatures: async (
    id: number,
    features: Record<string, boolean>,
  ): Promise<{ data: { features: Record<string, boolean> } }> =>
    fetchJsonWithAuth<{ data: { features: Record<string, boolean> } }>(
      `${ADMIN_ORGS}/${id}/features`,
      { method: "PATCH", body: JSON.stringify({ features }) },
    ),

  // Per-org internal/housekeeping model (a ModelCatalog public_id; "" = env default).
  getInternalModel: async (
    id: number,
  ): Promise<{ data: { internal_model: string } }> =>
    fetchJsonWithAuth<{ data: { internal_model: string } }>(
      `${ADMIN_ORGS}/${id}/internal-model`,
    ),

  updateInternalModel: async (
    id: number,
    internalModel: string,
  ): Promise<{ data: { internal_model: string } }> =>
    fetchJsonWithAuth<{ data: { internal_model: string } }>(
      `${ADMIN_ORGS}/${id}/internal-model`,
      { method: "PATCH", body: JSON.stringify({ internal_model: internalModel }) },
    ),

  updateName: async (
    id: number,
    name: string,
  ): Promise<{ data: PlatformOrganization }> =>
    fetchJsonWithAuth<{ data: PlatformOrganization }>(`${ADMIN_ORGS}/${id}`, {
      method: "PATCH",
      body: JSON.stringify({ name }),
    }),

  addAdmin: async (
    id: number,
    email: string,
  ): Promise<{ data: OrganizationMember }> =>
    fetchJsonWithAuth<{ data: OrganizationMember }>(
      `${ADMIN_ORGS}/${id}/admins`,
      { method: "POST", body: JSON.stringify({ email }) },
    ),

  archive: async (id: number): Promise<{ data: PlatformOrganization }> =>
    fetchJsonWithAuth<{ data: PlatformOrganization }>(
      `${ADMIN_ORGS}/${id}/archive`,
      { method: "POST" },
    ),

  unarchive: async (id: number): Promise<{ data: PlatformOrganization }> =>
    fetchJsonWithAuth<{ data: PlatformOrganization }>(
      `${ADMIN_ORGS}/${id}/unarchive`,
      { method: "POST" },
    ),
};

