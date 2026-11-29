import { describe, expect, it, vi } from "vitest";

vi.mock("@/lib/api-client", () => ({ fetchJsonWithAuth: vi.fn() }));

import { draftFromDefaults, policyInput, type ModelRouterDefaults, type ModelRouterPolicy } from "./model-router-service";

const defaults: ModelRouterDefaults = {
  virtual_model: "tokamak/auto",
  classifier_model: "jev/jev-latest",
  min_confidence: 0.5,
  classifier_timeout_ms: 1500,
  tiers: [
    { name: "fast", description: "easy", models: [] },
    { name: "frontier", description: "hard", models: [] },
  ],
  tasks: [],
  task_min_confidence: 0.5,
  escalate_on_correction: true,
  sticky_min_context_tokens: 20000,
};

describe("model router policy drafts", () => {
  it("offers a new policy the follow-up settings the defaults recommend", () => {
    const draft = draftFromDefaults(defaults);
    expect(draft.escalate_on_correction).toBe(true);
    expect(draft.sticky_min_context_tokens).toBe(20000);
    expect(draft.enabled).toBe(false);
  });

  it("keeps a stored policy's follow-up settings, and reads a policy from before them as off", () => {
    const stored = {
      ...draftFromDefaults(defaults),
      tasks: [],
      task_min_confidence: 0.5,
      prefer_native_api: false,
      escalate_on_correction: false,
      sticky_min_context_tokens: 32000,
      scope: "platform",
      version: 3,
      created_at: "",
      updated_at: "",
    } as ModelRouterPolicy;
    expect(policyInput(stored)).toMatchObject({ escalate_on_correction: false, sticky_min_context_tokens: 32000 });
    const older = { ...stored } as Partial<ModelRouterPolicy>;
    delete older.escalate_on_correction;
    delete older.sticky_min_context_tokens;
    expect(policyInput(older as ModelRouterPolicy)).toMatchObject({ escalate_on_correction: false, sticky_min_context_tokens: 0 });
  });
});
