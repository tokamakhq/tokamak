import { describe, expect, it } from "vitest";

import type { GuardrailRule } from "@/services/guardrail-service";
import {
  actionsFor,
  cleanRule,
  collectOrgKeys,
  countByAction,
  newRule,
  nextRuleId,
  overrideCount,
  policyInput,
  prettyJson,
  ruleChips,
  ruleDetail,
  sampleInput,
  stagesFor,
  validateRule,
} from "./guardrail-model";

const pii: GuardrailRule = {
  id: "pii",
  type: "pii",
  stage: "both",
  action: "cloak",
  enabled: true,
  entities: ["email", "phone", "credit_card", "us_ssn"],
  entity_actions: { credit_card: "block", us_ssn: "block", email: "cloak" },
  custom: [{ name: "employee_id", pattern: "\\bEMP-\\d{6}\\b", mask_with: "[EMPLOYEE_ID]" }],
  threshold: 0.5,
  block_scope: "whole_request",
};

describe("rule chips and details", () => {
  it("summarises enabled rules and groups per-entity overrides by action", () => {
    const chips = ruleChips([
      { id: "secrets", type: "secrets", stage: "both", action: "mask", enabled: true },
      pii,
      { id: "cap", type: "max_chars", stage: "input", action: "block", enabled: true, limit: 2_000_000 },
      { id: "rival", type: "keyword", stage: "both", action: "flag", enabled: false, words: ["x"] },
    ]);
    expect(chips.map((c) => [c.label, c.action])).toEqual([
      ["Secrets · mask", "mask"],
      ["PII · cloak", "cloak"],
      ["credit_card, us_ssn · block", "block"],
      ["Size cap 2M chars", "block"],
    ]);
  });

  it("counts overrides that differ from the rule's action", () => {
    expect(overrideCount(pii)).toBe(2);
    expect(ruleDetail(pii)).toBe("4 entities, 1 custom");
    expect(ruleDetail({ id: "k", type: "keyword", stage: "both", action: "flag", enabled: true, words: ["acme-rival", "rivalbot"], whole_word: true })).toBe("acme-rival, rivalbot (whole words)");
    expect(ruleDetail({ id: "s", type: "secrets", stage: "both", action: "mask", enabled: true }, 222)).toBe("All 222 secret patterns plus .env assignments");
  });
});

describe("new rules", () => {
  it("picks an unused id and starts in flag (the size cap blocks)", () => {
    expect(nextRuleId("prompt_injection", [])).toBe("prompt-injection");
    expect(nextRuleId("pii", [{ id: "pii" }, { id: "pii-2" }])).toBe("pii-3");
    expect(newRule("pii", []).action).toBe("flag");
    expect(newRule("max_chars", []).action).toBe("block");
  });

  it("falls back to the engine's action and stage limits without a catalog", () => {
    expect(actionsFor("secrets")).toEqual(["flag", "mask", "block"]);
    expect(actionsFor("prompt_injection")).toEqual(["flag", "block"]);
    expect(actionsFor("pii", [{ type: "pii", label: "PII", actions: ["flag", "mask"], stages: ["input"] }])).toEqual(["flag", "mask"]);
    expect(stagesFor("max_chars")).toEqual(["input"]);
  });
});

describe("cleanRule", () => {
  it("drops fields the type does not read and overrides equal to the default", () => {
    const out = cleanRule({ ...pii, words: ["stray"], limit: 3, entity_actions: { ...pii.entity_actions, gone: "block" } });
    expect(out.words).toBeUndefined();
    expect(out.limit).toBeUndefined();
    expect(out.entity_actions).toEqual({ credit_card: "block", us_ssn: "block" });
    expect(cleanRule({ id: "k", type: "keyword", stage: "input", action: "flag", enabled: true, words: [" a ", "", "b"] }).words).toEqual(["a", "b"]);
  });
});

describe("validateRule", () => {
  it("refuses what the engine would refuse", () => {
    expect(validateRule({ ...pii, id: "Bad Id" }, [])).toMatch(/rule id/);
    expect(validateRule(pii, ["pii"])).toMatch(/already uses/);
    expect(validateRule({ ...pii, entities: [], custom: [] }, [])).toMatch(/at least one entity/);
    expect(validateRule({ ...pii, custom: [{ name: "Emp", pattern: "x" }] }, [])).toMatch(/lowercase/);
    expect(validateRule({ id: "r", type: "regex", stage: "input", action: "mask", enabled: true, patterns: [] }, [])).toMatch(/pattern/);
    expect(validateRule({ id: "c", type: "max_chars", stage: "input", action: "block", enabled: true, limit: 0 }, [])).toMatch(/positive/);
    expect(validateRule(pii, [])).toBeNull();
  });
});

describe("sandbox helpers", () => {
  it("offers a parseable sample in every request format", () => {
    expect(sampleInput("text")).toContain("AKIAZ7Q4W2E6R3T5Y7UA");
    for (const f of ["chat", "messages", "responses"] as const) {
      const body = JSON.parse(sampleInput(f)) as Record<string, unknown>;
      expect(JSON.stringify(body)).toContain("jane.doe@acme.com");
    }
    expect(JSON.parse(sampleInput("messages")).messages).toHaveLength(3);
  });

  it("counts matches by action and pretty-prints a JSON refusal", () => {
    expect(countByAction([{ action: "mask" }, { action: "mask" }, { action: "cloak" }])).toEqual({ mask: 2, cloak: 1 });
    expect(prettyJson('{"error":{"type":"guardrail_blocked"}}')).toBe('{\n  "error": {\n    "type": "guardrail_blocked"\n  }\n}');
    expect(prettyJson("not json")).toBe("not json");
  });
});

describe("collectOrgKeys", () => {
  it("lists every inference key once across agent groups and the unassigned group", () => {
    const key = (id: string, name: string, kind: "inference" | "management" = "inference") => ({ id, name, kind, is_system: false, status: "active", own: false, agent_revision: 1 });
    const group = (keys: ReturnType<typeof key>[]) => ({ agent_id: "", agent_type: "" as const, label: "", linked_keys: 0, expired_keys: 0, disabled_keys: 0, revoked_keys: 0, linked_owners: 0, keys, keys_omitted: 0, inactive_keys_omitted: 0 });
    const out = collectOrgKeys({
      agents: [group([key("k2", "release-bot"), key("k3", "admin", "management")])],
      unassigned: group([key("k1", "ci-agent"), key("k2", "release-bot")]),
    });
    expect(out.map((k) => k.id)).toEqual(["k1", "k2"]);
    expect(collectOrgKeys(null)).toEqual([]);
  });
});

describe("policy input", () => {
  it("sends allow_unscreened_voice, false when an older server omitted it", () => {
    const base = { name: " acme ", description: "", enabled: true, is_default: true, rules: [] };
    expect(policyInput(base)).toEqual({ name: "acme", description: "", enabled: true, is_default: true, rules: [], allow_unscreened_voice: false });
    expect(policyInput({ ...base, allow_unscreened_voice: true }).allow_unscreened_voice).toBe(true);
  });
});
