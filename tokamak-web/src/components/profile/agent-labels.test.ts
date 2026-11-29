import { describe, expect, it } from "vitest";
import { agentAssignmentEditable, agentAssignmentLabel, agentClassificationSupported, agentTypeLabel } from "./agent-labels";

const base: ApiKey = {
  id: "k1",
  name: "Dev key",
  created_at: "2026-09-01T00:00:00Z",
  kind: "inference",
  organization_id: 1,
  billing_subject_id: "org_0123456789abcdef",
  binding_state: "bound",
  unbound: false,
  agent_revision: 0,
};

describe("agent labels", () => {
  it("names built-ins, custom labels and the unassigned state", () => {
    expect(agentAssignmentLabel({ agent_type: "claude_code" })).toBe("Claude Code");
    expect(agentAssignmentLabel({ agent_type: "custom", agent_label: "Support assistant" })).toBe("Support assistant");
    expect(agentAssignmentLabel({ agent_type: "custom", agent_label: "" })).toBe("Custom agent");
    expect(agentAssignmentLabel({})).toBe("Unassigned");
    expect(agentTypeLabel("opencode")).toBe("OpenCode");
    expect(agentTypeLabel(undefined)).toBe("Unassigned");
  });
  it("hides the editor on a deployment that does not report classification", () => {
    expect(agentClassificationSupported({ agent_revision: 0 })).toBe(true);
    expect(agentClassificationSupported({})).toBe(false);
  });
  it("lets the owner edit only live, bound, inference keys", () => {
    expect(agentAssignmentEditable(base, "active")).toBe(true);
    expect(agentAssignmentEditable(base, "disabled")).toBe(true);
    expect(agentAssignmentEditable(base, "revoked")).toBe(false);
    expect(agentAssignmentEditable({ ...base, kind: "management" }, "active")).toBe(false);
    expect(agentAssignmentEditable({ ...base, unbound: true, binding_state: "legacy_unbound" }, "active")).toBe(false);
    expect(agentAssignmentEditable({ ...base, agent_revision: undefined }, "active")).toBe(false);
  });
});
