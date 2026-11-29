import { describe, expect, it } from "vitest";
import type { BreakdownPage } from "@tokamak/analytics";
import type { AgentAssignments } from "@/services/admin-service";
import { agentLabelFrom, buildAgentRows, inactiveKeyCount, inactiveKeySummary, sumRows } from "./agents-data";

const row = (key: string, requests: number, cost: string) => ({
  key,
  label: "",
  request_count: requests,
  total_prompt_tokens: requests * 10,
  total_completion_tokens: requests * 5,
  total_tokens: requests * 15,
  estimated_cost_usd: cost,
  last_active_at: "2026-09-13T12:00:00Z",
});

const usage: BreakdownPage = {
  dimension: "agent",
  rows: [row("claude_code", 4, "0.40"), row("custom:0123456789abcdef", 2, "0.20"), row("custom:fedcba9876543210", 1, "0.10"), row("none", 3, "0.30")],
  total: 4,
  limit: 200,
  offset: 0,
};

const assignments: AgentAssignments = {
  scope: "org",
  organization_id: 1,
  can_view_identities: false,
  agents: [
    { agent_id: "claude_code", agent_type: "claude_code", label: "Claude Code", linked_keys: 2, expired_keys: 4, disabled_keys: 0, revoked_keys: 1, linked_owners: 2, keys: [], keys_omitted: 0, inactive_keys_omitted: 5 },
    { agent_id: "custom:0123456789abcdef", agent_type: "custom", label: "Support assistant", linked_keys: 1, expired_keys: 0, disabled_keys: 0, revoked_keys: 0, linked_owners: 1, keys: [], keys_omitted: 0, inactive_keys_omitted: 0 },
    // Configured, no calls in the period.
    { agent_id: "opencode", agent_type: "opencode", label: "OpenCode", linked_keys: 1, expired_keys: 0, disabled_keys: 1, revoked_keys: 0, linked_owners: 1, keys: [], keys_omitted: 0, inactive_keys_omitted: 1 },
  ],
  unassigned: { agent_id: "", agent_type: "", label: "Unassigned", linked_keys: 3, expired_keys: 4500, disabled_keys: 0, revoked_keys: 3, linked_owners: 2, keys: [], keys_omitted: 0, inactive_keys_omitted: 4503 },
  historical: [{ agent_id: "custom:fedcba9876543210", agent_type: "custom", label: "Research bot", last_assigned_at: "2026-08-01T00:00:00Z" }],
  catalog: ["claude_code", "codex", "opencode", "custom"],
};

describe("agent rows", () => {
  it("joins usage history to current assignments without conflating them", () => {
    const rows = buildAgentRows(usage, assignments, false);
    const byId = new Map(rows.map((r) => [r.agentId, r]));
    // Current group with usage.
    expect(byId.get("claude_code")).toMatchObject({ label: "Claude Code", linkedKeys: 2, revokedKeys: 1, hasCalls: true, retired: false });
    expect(byId.get("claude_code")?.figures?.cost).toBeCloseTo(0.4);
    // Configured agent with no calls is an explicit zero, not omitted.
    expect(byId.get("opencode")).toMatchObject({ hasCalls: false, retired: false, linkedKeys: 1 });
    expect(byId.get("opencode")?.figures).toEqual({ requests: 0, tokens: 0, cost: 0 });
    // Retired identity keeps its usage and its historical label.
    expect(byId.get("custom:fedcba9876543210")).toMatchObject({ label: "Research bot", retired: true, linkedKeys: 0, hasCalls: true });
    // Unassigned is last and carries both the current unassigned keys and the historical unassigned usage.
    expect(rows[rows.length - 1]).toMatchObject({ agentId: "none", label: "Unassigned", linkedKeys: 3, expiredKeys: 4500, revokedKeys: 3, hasCalls: true });
    expect(rows[rows.length - 1].figures?.requests).toBe(3);
  });
  it("counts and describes the inactive keys that still carry an agent", () => {
    const rows = buildAgentRows(usage, assignments, false);
    const byId = new Map(rows.map((r) => [r.agentId, r]));
    // linkedKeys is the ACTIVE count; expired, disabled and revoked keys are kept apart from it.
    expect(byId.get("claude_code")).toMatchObject({ linkedKeys: 2, expiredKeys: 4, disabledKeys: 0, revokedKeys: 1 });
    expect(inactiveKeyCount(byId.get("claude_code")?.group)).toBe(5);
    expect(inactiveKeySummary(byId.get("claude_code")?.group)).toBe("4 expired · 1 revoked");
    expect(inactiveKeySummary(byId.get("opencode")?.group)).toBe("1 disabled");
    expect(inactiveKeySummary(byId.get("custom:0123456789abcdef")?.group)).toBe("");
    // A retired identity has no current keys of any class.
    expect(inactiveKeyCount(byId.get("custom:fedcba9876543210")?.group)).toBe(0);
    expect(inactiveKeySummary(byId.get("none")?.group, (n) => n.toLocaleString("en-US"))).toBe("4,500 expired · 3 revoked");
  });
  it("reconciles: every agent plus Unassigned equals the whole", () => {
    const rows = buildAgentRows(usage, assignments, false);
    const total = sumRows(rows);
    expect(total.requests).toBe(10);
    expect(total.cost).toBeCloseTo(1.0);
  });
  it("leaves figures null while usage loads and labels identities from the projection", () => {
    const rows = buildAgentRows(undefined, assignments, true);
    expect(rows.find((r) => r.agentId === "claude_code")?.figures).toBeNull();
    const label = agentLabelFrom(assignments);
    expect(label("custom:0123456789abcdef")).toBe("Support assistant");
    expect(label("custom:fedcba9876543210")).toBe("Research bot");
    expect(label("codex")).toBe("Codex");
    expect(label("custom:0000000000000000")).toBe("Custom agent (00000000)");
    expect(label("none")).toBe("Unassigned");
  });
});
