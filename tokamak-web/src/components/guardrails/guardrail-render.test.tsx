import { describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";

import type { GuardrailPolicySummary } from "@/services/guardrail-service";
import { RuleChipList, EnforcementBanner } from "./guardrail-ui";
import { KeysTab } from "./keys-tab";
import { SettingsBody, SettingsTab } from "./settings-tab";
import { TestTab } from "./test-tab";

// Static-markup smoke tests (the web app's Vitest runs in node, no DOM): each
// tab renders its wording without a router or a fetch. Zustand serves its
// initial state to a server render, so store-fed bodies are rendered directly.

const policy = (over: Partial<GuardrailPolicySummary> = {}): GuardrailPolicySummary => ({
  id: "grd_a",
  name: "acme-default",
  description: "",
  enabled: true,
  is_default: true,
  rules: [{ id: "secrets", type: "secrets", stage: "both", action: "mask", enabled: true }],
  version: 7,
  created_by: "u1",
  updated_by: "u1",
  created_at: "2026-10-01T00:00:00Z",
  updated_at: "2026-10-01T00:00:00Z",
  bound_keys: 0,
  matches_7d: 12,
  rules_count: 1,
  ...over,
});

describe("guardrail tabs", () => {
  it("renders the sandbox with the formats, the sample and the no-side-effect note", () => {
    const html = renderToStaticMarkup(<TestTab orgId={1} policies={[policy(), policy({ id: "grd_b", name: "ci-strict", is_default: false })]} initialPolicy="grd_b" />);
    for (const label of ["Plain text", "Chat Completions", "Anthropic Messages", "Responses", "Run test"]) expect(html).toContain(label);
    expect(html).toContain("AKIAZ7Q4W2E6R3T5Y7UA");
    expect(html).toContain("Nothing is sent to a provider, recorded or charged.");
  });

  it("asks for a policy before the sandbox can run", () => {
    expect(renderToStaticMarkup(<TestTab orgId={1} policies={[]} />)).toContain("Nothing to test yet");
  });

  it("renders the settings with the fail mode, retention and the cloak note", () => {
    const settings = { fail_mode: "closed" as const, log_matched_content: true, retention_days: 30, max_scan_bytes: 4 * 1024 * 1024, on_truncate: "allow" as const, cloak_key_version: 2, cloak_key_rotated_at: "2026-09-12T00:00:00Z", updated_by: "u1", updated_at: "2026-09-12T00:00:00Z" };
    const html = renderToStaticMarkup(<SettingsBody orgId={1} settings={settings} cloakAvailable={false} />);
    expect(html).toContain("Let requests through");
    expect(html).toContain("Refuse requests (503 guardrail_unavailable)");
    expect(html).toContain("ck_v2");
    expect(html).toContain("rotated 2026-09-12");
    expect(html).toContain("Cloak is not configured on this deployment; cloak rules mask instead.");
    expect(html).toContain("Matches now keep excerpts");
  });

  it("shows the settings loading state before the store has them", () => {
    expect(renderToStaticMarkup(<SettingsTab orgId={1} />)).toContain("Loading settings");
  });

  it("renders the key-policy note and the disabled-policy warning", () => {
    const html = renderToStaticMarkup(<KeysTab orgId={1} policies={[policy(), policy({ id: "grd_b", name: "ci-strict", is_default: false, enabled: false })]} />);
    expect(html).toContain("Every other key uses the default");
    expect(html).toContain("acme-default");
    expect(html).toContain("A key set to a disabled policy gets no screening at all; it never falls back to the default.");
  });

  it("colours rule chips by action and shows the enforcement banner only when not enforcing", () => {
    const chips = renderToStaticMarkup(<RuleChipList rules={[{ id: "b", type: "pii", stage: "input", action: "block", enabled: true, entities: ["email"] }]} />);
    expect(chips).toContain("PII · block");
    expect(chips).toContain("text-destructive");
    expect(renderToStaticMarkup(<EnforcementBanner enforcement="enforce" />)).toBe("");
    expect(renderToStaticMarkup(<EnforcementBanner enforcement="flag_only" />)).toContain("Flag only");
  });
});
