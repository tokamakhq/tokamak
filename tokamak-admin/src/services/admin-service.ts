import {
  ApiError,
  fetchJsonWithAuth,
  fetchJsonWithAuthShared,
  fetchWithAuth,
} from "@/lib/api-client";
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
// Provider Model Management
// ============================================================================

// modelAliasService publishes the one client-visible alias a model may carry
// (for example anthropic/claude-opus-5-5[1m]). The id in the path may contain
// slashes; the backend route is a wildcard, so it goes through unencoded.
export const modelAliasService = {
  listModelAliases: async (): Promise<ModelAlias[]> => {
    const response = await fetchJsonWithAuth<{ data: ModelAlias[] }>(
      `${TOKAMAK_API_BASE_URL}v1/admin/models/aliases`,
    );
    return response.data ?? [];
  },

  setModelAlias: async (
    modelPublicId: string,
    alias: string,
  ): Promise<ModelAlias> => {
    const saved = await fetchJsonWithAuth<ModelAlias>(
      `${TOKAMAK_API_BASE_URL}v1/admin/models/aliases/${modelPublicId}`,
      { method: "PUT", body: JSON.stringify({ alias }) },
    );
    notifyAdminWriteOccurred();
    return saved;
  },

  clearModelAlias: async (modelPublicId: string): Promise<void> => {
    await fetchJsonWithAuth<void>(
      `${TOKAMAK_API_BASE_URL}v1/admin/models/aliases/${modelPublicId}`,
      { method: "DELETE" },
    );
    notifyAdminWriteOccurred();
  },
};

