// Admin Types for User, Provider, Model, and Tool Management

// User Management Types
interface UserProfile {
  id: string;
  email?: string;
  username?: string;
  first_name?: string;
  last_name?: string;
  name?: string;
  picture?: string;
  object: string;
  role?: string;
  is_admin?: boolean;
  has_internal_access?: boolean;
  enabled?: boolean;
  active?: boolean;
  created_at?: string;
  updated_at?: string;
  last_login_at?: string;
  groups?: Group[];
  roles?: string[];
}

interface Group {
  id: string;
  name: string;
  path?: string;
  feature_flags?: string[];
  created_at?: string;
  updated_at?: string;
}

interface FeatureFlag {
  id: string;
  key: string;
  name: string;
  description?: string;
  enabled?: boolean;
  created_at?: string;
  updated_at?: string;
}

// Provider Types
interface Provider {
  id: string;
  name: string;
  vendor: string;
  // Provider kind resolved by the backend from vendor (e.g. "openai",
  // "serper", "exa", "deepseek_search").
  kind?: string;
  base_url?: string;
  endpoints?: Endpoint[];
  active: boolean;
  category?: string;
  model_count?: number;
  model_active_count?: number;
  metadata?: Record<string, unknown>;
  created_at?: string;
  updated_at?: string;
}

interface Endpoint {
  url: string;
  weight?: number;
  priority?: number;
  healthy?: boolean;
}

// Single line in the canonical Pricing shape returned by the backend.
// `amount_micro_usd` is the rate per 1K tokens in micro-USD
// ($1 = 1_000_000 µUSD), so $15/1M tokens = $0.015/1K = 15000 µUSD/1K.
interface PriceLine {
  unit:
    | "per_1k_prompt_tokens"
    | "per_1k_completion_tokens"
    | "per_1k_cache_creation_tokens"
    | "per_1k_cache_creation_1h_tokens"
    | "per_1k_cache_read_tokens"
    | "per_request"
    | "per_image"
    | "per_web_search"
    | "per_internal_reasoning"
    | "per_1k_audio_input_tokens"
    | "per_1k_audio_cache_read_tokens"
    | "per_1k_audio_output_tokens"
    | "per_1k_image_input_tokens"
    | "per_1k_image_cache_read_tokens"
    | "per_1k_audio_input_seconds";
  amount_micro_usd: number;
  currency: string;
}

// One client-visible second name for a model. /v1/models lists the alias in
// place of the model's id; requests naming either resolve to the model and
// usage is recorded on the id. One alias per model, one model per alias.
interface ModelAlias {
  model_public_id: string;
  alias: string;
  created_at: string;
  updated_at: string;
  // A synced model now uses this alias as its own id, so requests naming it
  // reach that model and /v1/models lists this model under its id instead.
  shadowed?: boolean;
}

// Provider Model Types
interface ProviderModel {
  id: string;
  // The numeric id the Models area's offering routes take.
  offering_id?: number;
  provider_id: string;
  provider_vendor: string;
  model_catalog_id?: string;
  model_public_id: string;
  provider_original_model_id: string;
  model_display_name: string;
  category: string;
  category_order_number?: number;
  model_order_number?: number;
  // Canonical pricing shape from the backend: a flexible Lines[] list where
  // each line carries a per-1K-tokens rate in micro-USD ($1 = 1_000_000 µUSD).
  // The admin UI flattens these to per-million-token rates for editing via
  // flattenPricing() / buildPricingPayload() in provider-models-management.tsx.
  pricing: {
    lines?: PriceLine[];
    // Legacy flat shape retained for older callers; populated by the FE
    // converter when present so existing UI bits keep rendering. Prefer .lines.
    prompt?: number;
    completion?: number;
    image?: number;
    request?: number;
    cache_creation?: number;
    cache_read?: number;
  };
  // "manual" once an admin has set the price: native sync then leaves it alone.
  pricing_source?: "synced" | "manual";
  token_limits?: {
    context_length?: number;
    max_completion_tokens?: number;
  };
  family?: string;
  active: boolean;
  supports_audio?: boolean;
  supports_embeddings?: boolean;
  supports_images?: boolean;
  supports_reasoning?: boolean;
  supports_instruct?: boolean;
  supports_video?: boolean;
  supports_tools?: boolean;
  supports_browser?: boolean;
  created_at?: number;
  updated_at?: number;
}

