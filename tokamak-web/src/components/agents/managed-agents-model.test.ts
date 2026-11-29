import { describe, expect, it } from "vitest";
import { ApiError } from "@/lib/api-client";
import type { ManagedAgent } from "@/services/agent-service";
import type { OrgTeam } from "@/services/admin-service";
import type { ToolRow } from "@tokamak/analytics";
import {
  AGENT_CAPTURE_LABEL,
  agentAccess,
  agentsByPrincipal,
  agentCaptureMode,
  capturesLessThanOrg,
  agentErrorMessage,
  agentNameError,
  clientsSeen,
  describeAgentEvent,
  effectiveCapture,
  expiringSoon,
  filterAgents,
  isManagedAgentId,
  lowersCapture,
  managedByLabel,
  ownerChoices,
  ownerLabel,
  sumFigures,
  usageByAgent,
  usageReach,
} from "./managed-agents-model";

const agent = (over: Partial<ManagedAgent>): ManagedAgent => ({
  id: "sa_0123456789abcdef0123",
  name: "release-bot",
  description: "Cuts release notes.",
  status: "active",
  revision: 1,
  active_keys: 1,
  created_at: "2026-09-02T00:00:00Z",
  updated_at: "2026-09-02T00:00:00Z",
  created_by: { name: "An", left_organization: false },
  principal_user_id: 100,
  can_manage: false,
  ...over,
});

describe("isManagedAgentId", () => {
  it("routes sa_ ids to the managed detail and everything else to the label detail", () => {
    expect(isManagedAgentId("sa_0123456789abcdef0123")).toBe(true);
    for (const id of ["claude_code", "codex", "custom:0123456789abcdef", "none", "sa_", "sa_XYZ"]) {
      expect(isManagedAgentId(id)).toBe(false);
    }
  });
});

describe("agentNameError", () => {
  it("mirrors the server's name rule", () => {
    expect(agentNameError("release-bot")).toBeNull();
    expect(agentNameError(" CI-Runner ")).toBeNull();
    expect(agentNameError("ab")).not.toBeNull();
    expect(agentNameError("-bot")).not.toBeNull();
    expect(agentNameError("a--b")).not.toBeNull();
    expect(agentNameError("has space")).not.toBeNull();
    expect(agentNameError("a".repeat(41))).not.toBeNull();
  });
});