// providerModelService reads provider_models rows and edits their display
// attributes. Prices and activation moved to catalogAdminService: the
// old PATCH refuses a change to pricing, pricing_source or active with 409, so
// this client never sends them.
export const providerModelService = {
  listProviderModels: async (params?: {
    limit?: number;
    offset?: number;
    provider_id?: string;
    model_key?: string;
    search?: string;
    active?: boolean;
    supports_images?: boolean;
  }): Promise<ListResponse<ProviderModel>> => {
    const query = params ? buildQueryString(params) : "";
    return fetchJsonWithAuth<ListResponse<ProviderModel>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/models/provider-models${query}`,
    );
  },

  getProviderModel: async (publicId: string): Promise<ProviderModel> => {
    return fetchJsonWithAuth<ProviderModel>(
      `${TOKAMAK_API_BASE_URL}v1/admin/models/provider-models/${publicId}`,
    );
  },

  updateProviderModel: async (
    publicId: string,
    data: Omit<Partial<ProviderModel>, "pricing" | "pricing_source" | "active">,
  ): Promise<ProviderModel> => {
    return fetchJsonWithAuth<ProviderModel>(
      `${TOKAMAK_API_BASE_URL}v1/admin/models/provider-models/${publicId}`,
      {
        method: "PATCH",
        body: JSON.stringify(data),
      },
    );
  },
};

// ============================================================================
// Model Catalog Management
// ============================================================================

export const modelCatalogService = {
  listModelCatalogs: async (params?: {
    limit?: number;
    offset?: number;
    family?: string;
    status?: string;
    is_moderated?: boolean;
    active?: boolean;
    supports_embeddings?: boolean;
    supports_images?: boolean;
    supports_reasoning?: boolean;
    supports_audio?: boolean;
    supports_video?: boolean;
    supports_tools?: boolean;
    supports_browser?: boolean;
    experimental?: boolean;
    requires_feature_flag?: string;
  }): Promise<ListResponse<ModelCatalog>> => {
    const query = params ? buildQueryString(params) : "";
    return fetchJsonWithAuth<ListResponse<ModelCatalog>>(
      `${TOKAMAK_API_BASE_URL}v1/admin/models/catalogs${query}`,
    );
  },

  getModelCatalog: async (publicId: string): Promise<ModelCatalog> => {
    return fetchJsonWithAuth<ModelCatalog>(
      `${TOKAMAK_API_BASE_URL}v1/admin/models/catalogs/${publicId}`,
    );
  },

  // Activation moved to the model lifecycle in catalogAdminService;
  // the old PATCH refuses a change to active with 409.
  updateModelCatalog: async (
    publicId: string,
    data: Omit<Partial<ModelCatalog>, "active">,
  ): Promise<ModelCatalog> => {
    return fetchJsonWithAuth<ModelCatalog>(
      `${TOKAMAK_API_BASE_URL}v1/admin/models/catalogs/${publicId}`,
      {
        method: "PATCH",
        body: JSON.stringify(data),
      },
    );
  },
};

// ============================================================================
// Catalog admin: models, offerings and versioned prices
// ============================================================================

// The go-live check refused the change: a 409 whose body lists what blocks it.
export class GoLiveRefusedError extends ApiError {
  blocks: string[];
  warnings: string[];

  constructor(message: string, code: string, blocks: string[], warnings: string[]) {
    super(409, message, code);
    this.name = "GoLiveRefusedError";
    this.blocks = blocks;
    this.warnings = warnings;
  }
}

const MANAGE = () => `${TOKAMAK_API_BASE_URL}v1/admin/models/manage`;

function send<T>(url: string, method: string, body?: unknown): Promise<T> {
  return fetchJsonWithAuth<T>(url, {
    method,
    body: body === undefined ? undefined : JSON.stringify(body),
  });
}

// Every write takes a reason: it is recorded on the version written and in
// the audit log. Reads and writes need admin.models.manage on the platform.
export const catalogAdminService = {
  listModels: async (params?: {
    lifecycle?: CatalogLifecycle;
    q?: string;
    provider_id?: number;
  }): Promise<CatalogModelList> =>
    fetchJsonWithAuth<CatalogModelList>(`${MANAGE()}/models${buildQueryString(params ?? {})}`),

  createModel: async (data: CreateCatalogModelRequest): Promise<CatalogModel> =>
    send<CatalogModel>(`${MANAGE()}/models`, "POST", data),

  getModel: async (modelId: number): Promise<CatalogModelDetail> =>
    fetchJsonWithAuth<CatalogModelDetail>(`${MANAGE()}/models/${modelId}`),

  updateModel: async (modelId: number, data: UpdateCatalogModelRequest): Promise<CatalogModel> =>
    send<CatalogModel>(`${MANAGE()}/models/${modelId}`, "PATCH", data),

  // A refused go-live throws GoLiveRefusedError with the server's blocks.
  changeLifecycle: async (
    modelId: number,
    to: "live" | "retired",
    reason: string,
  ): Promise<CatalogLifecycleResult> => {
    const response = await fetchWithAuth(`${MANAGE()}/models/${modelId}/lifecycle`, {
      method: "POST",
      body: JSON.stringify({ to, reason }),
    });
    const text = await response.text();
    let body: Record<string, unknown> = {};
    try {
      body = text ? (JSON.parse(text) as Record<string, unknown>) : {};
    } catch {
      body = {};
    }
    if (response.ok) return body as unknown as CatalogLifecycleResult;
    const message = String(body.message || body.error || text || "Unknown error");
    const code = String(body.code ?? "");
    if (response.status === 409 && Array.isArray(body.blocks)) {
      const warnings = Array.isArray(body.warnings) ? body.warnings.map(String) : [];
      throw new GoLiveRefusedError(message, code, body.blocks.map(String), warnings);
    }
    throw new ApiError(response.status, message, code);
  },

  mapOffering: async (
    modelId: number,
    // offering_id: remap that existing offering of the model (same provider)
    // onto the discovered upstream id instead of creating one; the server
    // keeps everything else about it, active included.
    data: { discovered_model_id: number; active: boolean; reason: string; offering_id?: number },
  ): Promise<CatalogOffering> => send<CatalogOffering>(`${MANAGE()}/models/${modelId}/offerings`, "POST", data),

  updateOffering: async (offeringId: number, data: UpdateCatalogOfferingRequest): Promise<CatalogOffering> =>
    send<CatalogOffering>(`${MANAGE()}/offerings/${offeringId}`, "PATCH", data),

  // offeringIds: every offering of the model, first to serve first.
  reorderOfferings: async (
    modelId: number,
    offeringIds: number[],
    reason: string,
  ): Promise<CatalogReorderResult> =>
    send<CatalogReorderResult>(`${MANAGE()}/models/${modelId}/offering-order`, "PUT", {
      offering_ids: offeringIds,
      reason,
    }),

  listSellPrices: async (modelId: number): Promise<CatalogSellPriceHistory> =>
    fetchJsonWithAuth<CatalogSellPriceHistory>(`${MANAGE()}/models/${modelId}/prices`),

  // Without offeringId: the model default. With it: that offering's override.
  appendSellPrice: async (
    modelId: number,
    // expected_open_version_id: the open version of the target the editor
    // read (0: none open); the server refuses a mismatch with 409.
    // expected_upstream_model_id (with offering_id only): the upstream id the
    // offering forwarded to when the editor opened; a remap meanwhile is
    // refused with 409.
    data: {
      offering_id?: number;
      price: CatalogPricing;
      reason: string;
      expected_open_version_id?: number;
      expected_upstream_model_id?: string;
    },
  ): Promise<CatalogSellPriceVersion> =>
    send<CatalogSellPriceVersion>(`${MANAGE()}/models/${modelId}/prices`, "POST", data),

  previewSellPrice: async (
    modelId: number,
    data: { offering_id?: number; price: CatalogPricing },
  ): Promise<CatalogPricePreview> =>
    send<CatalogPricePreview>(`${MANAGE()}/models/${modelId}/prices/preview`, "POST", data),

  // expected_open_version_id: the override the dialog was opened on; the
  // server refuses a newer one with the stale-version 409.
  closeSellOverride: async (
    offeringId: number,
    data: { expected_open_version_id: number; reason: string },
  ): Promise<CatalogOffering> =>
    send<CatalogOffering>(`${MANAGE()}/offerings/${offeringId}/sell-override`, "DELETE", data),

  // The price of an offering with no model (it has no sell versions).
  // expected_price: the price the editor opened on; the server refuses a
  // changed one with the stale-version 409, and a remapped offering
  // (expected_upstream_model_id) with the stale-upstream 409.
  setUnlinkedOfferingPrice: async (
    offeringId: number,
    data: {
      expected_price: CatalogPricing;
      expected_upstream_model_id?: string;
      price: CatalogPricing;
      reason: string;
    },
  ): Promise<CatalogOffering> =>
    send<CatalogOffering>(`${MANAGE()}/offerings/${offeringId}/price`, "PUT", data),

  listCosts: async (offeringId: number): Promise<{ data: CatalogCostVersion[] }> =>
    fetchJsonWithAuth<{ data: CatalogCostVersion[] }>(`${MANAGE()}/offerings/${offeringId}/costs`),

  appendManualCost: async (
    offeringId: number,
    data: { price: CatalogPricing; reason: string },
  ): Promise<CatalogCostVersion> =>
    send<CatalogCostVersion>(`${MANAGE()}/offerings/${offeringId}/costs`, "POST", data),

  revertCostToSynced: async (offeringId: number, reason: string): Promise<CatalogOffering> =>
    send<CatalogOffering>(`${MANAGE()}/offerings/${offeringId}/costs/manual`, "DELETE", { reason }),

  listDiscovery: async (params: {
    view: CatalogDiscoveryView;
    provider_id?: number;
  }): Promise<{ data: CatalogDiscoveredModel[] }> =>
    fetchJsonWithAuth<{ data: CatalogDiscoveredModel[] }>(`${MANAGE()}/discovery${buildQueryString(params)}`),

  ignoreDiscovered: async (discoveredId: number, reason: string): Promise<CatalogDiscoveredModel> =>
    send<CatalogDiscoveredModel>(`${MANAGE()}/discovery/${discoveredId}/ignore`, "POST", { reason }),

  // accept=true lets the synced cost apply (closes the manual one); false
  // keeps the manual cost. Both mark the change as seen. `seen` names the cost
  // versions the admin was shown; the server answers 409 when they changed.
  decideCost: async (
    discoveredId: number,
    accept: boolean,
    reason: string,
    seen: SeenCostVersions,
  ): Promise<CatalogDiscoveredModel> =>
    send<CatalogDiscoveredModel>(`${MANAGE()}/discovery/${discoveredId}/cost-decision`, "POST", {
      accept,
      reason,
      ...seen,
    } satisfies CatalogCostDecisionRequest),
};

// ============================================================================
// API Key Management
// ============================================================================

export const apiKeyService = {
  listApiKeys: async (
    includeSystem = false,
  ): Promise<ListApiKeysResponse> => {
    const params = includeSystem ? "?include_system=true" : "";
    return fetchJsonWithAuth<ListApiKeysResponse>(
      `${TOKAMAK_API_BASE_URL}auth/api-keys${params}`,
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
};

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

  getMyActivityUsage: async (
    startDate: string,
    endDate: string,
  ): Promise<ActivityBucket[]> => {
    return fetchJsonWithAuth<ActivityBucket[]>(
      `${TOKAMAK_API_BASE_URL}v1/usage/me/activity?start_date=${startDate}&end_date=${endDate}`,
    );
  },
};

// ============================================================================
// Admin Usage Service
// ============================================================================

export const adminUsageService = {
  getPlatformUsage: async (
    startDate: string,
    endDate: string,
    source?: "proxy" | "otlp",
  ): Promise<PlatformUsageResponse> => {
    const params = new URLSearchParams({ start_date: startDate, end_date: endDate });
    if (source) params.set("source", source);
    return fetchJsonWithAuth<PlatformUsageResponse>(
      `${TOKAMAK_API_BASE_URL}v1/usage?${params.toString()}`,
    );
  },

  getUsageByOrganization: async (
    startDate: string,
    endDate: string,
  ): Promise<OrgUsageResponse> => {
    const params = new URLSearchParams({ start_date: startDate, end_date: endDate });
    return fetchJsonWithAuth<OrgUsageResponse>(
      `${TOKAMAK_API_BASE_URL}v1/usage/by-organization?${params.toString()}`,
    );
  },

  getPlatformStats: async (
    startDate: string,
    endDate: string,
    internalOnly: boolean = false,
  ): Promise<PlatformStats> => {
    return fetchJsonWithAuth<PlatformStats>(
      `${TOKAMAK_API_BASE_URL}v1/usage/stats?start_date=${startDate}&end_date=${endDate}&internal_only=${internalOnly}`,
    );
  },

  getAllUsersUsage: async (
    startDate: string,
    endDate: string,
    limit: number = 20,
    offset: number = 0,
  ): Promise<AllUsersUsageResponse> => {
    return fetchJsonWithAuth<AllUsersUsageResponse>(
      `${TOKAMAK_API_BASE_URL}v1/usage/users?start_date=${startDate}&end_date=${endDate}&limit=${limit}&offset=${offset}`,
    );
  },

  getUserUsage: async (
    userId: string,
    startDate: string,
    endDate: string,
  ): Promise<UserUsageDetail> => {
    return fetchJsonWithAuth<UserUsageDetail>(
      `${TOKAMAK_API_BASE_URL}v1/usage/users/${userId}?start_date=${startDate}&end_date=${endDate}`,
    );
  },

  getUserUsageEnhanced: async (
    userId: string,
    startDate: string,
    endDate: string,
    internalOnly: boolean = false,
  ): Promise<UserUsageDetailEnhanced> => {
    return fetchJsonWithAuth<UserUsageDetailEnhanced>(
      `${TOKAMAK_API_BASE_URL}v1/usage/users/${userId}/enhanced?start_date=${startDate}&end_date=${endDate}&internal_only=${internalOnly}`,
    );
  },

  getStatistics: async (
    startDate: string,
    endDate: string,
    granularity?: string,
  ): Promise<UsageStatistics> => {
    const params = new URLSearchParams({ start_date: startDate, end_date: endDate });
    if (granularity) params.set("granularity", granularity);
    return fetchJsonWithAuth<UsageStatistics>(
      `${TOKAMAK_API_BASE_URL}v1/usage/statistics?${params.toString()}`,
    );
  },

  getDailyTrends: async (
    startDate: string,
    endDate: string,
    granularity?: string,
    agentType?: string,
  ): Promise<PlatformDailyTrend[]> => {
    const params = new URLSearchParams({ start_date: startDate, end_date: endDate });
    if (granularity) params.set("granularity", granularity);
    if (agentType) params.set("agent_type", agentType);
    return fetchJsonWithAuth<PlatformDailyTrend[]>(
      `${TOKAMAK_API_BASE_URL}v1/usage/trends/daily?${params.toString()}`,
    );
  },

  getLeaderboard: async (
    startDate: string,
    endDate: string,
    sortBy: "tokens" | "requests" | "daily_avg" | "performance" = "tokens",
    limit: number = 10,
    offset: number = 0,
    internalOnly: boolean = false,
    agentType: '' | 'claude' | 'minimax' | 'research' = '',
  ): Promise<LeaderboardResponse> => {
    return fetchJsonWithAuth<LeaderboardResponse>(
      `${TOKAMAK_API_BASE_URL}v1/usage/leaderboard?start_date=${startDate}&end_date=${endDate}&sort_by=${sortBy}&limit=${limit}&offset=${offset}&internal_only=${internalOnly}${agentType ? `&agent_type=${agentType}` : ''}`,
    );
  },
};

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

// Platform settings (formerly adminConfigService) moved to the dedicated
// service in src/services/platform-settings-service.ts.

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

export const organizationActiveService = {
  listMembers: async (): Promise<{ data: OrganizationMember[] }> =>
    fetchJsonWithAuth<{ data: OrganizationMember[] }>(
      `${ADMIN_ACTIVE_ORG}/members`,
    ),

  upsertMember: async (
    userId: string | number,
    role: "admin" | "manager" | "member",
  ): Promise<OrganizationMember> =>
    fetchJsonWithAuth<OrganizationMember>(
      `${ADMIN_ACTIVE_ORG}/members/${encodeURIComponent(String(userId))}`,
      { method: "PUT", body: JSON.stringify({ role }) },
    ),

  removeMember: async (userId: string | number): Promise<void> => {
    await fetchJsonWithAuth<void>(
      `${ADMIN_ACTIVE_ORG}/members/${encodeURIComponent(String(userId))}`,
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
};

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
  // the entered org has to be reported separately or the caller cannot tell
  // which one the audit row recorded.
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


// ── Claude Pool (platform admin) ─────────────────────────────────────────────
// Mirrors services/core/internal/handlers/claudepooladmin. The pool is a
// server-side credential source: admins register Claude setup-tokens for an
// organization and core serves that org's Anthropic traffic on them through
// the ordinary metered /v1/messages funnel. Members never see any of this.

export type ClaudePoolCredentialOrder = "pool_first" | "provider_first";

export interface ClaudePoolSettings {
  organization_id: number;
  enabled: boolean;
  credential_order: ClaudePoolCredentialOrder;
  /** False when TOKAMAK_CLAUDE_POOL_ENABLED is off on core; nothing can be enabled. */
  platform_enabled: boolean;
}

export interface ClaudePoolUsage {
  requests: number;
  tokens: number;
  cost_usd: string;
}

export interface ClaudePoolCredential {
  id: number;
  alias: string;
  shared: boolean;
  token_hint: string;
  token_type: "setup_token" | "api_key";
  status: "active" | "paused" | "revoked" | "invalid";
  user_id?: number;
  created_by: number;
  account_fingerprint?: string;
  rate_limited_until?: string | null;
  util_5h?: number | null;
  util_7d?: number | null;
  util_reset_at?: string | null;
  last_used_at?: string | null;
  created_at: string;
  today?: ClaudePoolUsage;
}

export const claudePoolService = {
  getSettings: async (orgId: number): Promise<{ data: ClaudePoolSettings }> =>
    fetchJsonWithAuth<{ data: ClaudePoolSettings }>(`${ADMIN_ORGS}/${orgId}/claude-pool`),

  updateSettings: async (
    orgId: number,
    body: { enabled: boolean; credential_order?: ClaudePoolCredentialOrder },
  ): Promise<{ data: ClaudePoolSettings }> =>
    fetchJsonWithAuth<{ data: ClaudePoolSettings }>(`${ADMIN_ORGS}/${orgId}/claude-pool`, {
      method: "PUT",
      body: JSON.stringify(body),
    }),

  listCredentials: async (orgId: number): Promise<{ data: ClaudePoolCredential[] }> =>
    fetchJsonWithAuth<{ data: ClaudePoolCredential[] }>(`${ADMIN_ORGS}/${orgId}/claude-pool/credentials`),

  /** The token travels once, in this request body, and is never returned. */
  addCredential: async (
    orgId: number,
    body: { token: string; alias?: string; user_id?: number },
  ): Promise<{ data: ClaudePoolCredential }> =>
    fetchJsonWithAuth<{ data: ClaudePoolCredential }>(`${ADMIN_ORGS}/${orgId}/claude-pool/credentials`, {
      method: "POST",
      body: JSON.stringify(body),
    }),

  setCredentialStatus: async (
    orgId: number,
    credentialId: number,
    action: "pause" | "resume" | "revoke",
  ): Promise<{ data: ClaudePoolCredential }> =>
    fetchJsonWithAuth<{ data: ClaudePoolCredential }>(
      `${ADMIN_ORGS}/${orgId}/claude-pool/credentials/${credentialId}/${action}`,
      { method: "POST" },
    ),
};