interface ProviderModelPreview {
  model_public_id: string;
  provider_original_model_id: string;
  model_display_name: string;
  category: string;
  category_order_number?: number;
  model_order_number?: number;
  pricing: ProviderModel["pricing"];
  token_limits?: ProviderModel["token_limits"];
  family?: string;
  supports_audio?: boolean;
  supports_embeddings?: boolean;
  supports_images?: boolean;
  supports_reasoning?: boolean;
  supports_instruct?: boolean;
  supports_video?: boolean;
  supports_tools?: boolean;
  supports_browser?: boolean;
  already_synced: boolean;
  active: boolean;
  provider_model_public_id?: string;
}

// Model Catalog Types
interface ModelCatalog {
  id: string;
  public_id: string;
  model_display_name?: string;
  description?: string;
  supported_parameters?: unknown;
  architecture?:
    | string
    | {
        modality?: string;
        input_modalities?: string[] | null;
        output_modalities?: string[] | null;
        tokenizer?: string;
        instruct_type?: string | null;
      };
  tags?: string[];
  notes?: string;
  context_length?: number;
  is_moderated?: boolean;
  active?: boolean;
  extras?: Record<string, unknown>;
  status?: string;
  family?: string;
  experimental?: boolean;
  requires_feature_flag?: string | null;
  supports_images?: boolean;
  supports_embeddings?: boolean;
  supports_reasoning?: boolean;
  supports_instruct?: boolean;
  supports_audio?: boolean;
  supports_video?: boolean;
  supports_tools?: boolean;
  supports_browser?: boolean;
  last_synced_at?: number;
  created_at?: number;
  updated_at?: number;
}

// API Response Types
interface ListResponse<T> {
  data: T[];
  total?: number;
  limit?: number;
  offset?: number;
}

interface OrganizationMember {
  id: string;
  internal_id: number;
  organization_id: number;
  user_id: number;
  role: "admin" | "manager" | "member";
  // Marks the org's single owner. The roster row still carries role "admin" —
  // ownership lives on the organization (owner_id) and in the RBAC owner
  // grant, so it is reported separately. Ownership is transferred from the
  // platform Organizations page, never by editing this row.
  is_owner?: boolean;
  // Populated by the active-org members endpoint (server-side users join) so
  // the org Members page can show people by name/email.
  email?: string;
  name?: string;
  joined_at: string;
  created_at: string;
  updated_at: string;
}

interface OrganizationRepository {
  id: string;
  internal_id: number;
  organization_id: number;
  installation_id?: number;
  repo_full_name: string;
  repo_owner: string;
  repo_name: string;
  default_branch?: string;
  status: "active" | "unknown" | "permission_lost" | "removed";
  created_at: string;
  updated_at: string;
}

interface SyncProviderResponse {
  synced_models_count: number;
  discovered_models_count?: number;
  selected_models_count?: number;
  message?: string;
}

interface BatchUpdateResponse {
  updated_count: number;
  message?: string;
}

// API Key Types
interface ApiKey {
  id: string;
  name: string;
  key?: string;
  prefix?: string;
  suffix?: string;
  source?: string;
  is_system?: boolean;
  // Org the key is pinned to (omitted/0 = floating, follows the active org).
  organization_id?: number;
  created_at: string;
  expires_at?: string;
  revoked_at?: string;
  last_used?: string;
  status?: "active" | "revoked" | "expired";
}

interface CreateApiKeyRequest {
  name: string;
  // Optional: pin the key to a specific org the caller belongs to. When
  // omitted, the backend falls back to the caller's active org. Backend
  // validates membership and 403s if the caller is not a member.
  organization_id?: number;
}

interface CreateApiKeyResponse {
  id: string;
  name: string;
  key: string;
  created_at: number;
}

interface ListApiKeysResponse {
  items: ApiKey[];
}

// Usage Types
interface UsageSummary {
  model: string;
  provider: string;
  total_prompt_tokens: number;
  total_completion_tokens: number;
  total_tokens: number;
  request_count: number;
  estimated_cost_usd: string;
  cache_read_tokens?: number;
  cache_creation_tokens?: number;
  source?: "proxy" | "otlp";
}

interface UsagePeriod {
  start_date: string;
  end_date: string;
}

interface UsageResponse {
  period: UsagePeriod;
  total_usage: UsageSummary;
  by_model: UsageSummary[];
  by_provider: UsageSummary[];
}

