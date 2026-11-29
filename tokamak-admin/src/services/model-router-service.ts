import { fetchJsonWithAuth } from "@/lib/api-client";

declare const TOKAMAK_API_BASE_URL: string;

// The `tokamak/auto` routing policies (core domain/modelrouter): a request
// that names the virtual model is classified by a Jev (TypeSafe) System One
// model into one of the policy's tiers, cheapest first, and served by the
// first available model of that tier. Platform scope, admin.models.manage.

export interface ModelRouterTier {
  name: string;
  description: string;
  models: string[];
  /** Per candidate, the kinds of work (tasks) it goes first for within this tier. */
  strengths?: Record<string, string[]>;
}

/** One kind of work the classifier names alongside the tier. */
export interface ModelRouterTask {
  name: string;
  description: string;
}

export interface ModelRouterPolicyInput {
  enabled: boolean;
  classifier_model: string;
  min_confidence?: number;
  classifier_timeout_ms?: number;
  fallback_tier?: string;
  tiers: ModelRouterTier[];
  /** Empty: no kind-of-work question, and no strengths. */
  tasks?: ModelRouterTask[];
  task_min_confidence?: number;
  /** Try the model family of the request's API first (anthropic/* for Messages, openai/* for Responses). */
  prefer_native_api?: boolean;
  /** Start a follow-up that corrects the previous answer one tier above that answer's. */
  escalate_on_correction?: boolean;
  /** Keep a session on its model from this request size on (tokens); 0 is off. */
  sticky_min_context_tokens?: number;
}

export interface ModelRouterPolicy
  extends Required<
    Omit<
      ModelRouterPolicyInput,
      "fallback_tier" | "tasks" | "task_min_confidence" | "prefer_native_api" | "escalate_on_correction" | "sticky_min_context_tokens"
    >
  > {
  tasks: ModelRouterTask[];
  task_min_confidence: number;
  prefer_native_api: boolean;
  escalate_on_correction: boolean;
  sticky_min_context_tokens: number;
  scope: "platform" | "organization";
  organization_id?: number;
  organization_name?: string;
  fallback_tier?: string;
  version: number;
  updated_by?: number;
  created_at: string;
  updated_at: string;
}

export interface ModelRouterDefaults {
  virtual_model: string;
  classifier_model: string;
  min_confidence: number;
  classifier_timeout_ms: number;
  tiers: ModelRouterTier[];
  /** The evaluated kinds of work, to start a policy's taxonomy from. */
  tasks: ModelRouterTask[];
  task_min_confidence: number;
  /** What a new policy is offered; a stored policy without them has both off. */
  escalate_on_correction: boolean;
  sticky_min_context_tokens: number;
}

export interface ModelRouterPolicyList {
  defaults: ModelRouterDefaults;
  platform: ModelRouterPolicy | null;
  organizations: ModelRouterPolicy[];
}

export interface ModelRouterRejection {
  model: string;
  tier: string;
  reason: "unavailable" | "not_generative" | "access_policy" | "context_window" | "other_provider";
}

export interface ModelRouterDecision {
  requested: string;
  model: string;
  tier: string;
  /** Tier's position in the policy, 0 = the cheapest. */
  tier_rank: number;
  classified_tier?: string;
  reason:
    | "classified"
    | "low_confidence_escalated"
    | "classifier_failed"
    | "no_request_text"
    | "classifier_skipped"
    | "continuation"
    | "correction_escalated";
  confidence?: number;
  probabilities?: Record<string, number>;
  /** The kind of work the classifier named; task_applied when it was confident enough to order the tier. */
  task?: string;
  task_confidence?: number;
  task_applied?: boolean;
  /** Why a model other than the tier's first servable one served. */
  picked_by?: "strength" | "native_api";
  /** The follow-up corrects an earlier answer (asked only when there are earlier prompts). */
  correction?: boolean;
  correction_probability?: number;
  /** How the previous turn was routed: the session memory's, or the preview's stated model. */
  previous_model?: string;
  previous_tier?: string;
  previous_tier_rank?: number;
  /** Kept on the previous turn's model for its prompt cache. */
  sticky?: boolean;
  classifier: string;
  classifier_version?: string;
  classifier_latency_ms?: number;
  classifier_input_tokens?: number;
  classifier_error?: string;
  cached?: boolean;
  policy_scope: string;
  policy_version: number;
  access_policy_observed?: boolean;
  context_window_ignored?: boolean;
  continuation_unpinned?: boolean;
  rejected?: ModelRouterRejection[];
  /** The always-strongest-tier alternative the usage row prices the request at. */
  baseline_model?: string;
}