describe("agentErrorMessage", () => {
  it("explains each refusal code", () => {
    expect(agentErrorMessage(new ApiError(409, "x", "name_taken"))).toMatch(/already exists/);
    expect(agentErrorMessage(new ApiError(409, "x", "revision_stale"))).toMatch(/Reload/);
    expect(agentErrorMessage(new ApiError(403, "x", "permission_denied"))).toMatch(/owning team's owners and admins/);
    expect(agentErrorMessage(new ApiError(409, "x", "key_limit"))).toMatch(/10 active keys/);
    expect(agentErrorMessage(new ApiError(403, "", ""))).toMatch(/do not have access/);
    expect(agentErrorMessage(new Error("boom"))).toBe("boom");
  });
});

describe("filterAgents", () => {
  const list = [
    agent({ id: "sa_a1a1a1a1", name: "release-bot", team_id: 3 }),
    agent({ id: "sa_b2b2b2b2", name: "nightly-evals", description: "Eval harness", team_id: undefined }),
    agent({ id: "sa_c3c3c3c3", name: "data-backfill", team_id: 5, status: "disabled" }),
  ];
  it("filters by search, owner and status", () => {
    expect(filterAgents(list, { q: "harness", owner: "all", status: "all" }).map((a) => a.name)).toEqual(["nightly-evals"]);
    expect(filterAgents(list, { q: "", owner: "org", status: "all" }).map((a) => a.name)).toEqual(["nightly-evals"]);
    expect(filterAgents(list, { q: "", owner: "3", status: "all" }).map((a) => a.name)).toEqual(["release-bot"]);
    expect(filterAgents(list, { q: "", owner: "all", status: "disabled" }).map((a) => a.name)).toEqual(["data-backfill"]);
  });
});

describe("usageByAgent", () => {
  it("joins the organization user breakdown on each agent's backing principal", () => {
    const list = [agent({ id: "sa_a1a1a1a1", principal_user_id: 100 }), agent({ id: "sa_b2b2b2b2", principal_user_id: 200 })];
    const rows = [
      { key: "100", label: "", request_count: 7, total_prompt_tokens: 0, total_completion_tokens: 0, total_tokens: 70, estimated_cost_usd: "1.25", last_active_at: "2026-10-01T10:00:00Z" },
      { key: "999", label: "a@b.c", request_count: 3, total_prompt_tokens: 0, total_completion_tokens: 0, total_tokens: 30, estimated_cost_usd: "9", last_active_at: "" },
    ];
    const figures = usageByAgent(list, rows);
    expect(figures.get("sa_a1a1a1a1")).toEqual({ requests: 7, tokens: 70, cost: 1.25, lastActiveAt: "2026-10-01T10:00:00Z" });
    expect(figures.get("sa_b2b2b2b2")).toEqual({ requests: 0, tokens: 0, cost: 0 });
    expect(sumFigures(figures.values())).toEqual({ requests: 7, tokens: 70, cost: 1.25 });
    expect(usageByAgent(list, undefined).size).toBe(0);
  });
});

describe("ownerLabel", () => {
  const teams = [{ internal_id: 3, name: "Release", path_names: ["Platform", "Release"] }] as unknown as OrgTeam[];
  it("names the organization or the owning team", () => {
    expect(ownerLabel({ team_id: undefined }, teams)).toBe("Organization");
    expect(ownerLabel({ team_id: 3 }, teams)).toBe("Platform / Release");
    expect(ownerLabel({ team_id: 9 }, null)).toBe("Team 9");
  });
});

describe("agent access", () => {
  const teams = [
    { internal_id: 3, name: "Release" },
    { internal_id: 5, name: "Research" },
  ] as unknown as OrgTeam[];
  const orgAdmin = agentAccess({ can_manage: true, can_manage_org_agents: true, manageable_team_ids: [] });
  const teamLead = agentAccess({ can_manage: true, can_manage_org_agents: false, manageable_team_ids: [3] });
  const member = agentAccess({ can_manage: false, can_manage_org_agents: false, manageable_team_ids: [] });

  it("offers the organization only to org owners/admins, and teams only where the caller reaches", () => {
    expect(ownerChoices(teams, orgAdmin)).toEqual({ org: true, teams });
    expect(ownerChoices(teams, teamLead)).toEqual({ org: false, teams: [teams[0]] });
    expect(ownerChoices(teams, member)).toEqual({ org: false, teams: [] });
    expect(agentAccess(null)).toEqual({ canCreate: false, canManageOrg: false, teamIds: [] });
  });

  it("reads usage on the org surface for usage admins and on the team surface for that team's lead", () => {
    expect(usageReach({ team_id: 5 }, true, [])).toBe("org");
    expect(usageReach({ team_id: undefined }, true, [])).toBe("org");
    expect(usageReach({ team_id: 3 }, false, [3])).toBe("team");
    expect(usageReach({ team_id: 5 }, false, [3])).toBeNull();
    expect(usageReach({ team_id: undefined }, false, [3])).toBeNull();
  });

  it("says who manages an agent", () => {
    expect(managedByLabel({ team_id: undefined }, "Organization")).toBe("Organization owners and admins");
    expect(managedByLabel({ team_id: 3 }, "Release")).toBe("Release's owners and admins, and organization owners and admins");
  });
});

describe("clientsSeen", () => {
  const row = (client: string, requests: number) => ({ client, requests } as ToolRow);
  it("orders the observed clients by requests and gives each its share", () => {
    const seen = clientsSeen({ totals: row("", 10), tools: [row("codex-cli", 2), row("claude-code", 7), row("unknown", 1), row("opencode", 0)] });
    expect(seen.map((c) => [c.client, c.requests])).toEqual([["claude-code", 7], ["codex-cli", 2], ["unknown", 1]]);
    expect(seen[0]).toMatchObject({ label: "Claude Code", share: 0.7 });
    expect(seen[2].label).toBe("Unknown client");
  });
  it("is empty with no report or no calls", () => {
    expect(clientsSeen(undefined)).toEqual([]);
    expect(clientsSeen({ totals: row("", 0), tools: [] })).toEqual([]);
  });
});

describe("expiringSoon", () => {
  it("flags keys within 14 days and ignores expired ones", () => {
    const now = Date.parse("2026-10-01T00:00:00Z");
    expect(expiringSoon("2026-10-09T00:00:00Z", now)).toBe(true);
    expect(expiringSoon("2026-12-01T00:00:00Z", now)).toBe(false);
    expect(expiringSoon("2026-09-30T00:00:00Z", now)).toBe(false);
  });
});

describe("describeAgentEvent", () => {
  it("writes one sentence per audit action", () => {
    expect(describeAgentEvent({ occurred_at: "", action: "service_account.created", actor_name: "Mai", detail: { first_key: "ci" } })).toBe("Mai created the agent and key ci.");
    expect(describeAgentEvent({ occurred_at: "", action: "service_account.key_revoked", actor_name: "Mai", detail: { key_name: "ci" } })).toBe("Mai revoked key ci.");
    // Tokens agents held under the earlier agent-owned scheme stay in their history.
    expect(describeAgentEvent({ occurred_at: "", action: "service_account.mcp_token_created", actor_name: "Ana", detail: { token_name: "bot" } })).toBe("Ana created MCP token bot.");
    expect(describeAgentEvent({ occurred_at: "", action: "service_account.mcp_token_revoked", actor_name: "Ana", detail: { token_name: "bot" } })).toBe("Ana revoked MCP token bot.");
    expect(describeAgentEvent({ occurred_at: "", action: "service_account.disabled" })).toBe("Someone disabled the agent. Its keys stopped working.");
  });
});

describe("agent data capture", () => {
  it("reads an absent or unknown ceiling as inherit", () => {
    expect(agentCaptureMode(agent({}))).toBe("inherit");
    expect(agentCaptureMode(agent({ capture_mode: "off" }))).toBe("off");
    expect(agentCaptureMode(agent({ capture_mode: "metadata_only" }))).toBe("metadata_only");
    expect(agentCaptureMode({ capture_mode: "full" as never })).toBe("inherit");
  });

  it("records the lower of the organization's mode and the agent's ceiling, never more", () => {
    expect(effectiveCapture("inherit", "full")).toBe("full");
    expect(effectiveCapture("inherit", "metadata_only")).toBe("metadata_only");
    expect(effectiveCapture("metadata_only", "full")).toBe("metadata_only");
    expect(effectiveCapture("off", "full")).toBe("off");
    expect(effectiveCapture("inherit", "off")).toBe("off");
    expect(effectiveCapture("inherit", null)).toBe("off");
  });

  it("lists an agent as lowered only when it records less than the organization", () => {
    expect(capturesLessThanOrg("metadata_only", "full")).toBe(true);
    expect(capturesLessThanOrg("off", "metadata_only")).toBe(true);
    expect(capturesLessThanOrg("metadata_only", "metadata_only")).toBe(false);
    expect(capturesLessThanOrg("off", "off")).toBe(false);
    expect(capturesLessThanOrg("inherit", "full")).toBe(false);
  });

  it("knows which changes record less", () => {
    expect(lowersCapture("inherit", "off")).toBe(true);
    expect(lowersCapture("inherit", "metadata_only")).toBe(true);
    expect(lowersCapture("metadata_only", "off")).toBe(true);
    expect(lowersCapture("off", "inherit")).toBe(false);
    expect(lowersCapture("off", "off")).toBe(false);
  });

  it("filters the list by ceiling", () => {
    const list = [agent({ id: "sa_a1a1a1a1", name: "a" }), agent({ id: "sa_b2b2b2b2", name: "b", capture_mode: "off" }), agent({ id: "sa_c3c3c3c3", name: "c", capture_mode: "metadata_only" })];
    const base = { q: "", owner: "all", status: "all" };
    expect(filterAgents(list, base).map((a) => a.name)).toEqual(["a", "b", "c"]);
    expect(filterAgents(list, { ...base, capture: "lowered" }).map((a) => a.name)).toEqual(["b", "c"]);
    expect(filterAgents(list, { ...base, capture: "off" }).map((a) => a.name)).toEqual(["b"]);
    expect(filterAgents(list, { ...base, capture: "inherit" }).map((a) => a.name)).toEqual(["a"]);
  });

  it("describes a capture change in the activity", () => {
    expect(describeAgentEvent({ occurred_at: "", action: "service_account.capture_mode_changed", actor_name: "An", detail: { from: "inherit", to: "off" } }))
      .toBe("An changed data capture from Follow organization to Off.");
    expect(AGENT_CAPTURE_LABEL.metadata_only).toBe("Metadata only");
  });

  it("explains a refused capture mode", () => {
    expect(agentErrorMessage(new ApiError(400, "bad", "invalid_capture_mode"))).toMatch(/Follow organization, Metadata only or Off/);
  });
});

describe("agentsByPrincipal", () => {
  it("keys the organization's agents by the user id their usage rows carry", () => {
    const list = { organization_id: 5, agents: [agent({ id: "sa_a1a1a1a1", name: "invoice-reader", principal_user_id: 100 })] };
    const map = agentsByPrincipal(list, 5);
    expect(map.get("100")?.name).toBe("invoice-reader");
    expect(map.size).toBe(1);
  });

  it("never labels one organization's rows from another's listing", () => {
    const list = { organization_id: 5, agents: [agent({ principal_user_id: 100 })] };
    expect(agentsByPrincipal(list, 6).size).toBe(0);
    expect(agentsByPrincipal(null, 5).size).toBe(0);
    expect(agentsByPrincipal(list, undefined).size).toBe(0);
  });
});