interface ActivityBucket {
  bucket_time: string;
  total_prompt_tokens: number;
  total_completion_tokens: number;
  total_tokens: number;
  request_count: number;
}

interface DailyAggregate {
  date: string;
  total_prompt_tokens: number;
  total_completion_tokens: number;
  total_tokens: number;
  request_count: number;
  estimated_cost_usd: string;
}

interface AdminUsageSummary {
  model: string;
  provider: string;
  total_prompt_tokens: number;
  total_completion_tokens: number;
  total_tokens: number;
  request_count: number;
  estimated_cost_usd?: string;
  cache_read_tokens?: number;
  cache_creation_tokens?: number;
  source?: string;
  user_agent?: string;
  client_name?: string;
}

// Admin Usage Types
interface UserDailyUsageDetail {
  date: string;
  total_tokens: number;
  request_count: number;
}

interface UserHourlyUsageDetail {
  hour: number;
  total_tokens: number;
  request_count: number;
}

interface UserUsageDetail {
  user_id: string;
  email?: string;
  username?: string;
  /** Display name: a person's, or the agent's when principal_kind is "agent" (agents have no email). */
  name?: string;
  principal_kind?: "agent";
  total_prompt_tokens: number;
  total_completion_tokens: number;
  total_tokens: number;
  request_count: number;
  estimated_cost_usd?: string;
  by_model?: AdminUsageSummary[];
  by_provider?: AdminUsageSummary[];
  daily_usage?: UserDailyUsageDetail[];
  hourly_usage?: UserHourlyUsageDetail[];
}

interface AllUsersUsageResponse {
  period: UsagePeriod;
  users: UserUsageDetail[];
  total: number;
}

interface PlatformUsageResponse {
  period: UsagePeriod;
  total_usage: AdminUsageSummary;
  by_model: AdminUsageSummary[];
  by_provider: AdminUsageSummary[];
  top_users: UserUsage[];
  owner_cost_usd?: string;
}

interface UserUsage {
  user_id: string;
  email?: string;
  total_prompt_tokens: number;
  total_completion_tokens: number;
  total_tokens: number;
  request_count: number;
  estimated_cost_usd?: string;
}

interface OrgUsageSummary {
  organization_id: number;
  organization_name: string;
  /** True for the id-0 bucket: rows that carry no organization at all. */
  unattributed?: boolean;
  total_prompt_tokens: number;
  total_completion_tokens: number;
  total_tokens: number;
  request_count: number;
  estimated_cost_usd: string;
  active_users: number;
}

interface OrgUsageResponse {
  period: UsagePeriod;
  organizations: OrgUsageSummary[];
}

// Statistics Types
interface StatRow {
  min: number;
  mean: number;
  max: number;
}

interface UsageStatistics {
  period: UsagePeriod;
  total_days: number;
  total_periods: number;
  granularity: string;
  tokens_per_day: StatRow;
  requests_per_day: StatRow;
  active_users_per_day: StatRow;
}

// Daily Trends Types
interface PlatformDailyTrend {
  date: string;
  total_prompt_tokens: number;
  total_completion_tokens: number;
  total_tokens: number;
  request_count: number;
  active_users: number;
  estimated_cost_usd: string;
}

// Leaderboard Types
interface UserDailyUsage {
  date: string;
  total_tokens: number;
}

interface LeaderboardEntry {
  rank: number;
  user_id: string;
  email?: string;
  username?: string;
  total_prompt_tokens: number;
  total_completion_tokens: number;
  total_tokens: number;
  request_count: number;
  estimated_cost_usd?: string;
  daily_avg_tokens: number;
  /** Average tokens per request (total_tokens / request_count). */
  avg_tokens_per_request?: number;
  /** @deprecated Use avg_tokens_per_request. Kept while BE ships the alias. */
  performance: number;
  daily_usage?: UserDailyUsage[];
}

interface LeaderboardResponse {
  period: UsagePeriod;
  entries: LeaderboardEntry[];
  total: number;
  limit: number;
  offset: number;
}

// Usage Limit Types
type UsageLimitScopeKind = "platform" | "organization" | "user" | "team";
type UsageLimitAllocation = "shared" | "per_user";
type UsageLimitEnforcementMode = "observe" | "block";

interface UsageLimitAmount {
  requests?: number;
  total_tokens?: number;
  cost_usd?: string | number;
}

