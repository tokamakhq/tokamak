import { describe, expect, it } from "vitest";
import { filterFeatures, groupFeatures, needsAttention } from "./platform-status-model";
import type { StatusFeature } from "@/services/platform-status-service";

const feature = (overrides: Partial<StatusFeature>): StatusFeature => ({
  id: "x", name: "X", group: "Platform", description: "", services: ["core"],
  enabled: "yes", configured: "yes", correct: "yes", status: "operational",
  summary: "", checks: [], settings: [], ...overrides,
});

const features = [
  feature({ id: "gateway", name: "API gateway" }),
  feature({ id: "payments", group: "Billing", status: "misconfigured", configured: "no", settings: ["TOKAMAK_BILLING_STRIPE_WEBHOOK_SECRET"] }),
  feature({ id: "claude-pool", group: "Inference", enabled: "no", status: "disabled" }),
  feature({ id: "oidc", status: "unknown", configured: "unknown" }),
  feature({ id: "preview", enabled: "unknown", status: "unknown" }),
];

describe("status filters", () => {
  it("needs attention covers broken, degraded and unverified enabled features only", () => {
    expect(features.filter(needsAttention).map((f) => f.id)).toEqual(["payments", "oidc"]);
  });
  it("filters by enablement and searches setting names", () => {
    expect(filterFeatures(features, "disabled", "").map((f) => f.id)).toEqual(["claude-pool"]);
    expect(filterFeatures(features, "enabled", "").map((f) => f.id)).toEqual(["gateway", "payments", "oidc"]);
    expect(filterFeatures(features, "all", "webhook_secret").map((f) => f.id)).toEqual(["payments"]);
  });
  it("groups in the server's order", () => {
    expect(groupFeatures(features).map(([group]) => group)).toEqual(["Platform", "Billing", "Inference"]);
  });
});
