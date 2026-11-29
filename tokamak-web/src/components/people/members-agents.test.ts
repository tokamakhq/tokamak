import { describe, expect, it } from "vitest";
import type { BreakdownRow } from "@tokamak/analytics";
import type { ManagedAgent } from "@/services/agent-service";
import { agentEntries } from "./people-data";

const row = (key: string, label: string, cost: string, agent = false): BreakdownRow => ({
  key,
  label,
  request_count: 1,
  total_prompt_tokens: 0,
  total_completion_tokens: 0,
  total_tokens: 10,
  estimated_cost_usd: cost,
  last_active_at: "",
  ...(agent ? { principal_kind: "agent" as const } : {}),
});

describe("agentEntries", () => {
  const usage = new Map<string, BreakdownRow>([
    ["9", row("9", "ada@acme.test", "5")],
    ["50", row("50", "invoice-reader", "2", true)],
    ["51", row("51", "old-bot", "3", true)],
    ["77", row("77", "gone@acme.test", "1")],
  ]);
  const members = new Set(["9"]);
  const directory = new Map([["50", { id: "sa_0123456789abcdef0123", name: "invoice-reader-v2" } as ManagedAgent]]);

  it("lists every agent with usage as its own row, most cost first", () => {
    const out = agentEntries(usage, members, directory);
    expect(out.map((e) => e.key)).toEqual(["51", "50"]);
  });

  it("names an agent from the directory, linking it, and keeps a deleted agent by its server label", () => {
    const [deleted, live] = agentEntries(usage, members, directory);
    expect(live).toMatchObject({ name: "invoice-reader-v2", agentId: "sa_0123456789abcdef0123" });
    expect(deleted).toMatchObject({ name: "old-bot", agentId: undefined });
  });

  it("leaves members and removed people to their own rows", () => {
    const keys = agentEntries(usage, members, directory).map((e) => e.key);
    expect(keys).not.toContain("9");
    expect(keys).not.toContain("77");
  });
});