interface UsageLimitPolicy {
  id: number;
  scope_kind: UsageLimitScopeKind;
  scope_id?: number | null;
  allocation: UsageLimitAllocation;
  window_kind?: "fixed" | "calendar_month";
  window_seconds: number;
  limit_usd?: string | number | null;
  limit_requests?: number | null;
  limit_total_tokens?: number | null;
  provider?: string | null;
  model?: string | null;
  source?: string | null;
  enabled: boolean;
  enforcement_mode: UsageLimitEnforcementMode;
  description?: string | null;
  created_at?: string;
  updated_at?: string;
}

interface UsageLimitWindow {
  id: number;
  policy_id: number;
  subject_key: string;
  window_start: string;
  window_end: string;
  used_requests: number;
  used_total_tokens: number;
  used_cost_usd: string | number;
  reserved_requests: number;
  reserved_total_tokens: number;
  reserved_cost_usd: string | number;
  status: string;
  created_at?: string;
  updated_at?: string;
}

interface UsageLimitDecision {
  policy: UsageLimitPolicy;
  window: UsageLimitWindow;
  subject_key: string;
  would_exceed: boolean;
  remaining: UsageLimitAmount;
  used: UsageLimitAmount;
  reserved: UsageLimitAmount;
  limit: UsageLimitAmount;
}

interface UsageLimitStatus {
  allowed: boolean;
  reservation_group_id?: string;
  decisions: UsageLimitDecision[];
  violations?: UsageLimitDecision[];
  retry_after_seconds?: number;
  reset_at?: string;
}

interface UsageLimitPolicyPayload {
  scope_kind: UsageLimitScopeKind;
  scope_id?: number | null;
  allocation?: UsageLimitAllocation;
  window_seconds?: number;
  limit_usd?: string | number | null;
  limit_requests?: number | null;
  limit_total_tokens?: number | null;
  provider?: string | null;
  model?: string | null;
  source?: string | null;
  enabled?: boolean;
  enforcement_mode?: UsageLimitEnforcementMode;
  description?: string | null;
}

// Hierarchy (top-down enforcement) types
type UsageLimitDimension = "usd" | "requests" | "total_tokens";

interface UsageLimitClampViolation {
  policy_id?: number;
  dimension: UsageLimitDimension;
  requested_limit: string | number;
  requested_window_seconds: number;
  parent_policy_id: number;
  parent_scope_kind: UsageLimitScopeKind;
  parent_limit: string | number;
  parent_window_kind?: "fixed" | "calendar_month";
  parent_window_seconds: number;
  windows_differ?: boolean;
}

interface UsageLimitWriteWarnings {
  children_exceeding?: UsageLimitClampViolation[];
}

// Policy create/update responses keep the policy fields at the top level and
// add optional hierarchy warnings (e.g. descendants a tightened parent caps).
interface UsageLimitWriteResult extends UsageLimitPolicy {
  warnings?: UsageLimitWriteWarnings;
}

interface EffectiveLimitDimension {
  dimension: UsageLimitDimension;
  limit: string | number;
  window_kind?: "fixed" | "calendar_month";
  window_seconds: number;
  source_policy_id: number;
  source_scope_kind: UsageLimitScopeKind;
  source_allocation: UsageLimitAllocation;
  enforcement_mode: UsageLimitEnforcementMode;
}

interface EffectiveLimitGroup {
  provider?: string | null;
  model?: string | null;
  source?: string | null;
  dimensions: EffectiveLimitDimension[];
}

interface EffectiveLimitsResult {
  scope_kind: UsageLimitScopeKind;
  scope_id?: number | null;
  groups: EffectiveLimitGroup[];
}

// Platform Stats Types (for stats cards)
interface PlatformStats {
  period: UsagePeriod;
  total_users: number;
  total_tokens: number;
  total_requests: number;
  top_user_tokens: number;
  top_user_id: string;
  top_user_email?: string;
}

// Enhanced User Usage Detail Types (for user modal)
interface DailyUsageDetail {
  date: string;
  total_tokens: number;
  request_count: number;
}