export interface ModelRouterPreview {
  decision: ModelRouterDecision | null;
  error?: string;
}

const BASE = () => `${TOKAMAK_API_BASE_URL}v1/admin/models/router`;

export const modelRouterService = {
  list: async (): Promise<ModelRouterPolicyList> =>
    fetchJsonWithAuth<ModelRouterPolicyList>(BASE()),

  savePlatform: async (policy: ModelRouterPolicyInput): Promise<ModelRouterPolicy> =>
    fetchJsonWithAuth<ModelRouterPolicy>(`${BASE()}/platform`, {
      method: "PUT",
      body: JSON.stringify(policy),
    }),

  saveOrganization: async (
    organizationId: number,
    policy: ModelRouterPolicyInput,
  ): Promise<ModelRouterPolicy> =>
    fetchJsonWithAuth<ModelRouterPolicy>(`${BASE()}/organizations/${organizationId}`, {
      method: "PUT",
      body: JSON.stringify(policy),
    }),

  deleteOrganization: async (organizationId: number): Promise<void> =>
    fetchJsonWithAuth<void>(`${BASE()}/organizations/${organizationId}`, { method: "DELETE" }),

  preview: async (body: {
    organization_id?: number;
    prompt: string;
    earlier_prompts?: string[];
    policy?: ModelRouterPolicyInput;
    /** The API the sample arrives on; what prefer_native_api orders by. */
    dialect?: "chat" | "messages" | "responses";
    /** The model that answered the earlier prompts, as a session would remember it. */
    previous_model?: string;
    /** The request size to assume, for the stickiness threshold and context windows. */
    context_tokens?: number;
  }): Promise<ModelRouterPreview> =>
    fetchJsonWithAuth<ModelRouterPreview>(`${BASE()}/preview`, {
      method: "POST",
      body: JSON.stringify(body),
    }),
};

/** policyInput strips a stored policy down to the fields a save accepts. */
export function policyInput(p: ModelRouterPolicy): ModelRouterPolicyInput {
  return {
    enabled: p.enabled,
    classifier_model: p.classifier_model,
    min_confidence: p.min_confidence,
    classifier_timeout_ms: p.classifier_timeout_ms,
    fallback_tier: p.fallback_tier ?? "",
    tiers: p.tiers.map(copyTier),
    tasks: (p.tasks ?? []).map((t) => ({ ...t })),
    task_min_confidence: p.task_min_confidence,
    prefer_native_api: p.prefer_native_api,
    escalate_on_correction: p.escalate_on_correction ?? false,
    sticky_min_context_tokens: p.sticky_min_context_tokens ?? 0,
  };
}

function copyTier(t: ModelRouterTier): ModelRouterTier {
  const out: ModelRouterTier = { name: t.name, description: t.description, models: [...t.models] };
  if (t.strengths) out.strengths = Object.fromEntries(Object.entries(t.strengths).map(([m, ks]) => [m, [...ks]]));
  return out;
}

/** draftFromDefaults is the starting point for a new policy. */
export function draftFromDefaults(d: ModelRouterDefaults): ModelRouterPolicyInput {
  return {
    enabled: false,
    classifier_model: d.classifier_model,
    min_confidence: d.min_confidence,
    classifier_timeout_ms: d.classifier_timeout_ms,
    fallback_tier: "",
    tiers: d.tiers.map(copyTier),
    tasks: (d.tasks ?? []).map((t) => ({ ...t })),
    task_min_confidence: d.task_min_confidence,
    prefer_native_api: true,
    escalate_on_correction: d.escalate_on_correction ?? true,
    sticky_min_context_tokens: d.sticky_min_context_tokens ?? 20000,
  };
}