interface UserUsageDetailEnhanced {
  user_id: string;
  email?: string;
  username?: string;
  joined_date?: string;
  total_prompt_tokens: number;
  total_completion_tokens: number;
  total_tokens: number;
  request_count: number;
  days_active: number;
  global_rank: number;
  daily_avg_tokens: number;
  peak_usage_day?: DailyUsageDetail;
  most_used_model?: string;
  last_updated: string;
  by_model?: AdminUsageSummary[];
  by_provider?: AdminUsageSummary[];
  daily_usage?: DailyUsageDetail[];
}

// Platform settings (admin config). Editable rows are core-owned settings
// persisted as admin_config overrides; read-only rows (editable=false) carry
// catalog metadata only — peer-service rows never claim live values.
interface AdminConfigEntry {
  id: number;
  config_key: string;
  config_value: string;
  env_value: string;
  source: "env" | "admin";
  is_sensitive: boolean;
  category: string;
  description: string;
  updated_by?: string;
  created_at: string;
  updated_at: string;
  status?: "synced" | "missing" | "overridden" | "reported" | "mixed" | "unobserved";
  service: string;
  runtime_name: string;
  value_type: "string" | "int" | "float" | "bool" | "duration";
  options?: string[];
  default_value: string;
  applied_value: string;
  reload_class?: "hot" | "restart";
  editable: boolean;
  pending_restart: boolean;
}

// ============================================================================
// Catalog admin: models, provider offerings and versioned prices.
// The API is /v1/admin/models/manage. Ids are numeric. Prices are the Pricing
// shape in micro-USD (per 1K for the per_1k_* units, per occurrence for the
// flat ones); preview totals are USD decimal strings.
// ============================================================================

type CatalogLifecycle = "draft" | "live" | "retired";

interface CatalogPricing {
  // null when the backend has no lines at all.
  lines: PriceLine[] | null;
}

interface CatalogTokenLimits {
  context_length: number;
  max_completion_tokens: number;
}

interface CatalogModel {
  id: number;
  public_id: string;
  display_name: string;
  family: string;
  description: string | null;
  context_length: number | null;
  max_completion_tokens: number | null;
  supports_images: boolean;
  supports_embeddings: boolean;
  supports_reasoning: boolean;
  supports_instruct: boolean;
  supports_audio: boolean;
  supports_video: boolean;
  supports_tools: boolean;
  supports_browser: boolean;
  requires_feature_flag: string | null;
  lifecycle: CatalogLifecycle;
  created_at: string;
  updated_at: string;
}

interface CatalogUnitRange {
  unit: PriceLine["unit"];
  min_amount_micro_usd: number;
  max_amount_micro_usd: number;
}

interface CatalogModelSummary {
  id: number;
  public_id: string;
  display_name: string;
  lifecycle: CatalogLifecycle;
  default_sell_price: CatalogPricing | null;
  cost_range: CatalogUnitRange[];
  offering_count: number;
  eligible_offering_count: number;
}

interface CatalogModelList {
  data: CatalogModelSummary[];
  total: number;
}

type CatalogSellSource = "override" | "default" | "none";
type CatalogCostSource = "manual" | "synced" | "legacy" | "none";

interface CatalogPriceInEffect<S extends string> {
  price: CatalogPricing | null;
  source: S;
  version_id: number | null;
}

interface CatalogOffering {
  id: number;
  public_id: string;
  model_id: number | null;
  provider_id: number;
  provider_name: string;
  provider_active: boolean;
  // What is sent upstream (provider_original_model_id).
  upstream_model_id: string;
  active: boolean;
  // Active, not paused, on an active provider.
  eligible: boolean;
  // Lowest serves first; null sorts last.
  route_position: number | null;
  paused_at: string | null;
  paused_reason: "admin" | "missed_syncs" | null;
  missed_syncs: number;
  token_limits: CatalogTokenLimits | null;
  sell: CatalogPriceInEffect<CatalogSellSource>;
  cost: CatalogPriceInEffect<CatalogCostSource>;
}

interface CatalogModelDetail {
  model: CatalogModel;
  // Route order: first to serve first.
  offerings: CatalogOffering[];
}

// The editable attributes of a model. An absent field is left unchanged.
interface CatalogModelAttributes {
  display_name?: string;
  family?: string;
  description?: string;
  context_length?: number;
  max_completion_tokens?: number;
  supports_images?: boolean;
  supports_embeddings?: boolean;
  supports_reasoning?: boolean;
  supports_instruct?: boolean;
  supports_audio?: boolean;
  supports_video?: boolean;
  supports_tools?: boolean;
  supports_browser?: boolean;
  // "" clears it.
  requires_feature_flag?: string;
}

interface CreateCatalogModelRequest extends CatalogModelAttributes {
  public_id: string;
  discovered_model_id?: number;
  default_price?: CatalogPricing;
  reason: string;
}

interface UpdateCatalogModelRequest extends CatalogModelAttributes {
  // Changeable only while the model is a draft.
  public_id?: string;
  reason: string;
}

interface CatalogLifecycleResult {
  model: CatalogModel;
  warnings: string[];
}

interface UpdateCatalogOfferingRequest {
  active?: boolean;
  paused?: boolean;
  token_limits?: CatalogTokenLimits;
  // The upstream id the confirmation was made for; the server refuses the
  // write with 409 once the offering forwards to another one.
  expected_upstream_model_id?: string;
  reason: string;
}

interface CatalogFirstOffering {
  offering_id: number;
  sell_price: CatalogPricing | null;
}

interface CatalogReorderResult {
  offerings: CatalogOffering[];
  before: CatalogFirstOffering | null;
  after: CatalogFirstOffering | null;
}

interface CatalogSellPriceVersion {
  id: number;
  model_id: number;
  // null for the model default.
  offering_id: number | null;
  price: CatalogPricing;
  effective_from: string;
  superseded_at: string | null;
  open: boolean;
  created_by: number | null;
  reason: string;
}

interface CatalogSellPriceHistory {
  default: CatalogSellPriceVersion[];
  overrides: { offering_id: number; versions: CatalogSellPriceVersion[] }[];
}

interface CatalogCostVersion {
  id: number;
  offering_id: number;
  price: CatalogPricing;
  source: "legacy" | "synced" | "manual";
  effective_from: string;
  superseded_at: string | null;
  open: boolean;
  created_by: number | null;
  reason: string;
}

interface CatalogPricePreview {
  since: string;
  offering_ids: number[];
  requests: number;
  // USD decimal strings.
  // Settled customer charges of the settled_requests that carry one.
  charged_usd: string;
  settled_requests: number;
  // Recorded estimated_cost_usd of the other requests: an analytics estimate,
  // never a charge (billing bypassed or off, shadow/free, not settled yet).
  unsettled_estimate_usd: string;
  current_usd: string;
  proposed_usd: string;
  difference_usd: string;
  organizations: number;
  // Share of requests matched by model and provider name (no routing decision).
  fallback_share: number;
  // Requests with no routing decision whose provider serves several of the
  // offerings at different prices. Left out of requests and every total.
  ambiguous_fallback_rows: number;
  // Realtime turns and speech requests: their token counts are not split by
  // class, so they cannot be re-rated. Left out of requests and every total.
  voice_rows: number;
  // Requests whose stored token counts the rater refuses (for example more
  // 1-hour cache writes than cache writes). Left out of requests and every total.
  unrateable_rows: number;
  // Requests recorded without reported usage (an upstream failure): settlement
  // charged nothing. Left out of requests and every total.
  unreported_rows: number;
  // Requests whose recorded source names no billing dialect, so which counts
  // settlement charged is unknown. Left out of requests and every total.
  unknown_dialect_rows: number;
  // Priced units the stored usage cannot reconstruct; the totals leave them out.
  unrated_units: PriceLine["unit"][];
}

// The cost versions an inbox row showed when the admin decided; null when it
// showed none. The server refuses the decision (409) if either has changed.
interface SeenCostVersions {
  seen_synced_cost_id: number | null;
  seen_effective_cost_id: number | null;
}

interface CatalogCostDecisionRequest extends SeenCostVersions {
  accept: boolean;
  reason: string;
}

type CatalogDiscoveryView = "new" | "price_changed" | "gone";

interface CatalogDiscoveredModel {
  id: number;
  provider_id: number;
  upstream_model_id: string;
  reported_price: CatalogPricing | null;
  reported_limits: CatalogTokenLimits | null;
  suggested_model_public_id: string | null;
  offering_id: number | null;
  first_seen_at: string;
  last_seen_at: string;
  ignored_at: string | null;
  acknowledged_cost_version_id: number | null;
  // Set on list rows only (mapped rows).
  missed_syncs?: number;
  paused_at?: string | null;
  effective_cost?: CatalogCostVersion | null;
  newest_synced_cost?: CatalogCostVersion | null;
}
